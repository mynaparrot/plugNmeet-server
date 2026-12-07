package models

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	"github.com/sirupsen/logrus"
)

var validUserIDRegex = regexp.MustCompile("^[a-zA-Z0-9-_]+$")

func (m *UserModel) GetPNMJoinToken(ctx context.Context, g *plugnmeet.GenerateTokenReq, backToMainRoom bool) (plugnmeet.StatusCode, string, error) {
	log := m.logger.WithFields(logrus.Fields{
		"room_id":  g.GetRoomId(),
		"user_id":  g.GetUserInfo().GetUserId(),
		"name":     g.GetUserInfo().GetName(),
		"is_admin": g.GetUserInfo().GetIsAdmin(),
		"method":   "GetPNMJoinToken",
	})
	log.Infoln("request to generate join token")

	// Step 1: Wait until any ongoing room creation process is complete to avoid race conditions.
	_ = waitUntilRoomCreationCompletes(ctx, m.rs, g.GetRoomId(), log)

	// Step 2: Validate the user's name to prevent conflicts with reserved system names.
	if g.GetUserInfo().GetName() == config.RecorderUserAuthName {
		log.Warnf("name: %s is reserved for internal use only", config.RecorderUserAuthName)
		return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrUserReservedName
	}
	if config.IsUserIdInternal(g.GetUserInfo().GetUserId()) {
		log.Warnf("user_id: %s is reserved for internal use only", g.GetUserInfo().GetUserId())
		return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrUserReservedUserId
	}
	if strings.HasSuffix(g.GetUserInfo().GetUserId(), config.NativeTwinIdentitySuffix) {
		log.Warnf("user_id: suffix %s is reserved for internal use only", config.NativeTwinIdentitySuffix)
		return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrUserReservedUserId
	}

	// Step 3: Fetch the current room information and metadata from NATS.
	rInfo, meta, err := m.natsService.GetRoomInfoWithMetadata(g.GetRoomId())
	if err != nil {
		log.WithError(err).Errorln("failed to get room info with metadata")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
	}

	if rInfo == nil || meta == nil {
		log.Warnln("did not find correct room info")
		return plugnmeet.StatusCode_ROOM_NOT_FOUND, "", config.ErrUserRoomInfoNotFound
	}

	// Step 4: Ensure the room is not in an ended state.
	if rInfo.Status == natsservice.RoomStatusEnded {
		log.Warnln("room found in delete status, need to recreate it")
		return plugnmeet.StatusCode_ROOM_NOT_ACTIVE, "", config.ErrUserRoomEnded
	}

	if g.UserInfo.UserMetadata == nil {
		g.UserInfo.UserMetadata = new(plugnmeet.UserMetadata)
	}
	if g.UserInfo.UserMetadata.RaisedHand == nil {
		g.UserInfo.UserMetadata.RaisedHand = new(plugnmeet.UserRaisedHand)
	}

	// Step 5: If no external user ID is provided, use the internal user ID as the default.
	if g.UserInfo.UserMetadata.ExUserId == nil || *g.UserInfo.UserMetadata.ExUserId == "" {
		// if empty, then we'll use the default user id
		g.UserInfo.UserMetadata.ExUserId = new(strings.Clone(g.UserInfo.UserId))
	}

	// Step 6: Handle user ID generation and duplicate user checks.
	// during backToMainRoom we'll not generate user id
	if !backToMainRoom && meta.RoomFeatures.AutoGenUserId != nil && *meta.RoomFeatures.AutoGenUserId {
		if g.UserInfo.UserId != config.RecorderBot && g.UserInfo.UserId != config.RtmpBot {
			// we'll auto generate user id no matter what sent
			g.UserInfo.UserId = uuid.NewString()
			log.WithFields(logrus.Fields{
				"ex_user_id":  g.UserInfo.GetUserMetadata().GetExUserId(),
				"new_user_id": g.UserInfo.GetUserId(),
			}).Infof("room has auto generated userId feature enabled, assigning new random user_id: %s", g.UserInfo.GetUserId())
		}
	} else {
		// If auto-generation is off, check if a user with the same ID is already online.
		// If so, remove the existing participant to prevent a duplicate join issue.
		status, err := m.natsService.GetRoomUserStatus(g.GetRoomId(), g.GetUserInfo().GetUserId())
		if err != nil {
			log.WithError(err).Errorln("failed to get room user status")
			return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
		}
		if status == natsservice.UserStatusOnline {
			log.Warnln("same user found in online status, removing that user before re-generating token")

			_, _ = m.RemoveParticipant(&plugnmeet.RemoveParticipantReq{
				RoomId: g.GetRoomId(),
				UserId: g.GetUserInfo().GetUserId(),
				Msg:    "notifications.room-disconnected-duplicate-entry",
			})

			// Wait for the user to be fully offline before proceeding.
			m.waitForUserToBeOffline(ctx, g.GetRoomId(), g.GetUserInfo().GetUserId(), log)
		}
	}

	// Step 7: Validate the format of the final user ID.
	if !validUserIDRegex.MatchString(g.UserInfo.UserId) {
		log.Warnln("user_id should only contain ASCII letters (a-z A-Z), digits (0-9) or -_")
		return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrUserInvalidUserId
	}
	// Add an extra check to ensure our chosen separator pattern is not present.
	if strings.Contains(g.UserInfo.UserId, natsservice.UserKeyFieldPrefix) {
		log.Warnf("user_id cannot contain the reserved pattern '%s'", natsservice.UserKeyFieldPrefix)
		return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrUserInvalidUserId
	}
	if strings.HasPrefix(g.UserInfo.UserId, natsservice.UserKeyPrefix) {
		log.Warnf("user_id cannot start with the reserved pattern '%s'", natsservice.UserKeyPrefix)
		return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrUserInvalidUserId
	}

	// Step 8: Assign permissions and lock settings based on whether the user is an admin.
	if g.UserInfo.IsAdmin {
		g.UserInfo.UserMetadata.IsAdmin = true
		g.UserInfo.UserMetadata.WaitForApproval = false
		g.UserInfo.UserMetadata.LockSettings = new(plugnmeet.LockSettings)

		if !insightsservice.IsOneOnOneAIAgentRoom(meta) {
			// check current room users to make presenter
			if err := m.CreateNewPresenter(g); err != nil {
				log.WithError(err).Errorln("failed to create new presenter")
				return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
			}
			// except for whiteboard, which should follow as room settings for non-presenter
			// otherwise UI become confusion during allowing other admin to draw on whiteboard
			// admin can always take over the whiteboard
			if !g.UserInfo.UserMetadata.GetIsPresenter() {
				if roomLocks := meta.GetDefaultLockSettings(); roomLocks != nil {
					g.UserInfo.UserMetadata.LockSettings.LockWhiteboard = roomLocks.LockWhiteboard
				}
			}
		}
	} else {
		// only the pre-authorized participants of an AI agent session may join
		aiFeatures := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
		if allowedIds := insightsservice.AIAgentAllowedParticipantIds(aiFeatures); aiFeatures.GetIsAllow() && len(allowedIds) > 0 {
			if !containsUserId(allowedIds, g.GetUserInfo().GetUserId()) {
				log.Warnln("user is not allowed to join this AI session")
				return plugnmeet.StatusCode_INVALID_PARAMETERS, "", config.ErrAIAgentUserNotAllowed
			}
		}

		m.AssignLockSettingsToUser(meta, g)

		// if waiting room features active then we won't allow direct access
		if meta.RoomFeatures.WaitingRoomFeatures.IsActive && !backToMainRoom {
			g.UserInfo.UserMetadata.WaitForApproval = true
		}
	}

	// previous_session_context is server-side state: the NATS bucket is broadcast
	// to every participant, so the payload is kept in Redis and stripped before
	// the user is added to the room.
	prevSessionCtx := strings.TrimSpace(g.GetUserInfo().GetUserMetadata().GetPreviousSessionContext())
	if prevSessionCtx != "" {
		g.UserInfo.UserMetadata.PreviousSessionContext = nil
	}

	// a 1-on-1 AI agent room is owned by the agent, whoever joins it
	lockAIAgentRoomWorkspace(meta, g)

	if g.UserInfo.UserMetadata.RecordWebcam == nil {
		g.UserInfo.UserMetadata.RecordWebcam = new(true)
	}

	// Step 9: a per-user AI session runs in the participant's own 1-on-1 room,
	// so the token must target that room instead of the parent lobby.
	if !backToMainRoom {
		perUserRoomId, perUserErr := m.perUserAISessionRoom(ctx, g, meta, prevSessionCtx, m.breakoutModel.EnsurePerUserAIBreakoutRoom, log)
		if perUserErr != nil {
			log.WithError(perUserErr).Errorln("failed to prepare the per-user AI session room")
			// a full session is user-facing; any other failure is operational and
			// must not leak a breakout-room sentinel into the join response
			if errors.Is(perUserErr, config.ErrAIAgentSessionsFull) {
				return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", perUserErr
			}
			return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
		}
		if perUserRoomId != "" {
			g.RoomId = perUserRoomId
			log = log.WithField("room_id", perUserRoomId)
			// the 1-on-1 room carries its own, stricter lock settings
			m.AssignLockSettingsToUserFromRoom(g)
			// a rejoin must not leave the previous connection in the room behind
			if status, sErr := m.natsService.GetRoomUserStatus(perUserRoomId, g.GetUserInfo().GetUserId()); sErr == nil && status == natsservice.UserStatusOnline {
				_, _ = m.RemoveParticipant(&plugnmeet.RemoveParticipantReq{
					RoomId: perUserRoomId,
					UserId: g.GetUserInfo().GetUserId(),
					Msg:    "notifications.room-disconnected-duplicate-entry",
				})
				m.waitForUserToBeOffline(ctx, perUserRoomId, g.GetUserInfo().GetUserId(), log)
			}

			// the per-user room has its own limits, not the parent lobby's
			rInfo, meta, err = m.natsService.GetRoomInfoWithMetadata(perUserRoomId)
			if err != nil || rInfo == nil {
				log.WithError(err).Errorln("failed to get per-user room info")
				return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
			}
		}
	}

	// the agent of the session room reads its copy of the context from Redis; a
	// participant still queued in the parent lobby keeps it there until admitted
	if prevSessionCtx != "" {
		if err := m.rs.SaveAIAgentPreviousSessionContext(ctx, g.RoomId, g.GetUserInfo().GetUserId(), prevSessionCtx); err != nil {
			log.WithError(err).Warnln("failed to save the previous session context")
		}
	}

	// the lobby of an open per-user AI session is limited by its session slots instead
	var maxParticipants uint64
	if rInfo.MaxParticipants > 0 && !insightsservice.IsOpenPerUserAISessionParent(meta) {
		maxParticipants = rInfo.MaxParticipants
	}

	// Step 10: Add the user's information to the NATS key-value store for the room,
	// atomically with the max_participants check so two joins cannot oversubscribe it.
	err = m.natsService.AdmitParticipant(g.RoomId, g.UserInfo.UserId, maxParticipants, func() error {
		return m.natsService.AddUser(g.RoomId, g.UserInfo.UserId, g.UserInfo.Name, g.UserInfo.IsAdmin, g.UserInfo.UserMetadata.IsPresenter, g.UserInfo.UserMetadata, g.UserInfo.ClientType)
	})
	if err != nil {
		if errors.Is(err, config.ErrAuthMaxParticipants) {
			return plugnmeet.StatusCode_CONFLICT, "", config.ErrAuthMaxParticipants
		}
		log.WithError(err).Errorln("failed to add user to nats")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
	}

	// Step 11: Generate and return the final JWT for the client to use.
	c := &plugnmeet.PlugNmeetTokenClaims{
		Name:       g.UserInfo.Name,
		UserId:     g.UserInfo.UserId,
		RoomId:     g.RoomId,
		IsAdmin:    g.UserInfo.IsAdmin,
		IsHidden:   g.UserInfo.IsHidden,
		ClientType: g.UserInfo.ClientType,
	}

	token, err := m.am.GeneratePNMJoinToken(c)
	if err != nil {
		log.WithError(err).Errorln("failed to sign pnm join token")
		return plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, "", config.ErrUserUnexpectedError
	}

	log.Infoln("Successfully generated pnm join token")
	return plugnmeet.StatusCode_SUCCESS, token, nil
}

