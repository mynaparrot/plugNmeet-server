package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
	"google.golang.org/protobuf/proto"
)

// aiAgentSendContextMaxRunes bounds a client-supplied context injection.
const aiAgentSendContextMaxRunes = 4000

// Bounds of one client-supplied whiteboard snapshot. The image is base64 encoded and sent to the provider,
// so an oversized frame would cost an unbounded amount of tokens.
const (
	aiAgentMaxWhiteboardImageBytes = 512 * 1024
	aiAgentMaxWhiteboardSceneBytes = 128 * 1024
)

// Start activates the agent for the room. It is idempotent: it returns nil when
// the agent already runs, either on this server or on another one.
func (m *AIAgentModel) Start(ctx context.Context, roomId string, req *plugnmeet.AIAgentStartReq) error {
	log := m.logger.WithFields(logrus.Fields{"roomId": roomId, "method": "Start"})

	metadata, err := m.natsService.GetRoomMetadataStruct(roomId)
	if err != nil {
		log.WithError(err).Error("failed to get room metadata")
		return config.ErrAIAgentGeneric
	}
	if metadata == nil {
		return config.ErrRoomNotFound
	}
	// the voice agent only ever runs inside a 1-on-1 session room, never in a
	// normal group room or in the parent lobby of per-user sessions
	if !insightsservice.IsOneOnOneAIAgentRoom(metadata) {
		log.Warn("the ai agent can only be started in a 1-on-1 session room")
		return config.ErrAIAgentNotAllowed
	}

	insightsFeatures := metadata.GetRoomFeatures().GetInsightsFeatures()
	features := insightsservice.NormalizeAIAgentFeatures(insightsFeatures.GetAiAgentFeatures())
	// A BYOK room stores its provider server-side, so the credentials are no
	// longer part of the features: the room-aware validation must accept the
	// stored provider in place of the server configuration.
	if err := m.ValidateRoomAIAgentFeatures(ctx, roomId, features, metadata.GetRoomFeatures().GetEndToEndEncryptionFeatures(), insightsFeatures.GetIsAllow(), log); err != nil {
		log.WithError(err).Warn("ai agent activation refused")
		return err
	}
	if agent, ok := m.hostedAgent(roomId); ok {
		if !isAgentStopping(agent) {
			return nil
		}
		// A restart right after a stop waits for the running teardown, which still
		// holds the lock, the participant and the stored state of the old session.
		log.Debug("waiting for the stopping ai agent to finish")
		select {
		case <-agent.Done():
		case <-time.After(aiAgentStartWaitTimeout):
			log.Warn("the stopping ai agent did not finish in time")
			return config.ErrAIAgentGeneric
		case <-ctx.Done():
			return config.ErrAIAgentGeneric
		}
	}

	// Leader election per room, shared with the rest of the insights machinery.
	redisLock := m.redisService.NewLock(aiAgentLockKey(roomId), aiAgentLockTTL)
	acquired, err := redisLock.TryLock(ctx)
	if err != nil {
		log.WithError(err).Error("leader election failed")
		return config.ErrAIAgentGeneric
	}
	if !acquired {
		if m.IsAgentActive(ctx, roomId) {
			log.Debug("another server hosts the ai agent for this room")
			return nil
		}
		acquired, err = m.waitForLeadership(ctx, roomId, redisLock, log)
		if err != nil {
			return err
		}
		if !acquired {
			log.Debug("another server hosts the ai agent for this room")
			return nil
		}
	}
	started := false
	defer func() {
		if !started {
			_ = redisLock.Unlock(m.ctx)
		}
	}()

	roomInfo, err := m.natsService.GetRoomInfo(roomId)
	if err != nil || roomInfo == nil {
		log.WithError(err).Warn("room info is not available")
		return config.ErrRoomNotFound
	}
	currentSid := roomInfo.GetRoomSid()

	account, serviceConfig, isCustomProvider, err := m.resolveAIAgentProvider(ctx, roomId)
	if err != nil || account == nil {
		log.WithError(err).Error("ai_agent service is not configured")
		return config.ErrAIAgentProviderMissing
	}

	boundary := insightsservice.BoundaryConfigFromFeatures(features)
	// A service without an examiner model has no evaluate_speech tool, so the
	// instruction must not ask for one.
	boundary.DisableSpeechEvaluation = insights.SpeechEvalDisabled(serviceConfig)
	if req.GetSystemPrompt() != "" {
		boundary.HostSystemPrompt = req.GetSystemPrompt()
	}
	features.SystemPrompt = boundary.HostSystemPrompt

	delegate, err := m.SelectOrGetDelegate(ctx, roomId)
	if err != nil {
		log.WithError(err).Warn("no delegate could be selected yet")
	}
	// Resolve the learner before the agent starts: the session telemetry carries
	// the identity, so the summary artifact still names them after they left.
	learner := insightsservice.AIAgentLearnerIdentity(m.aiAgentSessionLearner(ctx, roomId, nil))
	if learner.UserID == "" && delegate != "" {
		// The delegate is the participant the agent talks to, so it is the
		// learner even when the earlier lookups came back empty.
		learner = insightsservice.AIAgentLearnerIdentity(m.aiAgentParticipantInfo(roomId, delegate))
	}
	// The memory of an earlier session is context only, so it is read from the
	// server-side store where the join kept it and compiled before the agent can
	// join: the voice model only ever receives the compiled memory.
	prevCtxRaw, err := m.redisService.GetAIAgentPreviousSessionContext(ctx, roomId, learner.UserID)
	if err != nil {
		log.WithError(err).Debug("could not read the previous session context")
	}
	summarizeModel := m.aiAgentSummarizeModel(serviceConfig)
	prevCtx, prevPromptTokens, prevCompletionTokens, err := insightsservice.PreparePreviousSessionContext(ctx, prevCtxRaw,
		m.aiAgentPreviousSessionContextProvider(ctx, serviceConfig, account, summarizeModel), summarizeModel)
	if err != nil {
		log.WithError(err).Error("the previous session context could not be prepared")
		return config.ErrAIAgentGeneric
	}
	boundary.PreviousSessionSummary = prevCtx
	// Replace the structured artifact with the prepared memory, so the next
	// session reads plain text and skips the summarization; a save failure is
	// best effort.
	if insightsservice.IsStructuredPreviousSessionContext(prevCtxRaw) && prevCtx != "" {
		if err := m.redisService.SaveAIAgentPreviousSessionContext(ctx, roomId, learner.UserID, prevCtx); err != nil {
			log.WithError(err).Warn("could not save the prepared previous session context")
		}
	}
	displayName := boundary.AgentDisplayName

	payload := &insights.InsightsTaskPayload{
		Task:                         TaskConfigureAgent,
		ServiceType:                  insights.ServiceTypeAIAgent,
		RoomId:                       roomId,
		RoomTableId:                  roomInfo.GetDbTableId(),
		UserId:                       delegate,
		RoomE2EEKey:                  metadata.GetRoomFeatures().GetEndToEndEncryptionFeatures().EncryptionKey,
		AgentName:                    &displayName,
		HiddenAgent:                  false,
		CaptureAllParticipantsTracks: true,
	}
	// a 1-on-1 room listens to its named participants only, so a supervisor joining to observe is never fed to the agent
	if allowed := insightsservice.AIAgentAllowedParticipantIds(features); len(allowed) > 0 {
		payload.TargetUsers = make(map[string]bool, len(allowed))
		for _, id := range allowed {
			payload.TargetUsers[id] = true
		}
	} else if learner.UserID != "" {
		// Without a fixed roster the learner is the one the agent talks to, so an
		// observing administrator is never captured either.
		payload.TargetUsers = map[string]bool{learner.UserID: true}
	}

	// nil client RPC: the session reaches its browser through the room's delegate, which the model brokers.
	deps := m.BuildToolDependencies(roomId, delegate, nil, log)
	// The 1-on-1 voice agent only needs the countdown timer from the room-admin
	// tool set; breakout, insights, media/recording and participant moderation
	// belong to the administrator's AI text chat.
	deps.Breakout = nil
	deps.Insights = nil
	deps.Participants = nil
	// The voice agent owns the ai_agent-scoped external MCP servers; it may
	// also use the shared ones. The text chat's servers stay invisible here.
	deps.MCPScope = mcp.MCPScopeAIAgent

	agentUserId := fmt.Sprintf("%s%s-%s", config.AgentUserUserIdPrefix, insights.ServiceTypeAIAgent, uuid.NewString())
	// Register the agent as a room participant before it joins LiveKit: browsers
	// resolve agent tracks through the NATS-backed participant list, so the entry
	// must exist by the time TrackSubscribed fires.
	if _, err := m.natsService.AddUserManuallyAndBroadcast(roomId, agentUserId, displayName, true, true); err != nil {
		log.WithError(err).Error("could not register the ai agent as a room participant")
		return config.ErrAIAgentGeneric
	}

	// A custom provider session carries the provider name into the telemetry, so
	// the artifacts can break the usage down per provider; the platform provider
	// stays unnamed.
	customProvider := ""
	if isCustomProvider {
		customProvider = string(serviceConfig.Provider)
	}

	// A restart in the same room (reconnect, crash, or an explicit stop) continues
	// the earlier session instead of wiping its usage and conversation.
	prevTelemetry, err := m.redisService.GetAIAgentSessionTelemetry(ctx, roomId)
	if err != nil {
		log.WithError(err).Debug("could not read the previous ai agent session telemetry")
	}

	// The avatar is either fully resolvable or the session never gets one: a
	// half configured provider would only fail once the agent is already live.
	var avatar *insightsservice.AIAgentAvatarConfig
	if features.GetAvatar().GetIsEnabled() {
		provider, avatarID, apiKey, endpoint, authHeader, isCustomAvatar, err := m.resolveAIAgentAvatarConfig(ctx, roomId, features)
		if err != nil {
			log.WithError(err).Warn("the ai agent avatar could not be resolved")
			return err
		}
		avatar = &insightsservice.AIAgentAvatarConfig{
			Provider:   provider,
			AvatarID:   avatarID,
			APIKey:     apiKey,
			Endpoint:   endpoint,
			AuthHeader: authHeader,
			IsCustom:   isCustomAvatar,
			MaxMinutes: features.GetAvatar().GetMaxAvatarMinutes(),
		}
	}
	avatarProvider := ""
	if avatar != nil {
		avatarProvider = string(avatar.Provider)
	}

	agent, err := insightsservice.NewAIAgent(&insightsservice.AIAgentArgs{
		Ctx:               m.ctx,
		AppConf:           m.insightsAppConf,
		AgentUserId:       agentUserId,
		NatsConn:          m.natsConn,
		Transport:         m.natsService,
		Broadcaster:       m.natsService,
		Store:             m.redisService.Store,
		ServiceConfig:     serviceConfig,
		ProviderAccount:   account,
		CustomProvider:    customProvider,
		Logger:            log,
		Payload:           payload,
		Features:          features,
		Boundary:          boundary,
		Deps:              deps,
		Learner:           learner,
		SummarizeModel:    summarizeModel,
		PreviousTelemetry: prevTelemetry,
		Avatar:            avatar,
		EstimateCost:      m.artifactModel.EstimateAIAgentLiveCost,
		OnStopped: func(reason string) {
			// The identity of this session travels with the cleanup, so a late stop
			// can never touch the session that replaced it.
			m.afterAgentStopped(roomId, reason, &aiAgentSession{
				AgentUserId:    agentUserId,
				Name:           displayName,
				AvatarProvider: avatarProvider,
			})
		},

		PreviousSummaryPromptTokens:     prevPromptTokens,
		PreviousSummaryCompletionTokens: prevCompletionTokens,
	})
	if err != nil {
		log.WithError(err).Error("failed to start the ai agent")
		m.removeAgentParticipant(roomId, agentUserId, displayName)
		if avatar != nil {
			// A failed start may already have brought the avatar bot into the
			// room, and it would keep publishing video on its own.
			m.removeAgentAvatarTwin(roomId, agentUserId)
		}
		return config.ErrAIAgentGeneric
	}
	started = true

	m.storeState(roomId, currentSid, agent)
	m.AcquirePresenterForAgent(m.ctx, roomId, agentUserId)
	// The agent owns both surfaces for the session: the participant always starts
	// in view-only mode, even when the room was created with unlocked defaults.
	_ = m.setWorkspaceLockForRoom(roomId, workspaceWhiteboard, true)
	_ = m.setWorkspaceLockForRoom(roomId, workspaceSharedNotepad, true)
	go m.superviseAgent(agent, redisLock, currentSid)

	log.WithField("agentUserId", agent.AgentUserID()).Info("ai agent started")
	return nil
}

