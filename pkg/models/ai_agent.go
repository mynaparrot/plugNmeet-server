package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"go.uber.org/fx"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	livekitservice "github.com/mynaparrot/plugnmeet-server/pkg/services/livekit"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
)

const (
	aiAgentKeyState         = "state"
	aiAgentKeyDelegate      = "delegate"
	aiAgentKeyPrevPresenter = "prev_presenter"

	aiAgentLockTTL        = 30 * time.Second
	aiAgentEmptyRoomGrace = 20 * time.Second
	// aiAgentStateTTL expires the shared session state as a safety net: a node that
	// dies before cleaning up would otherwise report a running agent forever.
	aiAgentStateTTL = 4 * time.Hour
	// aiAgentStartWaitTimeout bounds how long a start waits for a stopping, still
	// starting or replaced session to settle before it gives up.
	aiAgentStartWaitTimeout = 5 * time.Second
	aiAgentStartRetryStep   = 100 * time.Millisecond
	// aiAgentClusterStopTimeout covers the teardown of a session on the hosting
	// node, which writes the transcript and the summary.
	aiAgentClusterStopTimeout = 15 * time.Second
	// aiAgentCleanupTimeout holds the transcript write and the LLM summary, which
	// has its own 90s retry budget.
	aiAgentCleanupTimeout    = 120 * time.Second
	aiAgentPollContextBudget = 5 * time.Second
	// aiAgentFinalizeLockTTL adds one minute to the cleanup budget for artifact
	// delivery, then expires so a crashed owner can be recovered.
	aiAgentFinalizeLockTTL = aiAgentCleanupTimeout + time.Minute
	// aiAgentFinalizeUnlockTimeout bounds the release, which must not depend on
	// the caller context of a room that is already ending.
	aiAgentFinalizeUnlockTimeout = 5 * time.Second
	// aiAgentRoomCloseTimeout covers writing the transcript and summary artifacts
	// and ending the breakout room of a finished 1-on-1 session.
	aiAgentRoomCloseTimeout = 3 * time.Minute

	// Stop reasons that end a per-user 1-on-1 session for good.
	aiAgentStopReasonEmptyRoom = "empty_room"
	aiAgentStopReasonBudget    = "budget"

	// Bounds of a client tool answer, so a participant's browser can neither
	// flood the model with an unbounded payload nor inject a frame header.
	aiAgentClientToolErrorRunes  = 1024
	aiAgentClientToolOutputRunes = 64 * 1024
)

// aiAgentLockRefresh is when the supervisor renews the leadership lock. A variable
// so the tests can shorten the interval.
var aiAgentLockRefresh = 15 * time.Second

// Client API routes are submitted by the Admin's browser through the
// client_api_submit tool so that the request is validated by the auth router.
const (
	clientAPISubmitToolName = "client_api_submit"
	clientAPISubmitTimeout  = 25 * time.Second

	clientAPIRouteBreakoutCreate                = "breakoutRoom/create"
	clientAPIRouteTranscriptionConfigure        = "insights/transcription/configure"
	clientAPIRouteTranscriptionEnd              = "insights/transcription/end"
	clientAPIRouteChatTranslationConfigure      = "insights/translation/chat/configure"
	clientAPIRouteChatTranslationEnd            = "insights/translation/chat/end"
	clientAPIRouteMeetingSummarizationConfigure = "insights/ai/meetingSummarization/configure"
	clientAPIRouteMeetingSummarizationEnd       = "insights/ai/meetingSummarization/end"
	clientAPIRouteRecording                     = "recording"
)

// aiAgentRoomState is the room-scoped session state stored in Redis so any
// server in the fleet can answer status questions.
type aiAgentRoomState struct {
	SessionId   string                        `json:"session_id"`
	AgentUserId string                        `json:"agent_user_id"`
	AgentName   string                        `json:"agent_name"`
	StartedAt   int64                         `json:"started_at"`
	State       plugnmeet.AIAgentRuntimeState `json:"state"`
	Reason      string                        `json:"reason,omitempty"`
	// RoomSid is the LiveKit sid of the room instance the session was started in,
	// so a state left behind by a replaced room never reports the new one active.
	RoomSid string `json:"room_sid,omitempty"`
	// AvatarProvider is set when the session runs a realtime avatar, whose bot
	// participant has to leave LiveKit with the agent.
	AvatarProvider string `json:"avatar_provider,omitempty"`
}