// AssignLockSettingsToUserFromRoom re-applies the lock settings after the user
// was moved to another room of the same session.
func (m *UserModel) AssignLockSettingsToUserFromRoom(g *plugnmeet.GenerateTokenReq) {
	meta, err := m.natsService.GetRoomMetadataStruct(g.GetRoomId())
	if err != nil || meta == nil {
		return
	}

	g.UserInfo.UserMetadata.LockSettings = new(plugnmeet.LockSettings)
	m.AssignLockSettingsToUser(meta, g)
	lockAIAgentRoomWorkspace(meta, g)
}

// lockAIAgentRoomWorkspace locks the workspace in a 1-on-1 AI agent room, where the agent owns the whiteboard and the notepad.
// It overrides whatever lock settings the user already carried, e.g. from the parent lobby, and mutes anyone who joins
// only to observe someone else's session.
func lockAIAgentRoomWorkspace(meta *plugnmeet.RoomMetadata, g *plugnmeet.GenerateTokenReq) {
	if !insightsservice.IsOneOnOneAIAgentRoom(meta) {
		return
	}
	if g.UserInfo.UserMetadata.LockSettings == nil {
		g.UserInfo.UserMetadata.LockSettings = new(plugnmeet.LockSettings)
	}

	g.UserInfo.UserMetadata.IsPresenter = false
	g.UserInfo.UserMetadata.WaitForApproval = false
	g.UserInfo.UserMetadata.LockSettings.LockWhiteboard = new(true)
	g.UserInfo.UserMetadata.LockSettings.LockSharedNotepad = new(true)

	// only the named participant talks to the agent; an observer, typically an admin, joins with the microphone locked
	if allowed := insightsservice.AIAgentAllowedParticipantIds(meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()); len(allowed) > 0 && !containsUserId(allowed, g.GetUserInfo().GetUserId()) {
		g.UserInfo.UserMetadata.LockSettings.LockMicrophone = new(true)
	}
}

