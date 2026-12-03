package insightsservice

import (
	"context"
	"sort"
	"strings"

	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-protocol/utils"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
)

const (
	// AIAgentDefaultMaxSessionSecond is the session length applied when the host
	// left the field unset.
	AIAgentDefaultMaxSessionSecond = 1800

	aiAgentDefaultDisplayName       = "AI Assistant"
	aiAgentDefaultVisionDebounceMs  = 1200
	aiAgentDefaultVisionMaxEdgePx   = 1024
	aiAgentDefaultAnchorTurns       = 6
	aiAgentDefaultKnowledgeCacheTtl = 3600
	aiAgentDefaultSpeakingRate      = 1.0

	aiAgentMinVisionDebounceMs  = 500
	aiAgentMaxVisionDebounceMs  = 5000
	aiAgentMinVisionMaxEdgePx   = 512
	aiAgentMaxVisionMaxEdgePx   = 1600
	aiAgentMinAnchorTurns       = 3
	aiAgentMaxAnchorTurns       = 12
	aiAgentMinKnowledgeCacheTtl = 60
	aiAgentMaxKnowledgeCacheTtl = 86400
	aiAgentMaxSessionSecondsCap = 7200

	// AIAgentMaxAllowedParticipantIds caps the pre-authorized participant list.
	// It matches the max_items=32 of auto_session_config.allowed_participant_ids
	// in the protocol.
	AIAgentMaxAllowedParticipantIds = 32

	// Shape limits of the host-supplied activity quotas. They mirror the
	// uint32.lte=20 and repeated.max_items=16 constraints of activity_rules in
	// the protocol.
	AIAgentMaxActivityQuota  = 20
	MaxAIAgentMilestoneItems = 16
	MaxAIAgentMilestoneRunes = 240

	// Shape limits of one external MCP server entry.
	agentMCPMaxKeyChars         = 64
	agentMCPMaxURLChars         = 1024
	AgentMCPMaxAllowedTools     = 8
	AgentMCPMaxAllowedToolChars = 128

	// aiAgentMaxKnowledgeURLChars bounds a single approved prefix only. Whether it
	// can be fetched is decided by the host application's external URL rules.
	aiAgentMaxKnowledgeURLChars = 1024

	// Shape limits of the host-supplied custom provider (BYOK/BYOP).
	AIAgentCustomProviderGoogle      = "google"
	aiAgentCustomProviderOpenAI      = "openai"
	aiAgentCustomProviderMaxProvider = 32
	aiAgentCustomProviderMaxAPIKey   = 512
	AIAgentCustomProviderMaxEndpoint = 512
	AIAgentCustomProviderMaxHeader   = 128
	AIAgentCustomProviderMaxModel    = 128

	// Shape limits of the host-supplied realtime avatar config.
	aiAgentAvatarMaxProvider = 64
	AIAgentAvatarMaxID       = 256
	AIAgentAvatarMaxMinutes  = 240

	// Model defaults of a custom provider, used when the host set no override
	// and the server config has no ai_agent service for the same provider.
	aiAgentCustomGoogleLiveModel = "gemini-3.1-flash-live-preview"
	aiAgentCustomGoogleTextModel = "gemini-3.1-flash-lite-preview"
	AIAgentCustomOpenAILiveModel = "gpt-realtime-1.5"
	AIAgentCustomOpenAITextModel = "gpt-5.4-mini"
)

// aiAgentForbiddenAuthHeaders are the headers a custom provider key must never be
// injected into: request-shaping and hop-by-hop headers belong to the transport.
var aiAgentForbiddenAuthHeaders = map[string]struct{}{
	"host":              {},
	"content-length":    {},
	"transfer-encoding": {},
	"connection":        {},
	"upgrade":           {},
	"cookie":            {},
	"keep-alive":        {},
	"te":                {},
	"trailer":           {},
	"proxy-connection":  {},
}

