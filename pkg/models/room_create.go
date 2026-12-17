package models

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-protocol/utils"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cast"
)

func (m *RoomModel) CreateRoom(userCtx context.Context, r *plugnmeet.CreateRoomReq) (plugnmeet.StatusCode, *plugnmeet.ActiveRoomInfo, error) {
	log := m.logger.WithFields(logrus.Fields{
		"room_id":       r.GetRoomId(),
		"breakout_room": r.GetMetadata().GetIsBreakoutRoom(),
		"method":        "CreateRoom",
	})
	started := time.Now()
	log.Infoln("Room creation request received")

	// Validate the roomId to ensure it doesn't contain our internal patterns.
	if strings.Contains(r.RoomId, natsservice.UserKeyFieldPrefix) {
		log.Errorf("room_id cannot contain the reserved pattern '%s'", natsservice.UserKeyFieldPrefix)
		return plugnmeet.StatusCode_INVALID_PARAMETERS, nil, config.ErrRoomIdNotAllowed
	}
	if strings.HasPrefix(r.RoomId, natsservice.UserKeyPrefix) {
		log.Errorf("room_id cannot start with the reserved pattern '%s'", natsservice.UserKeyPrefix)
		return plugnmeet.StatusCode_INVALID_PARAMETERS, nil, config.ErrRoomIdNotAllowed
	}

	// we'll lock the same room creation until the room is created
	lockValue, err := acquireRoomCreationLockWithRetry(userCtx, m.rs, r.GetRoomId(), log)
	if err != nil {
		log.WithError(err).Errorln("failed to acquire room creation lock")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, nil, config.ErrRoomUnexpectedError
	}

	// Defer unlock using the obtained lockValue for safety.
	defer func() {
		unlockCtx, cancel := context.WithTimeout(userCtx, 5*time.Second)
		defer cancel()
		if unlockErr := m.rs.UnlockRoomCreation(unlockCtx, r.GetRoomId(), lockValue); unlockErr != nil {
			// UnlockRoomCreation in RedisService should log details
			log.WithError(unlockErr).Error("Error trying to clean up room creation lock")
		} else {
			log.Infof("Room creation lock released after %s", time.Since(started))
		}
	}()

	// check if room already exists in db or not
	roomDbInfo, err := m.ds.GetRoomInfoByRoomId(r.RoomId, 1)
	if err != nil {
		log.WithError(err).Error("Could not get room info from db")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, nil, config.ErrRoomUnexpectedError
	}

	// handle existing room logic
	if roomDbInfo != nil && roomDbInfo.Sid != "" {
		log.Info("Found existing active room in db, attempting to handle it")
		ari, err := m.handleExistingRoom(r, roomDbInfo, log)
		if err != nil {
			return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, nil, config.ErrRoomUnexpectedError
		}
		if ari != nil {
			log.Info("Successfully handled existing room, returning info")
			return plugnmeet.StatusCode_SUCCESS, ari, nil
		}
		// otherwise, we'll keep going
		log.Info("Existing room record was stale or mismatched, proceeding to create a new session")
	}

	// initialize room defaults
	m.setRoomDefaults(r)

	// reject pre-assignments that could never be created
	if err := m.validatePreassignedBreakoutRooms(r, log); err != nil {
		return plugnmeet.StatusCode_INVALID_PARAMETERS, nil, err
	}

	// an AI agent room is refused loudly instead of silently running without a boundary
	if err := m.validateAIAgentFeatures(userCtx, r, log); err != nil {
		return plugnmeet.StatusCode_INVALID_PARAMETERS, nil, err
	}

	// the AI text chat may bring its own external MCP servers; they share the
	// room-wide budget with the AI agent's servers
	if err := m.validateAITextChatMCPServers(r, log); err != nil {
		return plugnmeet.StatusCode_INVALID_PARAMETERS, nil, err
	}

	// every external URL the room would dial is vetted in this single place
	if err := m.validateAiExternalUrls(userCtx, r, log); err != nil {
		return plugnmeet.StatusCode_INVALID_PARAMETERS, nil, err
	}

	// prepare DB model
	roomDbInfo, sid := m.prepareRoomDbInfo(r, roomDbInfo)

	// save info to db
	if err := m.saveRoomDbInfo(r, roomDbInfo); err != nil {
		log.WithError(err).Error("Failed to insert or update room in db")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, nil, config.ErrRoomUnexpectedError
	}
	log = log.WithFields(logrus.Fields{
		"room_sid": sid,
	})
	log.WithField("webhook_url", roomDbInfo.WebhookUrl).Info("Room info added to DB")

	if !r.Metadata.IsBreakoutRoom {
		sipDialInFeatures := r.Metadata.RoomFeatures.SipDialInFeatures
		// in setRoomDefaults we've already verified if the feature can be enabled or not
		if sipDialInFeatures.IsAllow && sipDialInFeatures.EnableDialInOnCreate {
			ruleId, pin, err := m.lk.CreateSIPDispatchRule(r.RoomId, sipDialInFeatures.HidePhoneNumber, log)
			if err != nil {
				// just log as this isn't a critical error
				log.WithError(err).Error("failed to create SIP dispatch rule")
			} else {
				sipDialInFeatures.IsActive = true
				sipDialInFeatures.DispatchRuleId = &ruleId
				sipDialInFeatures.Pin = &pin
				sipDialInFeatures.PhoneNumbers = m.app.LivekitSipInfo.PhoneNumbers
			}
		}
	}

	// the host-supplied provider credentials and MCP endpoints stay in server-side Redis,
	// so the broadcast metadata never carries them. A breakout room inherits both from its parent
	// through a single Redis clone made right before its creation, so an empty inline configuration must not
	// wipe the keys that were just copied for it.
	insightsFeatures := r.GetMetadata().GetRoomFeatures().GetInsightsFeatures()
	agentFeatures := insightsFeatures.GetAiAgentFeatures()
	textChatFeatures := insightsFeatures.GetAiFeatures().GetAiTextChatFeatures()
	isBreakoutRoom := r.Metadata.GetIsBreakoutRoom()

	if !isBreakoutRoom || agentFeatures.GetCustomProvider() != nil {
		m.aiAgentModel.PrepareRoomCustomProvider(userCtx, r.RoomId, agentFeatures)
	}

	// strip inline MCP endpoints and credentials before the metadata is published,
	// and clear stale MCP state when a room ID is reused
	if !isBreakoutRoom || len(agentFeatures.GetMcpServers()) > 0 || len(textChatFeatures.GetMcpServers()) > 0 {
		m.aiAgentModel.PrepareRoomExternalMCP(userCtx, r.RoomId, agentFeatures, textChatFeatures)
	}

	// now create room bucket
	mt, err := m.natsService.AddRoom(roomDbInfo.ID, r.RoomId, sid, r.EmptyTimeout, r.MaxParticipants, r.Metadata)
	if err != nil {
		log.WithError(err).Error("Failed to add room to NATS")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, nil, config.ErrRoomUnexpectedError
	}
	log.WithField("table_id", roomDbInfo.ID).Info("Room info added to NATS")

	// parent rooms only pre-warm knowledge; children read what the parent fetched
	if !isBreakoutRoom && agentFeatures.GetAllowWebFetch() && len(agentFeatures.GetAllowedKnowledgeUrls()) > 0 {
		go m.aiAgentModel.PrefetchRoomKnowledge(m.ctx, r.RoomId, agentFeatures)
	}

	// preload whiteboard file if needed
	if !r.Metadata.IsBreakoutRoom {
		go m.prepareWhiteboardPreloadFile(r.Metadata, r.RoomId, sid, log)
	}

	ari := &plugnmeet.ActiveRoomInfo{
		RoomId:       r.RoomId,
		Sid:          sid,
		RoomTitle:    roomDbInfo.RoomTitle,
		IsRunning:    1,
		CreationTime: roomDbInfo.CreationTime,
		WebhookUrl:   roomDbInfo.WebhookUrl,
		Metadata:     mt,
	}

	// create and send room_created webhook
	go m.sendRoomCreatedWebhook(ari, r.EmptyTimeout, r.MaxParticipants)

	log.Infof("Successfully finished room creation after %s", time.Since(started))
	return plugnmeet.StatusCode_SUCCESS, ari, nil
}

