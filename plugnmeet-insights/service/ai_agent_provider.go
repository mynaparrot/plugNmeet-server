package insightsservice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
)

// aiAgentCustomProviderKeyTTL bounds how long the room's provider credentials
// outlive the room, mirroring the external MCP keys.
const aiAgentCustomProviderKeyTTL = 24 * time.Hour

// KnowledgeTokenRecorder books the tokens a knowledge call spent.
type KnowledgeTokenRecorder func(promptTokens, completionTokens uint32)

// KnowledgeImageTranscriber adapts a provider's vision model to the knowledge tools.
// It returns nil when the provider cannot read images, so those tools keep serving extracted text only.
func KnowledgeImageTranscriber(provider insights.Provider, record ...KnowledgeTokenRecorder) mcp.ImageTranscriber {
	vision, ok := provider.(insights.ImageTextProvider)
	if !ok {
		return nil
	}

	return func(ctx context.Context, image []byte, mimeType string) (string, error) {
		text, promptTokens, completionTokens, err := vision.TranscribeImage(ctx, image, mimeType)
		reportKnowledgeTokens(record, promptTokens, completionTokens)
		return text, err
	}
}

// AgentSpeechEvaluator adapts a provider's audio model to the speech evaluation tool.
// It returns nil when the provider cannot judge audio, so the tool is not
// registered and the agent cannot guess a pronunciation it never heard. onUsage
// books the tokens the call spent, onResult the verdict it returned.
func AgentSpeechEvaluator(provider insights.Provider, onUsage func(insights.SpeechEvalUsage), onResult func(req insights.SpeechEvalRequest, answer string)) mcp.SpeechEvaluator {
	evaluator, ok := provider.(insights.SpeechEvaluatorProvider)
	if !ok {
		return nil
	}

	return func(ctx context.Context, req insights.SpeechEvalRequest) (string, error) {
		answer, usage, err := evaluator.EvaluateSpeech(ctx, req)
		// The provider bills the call even when the verdict is unusable.
		if onUsage != nil && (usage.Total() > 0 || usage.AudioMillis > 0) {
			onUsage(usage)
		}
		if err != nil {
			return "", err
		}
		if onResult != nil {
			onResult(req, answer)
		}
		return answer, nil
	}
}

// KnowledgeTextDigester adapts a provider's text model to the knowledge tools.
// It returns nil when the provider cannot summarize text, so those tools keep
// serving the document text without a navigation guide.
func KnowledgeTextDigester(provider insights.Provider, record ...KnowledgeTokenRecorder) mcp.TextDigester {
	digest, ok := provider.(insights.TextDigestProvider)
	if !ok {
		return nil
	}

	return func(ctx context.Context, text string) (string, error) {
		answer, promptTokens, completionTokens, err := digest.DigestText(ctx, text)
		reportKnowledgeTokens(record, promptTokens, completionTokens)
		return answer, err
	}
}

// reportKnowledgeTokens reports the spent tokens even on error, so a failed call
// is still billed.
func reportKnowledgeTokens(record []KnowledgeTokenRecorder, promptTokens, completionTokens uint32) {
	if promptTokens == 0 && completionTokens == 0 {
		return
	}
	for _, rec := range record {
		if rec != nil {
			rec(promptTokens, completionTokens)
		}
	}
}

// AIAgentCustomProviderTTL derives the TTL of the room's provider
// configuration: long enough for the whole session, never longer than a day.
// Without a known session length it returns 0, which leaves the TTL to the
// store's default instead of pinning a guess.
func AIAgentCustomProviderTTL(maxSessionSeconds uint32) time.Duration {
	if maxSessionSeconds == 0 {
		return 0
	}

	return min(time.Duration(maxSessionSeconds)*time.Second+time.Hour, aiAgentCustomProviderKeyTTL)
}