// aiAgentPreviousSessionContextProvider builds the provider the previous-session
// summarization runs on: the same account and summarize model the room resolves
// for its own agent. A missing configuration returns nil, so the compilation
// falls back to the fields the LMS wrote.
func (m *AIAgentModel) aiAgentPreviousSessionContextProvider(ctx context.Context, serviceCfg *insights.ServiceConfig, account *insights.ProviderAccount, summarizeModel string) insights.Provider {
	if account == nil || serviceCfg == nil || summarizeModel == "" {
		return nil
	}
	provider, err := insightsservice.NewProvider(&insightsservice.ProviderArgs{
		Ctx:             ctx,
		ProviderType:    serviceCfg.Provider,
		ProviderAccount: account,
		ServiceConfig:   serviceCfg,
		Logger:          m.logger,
		RDS:             m.rds,
	})
	if err != nil || provider == nil {
		m.logger.WithError(err).Debug("could not create the provider for the previous session context")
		return nil
	}
	return provider
}

// Stop ends the room's agent session, here or on the node hosting it. It is a
// no-op when no agent runs in the room.
func (m *AIAgentModel) Stop(ctx context.Context, roomId, reason string) error {
	if agent, ok := m.hostedAgent(roomId); ok {
		// Marked before the teardown, so a start that waits for this session sees it ending instead of a live one.
		m.updateStoredRuntimeState(roomId, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED, agent.SessionID())
		agent.Stop(reason)
		return nil
	}
	// The stored state may already be STOPPED or gone while another node still  holds the room's lock,
	// so the lock decides whether a stop has to travel.
	if !m.agentIsUp(ctx, roomId) {
		return nil
	}
	// Another node hosts the session, so it has to stop it. The stop waits for
	// its answer: the hosting node removes the shared state and flushes the
	// telemetry inside agent.Stop, and a finalize that runs here depends on it.
	if err := m.requestClusterTask(&aiAgentClusterTaskPayload{
		Task:   aiAgentClusterTaskStop,
		RoomId: roomId,
		Reason: reason,
	}, aiAgentClusterStopTimeout); err != nil {
		if errors.Is(err, config.ErrAIAgentNotRunning) {
			// no node hosts the session anymore, so there is nothing left to stop
			return nil
		}
		m.logger.WithError(err).WithField("roomId", roomId).Warn("could not relay the ai agent stop")
		return err
	}
	return nil
}