// NormalizeAIAgentFeatures returns a copy of f with every documented default
// applied. The room's stored metadata is never mutated.
func NormalizeAIAgentFeatures(f *plugnmeet.InsightsAIAgentFeatures) *plugnmeet.InsightsAIAgentFeatures {
	if f == nil {
		return nil
	}

	out := proto.Clone(f).(*plugnmeet.InsightsAIAgentFeatures)

	displayName := strings.TrimSpace(out.GetAgentDisplayName())
	if displayName == "" {
		displayName = aiAgentDefaultDisplayName
	}
	out.AgentDisplayName = &displayName

	out.Topic = truncate(strings.TrimSpace(out.Topic), 200)
	// A topic that is both allowed and forbidden is forbidden: the narrower rule wins.
	out.ForbiddenTopics = cleanAgentList(out.ForbiddenTopics, 160)
	out.AllowedSubtopics = cleanAgentList(out.AllowedSubtopics, 160, out.ForbiddenTopics...)

	// The required milestones are an ordered agenda, so they are cleaned like
	// the topic lists while keeping the host's order.
	if rules := out.GetActivityRules(); rules != nil {
		milestones := cleanAgentList(rules.GetRequiredMilestones(), MaxAIAgentMilestoneRunes)
		if len(milestones) > MaxAIAgentMilestoneItems {
			milestones = milestones[:MaxAIAgentMilestoneItems]
		}
		rules.RequiredMilestones = milestones
	}

	if out.GetVisionDebounceMs() == 0 {
		out.VisionDebounceMs = aiAgentDefaultVisionDebounceMs
	}
	out.VisionDebounceMs = clampUint32Range(out.VisionDebounceMs, aiAgentMinVisionDebounceMs, aiAgentMaxVisionDebounceMs)

	if out.GetVisionMaxEdgePx() == 0 {
		out.VisionMaxEdgePx = aiAgentDefaultVisionMaxEdgePx
	}
	out.VisionMaxEdgePx = clampUint32Range(out.VisionMaxEdgePx, aiAgentMinVisionMaxEdgePx, aiAgentMaxVisionMaxEdgePx)

	if out.GetTopicAnchorIntervalTurns() == 0 {
		out.TopicAnchorIntervalTurns = aiAgentDefaultAnchorTurns
	}
	out.TopicAnchorIntervalTurns = clampUint32Range(out.TopicAnchorIntervalTurns, aiAgentMinAnchorTurns, aiAgentMaxAnchorTurns)

	if out.GetMaxSessionSeconds() == 0 {
		out.MaxSessionSeconds = AIAgentDefaultMaxSessionSecond
	}
	out.MaxSessionSeconds = clampUint32Range(out.MaxSessionSeconds, 60, aiAgentMaxSessionSecondsCap)

	if out.GetMaxAudioMinutes() == 0 {
		out.MaxAudioMinutes = aiAgentDefaultMaxAudioMinutes
	}

	if out.GetKnowledgeCacheTtlSeconds() == 0 {
		out.KnowledgeCacheTtlSeconds = aiAgentDefaultKnowledgeCacheTtl
	}
	out.KnowledgeCacheTtlSeconds = clampUint32Range(out.KnowledgeCacheTtlSeconds, aiAgentMinKnowledgeCacheTtl, aiAgentMaxKnowledgeCacheTtl)

	if out.GetSpeakingRate() == 0 {
		rate := float32(aiAgentDefaultSpeakingRate)
		out.SpeakingRate = &rate
	}

	// The prefixes are only trimmed and de-duplicated here. Dropping an unusable
	// one would hide it from the host application's external URL validation,
	// which refuses the room instead; the knowledge tools clean the list again
	// before they dial anything.
	out.AllowedKnowledgeUrls = cleanAgentList(out.GetAllowedKnowledgeUrls(), aiAgentMaxKnowledgeURLChars)
	out.McpServers = NormalizeExternalMCPServers(out.GetMcpServers())
	out.CustomProvider = NormalizeAIAgentCustomProvider(out.GetCustomProvider())
	out.Avatar = NormalizeAIAgentAvatarConfig(out.GetAvatar())

	// the session routing config is host input, the rest is runtime state. Only
	// the fields of the selected mode survive, so a room that switched modes
	// never keeps the settings of the previous one.
	normalizeAIAgentAutoSessionConfig(out)
	out.IsEnabled = false
	out.ActiveSessionId = nil

	return out
}