// AIAgentModel owns the AI agent lifecycle of a room: activation, delegate
// selection, presenter handover, teardown and the tool backends.
type AIAgentModel struct {
	ctx             context.Context
	appConfig       *config.AppConfig
	insightsAppConf *insightsservice.AppConfig
	rds             redis.UniversalClient
	natsConn        *nats.Conn
	redisService    *redisservice.RedisService
	natsService     *natsservice.NatsService
	pollModel       *PollModel
	userModel       *UserModel
	lk              *livekitservice.LivekitService
	logger          *logrus.Entry

	// Wired through initializers (see wireCircularModels): RoomModel already
	// depends on AIAgentModel, so the reverse references cannot go through Fx.
	roomModel     *RoomModel
	bkRoomModel   *BreakoutRoomModel
	artifactModel *ArtifactModel

	timerMu    sync.Mutex
	stopTimers map[string]*time.Timer

	// pendingClientCalls holds the tool calls delegated to a participant's
	// browser outside an agent session, e.g. the admin AI text chat. The agent's
	// own calls live in the services layer session.
	pendingClientMu    sync.Mutex
	pendingClientCalls map[string]*pendingClientToolCall

	// clientAPISubmitter overrides the browser round-trip in unit tests.
	clientAPISubmitter func(ctx context.Context, roomID, targetUserID, route string, payload proto.Message) error
	// activeAgentLookup overrides the hosted-agent registry in unit tests.
	activeAgentLookup func(roomID string) (*insightsservice.AIAgent, bool)
	// clusterPublish/clusterRequest override the NATS relay of the cluster tasks
	// in unit tests, which run without a NATS server.
	clusterPublish func(subject string, data []byte) error
	clusterRequest func(subject string, data []byte, timeout time.Duration) ([]byte, error)
	// closeBreakoutRoom overrides the 1-on-1 room teardown in unit tests.
	closeBreakoutRoom func(roomID, reason string)
}

// hostedAgent returns the agent this process hosts for the room, if any.
func (m *AIAgentModel) hostedAgent(roomID string) (*insightsservice.AIAgent, bool) {
	if m.activeAgentLookup != nil {
		return m.activeAgentLookup(roomID)
	}

	return insightsservice.GetActiveAIAgent(roomID)
}

// pendingClientToolCall is one client tool call waiting for the browser of
// exactly one participant in exactly one room to answer it.
type pendingClientToolCall struct {
	roomID       string
	targetUserID string
	ch           chan *plugnmeet.AIAgentToolResultMsg
}

type AIAgentModelArgs struct {
	fx.In
	Ctx             context.Context
	AppConfig       *config.AppConfig
	InsightsAppConf *insightsservice.AppConfig
	RDS             redis.UniversalClient
	NatsConn        *nats.Conn
	RedisService    *redisservice.RedisService
	NatsService     *natsservice.NatsService
	PollModel       *PollModel
	UserModel       *UserModel
	Lk              *livekitservice.LivekitService
	Logger          *logrus.Logger
}

func NewAIAgentModel(args AIAgentModelArgs) *AIAgentModel {
	m := &AIAgentModel{
		ctx:             args.Ctx,
		appConfig:       args.AppConfig,
		insightsAppConf: args.InsightsAppConf,
		rds:             args.RDS,
		natsConn:        args.NatsConn,
		redisService:    args.RedisService,
		natsService:     args.NatsService,
		pollModel:       args.PollModel,
		userModel:       args.UserModel,
		lk:              args.Lk,
		logger:          args.Logger.WithField("model", "aiAgent"),
		stopTimers:      make(map[string]*time.Timer),

		pendingClientCalls: make(map[string]*pendingClientToolCall),
	}

	return m
}

// userClientRPCSender delegates every tool call to one participant's browser.
type userClientRPCSender struct {
	model        *AIAgentModel
	targetUserID string
}

func (s userClientRPCSender) CallClientTool(ctx context.Context, call mcp.ToolCall, timeout time.Duration) (mcp.ToolResult, error) {
	return s.model.CallClientToolForUser(ctx, s.targetUserID, call, timeout)
}