// PrepareRoomCustomProvider moves the host-supplied provider credentials out of
// the room metadata, which is broadcast to every participant, and keeps them in
// server-side Redis only. It must run after the features are validated and
// before the metadata is published. A room recreated without a custom provider
// drops the credentials of an older session that used the same room id.
func PrepareRoomCustomProvider(ctx context.Context, store *insightsstore.Store, roomId string, log *logrus.Entry, agentFeatures *plugnmeet.InsightsAIAgentFeatures) {
	if agentFeatures == nil {
		return
	}

	custom := NormalizeAIAgentCustomProvider(agentFeatures.GetCustomProvider())
	avatar := agentFeatures.GetAvatar()
	var avatarProvider, avatarAPIKey, avatarEndpoint, avatarAuthHeader string
	if avatar != nil {
		avatarProvider = strings.ToLower(strings.TrimSpace(avatar.GetProvider()))
		avatarAPIKey = strings.TrimSpace(avatar.GetApiKey())
		avatarEndpoint = strings.TrimSpace(avatar.GetEndpoint())
		avatarAuthHeader = strings.TrimSpace(avatar.GetAuthHeader())
	}
	// Credentials and gateway overrides never travel with the metadata, so they
	// cannot leak through NATS to the browsers; they are only accepted while
	// creating the room.
	agentFeatures.CustomProvider = nil
	if agentFeatures.Avatar != nil {
		agentFeatures.Avatar.ApiKey = nil
		agentFeatures.Avatar.Endpoint = nil
		agentFeatures.Avatar.AuthHeader = nil
	}

	if custom == nil && avatarAPIKey == "" && avatarProvider == "" && avatarEndpoint == "" && avatarAuthHeader == "" {
		if err := store.DeleteAIAgentCustomProvider(ctx, roomId); err != nil {
			log.WithError(err).WithField("room_id", roomId).Debug("the stale custom ai provider configuration could not be removed")
		}
		return
	}

	cfg := insightsstore.AIAgentCustomProviderConfig{
		AvatarProvider:   avatarProvider,
		AvatarAPIKey:     avatarAPIKey,
		AvatarEndpoint:   avatarEndpoint,
		AvatarAuthHeader: avatarAuthHeader,
	}
	if custom != nil {
		cfg.Provider = custom.GetProvider()
		cfg.APIKey = custom.GetApiKey()
		cfg.Endpoint = custom.GetEndpoint()
		cfg.AuthHeader = custom.GetAuthHeader()
		cfg.RealtimeModel = custom.GetRealtimeModel()
		cfg.DelegationModel = custom.GetDelegationModel()
		cfg.SummarizeModel = custom.GetSummarizeModel()
	}

	err := store.SaveAIAgentCustomProvider(ctx, roomId, cfg, AIAgentCustomProviderTTL(agentFeatures.GetMaxSessionSeconds()))
	if err != nil {
		log.WithError(err).WithField("room_id", roomId).Warn("the custom ai provider configuration could not be stored")
	}
}

// LoadRoomCustomProvider returns the room's own provider, or the one of its
// parent room when the room is a 1-on-1 breakout session.
func LoadRoomCustomProvider(ctx context.Context, store *insightsstore.Store, roomId, parentRoomId string, log *logrus.Entry) *insightsstore.AIAgentCustomProviderConfig {
	if roomId == "" {
		return nil
	}

	custom, err := store.LoadAIAgentCustomProvider(ctx, roomId)
	if err != nil {
		log.WithError(err).WithField("room_id", roomId).Warn("could not read the custom ai provider configuration")
	}
	if custom != nil && strings.TrimSpace(custom.APIKey) != "" {
		return custom
	}

	// The configuration is normally copied when the child room is created; this
	// is the safety net for a 1-on-1 session room that predates the copy.
	if parentRoomId == "" {
		return nil
	}
	parent, err := store.LoadAIAgentCustomProvider(ctx, parentRoomId)
	if err != nil || parent == nil || strings.TrimSpace(parent.APIKey) == "" {
		return nil
	}

	return parent
}