// handleExistingRoom to handle logic if room already exists
func (m *RoomModel) handleExistingRoom(r *plugnmeet.CreateRoomReq, roomDbInfo *dbmodels.RoomInfo, log *logrus.Entry) (*plugnmeet.ActiveRoomInfo, error) {
	log = log.WithField("subMethod", "handleExistingRoom")
	log.Info("Checking NATS for live room info")

	rInfo, err := m.natsService.GetRoomInfo(r.RoomId)
	if err != nil {
		log.WithError(err).Error("failed to get room info from NATS")
		return nil, err
	}

	if rInfo == nil {
		log.Info("No active room found in NATS, proceeding to create a new session")
		return nil, nil
	}

	if rInfo.DbTableId != roomDbInfo.ID {
		log.WithFields(logrus.Fields{
			"nats_db_id": rInfo.DbTableId,
			"db_id":      roomDbInfo.ID,
		}).Warn("NATS room info does not match DB record, proceeding to create a new session")
		return nil, nil
	}

	// The room is active and matches the DB record.
	log.Info("Found matching active room in NATS, updating status")
	if err := m.natsService.UpdateRoomStatus(r.RoomId, natsservice.RoomStatusActive); err != nil {
		log.WithError(err).Error("Failed to update room status to active")
		return nil, err
	}

	return &plugnmeet.ActiveRoomInfo{
		RoomId:       rInfo.RoomId,
		Sid:          rInfo.RoomSid,
		RoomTitle:    roomDbInfo.RoomTitle,
		IsRunning:    1,
		CreationTime: roomDbInfo.CreationTime,
		WebhookUrl:   roomDbInfo.WebhookUrl,
		Metadata:     rInfo.Metadata,
	}, nil
}