// Status reports the agent state, from the local agent when this server hosts it
// and from the shared Redis state otherwise.
func (m *AIAgentModel) Status(ctx context.Context, roomId string) (*plugnmeet.AIAgentStatusRes, error) {
	if agent, ok := m.hostedAgent(roomId); ok {
		return agent.Status(), nil
	}

	state, err := m.readState(ctx, roomId)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return &plugnmeet.AIAgentStatusRes{
			Status: false,
			Msg:    config.ErrAIAgentNotRunning.Error(),
		}, nil
	}

	return &plugnmeet.AIAgentStatusRes{
		Status: true,
		Msg:    config.MsgSuccess,
		State: &plugnmeet.AIAgentStateMsg{
			SessionId:      state.SessionId,
			AgentUserId:    state.AgentUserId,
			AgentName:      state.AgentName,
			State:          state.State,
			StartedAt:      state.StartedAt,
			Reason:         state.Reason,
			AvatarProvider: optionalString(state.AvatarProvider),
		},
	}, nil
}

// SendContext injects a host-side event into the live session.
func (m *AIAgentModel) SendContext(ctx context.Context, roomId string, req *plugnmeet.AIAgentSendContextReq) error {
	source := req.GetSource()
	isReady := strings.EqualFold(strings.TrimSpace(source), string(aiAgentContextSourceParticipantReady))
	text := truncate(strings.TrimSpace(req.GetText()), aiAgentSendContextMaxRunes)
	if text == "" && !isReady {
		return config.ErrAIAgentInvalidRequest
	}
	proactive := strings.EqualFold(strings.TrimSpace(source), string(aiAgentContextSourceCountdownTimer))

	if agent, ok := m.hostedAgent(roomId); ok {
		if isReady {
			agent.NotifyParticipantReady()
			return nil
		}
		if proactive {
			return agent.SendProactiveContext(text, source)
		}
		return agent.SendContext(text, source)
	}
	// A participant_ready can arrive while the hosting node still prepares the
	// agent, before it stores the room state, so a missing state alone does not
	// refuse it; the leadership lock covers that start up window.
	if isReady {
		if !m.agentIsUp(ctx, roomId) {
			return config.ErrAIAgentNotRunning
		}
		return m.requestClusterTask(&aiAgentClusterTaskPayload{
			Task:   aiAgentClusterTaskSendContext,
			RoomId: roomId,
			Source: aiAgentContextSourceParticipantReady,
		}, aiAgentClusterRequestTimeout)
	}
	if !m.IsAgentActive(ctx, roomId) {
		return config.ErrAIAgentNotRunning
	}
	return m.requestClusterTask(&aiAgentClusterTaskPayload{
		Task:      aiAgentClusterTaskSendContext,
		RoomId:    roomId,
		Text:      text,
		Source:    aiAgentContextSource(source),
		Proactive: proactive,
	}, aiAgentClusterRequestTimeout)
}