// normalizeAIAgentAutoSessionConfig keeps only the auto session config that
// belongs to the selected session mode and applies its documented defaults.
func normalizeAIAgentAutoSessionConfig(out *plugnmeet.InsightsAIAgentFeatures) {
	switch out.GetSessionMode() {
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS:
		if out.AutoSessionConfig == nil {
			out.AutoSessionConfig = &plugnmeet.AIAgentAutoSessionConfig{}
		}
		out.AutoSessionConfig.AllowedParticipantIds = cleanAllowedParticipantIds(out.AutoSessionConfig.GetAllowedParticipantIds())
		// a controlled roster is a pre-authorization list, not a concurrency
		// limit: the sessions are capped when they are created
		out.AutoSessionConfig.MaxConcurrentSessions = 0
		if out.AutoSessionConfig.AutoStartAgent == nil {
			out.AutoSessionConfig.AutoStartAgent = new(true)
		}
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER:
		if out.AutoSessionConfig == nil {
			out.AutoSessionConfig = &plugnmeet.AIAgentAutoSessionConfig{}
		}
		out.AutoSessionConfig.AllowedParticipantIds = nil
		// the server opens at most the cap sessions, so a higher host value is
		// clamped instead of refused
		if out.AutoSessionConfig.GetMaxConcurrentSessions() > utils.AIAgentMaxConcurrentSessionsCap {
			out.AutoSessionConfig.MaxConcurrentSessions = utils.AIAgentMaxConcurrentSessionsCap
		}
		if out.AutoSessionConfig.AutoStartAgent == nil {
			out.AutoSessionConfig.AutoStartAgent = new(true)
		}
	default:
		// a normal room routes nothing automatically
		out.AutoSessionConfig = nil
	}
}

// AIAgentAllowedParticipantIds returns the pre-authorized participants of a
// controlled-users room, and nil in every other mode: only that mode has a
// fixed roster.
func AIAgentAllowedParticipantIds(f *plugnmeet.InsightsAIAgentFeatures) []string {
	if f.GetSessionMode() != plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS {
		return nil
	}
	return f.GetAutoSessionConfig().GetAllowedParticipantIds()
}

// AIAgentMaxConcurrentSessions returns how many 1-on-1 sessions an
// open-per-user room may run in parallel. 0 means "not configured"; the mode
// that does not open per-user sessions always reports 0.
func AIAgentMaxConcurrentSessions(f *plugnmeet.InsightsAIAgentFeatures) uint32 {
	if f.GetSessionMode() != plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER {
		return 0
	}
	return f.GetAutoSessionConfig().GetMaxConcurrentSessions()
}

// AIAgentAutoStart reports whether the agent starts by itself when its session
// room becomes occupied. It defaults to true in both routing modes and has no
// meaning in a normal room, where an admin starts the agent explicitly.
func AIAgentAutoStart(f *plugnmeet.InsightsAIAgentFeatures) bool {
	switch f.GetSessionMode() {
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS,
		plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER:
		if cfg := f.GetAutoSessionConfig(); cfg != nil && cfg.AutoStartAgent != nil {
			return cfg.GetAutoStartAgent()
		}
		return true
	default:
		return false
	}
}

// IsAutoPerUserAISessionRoom reports whether every participant gets their own
// 1-on-1 session room: always in open-per-user mode, and in controlled-users
// mode whenever at least one participant is pre-authorized.
func IsAutoPerUserAISessionRoom(f *plugnmeet.InsightsAIAgentFeatures) bool {
	if !f.GetIsAllow() {
		return false
	}

	switch f.GetSessionMode() {
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER:
		return true
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS:
		return len(f.GetAutoSessionConfig().GetAllowedParticipantIds()) > 0
	default:
		return false
	}
}

// cleanAllowedParticipantIds trims, dedupes and caps the pre-authorized
// participant list while keeping the host's order.
func cleanAllowedParticipantIds(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		if len(out) >= AIAgentMaxAllowedParticipantIds {
			break
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}

	return out
}