// setRoomDefaults to Sets default values and metadata
func (m *RoomModel) setRoomDefaults(r *plugnmeet.CreateRoomReq) {
	// assign all the default features
	utils.PrepareDefaultRoomFeatures(r)

	// set default values
	utils.SetCreateRoomDefaultValues(r, m.app.UploadFileSettings.MaxSize, m.app.UploadFileSettings.MaxSizeWhiteboardFile, m.app.UploadFileSettings.AllowedTypes)

	// set default lock settings
	utils.SetRoomDefaultLockSettings(r)

	// set default room settings
	utils.SetDefaultRoomSettings(m.app.RoomDefaultSettings, r)

	// copyright
	copyrightConf := m.app.Client.CopyrightConf
	if copyrightConf == nil {
		r.Metadata.CopyrightConf = &plugnmeet.CopyrightConf{
			Display: true,
			Text:    "Powered by <a href=\"https://www.plugnmeet.org\" target=\"_blank\">plugNmeet</a>",
		}
	} else {
		d := &plugnmeet.CopyrightConf{
			Display: copyrightConf.Display,
			Text:    copyrightConf.Text,
		}
		if r.Metadata.CopyrightConf != nil && !copyrightConf.AllowOverride {
			r.Metadata.CopyrightConf = d
		} else if r.Metadata.CopyrightConf == nil {
			r.Metadata.CopyrightConf = d
		}
	}

	if r.Metadata.IsBreakoutRoom && r.Metadata.RoomFeatures.EnableAnalytics {
		r.Metadata.RoomFeatures.EnableAnalytics = false
	}

	if r.Metadata.RoomFeatures.InsightsFeatures != nil {
		if r.Metadata.RoomFeatures.InsightsFeatures.IsAllow && (m.app.Insights == nil || !m.app.Insights.Enabled) {
			r.Metadata.RoomFeatures.InsightsFeatures.IsAllow = false
		}
		if r.Metadata.RoomFeatures.InsightsFeatures.IsAllow {
			if r.Metadata.RoomFeatures.InsightsFeatures.TranscriptionFeatures != nil {
				maxSelectedTranscriptionTransLangs := 2
				if _, serviceCnf, err := m.app.Insights.GetProviderAccountForService(insights.ServiceTypeTranscription); err == nil {
					if num, ok := serviceCnf.Options["max_selected_trans_langs"]; ok {
						maxSelectedTranscriptionTransLangs = cast.ToInt(num)
					}
				}
				r.Metadata.RoomFeatures.InsightsFeatures.TranscriptionFeatures.MaxSelectedTransLangs = int32(maxSelectedTranscriptionTransLangs)
			}

			if r.Metadata.RoomFeatures.InsightsFeatures.ChatTranslationFeatures != nil {
				maxSelectedChatTransLangs := 5
				if _, serviceCnf, err := m.app.Insights.GetProviderAccountForService(insights.ServiceTypeTranslation); err == nil {
					if num, ok := serviceCnf.Options["max_selected_trans_langs"]; ok {
						maxSelectedChatTransLangs = cast.ToInt(num)
					}
				}
				r.Metadata.RoomFeatures.InsightsFeatures.ChatTranslationFeatures.MaxSelectedTransLangs = int32(maxSelectedChatTransLangs)
			}

			// store the AI agent features with every documented default applied
			if aiAgentFeatures := r.Metadata.RoomFeatures.InsightsFeatures.GetAiAgentFeatures(); aiAgentFeatures != nil {
				r.Metadata.RoomFeatures.InsightsFeatures.AiAgentFeatures = insightsservice.NormalizeAIAgentFeatures(aiAgentFeatures)
			}
		}
	}

	if r.Metadata.RoomFeatures.SipDialInFeatures != nil {
		if (m.app.LivekitSipInfo == nil || !m.app.LivekitSipInfo.Enabled) && r.Metadata.RoomFeatures.SipDialInFeatures.IsAllow {
			r.Metadata.RoomFeatures.SipDialInFeatures.IsAllow = false
		}
	}

	m.applyAIAgentRoomDefaults(r)
}