// ForwardParticipantChatMessage passes a participant's AI Chat message to the
// room's agent, here or on the node hosting it.
func (m *AIAgentModel) ForwardParticipantChatMessage(ctx context.Context, roomId, userId, userName, text string) error {
	if agent, ok := m.hostedAgent(roomId); ok {
		return agent.HandleParticipantChatMessage(userId, userName, text)
	}
	if !m.IsAgentActive(ctx, roomId) {
		return config.ErrAIAgentNotRunning
	}
	return m.requestClusterTask(&aiAgentClusterTaskPayload{
		Task:     aiAgentClusterTaskParticipantChat,
		RoomId:   roomId,
		UserId:   userId,
		UserName: userName,
		Text:     text,
	}, aiAgentClusterRequestTimeout)
}

// Pause stops the agent's audio in and out but keeps the provider session.
func (m *AIAgentModel) Pause(ctx context.Context, roomId string) error {
	if agent, ok := m.hostedAgent(roomId); ok {
		return m.pauseHostedAgent(roomId, agent)
	}
	if !m.IsAgentActive(ctx, roomId) {
		return config.ErrAIAgentNotRunning
	}
	return m.requestClusterTask(&aiAgentClusterTaskPayload{
		Task:   aiAgentClusterTaskPause,
		RoomId: roomId,
	}, aiAgentClusterRequestTimeout)
}

// Resume re-enables the agent's audio after a pause.
func (m *AIAgentModel) Resume(ctx context.Context, roomId string) error {
	if agent, ok := m.hostedAgent(roomId); ok {
		return m.resumeHostedAgent(roomId, agent)
	}
	if !m.IsAgentActive(ctx, roomId) {
		return config.ErrAIAgentNotRunning
	}
	return m.requestClusterTask(&aiAgentClusterTaskPayload{
		Task:   aiAgentClusterTaskResume,
		RoomId: roomId,
	}, aiAgentClusterRequestTimeout)
}