// adminAISessionPreCreate reports whether an admin's own 1-on-1 room should be
// pre-created: only when the room runs auto per-user sessions and the admin is
// explicitly pre-authorized. An observer admin must not hold a session slot.
func adminAISessionPreCreate(f *plugnmeet.InsightsAIAgentFeatures, userId string) bool {
	return insightsservice.IsAutoPerUserAISessionRoom(f) && containsUserId(insightsservice.AIAgentAllowedParticipantIds(f), userId)
}

// ensurePerUserRoomFn returns the participant's own 1-on-1 AI session room.
type ensurePerUserRoomFn func(ctx context.Context, parentRoomId, userId, userName, previousSessionContext string) (string, error)

// perUserAISessionRoom returns the participant's own 1-on-1 AI room of an auto
// per-user session, or an empty id when the participant joins the requested room.
func (m *UserModel) perUserAISessionRoom(ctx context.Context, g *plugnmeet.GenerateTokenReq, meta *plugnmeet.RoomMetadata, prevSessionCtx string, ensure ensurePerUserRoomFn, log *logrus.Entry) (string, error) {
	aiFeatures := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
	if !insightsservice.IsAutoPerUserAISessionRoom(aiFeatures) || meta.GetIsBreakoutRoom() {
		return "", nil
	}
	userId := g.GetUserInfo().GetUserId()
	if config.IsUserIdInternal(userId) {
		return "", nil
	}

	parentRoomId := g.GetRoomId()
	if g.GetUserInfo().GetIsAdmin() {
		// the admin stays in the main room; their own room is only prepared ahead
		// of time, so a failure here must not block the join
		if adminAISessionPreCreate(aiFeatures, userId) {
			if _, err := ensure(ctx, parentRoomId, userId, g.GetUserInfo().GetName(), prevSessionCtx); err != nil {
				log.WithError(err).Warnln("failed to pre-create the admin's 1-on-1 AI session room")
			}
		}
		return "", nil
	}

	if aiFeatures.GetSessionMode() == plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER {
		return m.openPerUserAISessionRoom(ctx, g, parentRoomId, prevSessionCtx, ensure, log)
	}

	if err := m.addUserToParentRoom(g, parentRoomId, log); err != nil {
		return "", err
	}

	return ensure(ctx, parentRoomId, userId, g.GetUserInfo().GetName(), prevSessionCtx)
}