// applyAIAgentRoomDefaults prepares a room that hosts the AI agent: the
// session routing config is normalized to its mode, the 1-on-1 participants get
// a focused setup and the breakout rooms every session runs in are enabled with
// room for each concurrent session.
func (m *RoomModel) applyAIAgentRoomDefaults(r *plugnmeet.CreateRoomReq) {
	insightsFeatures := r.GetMetadata().GetRoomFeatures().GetInsightsFeatures()
	features := insightsFeatures.GetAiAgentFeatures()
	if !features.GetIsAllow() {
		return
	}

	// apply the defaults of the selected session mode (auto_start_agent, the cleaned participant roster, ...)
	// before anything reads them
	features = insightsservice.NormalizeAIAgentFeatures(features)
	insightsFeatures.AiAgentFeatures = features

	// Only the participants that talk to the agent are expected to be in the
	// room, so the media and interaction features they do not need are off.
	// That holds for a fixed roster and for per-user sessions.
	if len(insightsservice.AIAgentAllowedParticipantIds(features)) > 0 ||
		features.GetSessionMode() == plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER {
		applyAIAgentSessionRoomFeatures(r.Metadata)
	}

	// Every AI session runs in its own breakout room, so a parent room can never
	// disable them. The concurrent sessions are capped separately by
	// effectiveMaxAISessions, so allowed_number_rooms stays a host setting. A
	// breakout room only inherits the routing of the parent.
	if r.GetMetadata().IsBreakoutRoom {
		return
	}
	r.Metadata.RoomFeatures.BreakoutRoomFeatures.IsAllow = true
}

// applyAIAgentSessionRoomFeatures disables the features and the waiting room an
// AI agent session never needs and locks the workspace surfaces only the agent
// hands out, plus the private chat nobody else is in the room for.
func applyAIAgentSessionRoomFeatures(meta *plugnmeet.RoomMetadata) {
	if meta == nil {
		return
	}
	if rf := meta.GetRoomFeatures(); rf != nil {
		agent := rf.GetInsightsFeatures().GetAiAgentFeatures()
		rf.AllowWebcams = false
		rf.AllowScreenShare = false
		rf.AllowRaiseHand = new(false)
		rf.AllowReactions = new(false)
		if rf.WaitingRoomFeatures != nil {
			rf.WaitingRoomFeatures.IsActive = false
		}
		// an agent that cannot write to the whiteboard never captures it and never
		// leaves a drawing quota behind, and a breakout child hides the board it
		// would only inherit from its parent. The parent lobby keeps its whiteboard.
		if !agent.GetAllowWhiteboardWrite() {
			agent.AllowVisionCapture = false
			if rules := agent.GetActivityRules(); rules != nil {
				rules.MinWhiteboardDrawings = 0
			}
			if meta.GetIsBreakoutRoom() {
				if wb := rf.GetWhiteboardFeatures(); wb != nil {
					wb.IsAllow = false
					wb.Visible = false
				}
			}
		}
		// activate the pad the agent may write to, so the client pre-warms the editor and shows the footer icon from
		// the start of the session; it stays invisible until the agent opens or writes to it
		if agent.GetAllowNotepadWrite() {
			if np := rf.GetSharedNotePadFeatures(); np != nil && np.GetIsAllow() {
				if np.NotePadId == "" {
					np.NotePadId = uuid.NewString()
				}
				np.IsActive = true
			}
		}
	}
	if meta.DefaultLockSettings == nil {
		meta.DefaultLockSettings = new(plugnmeet.LockSettings)
	}
	// the agent owns the whiteboard and the shared notepad, so nobody starts
	// with the pen, not even an admin or the presenter
	meta.DefaultLockSettings.LockPrivateChat = new(true)
	meta.DefaultLockSettings.LockWhiteboard = new(true)
	meta.DefaultLockSettings.LockSharedNotepad = new(true)
}