// pauseHostedAgent pauses the agent of this node and mirrors the new runtime
// state into the shared store, so Status reports it from every node.
func (m *AIAgentModel) pauseHostedAgent(roomId string, agent *insightsservice.AIAgent) error {
	if err := agent.Pause(); err != nil {
		return err
	}
	m.updateStoredRuntimeState(roomId, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_PAUSED)
	return nil
}

// resumeHostedAgent re-enables the audio of the agent of this node and mirrors
// the new runtime state into the shared store.
func (m *AIAgentModel) resumeHostedAgent(roomId string, agent *insightsservice.AIAgent) error {
	if err := agent.Resume(); err != nil {
		return err
	}
	m.updateStoredRuntimeState(roomId, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING)
	return nil
}

// HandleClientToolResult resolves the tool call the answer belongs to. Every AI_AGENT_TOOL_RESULT of the room ends here,
// and only the participant and room  the call was dispatched to can resolve it.
func (m *AIAgentModel) HandleClientToolResult(ctx context.Context, roomId, userId string, msg *plugnmeet.AIAgentToolResultMsg) {
	if msg == nil {
		return
	}
	if pending := m.takePendingClientCall(msg.GetCallId(), roomId, userId); pending != nil {
		pending.ch <- msg
		return
	}
	// the call was dispatched by the node hosting the agent, which has to resolve it
	encoded, err := proto.Marshal(msg)
	if err != nil {
		m.logger.WithError(err).Debug("could not encode the tool result for the cluster")
		return
	}
	if err := m.publishClusterTask(&aiAgentClusterTaskPayload{
		Task:         aiAgentClusterTaskToolResult,
		RoomId:       roomId,
		UserId:       userId,
		ProtoPayload: encoded,
	}); err != nil {
		m.logger.WithError(err).Debug("could not relay the tool result to the hosting node")
	}
}

// HandleWhiteboardScene forwards a canvas snapshot to the running agent.
func (m *AIAgentModel) HandleWhiteboardScene(ctx context.Context, roomId, userId string, msg *plugnmeet.AIAgentWhiteboardSceneMsg) {
	if msg == nil {
		return
	}
	if !m.IsUserAgentDelegate(ctx, roomId, userId) && !m.natsService.IsUserPresenter(roomId, userId) {
		return
	}
	if msg.GetRoomId() == "" {
		msg.RoomId = roomId
	}
	if !m.sanitizeWhiteboardScene(roomId, msg) {
		return
	}

	if agent, ok := m.hostedAgent(roomId); ok {
		if err := agent.HandleWhiteboardScene(msg); err != nil {
			m.logger.WithError(err).Debug("failed to hand the whiteboard scene to the ai agent")
		}
		return
	}
	if !m.IsAgentActive(ctx, roomId) {
		return
	}
	// the snapshot travels to the node hosting the agent
	encoded, err := proto.Marshal(msg)
	if err != nil {
		m.logger.WithError(err).Debug("could not encode the whiteboard scene for the cluster")
		return
	}
	if err := m.publishClusterTask(&aiAgentClusterTaskPayload{
		Task:         aiAgentClusterTaskWhiteboardScene,
		RoomId:       roomId,
		UserId:       userId,
		ProtoPayload: encoded,
	}); err != nil {
		m.logger.WithError(err).Debug("could not relay the whiteboard scene to the hosting node")
	}
}

// sanitizeWhiteboardScene enforces the size limits and drops an image that is not
// a WebP frame. It reports whether the snapshot is still worth delivering.
func (m *AIAgentModel) sanitizeWhiteboardScene(roomId string, msg *plugnmeet.AIAgentWhiteboardSceneMsg) bool {
	if len(msg.GetSceneGraphJson()) > aiAgentMaxWhiteboardSceneBytes {
		m.logger.WithFields(logrus.Fields{
			"roomId": roomId,
			"bytes":  len(msg.GetSceneGraphJson()),
		}).Warn("dropping an oversized whiteboard scene graph")
		return false
	}
	if len(msg.GetWebpImage()) > aiAgentMaxWhiteboardImageBytes {
		m.logger.WithFields(logrus.Fields{
			"roomId": roomId,
			"bytes":  len(msg.GetWebpImage()),
		}).Warn("dropping an oversized whiteboard snapshot image")
		msg.WebpImage = nil
	}
	if img := msg.GetWebpImage(); len(img) > 0 && !isWebPImage(img) {
		m.logger.WithField("roomId", roomId).Warn("dropping a whiteboard snapshot image that is not webp")
		msg.WebpImage = nil
	}

	return len(msg.GetWebpImage()) > 0 || strings.TrimSpace(msg.GetSceneGraphJson()) != ""
}