// NewUserClientRPCSender returns the mcp.ClientRPCSender that a tool executor
// uses to reach targetUserID's browser, e.g. the administrator who runs an AI
// text chat session.
func (m *AIAgentModel) NewUserClientRPCSender(targetUserID string) mcp.ClientRPCSender {
	return userClientRPCSender{model: m, targetUserID: targetUserID}
}

// delegateClientRPCSender delegates every tool call to the room's current
// delegate, so an agent session never has to broker the round-trip itself.
type delegateClientRPCSender struct {
	model *AIAgentModel
}

func (s delegateClientRPCSender) CallClientTool(ctx context.Context, call mcp.ToolCall, timeout time.Duration) (mcp.ToolResult, error) {
	delegate, err := s.model.SelectOrGetDelegate(ctx, call.RoomID)
	if err != nil {
		return mcp.ToolResult{}, err
	}
	if delegate == "" {
		return mcp.ToolResult{}, errors.New("no client is available to run this tool. Speak your instruction instead")
	}

	return s.model.CallClientToolForUser(ctx, delegate, call, timeout)
}

// NewDelegateClientRPCSender returns the mcp.ClientRPCSender that runs a tool in
// the browser of the room's delegate, e.g. the learner of a 1-on-1 session.
func (m *AIAgentModel) NewDelegateClientRPCSender() mcp.ClientRPCSender {
	return delegateClientRPCSender{model: m}
}

var (
	_ mcp.ClientRPCSender = (*userClientRPCSender)(nil)
	_ mcp.ClientRPCSender = (*delegateClientRPCSender)(nil)
)

// CallClientToolForUser delegates one tool call to a specific participant's browser and waits for its answer.
// It is the single broker of every AI_AGENT_TOOL_CALL -> AI_AGENT_TOOL_RESULT round-trip: the agent session and
// the AI text chat both reach their browser through it.
func (m *AIAgentModel) CallClientToolForUser(ctx context.Context, targetUserID string, call mcp.ToolCall, timeout time.Duration) (mcp.ToolResult, error) {
	if targetUserID == "" || call.RoomID == "" {
		return mcp.ToolResult{}, errors.New("no client is available to run this tool")
	}

	callID := strings.TrimSpace(call.CallID)
	if callID == "" {
		callID = uuid.NewString()
		call.CallID = callID
	}

	ch := make(chan *plugnmeet.AIAgentToolResultMsg, 1)

	m.pendingClientMu.Lock()
	if _, exists := m.pendingClientCalls[callID]; exists {
		m.pendingClientMu.Unlock()
		return mcp.ToolResult{}, fmt.Errorf("a client tool call with id %q is already in flight", callID)
	}
	if m.pendingClientCalls == nil {
		m.pendingClientCalls = make(map[string]*pendingClientToolCall)
	}
	m.pendingClientCalls[callID] = &pendingClientToolCall{roomID: call.RoomID, targetUserID: targetUserID, ch: ch}
	m.pendingClientMu.Unlock()

	defer func() {
		m.pendingClientMu.Lock()
		delete(m.pendingClientCalls, callID)
		m.pendingClientMu.Unlock()
	}()

	msg := &plugnmeet.AIAgentToolCallMsg{
		SessionId:      call.SessionID,
		CallId:         callID,
		ToolName:       call.ToolName,
		ArgumentsJson:  call.ArgsJSON,
		TargetUserId:   targetUserID,
		DeadlineUnixMs: time.Now().Add(timeout).UnixMilli(),
		TraceId:        call.TraceID,
	}
	if err := m.sendClientToolCall(call.RoomID, targetUserID, msg); err != nil {
		return mcp.ToolResult{}, fmt.Errorf("the tool call could not be delivered: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		if !res.GetOk() {
			reason := insightsservice.SanitizeUntrustedToolText(res.GetError(), aiAgentClientToolErrorRunes)
			if reason == "" {
				reason = "the participant's browser could not run the tool"
			}
			return mcp.ToolResult{}, errors.New(reason)
		}
		out := insightsservice.SanitizeUntrustedToolText(res.GetResultJson(), aiAgentClientToolOutputRunes)
		if out == "" {
			out = "{}"
		}
		return mcp.ToolResult{OutputJSON: out}, nil
	case <-ctx.Done():
		return mcp.ToolResult{}, ctx.Err()
	case <-timer.C:
		return mcp.ToolResult{}, context.DeadlineExceeded
	}
}