// validateAIAgentFeatures refuses an AI agent room that could never run safely:
// a missing prompt or topic, an unreadable E2EE key, an unusable session mode or
// a missing provider. ValidateAIAgentFeatures also enforces the session mode,
// which a breakout child with its single controlled participant passes.
func (m *RoomModel) validateAIAgentFeatures(userCtx context.Context, r *plugnmeet.CreateRoomReq, log *logrus.Entry) error {
	features := r.GetMetadata().GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
	if !features.GetIsAllow() {
		return nil
	}

	// auto-generated ids would bypass the roster of a controlled-users room
	if r.GetMetadata().GetRoomFeatures().GetAutoGenUserId() &&
		features.GetSessionMode() == plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS {
		log.WithError(config.ErrAIAgentAutoGenUserIdUnsupported).Warn("ai_agent_features was refused")
		return config.ErrAIAgentAutoGenUserIdUnsupported
	}

	e2ee := r.GetMetadata().GetRoomFeatures().GetEndToEndEncryptionFeatures()
	insightsAllowed := r.GetMetadata().GetRoomFeatures().GetInsightsFeatures().GetIsAllow()

	var err error
	// A breakout room inherits the provider credentials and the external MCP
	// servers of its parent through a Redis clone, never through the metadata, so
	// it must be validated against the room-scoped configuration that was copied
	// for it. Any other room is validated from the request itself.
	if r.GetMetadata().GetIsBreakoutRoom() {
		err = m.aiAgentModel.ValidateRoomAIAgentFeatures(userCtx, r.RoomId, features, e2ee, insightsAllowed, log)
	} else {
		err = m.aiAgentModel.ValidateAIAgentFeatures(features, e2ee, insightsAllowed, log)
	}
	if err != nil {
		log.WithError(err).Warn("ai_agent_features was refused")
		return err
	}

	return nil
}

// validateAITextChatMCPServers refuses AI text chat MCP servers that could never
// be warmed: the feature must be enabled, the endpoints must pass the same shape
// checks as the AI agent's, and the merged room configuration must stay within
// the shared server budget.
func (m *RoomModel) validateAITextChatMCPServers(r *plugnmeet.CreateRoomReq, log *logrus.Entry) error {
	insightsFeatures := r.GetMetadata().GetRoomFeatures().GetInsightsFeatures()
	features := insightsFeatures.GetAiFeatures().GetAiTextChatFeatures()
	servers := features.GetMcpServers()
	if len(servers) == 0 {
		return nil
	}
	if !insightsFeatures.GetIsAllow() || !features.GetIsAllow() {
		log.Warn("ai text chat mcp servers rejected: the ai text chat is not enabled")
		return config.ErrAIAgentInvalidMCPServer
	}

	if err := insightsservice.ValidateExternalMCPServers(servers, log); err != nil {
		log.WithError(err).Warn("ai text chat mcp servers were refused")
		return err
	}

	agentServers := insightsFeatures.GetAiAgentFeatures().GetMcpServers()
	if _, err := insightsservice.MergeExternalMCPServers(agentServers, servers); err != nil {
		log.WithError(err).Warn("ai text chat mcp servers were refused")
		return err
	}

	return nil
}