// isWebPImage reports whether data starts with a RIFF/WEBP header.
func isWebPImage(data []byte) bool {
	return len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

func (m *AIAgentModel) storeState(roomId, roomSid string, agent *insightsservice.AIAgent) {
	// An agent that stopped while it was starting would leave a LISTENING state behind that no cleanup ever removes.
	if isAgentStopping(agent) {
		return
	}
	state := &aiAgentRoomState{
		SessionId:      agent.SessionID(),
		AgentUserId:    agent.AgentUserID(),
		AgentName:      agent.AgentName(),
		StartedAt:      time.Now().UnixMilli(),
		RoomSid:        roomSid,
		State:          plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING,
		AvatarProvider: agent.AvatarProvider(),
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		m.logger.WithError(err).Error("could not encode the ai agent state")
		return
	}
	if err := m.rds.Set(m.ctx, aiAgentKey(roomId, aiAgentKeyState), encoded, aiAgentStateTTL).Err(); err != nil {
		m.logger.WithError(err).Warn("could not store the ai agent state")
	}
}

// updateStoredRuntimeState mirrors a runtime state change into the shared store.
// Only the hosting node tracks the live state in memory, so every other node
// reads the pause and resume of a session from here. The optional sessionId keeps
// a late update from overwriting the session that replaced it.
func (m *AIAgentModel) updateStoredRuntimeState(roomId string, state plugnmeet.AIAgentRuntimeState, sessionId ...string) {
	current, err := m.readState(m.ctx, roomId)
	if err != nil {
		m.logger.WithError(err).Warn("could not read the ai agent state")
		return
	}
	if current == nil || current.State == state {
		return
	}
	// A finished session stays finished: a late pause or resume must not revive it.
	if current.State == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED &&
		state != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED {
		return
	}
	if len(sessionId) > 0 && sessionId[0] != "" && current.SessionId != sessionId[0] {
		return
	}

	current.State = state
	encoded, err := json.Marshal(current)
	if err != nil {
		m.logger.WithError(err).Error("could not encode the ai agent state")
		return
	}
	if err := m.rds.Set(m.ctx, aiAgentKey(roomId, aiAgentKeyState), encoded, aiAgentStateTTL).Err(); err != nil {
		m.logger.WithError(err).Warn("could not store the ai agent state")
	}
}

// superviseAgent keeps the leadership lock fresh and releases it on teardown.
// The lock is given back the moment the session ends, so the next start of the
// room is never blocked by a stop that is still winding down.
func (m *AIAgentModel) superviseAgent(agent *insightsservice.AIAgent, lock *redisservice.Lock, roomSid string) {
	ticker := time.NewTicker(aiAgentLockRefresh)
	defer ticker.Stop()
	defer func() { _ = lock.Unlock(m.ctx) }()

	for {
		select {
		case <-agent.Done():
			return
		case <-ticker.C:
			// Someone else owns the teardown, so nothing is refreshed anymore.
			if isAgentStopping(agent) {
				return
			}
			// The room instance changed, so this session has no room left to talk to.
			if currentSid := m.currentRoomSid(agent.RoomID()); !isRoomSidMatch(roomSid, currentSid) {
				m.logger.WithFields(logrus.Fields{
					"roomId":      agent.RoomID(),
					"roomSid":     roomSid,
					"currentSid":  currentSid,
					"agentUserId": agent.AgentUserID(),
				}).Warn("the ai agent room instance changed, stopping")
				go agent.Stop("room_replaced")
				return
			}
			if err := lock.Refresh(m.ctx); err != nil {
				m.logger.WithError(err).Warn("lost the ai agent leadership, stopping")
				go agent.Stop("leadership_lost")
				return
			}
			// Keeps the live cost current between speech turns, e.g. the avatar duration of a silent session.
			agent.FlushTelemetry()
		}
	}
}

// aiAgentSession is the identity of one started agent session, carried into the
// cleanup so it only ever touches the session it belongs to.
type aiAgentSession struct {
	AgentUserId    string
	Name           string
	AvatarProvider string
}

// afterAgentStopped cleans the room's session state once the agent has stopped.
func (m *AIAgentModel) afterAgentStopped(roomId, reason string, session *aiAgentSession) {
	m.logger.WithFields(logrus.Fields{"roomId": roomId, "reason": reason}).Info("ai agent stopped")
	m.cancelStopTimer(roomId)

	ctx, cancel := context.WithTimeout(m.ctx, aiAgentCleanupTimeout)
	defer cancel()

	state, err := m.readState(ctx, roomId)
	if err != nil {
		m.logger.WithError(err).Warn("could not read the ai agent state")
	}
	agentUserId, agentName, avatarProvider := "", "", ""
	if session != nil {
		agentUserId, agentName, avatarProvider = session.AgentUserId, session.Name, session.AvatarProvider
	}
	if agentUserId == "" && state != nil {
		agentUserId, agentName, avatarProvider = state.AgentUserId, state.AgentName, state.AvatarProvider
	}
	// The stopped session leaves with its own identity, not with whatever the
	// shared state holds by now.
	m.removeAgentParticipant(roomId, agentUserId, agentName)
	if avatarProvider != "" {
		m.removeAgentAvatarTwin(roomId, agentUserId)
	}

	// A late cleanup of a replaced session keeps everything the newer one owns.
	if state != nil && agentUserId != "" && state.AgentUserId != "" && state.AgentUserId != agentUserId {
		m.logger.WithFields(logrus.Fields{
			"roomId":         roomId,
			"stoppedAgentId": agentUserId,
			"storedAgentId":  state.AgentUserId,
		}).Info("keeping the ai agent session that replaced the stopped one")
		return
	}

	m.RestorePreviousPresenter(ctx, roomId)
	// The external MCP configuration and its warmed tools stay in Redis: a stop
	// is often temporary (pause, empty-room grace) and the same room may restart
	// the agent. OnRoomEnded removes them together with the rest of the room.
	// The learner identity is already in the session telemetry, so dropping the
	// delegate here cannot strand the summary that follows the stop.
	_ = m.rds.Del(ctx,
		aiAgentKey(roomId, aiAgentKeyState),
		aiAgentKey(roomId, aiAgentKeyDelegate),
	).Err()

	// Nothing drives the workspace anymore, so the participant gets it back. A
	// closing room has no participant left to unlock it for.
	if reason != aiAgentStopReasonEmptyRoom && reason != aiAgentStopReasonBudget {
		m.unlockWorkspace(roomId)
	}

	// a 1-on-1 breakout room exists only for its session
	if reason == aiAgentStopReasonEmptyRoom || reason == aiAgentStopReasonBudget {
		m.closeBreakoutRoomAfterStop(roomId, reason)
	}
}

// unlockWorkspace gives the whiteboard and the shared notepad back to the
// participant after the agent stopped.
func (m *AIAgentModel) unlockWorkspace(roomId string) {
	for _, service := range []string{workspaceWhiteboard, workspaceSharedNotepad} {
		if err := m.setWorkspaceLockForRoom(roomId, service, false); err != nil {
			m.logger.WithError(err).WithField("roomId", roomId).
				Warnln("failed to unlock the workspace after the ai agent stopped")
		}
	}
}

// closeBreakoutRoomAfterStop ends a breakout room and then saves its session
// summary, so its session slot is freed and the room disappears from the
// parent's list of active breakout rooms. Only the 1-on-1 room of an auto
// per-user session exists solely for its session; an AI breakout room of a
// normal session is a regular breakout room, whose lifecycle belongs to its
// duration or to the host who created it.
func (m *AIAgentModel) closeBreakoutRoomAfterStop(roomId, reason string) {
	if m.closeBreakoutRoom != nil {
		m.closeBreakoutRoom(roomId, reason)
		return
	}
	if m.bkRoomModel == nil {
		return
	}
	info, meta, err := m.natsService.GetRoomInfoWithMetadata(roomId)
	if err != nil || info == nil || meta == nil || !meta.GetIsBreakoutRoom() {
		return
	}
	parentRoomId, _, err := helpers.ParseBreakoutParentRoomRef(meta.GetParentRoomId())
	if err != nil {
		m.logger.WithError(err).WithField("roomId", roomId).Warn("could not resolve the parent of the breakout room")
		return
	}

	log := m.logger.WithFields(logrus.Fields{"roomId": roomId, "parentRoomId": parentRoomId, "reason": reason})

	// the parent decides: a normal session keeps its AI breakout rooms open
	parentMeta, err := m.natsService.GetRoomMetadataStruct(parentRoomId)
	if err != nil {
		log.WithError(err).Warn("could not get the parent room metadata, keeping the breakout room open")
		return
	}
	if !insightsservice.IsAutoPerUserAISessionRoom(parentMeta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()) {
		log.Info("breakout room does not belong to an auto per-user ai session, keeping it open")
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(m.ctx, aiAgentRoomCloseTimeout)
		defer cancel()

		// Ending first releases the session slot; the distributed finalization lock coalesces this fallback
		// with the room-end finalization.
		if err := m.bkRoomModel.EndBreakoutRoom(ctx, &plugnmeet.EndBreakoutRoomReq{RoomId: parentRoomId, BreakoutRoomId: roomId}); err != nil {
			log.WithError(err).Warn("could not end the breakout room of the stopped session")
		}

		m.FinalizeSession(ctx, info.GetDbTableId(), roomId, info.GetRoomSid())
	}()
}

// IsAgentActive reports whether an agent session is running in the room, either
// on this server or on another one.
func (m *AIAgentModel) IsAgentActive(ctx context.Context, roomId string) bool {
	// A stopping agent is no longer active: its teardown already runs and a start
	// has to wait for it instead of reporting a session that is going away.
	if agent, ok := m.hostedAgent(roomId); ok && !isAgentStopping(agent) {
		return true
	}
	state, err := m.readState(ctx, roomId)

	return err == nil && isLiveRoomState(state, m.currentRoomSid(roomId))
}

// currentRoomSid returns the LiveKit sid of the room's current instance, or an
// empty string when the room information is not available.
func (m *AIAgentModel) currentRoomSid(roomId string) string {
	if m.natsService == nil {
		return ""
	}
	info, err := m.natsService.GetRoomInfo(roomId)
	if err != nil || info == nil {
		return ""
	}
	return info.GetRoomSid()
}

// isRoomSidMatch reports whether a state of the given sid still belongs to the
// room's current instance. An unknown sid on either side cannot be compared, so
// it matches.
func isRoomSidMatch(stateSid, currentSid string) bool {
	return stateSid == "" || currentSid == "" || stateSid == currentSid
}

// isAgentStopping reports whether the agent already started its teardown. Stop
// switches the runtime state to STOPPED before it does any work, so the state
// shows a stopping agent before its Done channel closes.
func isAgentStopping(agent *insightsservice.AIAgent) bool {
	if agent == nil {
		return false
	}
	select {
	case <-agent.Done():
		return true
	default:
	}

	return agent.Status().GetState().GetState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED
}

// isLiveRoomState reports whether the stored state describes a session that is
// still running in the room's current instance.
func isLiveRoomState(state *aiAgentRoomState, currentSid string) bool {
	return state != nil &&
		state.State != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED &&
		isRoomSidMatch(state.RoomSid, currentSid)
}

// waitForLeadership waits out a session that is still stopping, still starting on
// another node, or a lock left behind by a replaced room instance. It reports
// whether this node may start the agent; false with a nil error means another node
// runs it, and an error means nothing runs and the start failed.
func (m *AIAgentModel) waitForLeadership(ctx context.Context, roomId string, lock *redisservice.Lock, log *logrus.Entry) (bool, error) {
	retry := time.NewTicker(aiAgentStartRetryStep)
	defer retry.Stop()
	deadline := time.NewTimer(aiAgentStartWaitTimeout)
	defer deadline.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, config.ErrAIAgentGeneric
		case <-deadline.C:
			log.Warn("could not take over the ai agent leadership")
			return false, config.ErrAIAgentGeneric
		case <-retry.C:
			// A session that appears here is the answer: another node started it, or
			// the stopping one is gone and its lock is about to be released.
			if m.IsAgentActive(ctx, roomId) {
				return false, nil
			}
			acquired, err := lock.TryLock(ctx)
			if err != nil {
				log.WithError(err).Error("leader election failed")
				return false, config.ErrAIAgentGeneric
			}
			if acquired {
				return true, nil
			}
		}
	}
}