// sendClientToolCall delivers the call to the participant's browser.
func (m *AIAgentModel) sendClientToolCall(roomId, targetUserID string, msg *plugnmeet.AIAgentToolCallMsg) error {
	return m.natsService.SendAIAgentToolCallToUser(roomId, targetUserID, msg)
}

// takePendingClientCall removes the pending call callID when it belongs to
// roomId and userId, so an answer from another participant or room can never
// resolve it.
func (m *AIAgentModel) takePendingClientCall(callID, roomId, userId string) *pendingClientToolCall {
	if callID == "" {
		return nil
	}

	m.pendingClientMu.Lock()
	defer m.pendingClientMu.Unlock()
	entry, ok := m.pendingClientCalls[callID]
	if !ok || entry.roomID != roomId || entry.targetUserID != userId {
		return nil
	}
	delete(m.pendingClientCalls, callID)

	return entry
}

// submitClientAPI hands a server-built protobuf request to the Admin's browser,
// which submits it through the same HTTP endpoint the UI uses.
func (m *AIAgentModel) submitClientAPI(ctx context.Context, roomID, actorUserID, route string, payload proto.Message) error {
	argsJSON, err := buildClientAPISubmitArgs(route, payload)
	if err != nil {
		return err
	}

	targetUserID := strings.TrimSpace(actorUserID)
	if targetUserID == "" || config.IsUserIdInternal(targetUserID) {
		targetUserID, err = m.SelectOrGetDelegate(ctx, roomID)
		if err != nil {
			return err
		}
	}
	if targetUserID == "" {
		return errors.New("no administrator client is available to submit this request")
	}

	if m.clientAPISubmitter != nil {
		return m.clientAPISubmitter(ctx, roomID, targetUserID, route, payload)
	}

	_, err = m.CallClientToolForUser(ctx, targetUserID, mcp.ToolCall{
		RoomID:   roomID,
		ToolName: clientAPISubmitToolName,
		ArgsJSON: argsJSON,
	}, clientAPISubmitTimeout)
	return err
}