// validateAiExternalUrls vets every external URL a room is about to dial:
// the AI agent's knowledge prefixes must be readable and its MCP servers, like the AI text chat's, must be dialable.
// The deployment's external_url_hook may refuse the room or vet them too. It runs on the normalised features,
// which keep every host-supplied knowledge prefix so an unusable one can still be refused here.
func (m *RoomModel) validateAiExternalUrls(userCtx context.Context, r *plugnmeet.CreateRoomReq, log *logrus.Entry) error {
	if r.GetMetadata().GetIsBreakoutRoom() {
		// a breakout room inherits the endpoints its parent already had vetted
		return nil
	}

	insightsFeatures := r.GetMetadata().GetRoomFeatures().GetInsightsFeatures()
	agentFeatures := insightsFeatures.GetAiAgentFeatures()
	chatFeatures := insightsFeatures.GetAiFeatures().GetAiTextChatFeatures()
	hook := mcp.NewExternalURLHookRunner(m.app.Hooks, log)

	if agentFeatures.GetIsAllow() {
		if err := mcp.ValidateAllowedKnowledgeURLs(userCtx, r.RoomId, agentFeatures.GetAllowedKnowledgeUrls(), hook); err != nil {
			log.WithError(err).Warn("allowed_knowledge_urls was refused")
			if errors.Is(err, mcp.ErrInvalidExternalURL) {
				return config.ErrAIAgentInvalidRequest
			}
			return err
		}
		if err := mcp.ValidateExternalMCPServerURLsWithHook(userCtx, r.RoomId, agentFeatures.GetMcpServers(), hook); err != nil {
			log.WithError(err).Warn("mcp_servers was refused")
			return err
		}
	}

	if chatFeatures.GetIsAllow() || len(chatFeatures.GetMcpServers()) > 0 {
		if err := mcp.ValidateExternalMCPServerURLsWithHook(userCtx, r.RoomId, chatFeatures.GetMcpServers(), hook); err != nil {
			log.WithError(err).Warn("ai text chat mcp servers were refused")
			return err
		}
	}

	return nil
}

// validatePreassignedBreakoutRooms rejects pre-assignment lists that can never
// be created: the count must fit both the server-wide maximum breakout rooms
// and the room's own allowed_number_rooms, and a user may not be pre-assigned
// to more than one room. It must run after setRoomDefaults so the implicit
// allowed_number_rooms default (6) is accounted for. Breakout rooms themselves
// clear pre-assigned rooms, so this is a no-op for them.
func (m *RoomModel) validatePreassignedBreakoutRooms(r *plugnmeet.CreateRoomReq, log *logrus.Entry) error {
	features := r.Metadata.RoomFeatures.BreakoutRoomFeatures
	if features == nil || len(features.PreassignedRooms) == 0 {
		return nil
	}
	count := uint32(len(features.PreassignedRooms))

	if s := m.app.RoomDefaultSettings; s != nil && s.MaxNumBreakoutRooms != nil {
		serverMax := *s.MaxNumBreakoutRooms
		if serverMax > 0 && count > serverMax {
			log.Errorf("preassigned_rooms count (%d) exceeds the server maximum breakout rooms (%d)", count, serverMax)
			return config.ErrRoomPreassignedLimit
		}
	}
	if allowedRooms := features.AllowedNumberRooms; allowedRooms > 0 && count > allowedRooms {
		log.Errorf("preassigned_rooms count (%d) exceeds allowed_number_rooms (%d)", count, allowedRooms)
		return config.ErrRoomPreassignedLimit
	}

	// a user can only be pre-assigned to a single room; crossed assignments
	// would be rejected at breakout-room creation time, so reject them here
	// so API callers get an immediate error.
	assignedUsers := make(map[string]struct{})
	for _, room := range features.PreassignedRooms {
		for _, u := range room.UserIds {
			if _, ok := assignedUsers[u]; ok {
				log.Errorf("user (%s) is pre-assigned to multiple breakout rooms", u)
				return config.ErrRoomPreassignedUser
			}
			assignedUsers[u] = struct{}{}
		}
	}
	return nil
}

// prepareRoomDbInfo Prepares DB model for room
func (m *RoomModel) prepareRoomDbInfo(r *plugnmeet.CreateRoomReq, existing *dbmodels.RoomInfo) (*dbmodels.RoomInfo, string) {
	sId := uuid.New().String()
	isBreakoutRoom := 0
	parentRoomID := ""
	if r.Metadata.IsBreakoutRoom {
		isBreakoutRoom = 1
		parentRoomID = r.Metadata.ParentRoomId
	}

	if existing == nil {
		existing = &dbmodels.RoomInfo{
			RoomTitle:          r.Metadata.RoomTitle,
			RoomId:             r.RoomId,
			Sid:                sId,
			JoinedParticipants: 0,
			IsRunning:          1,
			WebhookUrl:         "",
			IsBreakoutRoom:     isBreakoutRoom,
			ParentRoomID:       parentRoomID,
		}
	} else {
		existing.Sid = sId
		existing.IsBreakoutRoom = isBreakoutRoom
		existing.ParentRoomID = parentRoomID
	}
	if r.Metadata.WebhookUrl != nil {
		existing.WebhookUrl = *r.Metadata.WebhookUrl
	}
	return existing, sId
}