// NormalizeExternalMCPServers trims and caps the host's external MCP servers. It
// is shared by the AI agent and the AI text chat features. The servers are kept
// in a deterministic order so the applied cap never depends on the proto map's
// random iteration order.
func NormalizeExternalMCPServers(servers map[string]*plugnmeet.ExternalMCPServerConfig) map[string]*plugnmeet.ExternalMCPServerConfig {
	if len(servers) == 0 {
		return nil
	}

	keys := make([]string, 0, len(servers))
	for key, cfg := range servers {
		if cfg == nil || strings.TrimSpace(key) == "" {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	out := make(map[string]*plugnmeet.ExternalMCPServerConfig, len(keys))
	for _, rawKey := range keys {
		if len(out) >= mcp.MaxExternalMCPServersPerRoom {
			break
		}
		cfg := servers[rawKey]
		key := truncate(strings.TrimSpace(rawKey), agentMCPMaxKeyChars)
		endpoint := truncate(strings.TrimSpace(cfg.GetUrl()), agentMCPMaxURLChars)
		if key == "" || endpoint == "" {
			continue
		}
		tools := cleanAgentList(cfg.GetAllowedTools(), AgentMCPMaxAllowedToolChars)
		if len(tools) > AgentMCPMaxAllowedTools {
			tools = tools[:AgentMCPMaxAllowedTools]
		}
		out[key] = &plugnmeet.ExternalMCPServerConfig{
			Url:          endpoint,
			Headers:      mcp.SanitizeExternalMCPHeaders(cfg.GetHeaders()),
			AllowedTools: tools,
			Scope:        trimmedScope(cfg.GetScope()),
		}
	}
	if len(out) == 0 {
		return nil
	}

	return out
}

// NormalizeAIAgentCustomProvider trims the host-supplied provider credentials to
// their documented shape. An optional field left empty is dropped so the server
// defaults apply, and every secret is capped before it reaches Redis.
func NormalizeAIAgentCustomProvider(in *plugnmeet.InsightsAIAgentCustomProvider) *plugnmeet.InsightsAIAgentCustomProvider {
	if in == nil {
		return nil
	}

	out := proto.Clone(in).(*plugnmeet.InsightsAIAgentCustomProvider)
	out.Provider = truncate(strings.ToLower(strings.TrimSpace(out.GetProvider())), aiAgentCustomProviderMaxProvider)
	out.ApiKey = truncate(strings.TrimSpace(out.GetApiKey()), aiAgentCustomProviderMaxAPIKey)
	out.Endpoint = optionalTrimmedString(out.GetEndpoint(), AIAgentCustomProviderMaxEndpoint)
	out.AuthHeader = optionalTrimmedString(out.GetAuthHeader(), AIAgentCustomProviderMaxHeader)
	out.RealtimeModel = optionalTrimmedString(out.GetRealtimeModel(), AIAgentCustomProviderMaxModel)
	out.DelegationModel = optionalTrimmedString(out.GetDelegationModel(), AIAgentCustomProviderMaxModel)
	out.SummarizeModel = optionalTrimmedString(out.GetSummarizeModel(), AIAgentCustomProviderMaxModel)

	return out
}

// NormalizeAIAgentAvatarConfig trims the host-supplied realtime avatar config to
// its documented shape. A disabled avatar is dropped entirely, so an avatar that
// was turned off never lingers in the room metadata.
func NormalizeAIAgentAvatarConfig(in *plugnmeet.InsightsAIAgentAvatarConfig) *plugnmeet.InsightsAIAgentAvatarConfig {
	if in == nil || !in.GetIsEnabled() {
		return nil
	}

	out := proto.Clone(in).(*plugnmeet.InsightsAIAgentAvatarConfig)
	out.Provider = optionalTrimmedString(strings.ToLower(strings.TrimSpace(out.GetProvider())), aiAgentAvatarMaxProvider)
	out.AvatarId = optionalTrimmedString(out.GetAvatarId(), AIAgentAvatarMaxID)
	out.ApiKey = optionalTrimmedString(out.GetApiKey(), aiAgentCustomProviderMaxAPIKey)
	out.Endpoint = optionalTrimmedString(out.GetEndpoint(), AIAgentCustomProviderMaxEndpoint)
	out.AuthHeader = optionalTrimmedString(out.GetAuthHeader(), AIAgentCustomProviderMaxHeader)
	if out.GetMaxAvatarMinutes() > AIAgentAvatarMaxMinutes {
		minutes := uint32(AIAgentAvatarMaxMinutes)
		out.MaxAvatarMinutes = &minutes
	}

	return out
}

// optionalTrimmedString trims and caps an optional string, and returns nil when
// nothing is left so the proto field is omitted instead of sent empty.
func optionalTrimmedString(value string, max int) *string {
	value = truncate(strings.TrimSpace(value), max)
	if value == "" {
		return nil
	}
	return &value
}

// ValidateAIAgentCustomProvider enforces what a usable custom provider needs: a
// known provider, a clean API key, a safe gateway endpoint, a header name the
// key may travel in, and a delegation model for a gpt-live realtime model, which
// cannot answer a turn on its own.
func ValidateAIAgentCustomProvider(cp *plugnmeet.InsightsAIAgentCustomProvider, log *logrus.Entry) error {
	provider := strings.ToLower(strings.TrimSpace(cp.GetProvider()))
	switch provider {
	case AIAgentCustomProviderGoogle, aiAgentCustomProviderOpenAI:
	default:
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("custom ai provider refused: unsupported provider (%s)", provider)
		return insights.ErrAIAgentInvalidRequest
	}

	apiKey := strings.TrimSpace(cp.GetApiKey())
	if apiKey == "" || strings.ContainsAny(apiKey, "\r\n") {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warn("custom ai provider refused: the api key is empty or contains a line break")
		return insights.ErrAIAgentInvalidRequest
	}

	if endpoint := strings.TrimSpace(cp.GetEndpoint()); endpoint != "" && !IsAllowedAgentCustomProviderEndpoint(endpoint) {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warn("custom ai provider refused: the endpoint is not an allowed https endpoint")
		return insights.ErrAIAgentInvalidRequest
	}
	if header := strings.TrimSpace(cp.GetAuthHeader()); header != "" && !IsAllowedAgentCustomProviderAuthHeader(header) {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("custom ai provider refused: unsupported auth header (%s)", header)
		return insights.ErrAIAgentInvalidRequest
	}

	// A gpt-live session delegates every text turn to another model. The
	// ephemeral service config always carries the provider's default delegation
	// model, so nothing is missing unless the host overrode every source of one.
	if provider == aiAgentCustomProviderOpenAI &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(cp.GetRealtimeModel())), "gpt-live") &&
		strings.TrimSpace(cp.GetDelegationModel()) == "" &&
		strings.TrimSpace(aiAgentCustomProviderModelDefaults(insights.ProviderOpenAI)["delegation_model"]) == "" {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warn("custom ai provider refused: a gpt-live realtime model needs a delegation model")
		return insights.ErrAIAgentInvalidRequest
	}

	return nil
}