// buildClientAPISubmitArgs renders the client_api_submit arguments; a nil
// payload means the route takes no request body.
func buildClientAPISubmitArgs(route string, payload proto.Message) (string, error) {
	args := map[string]any{"route": route}
	if payload != nil {
		raw, err := protojson.Marshal(payload)
		if err != nil {
			return "", err
		}
		args["payload"] = json.RawMessage(raw)
	}

	encoded, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (m *AIAgentModel) SetRoomModel(rm *RoomModel) {
	m.roomModel = rm
}

func (m *AIAgentModel) SetBreakoutRoomModel(bm *BreakoutRoomModel) {
	m.bkRoomModel = bm
}

func (m *AIAgentModel) SetArtifactModel(am *ArtifactModel) {
	m.artifactModel = am
}

// BuildToolDependencies wires every MCP tool backend of a room session.
// actorUserID is the participant the tools act as; it is used when a tool call
// carries no user of its own. clientRPC reaches the browser that runs the
// delegated tools; nil falls back to the room's delegate. The caller sets
// MCPScope (and RequireQuizApproval for a text chat session) because the same
// backends serve the voice agent and the AI text chat.
func (m *AIAgentModel) BuildToolDependencies(roomID, actorUserID string, clientRPC mcp.ClientRPCSender, log *logrus.Entry) mcp.ToolDependencies {
	if clientRPC == nil {
		clientRPC = m.NewDelegateClientRPCSender()
	}

	deps := mcp.ToolDependencies{
		Poll:         aiAgentPollBackend{m: m},
		Quiz:         m.redisService,
		Chat:         aiAgentChatBackend{m: m},
		Room:         aiAgentRoomBackend{m: m},
		Progress:     m.redisService,
		QuizDrafts:   m.redisService,
		Notepad:      aiAgentNotepadBackend{nats: m.natsService},
		Whiteboard:   aiAgentWhiteboardBackend{nats: m.natsService},
		Cache:        m.redisService,
		Breakout:     aiAgentBreakoutBackend{m: m, actorUserID: actorUserID},
		Insights:     aiAgentInsightsBackend{m: m, actorUserID: actorUserID},
		RoomOps:      aiAgentRoomOpsBackend{m: m, actorUserID: actorUserID},
		Participants: aiAgentParticipantsBackend{m: m, actorUserID: actorUserID},
		Client:       clientRPC,
		RedisService: m.redisService.Store,
		RoomID:       roomID,
		// A 1-on-1 session room reads the knowledge its parent room already
		// fetched; everything else of the session stays scoped to the room.
		KnowledgeCacheRoomID: firstNonEmptyString(m.parentRoomID(roomID), roomID),
		Logger:               log,
	}
	// gates every external knowledge and MCP URL the session is about to dial
	deps.ExternalURLHook = mcp.NewExternalURLHookRunner(m.appConfig.Hooks, log)
	return deps
}

func aiAgentKey(roomId, suffix string) string {
	return fmt.Sprintf("pnm:ai_agent:%s:%s", roomId, suffix)
}

func aiAgentLockKey(roomId string) string {
	return fmt.Sprintf("%s@%s", roomId, insights.ServiceTypeAIAgent)
}

// containsUserId reports whether userId is part of ids.
func containsUserId(ids []string, userId string) bool {
	for _, id := range ids {
		if id == userId {
			return true
		}
	}

	return false
}

// IsAgenticWorkspaceExportParticipant reports whether userId may act on behalf of the workspace of a 1-on-1 AI agent session room.
// The agent is that room's presenter, so only its human participant stands in for it when exporting, and
// never an observer (an admin included) or an internal agent identity.
//
// A controlled-users session room names its participant in a fixed roster, while
// an open-per-user one has no roster at all: anyone human in it owns a session.
func IsAgenticWorkspaceExportParticipant(meta *plugnmeet.RoomMetadata, userId string) bool {
	if userId == "" || config.IsUserIdInternal(userId) || !insightsservice.IsOneOnOneAIAgentRoom(meta) {
		return false
	}
	aiAgent := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
	if aiAgent.GetSessionMode() == plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER {
		return true
	}
	allowed := insightsservice.AIAgentAllowedParticipantIds(aiAgent)
	return containsUserId(allowed, userId)
}

// PrepareRoomCustomProvider moves the host-supplied provider credentials out of the room metadata and into server-side Redis only.
func (m *AIAgentModel) PrepareRoomCustomProvider(ctx context.Context, roomId string, agentFeatures *plugnmeet.InsightsAIAgentFeatures) {
	insightsservice.PrepareRoomCustomProvider(ctx, m.store(), roomId, m.logger, agentFeatures)
}

// PrepareRoomExternalMCP moves the room's external MCP servers out of the room
// metadata and pre-warms their read-only tools in Redis.
func (m *AIAgentModel) PrepareRoomExternalMCP(ctx context.Context, roomId string, agentFeatures *plugnmeet.InsightsAIAgentFeatures, textChatFeatures ...*plugnmeet.InsightsAITextChatFeatures) {
	insightsservice.PrepareRoomExternalMCP(ctx, m.store(), m.hooksConfig(), roomId, m.logger, agentFeatures, textChatFeatures...)
}

// PrefetchRoomKnowledge caches the room's approved knowledge sources in the background; the caller runs it in a goroutine.
func (m *AIAgentModel) PrefetchRoomKnowledge(ctx context.Context, roomId string, agentFeatures *plugnmeet.InsightsAIAgentFeatures) {
	insightsservice.PrefetchRoomKnowledge(ctx, m.insightsConfig(), m.store(), m.hooksConfig(), roomId, m.parentRoomID(roomId), m.logger, agentFeatures)
}

// ValidateAIAgentFeatures enforces the activation rules that must hold both when
// a room is created and when the agent is started manually.
func (m *AIAgentModel) ValidateAIAgentFeatures(f *plugnmeet.InsightsAIAgentFeatures, e2ee *plugnmeet.EndToEndEncryptionFeatures, insightsAllowed bool, log *logrus.Entry) error {
	if log == nil {
		log = m.logger
	}

	return insightsservice.ValidateAIAgentFeatures(context.Background(), m.insightsConfig(), m.store(), "", "", log, f, e2ee, insightsAllowed, false)
}

// ValidateRoomAIAgentFeatures validates the agent features of a room that
// already exists, for instance when the agent is started manually. The room's
// provider credentials are stripped from the metadata at creation time and kept
// in Redis only, so a stored provider stands in for the server-configured
// ai_agent service; without one the service is still required.
func (m *AIAgentModel) ValidateRoomAIAgentFeatures(ctx context.Context, roomId string, f *plugnmeet.InsightsAIAgentFeatures, e2ee *plugnmeet.EndToEndEncryptionFeatures, insightsAllowed bool, log *logrus.Entry) error {
	if log == nil {
		log = m.logger
	}
	hasRoomProvider := m.loadRoomCustomProvider(ctx, roomId) != nil

	return insightsservice.ValidateAIAgentFeatures(ctx, m.insightsConfig(), m.store(), roomId, m.parentRoomID(roomId), log, f, e2ee, insightsAllowed, hasRoomProvider)
}

// resolveAIAgentProvider resolves the provider of a room: the host's own
// credentials when the room was created with them, otherwise the server
// configuration, and reports which of the two is used.
func (m *AIAgentModel) resolveAIAgentProvider(ctx context.Context, roomId string) (*insights.ProviderAccount, *insights.ServiceConfig, bool, error) {
	return insightsservice.ResolveAIAgentProvider(ctx, m.insightsConfig(), m.store(), roomId, m.parentRoomID(roomId), m.logger)
}

// loadRoomCustomProvider returns the room's own provider, or the one of its
// parent room when the room is a 1-on-1 breakout session.
func (m *AIAgentModel) loadRoomCustomProvider(ctx context.Context, roomId string) *insightsstore.AIAgentCustomProviderConfig {
	if m.store() == nil {
		return nil
	}

	return insightsservice.LoadRoomCustomProvider(ctx, m.store(), roomId, m.parentRoomID(roomId), m.logger)
}

// resolveAIAgentAvatarConfig resolves the realtime avatar of a room from the
// request, the room's stored configuration and the server configuration.
func (m *AIAgentModel) resolveAIAgentAvatarConfig(ctx context.Context, roomId string, f *plugnmeet.InsightsAIAgentFeatures) (provider insights.ProviderType, avatarID, apiKey, endpoint, authHeader string, isCustom bool, err error) {
	return insightsservice.ResolveAIAgentAvatarConfig(ctx, m.insightsConfig(), m.store(), roomId, m.parentRoomID(roomId), m.logger, f)
}

// parentRoomID returns the plain room id of a breakout room's parent, and "" for
// any other room.
func (m *AIAgentModel) parentRoomID(roomId string) string {
	if roomId == "" {
		return ""
	}
	meta, err := m.natsService.GetRoomMetadataStruct(roomId)
	if err != nil || !meta.GetIsBreakoutRoom() {
		return ""
	}
	parentRoomId, _, err := helpers.ParseBreakoutParentRoomRef(meta.GetParentRoomId())
	if err != nil || parentRoomId == roomId {
		return ""
	}

	return parentRoomId
}

// store returns the room-scoped insights store, and nil when the model was built
// without a Redis service, as the unit tests that never touch room state are.
func (m *AIAgentModel) store() *insightsstore.Store {
	if m.redisService == nil {
		return nil
	}

	return m.redisService.Store
}

// insightsConfig returns the server's insights configuration, and nil when the
// server runs the AI agent with room-supplied providers only.
func (m *AIAgentModel) insightsConfig() *insights.InsightsConfig {
	if m.appConfig == nil {
		return nil
	}

	return m.appConfig.Insights
}

// hooksConfig returns the configured external URL hooks, and nil when the server
// runs without them.
func (m *AIAgentModel) hooksConfig() *hooks.Config {
	if m.appConfig == nil {
		return nil
	}

	return m.appConfig.Hooks
}

// roomAgentFeatures returns the room's normalized AI agent features, or nil when
// the agent is not allowed in this room.
func (m *AIAgentModel) roomAgentFeatures(roomId string) *plugnmeet.InsightsAIAgentFeatures {
	metadata, err := m.natsService.GetRoomMetadataStruct(roomId)
	if err != nil || metadata == nil {
		return nil
	}
	features := metadata.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
	if features == nil || !features.GetIsAllow() {
		return nil
	}

	return insightsservice.NormalizeAIAgentFeatures(features)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

func clampUint32(value uint32, min, max uint32) uint32 {
	switch {
	case value < min:
		return min
	case value > max:
		return max
	default:
		return value
	}
}