// openPerUserAISessionRoom gives the participant their own room of an open
// per-user AI session, or queues them in the parent room until a slot frees up.
func (m *UserModel) openPerUserAISessionRoom(ctx context.Context, g *plugnmeet.GenerateTokenReq, parentRoomId, prevSessionCtx string, ensure ensurePerUserRoomFn, log *logrus.Entry) (string, error) {
	userId := g.GetUserInfo().GetUserId()

	// an already open child room is a rejoin and wins over the queue
	if !m.breakoutModel.HasPerUserAIBreakoutRoom(parentRoomId, userId) && m.breakoutModel.hasWaitingAISessionUsers(parentRoomId, userId) {
		log.Info("participants are waiting for an AI session slot, queueing this user")
		g.UserInfo.UserMetadata.WaitForApproval = true
		return "", nil
	}

	// the child room looks the participant up in the parent room
	if err := m.addUserToParentRoom(g, parentRoomId, log); err != nil {
		return "", err
	}
	g.UserInfo.UserMetadata.WaitForApproval = false

	childRoomId, err := ensure(ctx, parentRoomId, userId, g.UserInfo.GetName(), prevSessionCtx)
	if err != nil {
		if errors.Is(err, config.ErrAIAgentSessionsFull) {
			log.Info("no AI session slot is free, queueing this user")
			g.UserInfo.UserMetadata.WaitForApproval = true
			return "", nil
		}
		return "", err
	}

	return childRoomId, nil
}