// IsAllowedAgentCustomProviderEndpoint delegates to the shared endpoint guard so
// a custom gateway is checked exactly like every other external endpoint.
func IsAllowedAgentCustomProviderEndpoint(raw string) bool {
	return mcp.IsAllowedCustomProviderEndpoint(raw)
}

// IsAllowedAgentCustomProviderAuthHeader accepts a plain HTTP header token name
// that may carry the API key. Pseudo headers and the request-shaping or
// hop-by-hop headers a transport owns are refused.
func IsAllowedAgentCustomProviderAuthHeader(header string) bool {
	if header == "" || len(header) > AIAgentCustomProviderMaxHeader {
		return false
	}
	for i := 0; i < len(header); i++ {
		c := header[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	if _, forbidden := aiAgentForbiddenAuthHeaders[strings.ToLower(header)]; forbidden {
		return false
	}

	return true
}

// ValidateAIAgentActivityRules checks the host-supplied mandatory activity
// quotas: every quota stays inside its documented ceiling, and no quota may ask
// for a capability the host disabled.
func ValidateAIAgentActivityRules(f *plugnmeet.InsightsAIAgentFeatures, log *logrus.Entry) error {
	rules := f.GetActivityRules()
	if rules == nil {
		return nil
	}

	if rules.GetMinWhiteboardDrawings() > AIAgentMaxActivityQuota ||
		rules.GetMinQuizzes() > AIAgentMaxActivityQuota ||
		rules.GetMinNotepadEntries() > AIAgentMaxActivityQuota ||
		rules.GetMinParticipantExercises() > AIAgentMaxActivityQuota ||
		len(rules.GetRequiredMilestones()) > MaxAIAgentMilestoneItems {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("ai agent activity rules refused: a quota is above the maximum of %d or the required milestones exceed their limit (whiteboard_drawings=%d quizzes=%d notepad_entries=%d participant_exercises=%d required_milestones=%d/%d)",
			AIAgentMaxActivityQuota, rules.GetMinWhiteboardDrawings(), rules.GetMinQuizzes(), rules.GetMinNotepadEntries(), rules.GetMinParticipantExercises(), len(rules.GetRequiredMilestones()), MaxAIAgentMilestoneItems)
		return insights.ErrAIAgentInvalidRequest
	}

	// A quota the agent could never fulfil would only produce an unreachable
	// instruction.
	switch {
	case rules.GetMinWhiteboardDrawings() > 0 && !f.GetAllowWhiteboardWrite():
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("ai agent activity rules refused: min_whiteboard_drawings (%d) needs allow_whiteboard_write", rules.GetMinWhiteboardDrawings())
		return insights.ErrAIAgentInvalidRequest
	case rules.GetMinQuizzes() > 0 && !f.GetAllowPolls():
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("ai agent activity rules refused: min_quizzes (%d) needs allow_polls", rules.GetMinQuizzes())
		return insights.ErrAIAgentInvalidRequest
	case rules.GetMinNotepadEntries() > 0 && !f.GetAllowNotepadWrite():
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("ai agent activity rules refused: min_notepad_entries (%d) needs allow_notepad_write", rules.GetMinNotepadEntries())
		return insights.ErrAIAgentInvalidRequest
	case rules.GetMinParticipantExercises() > 0 && !f.GetAllowWhiteboardWrite() && !f.GetAllowNotepadWrite():
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("ai agent activity rules refused: min_participant_exercises (%d) needs allow_whiteboard_write or allow_notepad_write", rules.GetMinParticipantExercises())
		return insights.ErrAIAgentInvalidRequest
	}

	return nil
}

// ValidateAIAgentSessionMode enforces the session routing rules: the mode must be
// known, and the auto session config it needs must be usable.
func ValidateAIAgentSessionMode(f *plugnmeet.InsightsAIAgentFeatures, log *logrus.Entry) error {
	switch f.GetSessionMode() {
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_NORMAL_ROOM:
		return nil
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS:
		if len(cleanAllowedParticipantIds(f.GetAutoSessionConfig().GetAllowedParticipantIds())) == 0 {
			log.WithError(insights.ErrAIAgentAllowedUsersRequired).Warnf("ai agent session mode refused: controlled_users (%s) needs at least one allowed participant id", f.GetSessionMode())
			return insights.ErrAIAgentAllowedUsersRequired
		}
		return nil
	case plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER:
		// a value above the cap is clamped, only a missing one is refused
		if AIAgentMaxConcurrentSessions(f) == 0 {
			log.WithError(insights.ErrAIAgentMaxConcurrentSessions).Warnf("ai agent session mode refused: open_per_user (%s) needs max_concurrent_sessions", f.GetSessionMode())
			return insights.ErrAIAgentMaxConcurrentSessions
		}
		return nil
	default:
		// a mode this server does not know can never be routed
		log.WithError(insights.ErrAIAgentInvalidRequest).Warnf("ai agent session mode refused: unknown session mode (%d)", int32(f.GetSessionMode()))
		return insights.ErrAIAgentInvalidRequest
	}
}

// ValidateExternalMCPServers only checks the shape of the endpoints: https, port
// 443, no credentials, no fragment, and a host that is neither internal nor
// obviously resolving into the internal network. It is shared by the AI agent and
// the AI text chat features; the dial-time address check happens again in the MCP
// client, so a rebind after this point cannot reach a private address.
func ValidateExternalMCPServers(servers map[string]*plugnmeet.ExternalMCPServerConfig, log *logrus.Entry) error {
	if len(servers) > mcp.MaxExternalMCPServersPerRoom {
		log.WithError(insights.ErrAIAgentInvalidMCPServer).Warnf("external mcp servers refused: %d servers configured, at most %d are allowed", len(servers), mcp.MaxExternalMCPServersPerRoom)
		return insights.ErrAIAgentInvalidMCPServer
	}
	for key, cfg := range servers {
		if strings.TrimSpace(key) == "" || cfg == nil || !mcp.IsAllowedExternalMCPEndpoint(cfg.GetUrl()) {
			log.WithError(insights.ErrAIAgentInvalidMCPServer).Warnf("external mcp servers refused: invalid server (key=%q)", key)
			return insights.ErrAIAgentInvalidMCPServer
		}
	}

	return nil
}

// trimmedScope returns the host-provided scope without surrounding blanks, or
// nil when it left the field unset (the wiring layer then stamps the owning
// feature's scope).
func trimmedScope(scope string) *string {
	value := strings.TrimSpace(scope)
	if value == "" {
		return nil
	}
	return &value
}

// MergeExternalMCPServers stamps the AI agent's and the AI text chat's servers
// with the scope of the feature that configured them and returns the single
// room configuration. The endpoints themselves are validated separately
// (ValidateExternalMCPServers), so a room whose stored metadata is already
// trusted keeps working. The merged set must fit the room budget: both features
// share at most mcp.MaxExternalMCPServersPerRoom servers. The same key
// configured with the same endpoint by both features becomes one shared entry;
// the same key with different endpoints is a configuration error.
func MergeExternalMCPServers(agent, textChat map[string]*plugnmeet.ExternalMCPServerConfig) (map[string]*plugnmeet.ExternalMCPServerConfig, error) {
	if len(agent) == 0 && len(textChat) == 0 {
		return nil, nil
	}

	merged := make(map[string]*plugnmeet.ExternalMCPServerConfig, len(agent)+len(textChat))
	add := func(servers map[string]*plugnmeet.ExternalMCPServerConfig, scope string) error {
		for _, rawKey := range sortedMCPServerKeys(servers) {
			cfg := servers[rawKey]
			key := truncate(strings.TrimSpace(rawKey), agentMCPMaxKeyChars)
			endpoint := truncate(strings.TrimSpace(cfg.GetUrl()), agentMCPMaxURLChars)
			if key == "" || endpoint == "" {
				return insights.ErrAIAgentInvalidMCPServer
			}

			if existing, ok := merged[key]; ok {
				if strings.TrimSpace(existing.GetUrl()) != endpoint {
					// The two features must not claim one key for different
					// endpoints: the tool names would be ambiguous.
					return insights.ErrAIAgentInvalidMCPServer
				}
				// One endpoint serves both features, so it is shared.
				shared := mcp.MCPScopeShared
				existing.Scope = &shared
				continue
			}
			if len(merged) >= mcp.MaxExternalMCPServersPerRoom {
				return insights.ErrAIAgentInvalidMCPServer
			}

			serverScope := scope
			if own := strings.TrimSpace(cfg.GetScope()); own != "" {
				serverScope = own
			}
			merged[key] = &plugnmeet.ExternalMCPServerConfig{
				Url:          endpoint,
				Headers:      mcp.SanitizeExternalMCPHeaders(cfg.GetHeaders()),
				AllowedTools: cleanAgentList(cfg.GetAllowedTools(), AgentMCPMaxAllowedToolChars),
				Scope:        &serverScope,
			}
		}
		return nil
	}

	if err := add(agent, mcp.MCPScopeAIAgent); err != nil {
		return nil, err
	}
	if err := add(textChat, mcp.MCPScopeTextChat); err != nil {
		return nil, err
	}
	if len(merged) == 0 {
		return nil, nil
	}

	return merged, nil
}

// sortedMCPServerKeys keeps the merge deterministic: the applied cap must never
// depend on the proto map's random iteration order.
func sortedMCPServerKeys(servers map[string]*plugnmeet.ExternalMCPServerConfig) []string {
	keys := make([]string, 0, len(servers))
	for key, cfg := range servers {
		if cfg == nil {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// PrepareRoomExternalMCP moves the room's external MCP servers out of the room
// metadata, which is broadcast to every participant, and pre-warms their
// read-only tools in Redis. It must run after the features are validated and
// before the metadata is published. The optional text chat features carry the
// servers of the AI text chat, which share the room's server budget.
func PrepareRoomExternalMCP(ctx context.Context, store *insightsstore.Store, hooksCfg *hooks.Config, roomId string, log *logrus.Entry, agentFeatures *plugnmeet.InsightsAIAgentFeatures, textChatFeatures ...*plugnmeet.InsightsAITextChatFeatures) {
	var chatFeatures *plugnmeet.InsightsAITextChatFeatures
	if len(textChatFeatures) > 0 {
		chatFeatures = textChatFeatures[0]
	}
	if agentFeatures == nil && chatFeatures == nil {
		return
	}

	agentServers := agentFeatures.GetMcpServers()
	textChatServers := chatFeatures.GetMcpServers()
	// Credentials never travel with the metadata, so they cannot leak through
	// NATS to the browsers. Neither feature set keeps them: the servers are only
	// accepted while creating the room, never hydrated back into the metadata.
	if agentFeatures != nil {
		agentFeatures.McpServers = nil
	}
	if chatFeatures != nil {
		chatFeatures.McpServers = nil
	}

	servers, err := MergeExternalMCPServers(agentServers, textChatServers)
	if err != nil {
		log.WithError(err).WithField("room_id", roomId).Warn("external mcp servers were not warmed")
		servers = nil
	}
	if len(servers) == 0 {
		// A room recreated without external servers must not inherit the state
		// of an older session that used the same room id.
		_ = store.ClearExternalMCPTools(ctx, roomId)
		return
	}

	mcp.WarmRoomExternalMCP(ctx, store, roomId, servers, agentFeatures.GetMaxSessionSeconds(), log, mcp.NewExternalURLHookRunner(hooksCfg, log))
}

// PrefetchRoomKnowledge caches the room's approved knowledge sources in the background, before any session exists.
func PrefetchRoomKnowledge(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, hooksCfg *hooks.Config, roomId, parentRoomId string, log *logrus.Entry, features *plugnmeet.InsightsAIAgentFeatures) {
	if store == nil || roomId == "" || features == nil {
		return
	}
	if !features.GetAllowWebFetch() || len(features.GetAllowedKnowledgeUrls()) == 0 {
		return
	}

	cacheRoomId := roomId
	if parentRoomId != "" {
		cacheRoomId = parentRoomId
	}
	deps := mcp.ToolDependencies{
		Cache:                store,
		RoomID:               roomId,
		KnowledgeCacheRoomID: cacheRoomId,
		ExternalURLHook:      mcp.NewExternalURLHookRunner(hooksCfg, log),
		Logger:               log,
	}
	// The guide of a source is written by the room's text model, so the prefetch
	// uses the room's provider when it resolves; the documents are read either way.
	if provider, serviceConfig, isCustom := knowledgePrefetchProvider(ctx, insightsCfg, store, roomId, parentRoomId, log); provider != nil {
		customProvider := ""
		if isCustom {
			customProvider = string(serviceConfig.Provider)
		}
		summarizeModel := strings.TrimSpace(serviceConfig.GetOptionsString("summarize_model", ""))
		record := func(promptTokens, completionTokens uint32) {
			RecordAIAgentKnowledgeTokens(ctx, insightsCfg, store, cacheRoomId, customProvider, summarizeModel, promptTokens, completionTokens, log)
		}
		// "vision_model: none" ingests the documents with their embedded text
		// only, so a turned-off model is never called.
		if !insights.VisionDisabled(serviceConfig) {
			deps.ImageTranscriber = KnowledgeImageTranscriber(provider, func(promptTokens, completionTokens uint32) {
				RecordAIAgentVisionTokens(ctx, insightsCfg, store, cacheRoomId, customProvider, summarizeModel, promptTokens, completionTokens, log)
			})
		}
		deps.TextDigester = KnowledgeTextDigester(provider, record)
	}

	mcp.PrefetchKnowledgeSources(ctx, features, deps)
}

// knowledgePrefetchProvider resolves the room's provider for the knowledge
// prefetch. It returns nil when the room has no usable provider: the sources are
// then read without guides or image transcription.
func knowledgePrefetchProvider(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, parentRoomId string, log *logrus.Entry) (insights.Provider, *insights.ServiceConfig, bool) {
	account, serviceConfig, isCustom, err := ResolveAIAgentProvider(ctx, insightsCfg, store, roomId, parentRoomId, log)
	if err != nil {
		log.WithError(err).WithField("room_id", roomId).Debug("the knowledge prefetch runs without a provider")
		return nil, nil, false
	}
	if account == nil || serviceConfig == nil {
		return nil, nil, false
	}

	provider, err := NewProvider(&ProviderArgs{
		Ctx:             ctx,
		ProviderType:    serviceConfig.Provider,
		ProviderAccount: account,
		ServiceConfig:   serviceConfig,
		Logger:          log,
		RDS:             store.GetRedisClient(),
	})
	if err != nil {
		log.WithError(err).WithField("room_id", roomId).Debug("the knowledge prefetch runs without a provider")
		return nil, nil, false
	}

	return provider, serviceConfig, isCustom
}

// IsOneOnOneAIAgentRoom reports whether the voice agent may run in this room.
// Every AI session runs inside its own 1-on-1 breakout room, so a group room and
// the parent lobby of per-user sessions are never session rooms.
func IsOneOnOneAIAgentRoom(meta *plugnmeet.RoomMetadata) bool {
	return meta.GetIsBreakoutRoom() &&
		meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures().GetIsAllow()
}

// IsOpenPerUserAISessionParent reports whether meta is the lobby of an open
// per-user AI session, where the free session slots, not max_participants,
// govern who may join.
func IsOpenPerUserAISessionParent(meta *plugnmeet.RoomMetadata) bool {
	if meta.GetIsBreakoutRoom() {
		return false
	}
	ai := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
	return ai.GetIsAllow() && ai.GetSessionMode() == plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER
}

// IsPerUserAISessionParent reports whether meta describes the main room of an
// auto per-user AI session, whose breakout rooms are created one per
// participant. An unused pre-created session room must not keep that room alive.
func IsPerUserAISessionParent(meta *plugnmeet.RoomMetadata) bool {
	if meta.GetIsBreakoutRoom() {
		return false
	}
	return IsAutoPerUserAISessionRoom(meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures())
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// cleanAgentList trims, truncates and dedupes a list of topics. Entries that also
// appear in blocked are dropped: a forbidden topic always wins.
func cleanAgentList(items []string, maxRunes int, blocked ...string) []string {
	if len(items) == 0 {
		return nil
	}
	blockedSet := make(map[string]struct{}, len(blocked))
	for _, b := range blocked {
		blockedSet[strings.ToLower(strings.TrimSpace(b))] = struct{}{}
	}

	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = truncate(strings.TrimSpace(item), maxRunes)
		if item == "" {
			continue
		}
		if _, ok := blockedSet[strings.ToLower(item)]; ok {
			continue
		}
		if _, ok := seen[strings.ToLower(item)]; ok {
			continue
		}
		seen[strings.ToLower(item)] = struct{}{}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}

	return out
}

func clampUint32Range(value uint32, min, max uint32) uint32 {
	switch {
	case value < min:
		return min
	case value > max:
		return max
	default:
		return value
	}
}