// agentIsUp reports whether an agent runs in the room or is still starting there,
// either here or on another node. Start holds the room's leadership lock from its
// first step, before the agent is built and the room state is stored, so the lock
// also covers the start up itself: a relayed task would be answered by that node
// instead of waiting for an agent that never comes.
func (m *AIAgentModel) agentIsUp(ctx context.Context, roomId string) bool {
	if m.IsAgentActive(ctx, roomId) {
		return true
	}
	exists, err := m.rds.Exists(ctx, aiAgentLockKey(roomId)).Result()
	if err != nil {
		// an unreadable store must not swallow the event, the relay reports the failure
		m.logger.WithError(err).WithField("roomId", roomId).Debug("could not read the ai agent leadership lock")
		return true
	}
	return exists > 0
}

// readState returns the room's stored agent session state, or nil when none exists.
func (m *AIAgentModel) readState(ctx context.Context, roomId string) (*aiAgentRoomState, error) {
	raw, err := m.rds.Get(ctx, aiAgentKey(roomId, aiAgentKeyState)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	state := new(aiAgentRoomState)
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, err
	}
	return state, nil
}

// removeAgentAvatarTwin takes the avatar bot out of LiveKit. The bot joins as
// the agent's native twin, while shutting the room connection of the agent down
// only disconnects the agent itself: without this the avatar would keep
// publishing video to a room that no longer has an agent.
func (m *AIAgentModel) removeAgentAvatarTwin(roomId, agentUserId string) {
	if m.lk == nil || roomId == "" || agentUserId == "" {
		return
	}
	twinIdentity := config.GetNativeTwinIdentity(agentUserId)
	if twinIdentity == agentUserId {
		return
	}
	if _, err := m.lk.RemoveParticipant(roomId, twinIdentity); err != nil {
		m.logger.WithError(err).WithFields(logrus.Fields{
			"roomId":       roomId,
			"agentUserId":  agentUserId,
			"twinIdentity": twinIdentity,
		}).Debug("could not remove the ai agent avatar from livekit")
	}
}

// removeAgentParticipant takes the agent out of the room's participant list.
func (m *AIAgentModel) removeAgentParticipant(roomId, agentUserId, agentName string) {
	if agentUserId == "" {
		return
	}
	m.natsService.DeleteUser(roomId, agentUserId)
	info := &plugnmeet.NatsKvUserInfo{UserId: agentUserId, Name: agentName, RoomId: roomId}
	if err := m.natsService.BroadcastSystemEventToRoom(plugnmeet.NatsMsgServerToClientEvents_USER_OFFLINE, roomId, info, nil); err != nil {
		m.logger.WithError(err).Warn("could not broadcast the ai agent offline event")
	}
}