// addUserToParentRoom registers the participant in the parent room, so their
// child room can look them up there.
func (m *UserModel) addUserToParentRoom(g *plugnmeet.GenerateTokenReq, parentRoomId string, log *logrus.Entry) error {
	err := m.natsService.AddUser(parentRoomId, g.UserInfo.UserId, g.UserInfo.Name, g.UserInfo.IsAdmin, g.UserInfo.UserMetadata.IsPresenter, g.UserInfo.UserMetadata, g.UserInfo.ClientType)
	if err != nil {
		log.WithError(err).Errorln("failed to add user to the parent room")
		return config.ErrUserUnexpectedError
	}
	return nil
}

// waitForUserToBeOffline polls until the user's status is no longer "online".
// It includes a timeout to prevent indefinite waiting.
func (m *UserModel) waitForUserToBeOffline(ctx context.Context, roomID, userID string, log *logrus.Entry) {
	// We'll wait for a maximum of 5 seconds for the user to be offline.
	timeoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	ticker := time.NewTicker(200 * time.Millisecond) // Poll every 200ms
	defer ticker.Stop()

	for {
		select {
		case <-timeoutCtx.Done():
			log.Warn("timed out waiting for user to go offline")
			return
		case <-ticker.C:
			status, err := m.natsService.GetRoomUserStatus(roomID, userID)
			if err != nil {
				// An error (e.g., key not found) implies the user is gone.
				log.Info("user is offline (key not found)")
				return
			}
			if status != natsservice.UserStatusOnline {
				log.WithField("status", status).Info("user is now offline")
				return
			}
			// User is still online, loop will continue.
		}
	}
}