// aiAgentStoredAvatarConfig is the avatar part of a room's stored provider
// configuration: the provider, its key, and the gateway endpoint and header the
// key travels in when the room brought its own.
type aiAgentStoredAvatarConfig struct {
	Provider   string
	APIKey     string
	Endpoint   string
	AuthHeader string
}

// isEmpty reports that the room stored no avatar configuration of its own.
func (c aiAgentStoredAvatarConfig) isEmpty() bool {
	return c.Provider == "" && c.APIKey == "" && c.Endpoint == "" && c.AuthHeader == ""
}

// storedAvatarConfig returns the normalized avatar part of a stored provider
// configuration.
func storedAvatarConfig(custom *insightsstore.AIAgentCustomProviderConfig) aiAgentStoredAvatarConfig {
	if custom == nil {
		return aiAgentStoredAvatarConfig{}
	}

	return aiAgentStoredAvatarConfig{
		Provider:   strings.ToLower(strings.TrimSpace(custom.AvatarProvider)),
		APIKey:     strings.TrimSpace(custom.AvatarAPIKey),
		Endpoint:   strings.TrimSpace(custom.AvatarEndpoint),
		AuthHeader: strings.TrimSpace(custom.AvatarAuthHeader),
	}
}

// loadRoomCustomAvatarConfig returns the avatar configuration the room brought
// itself, or the one of its parent room when the room is a 1-on-1 breakout
// session. It is empty when the room has no own avatar.
func loadRoomCustomAvatarConfig(ctx context.Context, store *insightsstore.Store, roomId, parentRoomId string, log *logrus.Entry) aiAgentStoredAvatarConfig {
	if roomId == "" {
		return aiAgentStoredAvatarConfig{}
	}

	// a room may store the avatar configuration without an LLM provider, so it
	// is read independently of the provider one
	if custom := storedAvatarConfig(loadRoomCustomAvatarConfigFor(ctx, store, roomId, log)); !custom.isEmpty() {
		return custom
	}

	if parentRoomId == "" {
		return aiAgentStoredAvatarConfig{}
	}

	return storedAvatarConfig(loadRoomCustomAvatarConfigFor(ctx, store, parentRoomId, log))
}

// loadRoomCustomAvatarConfigFor reads the stored provider configuration of a
// single room, logging a lookup failure as a warning.
func loadRoomCustomAvatarConfigFor(ctx context.Context, store *insightsstore.Store, roomId string, log *logrus.Entry) *insightsstore.AIAgentCustomProviderConfig {
	custom, err := store.LoadAIAgentCustomProvider(ctx, roomId)
	if err != nil {
		log.WithError(err).WithField("room_id", roomId).Warn("could not read the custom avatar configuration")
		return nil
	}

	return custom
}