// saveRoomDbInfo stores the prepared room row. A brand-new breakout room clones
// its parent's row, so all table columns are inherited; anything else is a plain
// insert or update.
func (m *RoomModel) saveRoomDbInfo(r *plugnmeet.CreateRoomReq, info *dbmodels.RoomInfo) error {
	if r.GetMetadata().GetIsBreakoutRoom() && info.ID == 0 {
		if _, parentTableId, err := helpers.ParseBreakoutParentRoomRef(r.GetMetadata().GetParentRoomId()); err == nil && parentTableId > 0 {
			return m.ds.CloneParentRoomInfoForBreakout(parentTableId, info)
		}
	}

	_, err := m.ds.InsertOrUpdateRoomInfo(info)
	return err
}

// prepareWhiteboardPreloadFile preload whiteboard file
func (m *RoomModel) prepareWhiteboardPreloadFile(meta *plugnmeet.RoomMetadata, roomId, roomSid string, log *logrus.Entry) {
	defer func() {
		if r := recover(); r != nil {
			log.WithField("panic", r).Error("recovered from panic in background whiteboard file processing")
		}
	}()

	wbf := meta.RoomFeatures.WhiteboardFeatures
	if wbf == nil || !wbf.IsAllow || wbf.PreloadFile == nil || *wbf.PreloadFile == "" {
		return
	}
	preloadFile := *wbf.PreloadFile
	log = log.WithFields(logrus.Fields{
		"preload_file_url": preloadFile,
		"subMethod":        "prepareWhiteboardPreloadFile",
	})

	log.Info("Preparing preloaded whiteboard file")
	maxSize := *m.app.RoomDefaultSettings.MaxPreloadedWhiteboardFileSizeByte

	if _, err := m.fileModel.DownloadAndProcessWhiteboardFile(roomId, roomSid, preloadFile, maxSize, nil, log); err != nil {
		log.WithError(err).Error("Failed to download and process preloaded whiteboard file")
		if notifyErr := m.natsService.NotifyErrorMsg(roomId, "notifications.preloaded-whiteboard-file-processing-error", nil); notifyErr != nil {
			log.WithError(notifyErr).Error("failed to send notification for whiteboard processing error")
		}
	}

	// Read the latest metadata from NATS instead of broadcasting the creation-time
	// snapshot, which would revert any metadata change made while the file was
	// processing (e.g. whiteboardFileId from the conversion above).
	latestMeta, err := m.natsService.GetRoomMetadataStruct(roomId)
	if err != nil {
		log.WithError(err).Error("failed to get room metadata to clear preload file")
		return
	}
	if latestMeta == nil || latestMeta.RoomFeatures == nil || latestMeta.RoomFeatures.WhiteboardFeatures == nil {
		log.Warn("room metadata not found, skipping clearing of preload file")
		return
	}

	// clear only the preload file, keep the rest of the metadata untouched
	latestMeta.RoomFeatures.WhiteboardFeatures.PreloadFile = nil
	if updateErr := m.natsService.UpdateAndBroadcastRoomMetadata(roomId, latestMeta); updateErr != nil {
		log.WithError(updateErr).Error("failed to update room metadata to clear preload file")
		return
	}

	log.Info("Successfully proceeded preload file and cleared from room metadata")
}

// sendRoomCreatedWebhook to send webhook
func (m *RoomModel) sendRoomCreatedWebhook(info *plugnmeet.ActiveRoomInfo, emptyTimeout, maxParticipants *uint32) {
	if m.webhookNotifier != nil {
		m.webhookNotifier.RegisterWebhook(info.RoomId, info.Sid)
		msg := &plugnmeet.CommonNotifyEvent{
			Event: new("room_created"),
			Room: &plugnmeet.NotifyEventRoom{
				RoomId:          &info.RoomId,
				Sid:             &info.Sid,
				CreationTime:    new(uint64(info.CreationTime)),
				Metadata:        &info.Metadata,
				EmptyTimeout:    emptyTimeout,
				MaxParticipants: maxParticipants,
			},
		}

		if err := m.webhookNotifier.SendWebhookEvent(msg); err != nil {
			m.logger.WithError(err).Error("Error sending room created webhook")
		}
	}
}