// ResolveAIAgentAvatarConfig resolves the realtime avatar of a room from the
// request, the room's stored configuration and the server configuration.
// isCustom reports that the key belongs to the room instead of the server
// account.
func ResolveAIAgentAvatarConfig(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, parentRoomId string, log *logrus.Entry, f *plugnmeet.InsightsAIAgentFeatures) (provider insights.ProviderType, avatarID, apiKey, endpoint, authHeader string, isCustom bool, err error) {
	avatar := f.GetAvatar()
	if avatar == nil || !avatar.GetIsEnabled() {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warn("ai agent avatar refused: no enabled avatar in the request")
		return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
	}

	serviceCfg := aiAgentServiceConfig(insightsCfg)
	// A room that already exists keeps its avatar provider and credentials in
	// Redis only. The lookup is lazy so a request that carries everything never
	// touches Redis.
	var stored aiAgentStoredAvatarConfig
	storedLoaded := false
	loadStored := func() aiAgentStoredAvatarConfig {
		if !storedLoaded {
			stored = loadRoomCustomAvatarConfig(ctx, store, roomId, parentRoomId, log)
			storedLoaded = true
		}
		return stored
	}

	requestedProvider := strings.ToLower(strings.TrimSpace(avatar.GetProvider()))
	if requestedProvider == "" {
		requestedProvider = loadStored().Provider
	}
	provider = insights.ProviderType(requestedProvider)
	if provider == "" && serviceCfg != nil {
		provider = insights.ProviderType(strings.ToLower(strings.TrimSpace(serviceCfg.GetOptionsString("avatar_provider", ""))))
	}
	if !isAllowedAIAgentAvatarProvider(provider) {
		if provider == "" {
			log.WithError(insights.ErrAIAgentInvalidRequest).Warn("ai agent avatar refused: no avatar provider in the request, the room's stored configuration or the server ai_agent options")
		} else {
			log.WithError(insights.ErrAIAgentInvalidRequest).WithField("avatar_provider", string(provider)).Warn("ai agent avatar refused: unsupported avatar provider")
		}
		return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
	}

	var account *insights.ProviderAccount
	if insightsCfg != nil {
		accountID := ""
		if serviceCfg != nil {
			accountID = strings.TrimSpace(serviceCfg.GetOptionsString("avatar_account_id", ""))
		}
		// the room may run the avatar without any configured account
		account, _ = insightsCfg.GetProviderAccount(provider, accountID)
	}

	avatarID = strings.TrimSpace(avatar.GetAvatarId())
	if avatarID == "" && serviceCfg != nil {
		avatarID = strings.TrimSpace(serviceCfg.GetOptionsString("avatar_id", ""))
	}
	if avatarID == "" && account != nil {
		avatarID = strings.TrimSpace(account.GetOptionsString("avatar_id", ""))
	}
	if avatarID == "" {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warn("ai agent avatar refused: avatar_id is missing in the request, the room's stored configuration and the server account")
		return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
	}

	// At creation time the key is still part of the request; afterwards it lives
	// in Redis only, because the metadata is stripped before it is published.
	apiKey = strings.TrimSpace(avatar.GetApiKey())
	if apiKey == "" {
		apiKey = loadStored().APIKey
	}
	isCustom = apiKey != ""
	if apiKey == "" && account != nil {
		apiKey = strings.TrimSpace(account.Credentials.APIKey)
	}
	if apiKey == "" || strings.ContainsAny(apiKey, "\r\n") {
		log.WithError(insights.ErrAIAgentInvalidRequest).WithField("has_api_key", apiKey != "").Warn("ai agent avatar refused: the api key is empty or contains a line break")
		return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
	}

	// The gateway endpoint and the header that carries the key follow the same
	// fallback order as the rest: the request, then the room's stored
	// configuration, then the server account. Both are validated because a
	// stored value could predate a stricter rule.
	endpoint = strings.TrimSpace(avatar.GetEndpoint())
	if endpoint == "" {
		endpoint = loadStored().Endpoint
	}
	if endpoint == "" && account != nil {
		endpoint = strings.TrimSpace(account.GetOptionsString("endpoint", ""))
	}
	if endpoint == "" && isGenericAIAgentAvatarProvider(provider) {
		log.WithError(insights.ErrAIAgentInvalidRequest).WithField("avatar_provider", string(provider)).Warn("ai agent avatar refused: the endpoint is missing for a generic avatar provider")
		return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
	}
	// A websocket provider may point at the wss endpoint of the avatar server
	// directly; the public host check runs on the https form of the same URL.
	if endpoint != "" {
		checked := endpoint
		if provider == insights.ProviderWebSocket && strings.HasPrefix(strings.ToLower(endpoint), "wss://") {
			checked = "https://" + endpoint[len("wss://"):]
		}
		if !IsAllowedAgentCustomProviderEndpoint(checked) {
			log.WithError(insights.ErrAIAgentInvalidRequest).WithField("avatar_provider", string(provider)).Warn("ai agent avatar refused: the endpoint was refused by the allowed endpoints policy")
			return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
		}
	}

	authHeader = strings.TrimSpace(avatar.GetAuthHeader())
	if authHeader == "" {
		authHeader = loadStored().AuthHeader
	}
	if authHeader == "" && account != nil {
		authHeader = strings.TrimSpace(account.GetOptionsString("auth_header", ""))
	}
	if authHeader != "" && !IsAllowedAgentCustomProviderAuthHeader(authHeader) {
		log.WithError(insights.ErrAIAgentInvalidRequest).Warn("ai agent avatar refused: the auth header value was refused by the allowed headers policy")
		return "", "", "", "", "", false, insights.ErrAIAgentInvalidRequest
	}

	return provider, avatarID, apiKey, endpoint, authHeader, isCustom, nil
}

// ValidateAIAgentFeatures enforces the activation rules of a room's agent
// features. hasRoomProvider reports that the room manages its own provider
// server-side, which is always the case at start time: the credentials are
// stripped from the metadata during room creation, so they can never be part of
// f. roomId is the room whose stored credentials a stripped feature set resolves
// against, and parentRoomId the room it inherits them from when it is a 1-on-1
// breakout session.
func ValidateAIAgentFeatures(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, parentRoomId string, log *logrus.Entry, f *plugnmeet.InsightsAIAgentFeatures, e2ee *plugnmeet.EndToEndEncryptionFeatures, insightsAllowed, hasRoomProvider bool) error {
	if f == nil || !f.GetIsAllow() {
		log.WithError(insights.ErrAIAgentNotAllowed).Warn("ai agent features refused: is_allow is not enabled")
		return insights.ErrAIAgentNotAllowed
	}
	if !insightsAllowed {
		log.WithError(insights.ErrAIAgentNotAllowed).Warn("ai agent features refused: the insights features are not allowed")
		return insights.ErrAIAgentNotAllowed
	}
	// A room-managed key is fine (the agent receives the key), a self-inserted
	// per-device key can never be read by the server. The avatar is a server-side
	// media endpoint too, so it is just as unable to read an encrypted stream.
	if e2ee.GetIsEnabled() && f.GetAvatar().GetIsEnabled() {
		log.WithError(insights.ErrAIAgentE2EEUnsupported).Warn("ai agent features refused: the avatar cannot consume an e2ee stream")
		return insights.ErrAIAgentE2EEUnsupported
	}
	if e2ee.GetIsEnabled() && e2ee.GetEnabledSelfInsertEncryptionKey() {
		log.WithError(insights.ErrAIAgentE2EEUnsupported).Warn("ai agent features refused: a self-inserted encryption key cannot be read by the server")
		return insights.ErrAIAgentE2EEUnsupported
	}
	if strings.TrimSpace(f.GetSystemPrompt()) == "" {
		log.WithError(insights.ErrAIAgentPromptRequired).Warn("ai agent features refused: system_prompt is empty")
		return insights.ErrAIAgentPromptRequired
	}
	if strings.TrimSpace(f.GetTopic()) == "" {
		log.WithError(insights.ErrAIAgentTopicRequired).Warn("ai agent features refused: topic is empty")
		return insights.ErrAIAgentTopicRequired
	}
	// a room that brings its own provider does not need the server-configured
	// ai_agent service at all
	if cp := f.GetCustomProvider(); cp != nil {
		if err := ValidateAIAgentCustomProvider(cp, log); err != nil {
			return err
		}
	} else if !hasRoomProvider {
		if insightsCfg == nil {
			log.WithError(insights.ErrAIAgentProviderMissing).Warn("ai agent features refused: no ai_agent provider is configured")
			return insights.ErrAIAgentProviderMissing
		}
		if _, _, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAIAgent); err != nil {
			log.WithError(err).Warn("ai agent features refused: the configured ai_agent provider is not usable")
			return insights.ErrAIAgentProviderMissing
		}
	}
	// the avatar is either fully resolvable or the room could never show one
	if f.GetAvatar().GetIsEnabled() {
		if _, _, _, _, _, _, err := ResolveAIAgentAvatarConfig(ctx, insightsCfg, store, roomId, parentRoomId, log, f); err != nil {
			return err
		}
	}
	if err := ValidateExternalMCPServers(f.GetMcpServers(), log); err != nil {
		return err
	}
	if err := ValidateAIAgentActivityRules(f, log); err != nil {
		return err
	}

	return ValidateAIAgentSessionMode(f, log)
}

// ResolveAIAgentProvider resolves the provider of a room: the host's own
// credentials when the room was created with them, otherwise the server
// configuration. The third return value reports which of the two is used.
func ResolveAIAgentProvider(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, parentRoomId string, log *logrus.Entry) (*insights.ProviderAccount, *insights.ServiceConfig, bool, error) {
	if custom := LoadRoomCustomProvider(ctx, store, roomId, parentRoomId, log); custom != nil {
		account, serviceCfg := buildCustomProviderConfig(insightsCfg, custom)
		return account, serviceCfg, true, nil
	}

	if insightsCfg == nil {
		return nil, nil, false, insights.ErrAIAgentProviderMissing
	}
	account, serviceCfg, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAIAgent)

	return account, serviceCfg, false, err
}

// resolveAIAgentSpeechEvalProvider returns the account and service the speech
// examiner runs on: the realtime provider by default, or the configured Azure
// account when speech_eval_provider selects it. A room-provided provider always
// keeps its own account, even when its copied options name the platform Azure.
func resolveAIAgentSpeechEvalProvider(insightsCfg *insights.InsightsConfig, realtime insights.ProviderType, account *insights.ProviderAccount, service *insights.ServiceConfig, custom bool) (insights.ProviderType, *insights.ProviderAccount, *insights.ServiceConfig, error) {
	if custom || service == nil {
		return realtime, account, service, nil
	}

	override := insights.ProviderType(strings.ToLower(strings.TrimSpace(service.GetOptionsString("speech_eval_provider", ""))))
	if override == "" || override == realtime {
		return realtime, account, service, nil
	}
	if override != insights.ProviderAzure {
		return "", nil, nil, fmt.Errorf("unsupported speech_eval_provider %q", override)
	}
	if insightsCfg == nil {
		return "", nil, nil, fmt.Errorf("speech_eval_provider %q needs the insights provider configuration", override)
	}

	accountID := strings.TrimSpace(service.GetOptionsString("speech_eval_account_id", ""))
	selected, err := insightsCfg.GetProviderAccount(insights.ProviderAzure, accountID)
	if err != nil {
		return "", nil, nil, fmt.Errorf("speech evaluation account: %w", err)
	}

	return insights.ProviderAzure, selected, service, nil
}

// aiAgentServiceConfig returns the server-configured ai_agent service, and nil
// when the server runs the AI agent with a room-supplied provider only.
func aiAgentServiceConfig(insightsCfg *insights.InsightsConfig) *insights.ServiceConfig {
	if insightsCfg == nil {
		return nil
	}
	_, serviceCfg, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAIAgent)
	if err != nil {
		return nil
	}

	return serviceCfg
}

// isAllowedAIAgentAvatarProvider reports whether the avatar provider is one the
// server can drive.
func isAllowedAIAgentAvatarProvider(provider insights.ProviderType) bool {
	switch provider {
	case insights.ProviderBeyondPresence, insights.ProviderAnam, insights.ProviderSimli, insights.ProviderTavus,
		insights.ProviderHeyGen, insights.ProviderLiveKitDataStream, insights.ProviderWebSocket:
		return true
	}

	return false
}

// isGenericAIAgentAvatarProvider reports that the host supplies the endpoint of
// the avatar server, so the provider cannot work without one.
func isGenericAIAgentAvatarProvider(provider insights.ProviderType) bool {
	return provider == insights.ProviderLiveKitDataStream || provider == insights.ProviderWebSocket
}

// buildCustomProviderConfig turns the room's stored credentials into the account
// and service configuration the providers consume.
func buildCustomProviderConfig(insightsCfg *insights.InsightsConfig, custom *insightsstore.AIAgentCustomProviderConfig) (*insights.ProviderAccount, *insights.ServiceConfig) {
	provider := insights.ProviderType(strings.ToLower(strings.TrimSpace(custom.Provider)))

	accountOptions := map[string]interface{}{}
	if endpoint := strings.TrimSpace(custom.Endpoint); endpoint != "" {
		accountOptions["endpoint"] = endpoint
	}
	if header := strings.TrimSpace(custom.AuthHeader); header != "" {
		accountOptions["auth_header"] = header
	}

	account := &insights.ProviderAccount{
		ID:          customProviderAccountID(provider),
		Credentials: insights.CredentialsConfig{APIKey: custom.APIKey},
		Options:     accountOptions,
	}
	serviceCfg := &insights.ServiceConfig{
		Provider: provider,
		Options:  customProviderServiceOptions(insightsCfg, provider, custom),
	}

	return account, serviceCfg
}

// customProviderAccountID labels the synthetic account so logs and metrics can
// tell a room-supplied provider from a configured one.
func customProviderAccountID(provider insights.ProviderType) string {
	return "room_custom_provider_" + string(provider)
}

// customProviderServiceOptions builds the model options of a custom provider: the
// host's overrides win over the server's own ai_agent options when it configures
// the same provider, and the provider defaults fill whatever is still missing.
func customProviderServiceOptions(insightsCfg *insights.InsightsConfig, provider insights.ProviderType, custom *insightsstore.AIAgentCustomProviderConfig) map[string]interface{} {
	options := map[string]interface{}{}

	if insightsCfg != nil {
		if _, serviceCfg, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAIAgent); err == nil &&
			serviceCfg != nil && serviceCfg.Provider == provider {
			for key, value := range serviceCfg.Options {
				options[key] = value
			}
		}
	}
	for key, value := range aiAgentCustomProviderModelDefaults(provider) {
		if _, ok := options[key]; !ok {
			options[key] = value
		}
	}

	if model := strings.TrimSpace(custom.RealtimeModel); model != "" {
		options["realtime_model"] = model
		options["model"] = model
		// a host override must also win over a server live model
		delete(options, "live_model")
	}
	if model := strings.TrimSpace(custom.DelegationModel); model != "" {
		options["delegation_model"] = model
	}
	if model := strings.TrimSpace(custom.SummarizeModel); model != "" {
		options["summarize_model"] = model
	}
	if header := strings.TrimSpace(custom.AuthHeader); header != "" {
		options["realtime_auth_header"] = header
	}

	return options
}

// aiAgentCustomProviderModelDefaults returns the models a provider serves when
// neither the server nor the host named one.
func aiAgentCustomProviderModelDefaults(provider insights.ProviderType) map[string]string {
	switch provider {
	case insights.ProviderGoogle:
		return map[string]string{
			"realtime_model":   aiAgentCustomGoogleLiveModel,
			"model":            aiAgentCustomGoogleLiveModel,
			"delegation_model": aiAgentCustomGoogleTextModel,
			"summarize_model":  aiAgentCustomGoogleTextModel,
		}
	case insights.ProviderOpenAI:
		return map[string]string{
			"realtime_model":   AIAgentCustomOpenAILiveModel,
			"model":            AIAgentCustomOpenAILiveModel,
			"delegation_model": AIAgentCustomOpenAITextModel,
			"summarize_model":  AIAgentCustomOpenAITextModel,
		}
	}

	return nil
}
