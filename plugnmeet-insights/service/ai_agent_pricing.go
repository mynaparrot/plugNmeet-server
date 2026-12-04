package insightsservice

import (
	"context"
	"math"
	"strings"
	"sync"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
)

// MarshalAIAgentSessionSummary renders the summary as the artifact's JSON: zero
// values, empty lists and empty maps are emitted, while unset optional fields
// stay omitted.
func MarshalAIAgentSessionSummary(summary *plugnmeet.AIAgentSessionSummary) ([]byte, error) {
	opts := protojson.MarshalOptions{
		UseProtoNames:     true,
		EmitDefaultValues: true,
		Multiline:         true,
		Indent:            "  ",
	}
	return opts.Marshal(summary)
}

// AIAgentSummaryUserInfo returns the learner identity the artifacts carry. The
// identity lives on the summary itself, next to the session it belongs to.
func AIAgentSummaryUserInfo(summary *plugnmeet.AIAgentSessionSummary) *plugnmeet.RoomArtifactUserInfo {
	userInfo := summary.GetUserInfo()
	if userInfo.GetUserId() == "" {
		return nil
	}
	return userInfo
}

// Usage keys of the summary, so every cost is labelled with the role behind it.
const (
	aiAgentUsageKeySession    = "session"
	aiAgentUsageKeyDelegation = "delegation"
	aiAgentUsageKeySummary    = "summary"
	aiAgentUsageKeySpeechEval = "speech_eval"
	aiAgentUsageKeyVision     = "vision"
	// aiAgentUsageKeyCustomProviderPrefix marks a session that ran on the host's
	// own provider and therefore carries no platform cost. The provider name is
	// appended, so billing can tell which provider served the session.
	aiAgentUsageKeyCustomProviderPrefix = "custom_provider_"
	// aiAgentUsageKeyCustomAvatarProviderPrefix does the same for an avatar the
	// room brought its own key for: the duration is recorded, never priced.
	aiAgentUsageKeyCustomAvatarProviderPrefix = "custom_avatar_provider_"
)

// aiAgentUsesCustomProvider reports whether the session ran on the host's own
// provider (BYOK/BYOP).
func aiAgentUsesCustomProvider(telemetry *insightsstore.AIAgentSessionTelemetry) bool {
	return telemetry != nil && strings.TrimSpace(telemetry.CustomProvider) != ""
}

// aiAgentCustomProviderBreakdownKey names the breakdown flag of a BYOK session,
// e.g. custom_provider_google for a session served by the host's own Google
// provider.
func aiAgentCustomProviderBreakdownKey(telemetry *insightsstore.AIAgentSessionTelemetry) string {
	return aiAgentUsageKeyCustomProviderPrefix + strings.ToLower(strings.TrimSpace(telemetry.CustomProvider))
}

// aiAgentUsesCustomAvatar reports whether the room brought its own avatar key,
// so the avatar provider bills the room directly.
func aiAgentUsesCustomAvatar(telemetry *insightsstore.AIAgentSessionTelemetry) bool {
	return telemetry != nil && strings.TrimSpace(telemetry.CustomAvatarProvider) != ""
}

// aiAgentCustomAvatarBreakdownKey names the breakdown flag of a room-provided
// avatar, e.g. custom_avatar_provider_beyond_presence.
func aiAgentCustomAvatarBreakdownKey(telemetry *insightsstore.AIAgentSessionTelemetry) string {
	provider := strings.ToLower(strings.TrimSpace(telemetry.CustomAvatarProvider))
	if provider == "" {
		return ""
	}
	return aiAgentUsageKeyCustomAvatarProviderPrefix + provider
}

// costPointer prices a usage entry, or completely omits the cost fields when the
// session ran on the host's own provider: the optional proto fields then never
// reach the JSON, and the flag in the breakdown is the only cost information.
func costPointer(cost float64, custom bool) *float64 {
	if custom {
		return nil
	}
	return roundAndPointer(cost, 6)
}

// BuildAIAgentSessionUsages separates the session usage, the delegated text
// model usage and the tokens the summary synthesis spent, so each entry is
// priced at its own model rate.
func BuildAIAgentSessionUsages(insightsCfg *insights.InsightsConfig, telemetry *insightsstore.AIAgentSessionTelemetry, summaryPromptTokens, summaryCompletionTokens uint32, summarizeModel string, log *logrus.Entry) map[string]*plugnmeet.RoomArtifactTokenUsage {
	session := newAIAgentSessionTokens(telemetry)
	delegation := newAIAgentDelegationTokens(telemetry)
	audioMillis := session.audioMillis
	// A room that runs on the host's own provider pays that provider directly, so
	// the tokens are recorded but the platform never prices them.
	custom := aiAgentUsesCustomProvider(telemetry)

	realtimeModel := aiAgentRealtimeModel(insightsCfg, log)
	usages := make(map[string]*plugnmeet.RoomArtifactTokenUsage, 5)

	switch {
	case session.input > 0 || session.output > 0:
		// Token-based session (Realtime API, Gemini Live), priced per modality.
		var promptCost, completionCost float64
		if !custom {
			promptCost, completionCost = estimateModalitiesTokenCost(insightsCfg, session.modalities(), log, aiAgentRealtimePricingKey, realtimeModel)
		}

		breakdown := session.breakdown(aiAgentUsageKeySession)
		if audioMillis > 0 {
			breakdown["audio_millis"] = int64(audioMillis)
		}

		usages[aiAgentUsageKeySession] = &plugnmeet.RoomArtifactTokenUsage{
			PromptTokens:                  clampToUint32(session.input),
			CompletionTokens:              clampToUint32(session.output),
			TotalTokens:                   clampToUint32(session.input + session.output),
			Breakdown:                     breakdown,
			PromptTokensEstimatedCost:     costPointer(promptCost, custom),
			CompletionTokensEstimatedCost: costPointer(completionCost, custom),
			TotalTokensEstimatedCost:      costPointer(promptCost+completionCost, custom),
		}

	case audioMillis > 0:
		// Minute-based Live session: the speech model reports its own audio
		// duration and delegates every text turn, so it has no tokens of its own.
		var audioCost float64
		if !custom {
			audioCost = estimateAudioMillisCost(insightsCfg, insights.ServiceTypeAIAgent, audioMillis, log, aiAgentLivePricingKey, aiAgentRealtimePricingKey, realtimeModel)
		}
		usages[aiAgentUsageKeySession] = &plugnmeet.RoomArtifactTokenUsage{
			Breakdown:                map[string]int64{"audio_millis": int64(audioMillis)},
			TotalTokensEstimatedCost: costPointer(audioCost, custom),
		}
	}

	if delegation.input > 0 || delegation.output > 0 {
		// The delegated text model reports the same token detail as the session,
		// so it is normalized and priced exactly the same way.
		delegationModel := aiAgentDelegationModel(insightsCfg, log)
		var promptCost, completionCost float64
		if !custom {
			promptCost, completionCost = estimateModalitiesTokenCost(insightsCfg, delegation.modalities(), log, aiAgentDelegationPricingKey, delegationModel)
		}

		usages[aiAgentUsageKeyDelegation] = &plugnmeet.RoomArtifactTokenUsage{
			PromptTokens:                  clampToUint32(delegation.input),
			CompletionTokens:              clampToUint32(delegation.output),
			TotalTokens:                   clampToUint32(delegation.input + delegation.output),
			Breakdown:                     delegation.breakdown(aiAgentUsageKeyDelegation),
			PromptTokensEstimatedCost:     costPointer(promptCost, custom),
			CompletionTokensEstimatedCost: costPointer(completionCost, custom),
			TotalTokensEstimatedCost:      costPointer(promptCost+completionCost, custom),
		}
	}

	// The background rolling summaries and the end-of-session synthesis are the
	// same role, so they share one entry and one model rate.
	summaryPrompt, summaryCompletion := summaryTokensIncludingRolling(telemetry, summaryPromptTokens, summaryCompletionTokens)
	if summaryPrompt > 0 || summaryCompletion > 0 {
		var promptCost, completionCost float64
		if !custom {
			summaryModel := aiAgentSummaryModel(insightsCfg, summarizeModel, log)
			promptCost = estimateTokensCost(insightsCfg, insights.ServiceTypeAIAgent, summaryPrompt, true, log, aiAgentSummarizePricingKey, summaryModel)
			completionCost = estimateTokensCost(insightsCfg, insights.ServiceTypeAIAgent, summaryCompletion, false, log, aiAgentSummarizePricingKey, summaryModel)
		}

		usages[aiAgentUsageKeySummary] = &plugnmeet.RoomArtifactTokenUsage{
			PromptTokens:     clampToUint32(summaryPrompt),
			CompletionTokens: clampToUint32(summaryCompletion),
			TotalTokens:      clampToUint32(summaryPrompt + summaryCompletion),
			Breakdown: map[string]int64{
				"summary_prompt_tokens":     int64(summaryPrompt),
				"summary_completion_tokens": int64(summaryCompletion),
			},
			PromptTokensEstimatedCost:     costPointer(promptCost, custom),
			CompletionTokensEstimatedCost: costPointer(completionCost, custom),
			TotalTokensEstimatedCost:      costPointer(promptCost+completionCost, custom),
		}
	}

	speechEval := newAIAgentSpeechEvalTokens(telemetry)
	speechEvalAudioMillis := aiAgentSpeechEvalAudioMillis(telemetry)
	if speechEval.input > 0 || speechEval.output > 0 || speechEvalAudioMillis > 0 {
		var promptCost, completionCost, audioCost float64
		if !custom {
			promptCost, completionCost = estimateModalitiesTokenCost(insightsCfg, speechEval.modalities(), log,
				aiAgentSpeechEvalPricingKey, aiAgentSpeechEvalModel(insightsCfg, log))
			audioCost = estimateAudioMillisCost(insightsCfg, insights.ServiceTypeAIAgent, speechEvalAudioMillis, log,
				aiAgentSpeechEvalPricingKey, aiAgentSpeechEvalModel(insightsCfg, log))
		}

		breakdown := speechEval.breakdown(aiAgentUsageKeySpeechEval)
		if speechEvalAudioMillis > 0 {
			breakdown["speech_eval_audio_millis"] = int64(speechEvalAudioMillis)
		}

		usages[aiAgentUsageKeySpeechEval] = &plugnmeet.RoomArtifactTokenUsage{
			PromptTokens:                  clampToUint32(speechEval.input),
			CompletionTokens:              clampToUint32(speechEval.output),
			TotalTokens:                   clampToUint32(speechEval.input + speechEval.output),
			Breakdown:                     breakdown,
			PromptTokensEstimatedCost:     costPointer(promptCost, custom),
			CompletionTokensEstimatedCost: costPointer(completionCost, custom),
			TotalTokensEstimatedCost:      costPointer(promptCost+completionCost+audioCost, custom),
		}
	}

	vision := newAIAgentVisionTokens(telemetry)
	if vision.input > 0 || vision.output > 0 {
		var promptCost, completionCost float64
		if !custom {
			promptCost, completionCost = estimateModalitiesTokenCost(insightsCfg, vision.modalities(), log,
				aiAgentVisionPricingKeys(insightsCfg, summarizeModel, log)...)
		}

		usages[aiAgentUsageKeyVision] = &plugnmeet.RoomArtifactTokenUsage{
			PromptTokens:     clampToUint32(vision.input),
			CompletionTokens: clampToUint32(vision.output),
			TotalTokens:      clampToUint32(vision.input + vision.output),
			Breakdown: map[string]int64{
				"vision_prompt_tokens":     int64(vision.input),
				"vision_completion_tokens": int64(vision.output),
			},
			PromptTokensEstimatedCost:     costPointer(promptCost, custom),
			CompletionTokensEstimatedCost: costPointer(completionCost, custom),
			TotalTokensEstimatedCost:      costPointer(promptCost+completionCost, custom),
		}
	}

	// The realtime avatar is not a token or speech-LLM role: it is billed per
	// minute of generated video and is recorded as its own duration usage (see
	// BuildAIAgentAvatarDurationUsage), so this map stays strictly token-bound.
	return usages
}

// summaryTokensIncludingRolling combines the tokens of the end-of-session
// synthesis with the ones the background rolling summaries spent.
func summaryTokensIncludingRolling(telemetry *insightsstore.AIAgentSessionTelemetry, summaryPromptTokens, summaryCompletionTokens uint32) (prompt, completion uint64) {
	prompt, completion = uint64(summaryPromptTokens), uint64(summaryCompletionTokens)
	if telemetry != nil {
		prompt += telemetry.SummaryInputTokens
		completion += telemetry.SummaryOutputTokens
	}
	return prompt, completion
}

// aiAgentSummaryModel names the model the summary tokens are priced at: the one
// that synthesized the summary, else the configured one, because a session whose
// only summaries were the rolling ones still has to be priced.
func aiAgentSummaryModel(insightsCfg *insights.InsightsConfig, summarizeModel string, log *logrus.Entry) string {
	if model := strings.TrimSpace(summarizeModel); model != "" {
		return model
	}
	if model := aiAgentServiceOption(insightsCfg, aiAgentSummarizePricingKey, log); model != "" {
		return model
	}
	return "default"
}

// Pricing keys of the ai_agent service. Like the options of the same name, every
// role can be priced directly, so operators do not have to repeat the concrete
// model name; a specific model name and the "default" entry are the fallbacks.
const (
	aiAgentLivePricingKey       = "live_model"
	aiAgentRealtimePricingKey   = "realtime_model"
	aiAgentDelegationPricingKey = "delegation_model"
	aiAgentSummarizePricingKey  = "summarize_model"
	// aiAgentSpeechEvalPricingKey prices the pronunciation examiner, a role of its
	// own with its own audio-input rate.
	aiAgentSpeechEvalPricingKey = "speech_eval_model"
	// aiAgentVisionPricingKey prices the image reading; a deployment that priced
	// only the summarize model it falls back to is billed the same way.
	aiAgentVisionPricingKey = "vision_model"
	// aiAgentAvatarPricingKey prices the avatar per minute of generated video.
	aiAgentAvatarPricingKey = "avatar_model"
)

// aiAgentServiceOption returns one ai_agent option, "" when it is not configured.
func aiAgentServiceOption(insightsCfg *insights.InsightsConfig, key string, log *logrus.Entry) string {
	_, service, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAIAgent)
	if err != nil {
		log.WithError(err).Debug("could not get the ai_agent service config for pricing")
		return ""
	}
	return strings.TrimSpace(service.GetOptionsString(key, ""))
}

// aiAgentRealtimeModel returns the model of the session itself: the live model
// when one is configured, else the realtime model, else "default".
func aiAgentRealtimeModel(insightsCfg *insights.InsightsConfig, log *logrus.Entry) string {
	if model := aiAgentServiceOption(insightsCfg, aiAgentLivePricingKey, log); model != "" {
		return model
	}
	if model := aiAgentServiceOption(insightsCfg, aiAgentRealtimePricingKey, log); model != "" {
		return model
	}
	return "default"
}

// aiAgentDelegationModel returns the model of the delegated text backend of a
// live session.
func aiAgentDelegationModel(insightsCfg *insights.InsightsConfig, log *logrus.Entry) string {
	if model := aiAgentServiceOption(insightsCfg, aiAgentDelegationPricingKey, log); model != "" {
		return model
	}
	return "default"
}

// speechEvalProvider returns the provider the examiner is explicitly configured
// to run on, "" when the option is unset so the realtime provider keeps it.
func speechEvalProvider(service *insights.ServiceConfig) insights.ProviderType {
	if service == nil {
		return ""
	}
	return insights.ProviderType(strings.ToLower(strings.TrimSpace(service.GetOptionsString("speech_eval_provider", ""))))
}

// aiAgentSpeechEvalModel names the model the examiner is priced at: the stable
// "azure" key when speech_eval_provider runs the examiner on the platform Azure
// account, else the configured model, else the default audio model of the
// provider, which a deployment prices by its concrete name instead of repeating
// the option. The names mirror the provider defaults of the speech evaluators.
func aiAgentSpeechEvalModel(insightsCfg *insights.InsightsConfig, log *logrus.Entry) string {
	_, service, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAIAgent)
	if err != nil {
		log.WithError(err).Debug("could not get the ai_agent service config for pricing")
		return "default"
	}
	// Azure prices the duration of its own account, so the examiner must not be
	// priced at the realtime model's name, which the session keeps on Google.
	if speechEvalProvider(service) == insights.ProviderAzure {
		return string(insights.ProviderAzure)
	}
	if model := strings.TrimSpace(service.GetOptionsString(aiAgentSpeechEvalPricingKey, "")); model != "" && !strings.EqualFold(model, "none") {
		return model
	}
	switch service.Provider {
	case insights.ProviderGoogle:
		return "gemini-3.8-flash"
	case insights.ProviderOpenAI:
		return "gpt-audio-1.5"
	}
	return "default"
}

// aiAgentVisionPricingKeys prices the image reading: the vision model first, then
// the summary model it falls back to, so a deployment that priced only the
// summarize model is still billed.
func aiAgentVisionPricingKeys(insightsCfg *insights.InsightsConfig, summarizeModel string, log *logrus.Entry) []string {
	return []string{
		aiAgentVisionPricingKey,
		aiAgentServiceOption(insightsCfg, aiAgentVisionPricingKey, log),
		aiAgentSummarizePricingKey,
		aiAgentSummaryModel(insightsCfg, summarizeModel, log),
		"default",
	}
}

// BuildAIAgentUsageMetadata combines the session usage, the delegated model
// usage and the extra tokens the summary synthesis spent into one total, each
// part priced at its own model rate.
func BuildAIAgentUsageMetadata(insightsCfg *insights.InsightsConfig, telemetry *insightsstore.AIAgentSessionTelemetry, summaryPromptTokens, summaryCompletionTokens uint32, summarizeModel string, fileArtifactId *string, log *logrus.Entry) *plugnmeet.RoomArtifactMetadata {
	session := newAIAgentSessionTokens(telemetry)
	delegation := newAIAgentDelegationTokens(telemetry)
	audioMillis := session.audioMillis
	// The host's own provider bills the room directly, so no platform cost is
	// recorded; the usage stays complete otherwise.
	custom := aiAgentUsesCustomProvider(telemetry)

	realtimeModel := aiAgentRealtimeModel(insightsCfg, log)
	delegationModel := aiAgentDelegationModel(insightsCfg, log)

	// The rolling summaries of the session count towards the same summary role as
	// the end-of-session synthesis.
	summaryPrompt, summaryCompletion := summaryTokensIncludingRolling(telemetry, summaryPromptTokens, summaryCompletionTokens)
	speechEval := newAIAgentSpeechEvalTokens(telemetry)
	speechEvalAudioMillis := aiAgentSpeechEvalAudioMillis(telemetry)
	vision := newAIAgentVisionTokens(telemetry)
	totalPrompt := session.input + delegation.input + summaryPrompt + speechEval.input + vision.input
	totalCompletion := session.output + delegation.output + summaryCompletion + speechEval.output + vision.output

	var promptCost, completionCost, totalCost float64
	if !custom {
		summaryModel := aiAgentSummaryModel(insightsCfg, summarizeModel, log)
		sessionPromptCost, sessionCompletionCost := estimateModalitiesTokenCost(insightsCfg, session.modalities(), log, aiAgentRealtimePricingKey, realtimeModel)
		delegationPromptCost, delegationCompletionCost := estimateModalitiesTokenCost(insightsCfg, delegation.modalities(), log, aiAgentDelegationPricingKey, delegationModel)
		speechEvalPromptCost, speechEvalCompletionCost := estimateModalitiesTokenCost(insightsCfg, speechEval.modalities(), log,
			aiAgentSpeechEvalPricingKey, aiAgentSpeechEvalModel(insightsCfg, log))
		visionPromptCost, visionCompletionCost := estimateModalitiesTokenCost(insightsCfg, vision.modalities(), log,
			aiAgentVisionPricingKeys(insightsCfg, summarizeModel, log)...)
		promptCost = sessionPromptCost + delegationPromptCost + speechEvalPromptCost + visionPromptCost +
			estimateTokensCost(insightsCfg, insights.ServiceTypeAIAgent, summaryPrompt, true, log, aiAgentSummarizePricingKey, summaryModel)
		completionCost = sessionCompletionCost + delegationCompletionCost + speechEvalCompletionCost + visionCompletionCost +
			estimateTokensCost(insightsCfg, insights.ServiceTypeAIAgent, summaryCompletion, false, log, aiAgentSummarizePricingKey, summaryModel)

		var audioCost, speechEvalAudioCost float64
		if session.input == 0 && session.output == 0 && audioMillis > 0 {
			audioCost = estimateAudioMillisCost(insightsCfg, insights.ServiceTypeAIAgent, audioMillis, log, aiAgentLivePricingKey, aiAgentRealtimePricingKey, realtimeModel)
		}
		if speechEvalAudioMillis > 0 {
			speechEvalAudioCost = estimateAudioMillisCost(insightsCfg, insights.ServiceTypeAIAgent, speechEvalAudioMillis, log,
				aiAgentSpeechEvalPricingKey, aiAgentSpeechEvalModel(insightsCfg, log))
		}
		totalCost = promptCost + completionCost + audioCost + speechEvalAudioCost
	}

	// Only the token roles and the duration of a duration-priced examiner reach
	// this breakdown: the avatar is a per-minute usage of its own (see
	// BuildAIAgentAvatarDurationUsage), so it is never mixed into this total.
	breakdown := make(map[string]int64, 32)
	for key, value := range session.breakdown(aiAgentUsageKeySession) {
		breakdown[key] = value
	}
	for key, value := range delegation.breakdown(aiAgentUsageKeyDelegation) {
		breakdown[key] = value
	}
	for key, value := range speechEval.breakdown(aiAgentUsageKeySpeechEval) {
		breakdown[key] = value
	}
	if speechEvalAudioMillis > 0 {
		breakdown["speech_eval_audio_millis"] = int64(speechEvalAudioMillis)
	}
	for key, value := range map[string]uint64{
		"vision_prompt_tokens":     vision.input,
		"vision_completion_tokens": vision.output,
	} {
		if value > 0 {
			breakdown[key] = int64(value)
		}
	}
	for key, value := range map[string]uint64{
		"audio_millis":              audioMillis,
		"summary_prompt_tokens":     summaryPrompt,
		"summary_completion_tokens": summaryCompletion,
	} {
		if value > 0 {
			breakdown[key] = int64(value)
		}
	}
	if custom {
		// The breakdown is the only free-form usage surface, so downstream
		// webhooks and billing read the flag here: this session has no platform
		// token cost, and the key names the provider that served it.
		breakdown[aiAgentCustomProviderBreakdownKey(telemetry)] = 1
	}
	return &plugnmeet.RoomArtifactMetadata{
		UsageDetails: &plugnmeet.RoomArtifactMetadata_TokenUsage{
			TokenUsage: &plugnmeet.RoomArtifactTokenUsage{
				PromptTokens:                  clampToUint32(totalPrompt),
				CompletionTokens:              clampToUint32(totalCompletion),
				TotalTokens:                   clampToUint32(totalPrompt + totalCompletion),
				Breakdown:                     breakdown,
				PromptTokensEstimatedCost:     costPointer(promptCost, custom),
				CompletionTokensEstimatedCost: costPointer(completionCost, custom),
				// A host-provided LLM hides the platform token cost entirely.
				TotalTokensEstimatedCost: costPointer(totalCost, custom),
			},
		},
		ReferenceArtifactId: fileArtifactId,
	}
}

// BuildAIAgentAvatarDurationUsage prices the realtime video avatar of the
// session. The avatar is billed per minute of generated video, so it is a
// duration usage of its own rather than a token role. A room that brought its
// own avatar key pays the provider directly, so only its duration is recorded.
func BuildAIAgentAvatarDurationUsage(insightsCfg *insights.InsightsConfig, telemetry *insightsstore.AIAgentSessionTelemetry, log *logrus.Entry) *plugnmeet.RoomArtifactDurationUsage {
	if telemetry == nil || telemetry.AvatarMillis == 0 {
		return nil
	}

	// The exact duration stays in the breakdown; the seconds are rounded down so
	// that anything below one second is still reported as a started second.
	durationSec := clampToUint32(telemetry.AvatarMillis / 1000)
	if durationSec == 0 {
		durationSec = 1
	}

	breakdown := map[string]int64{"avatar_millis": int64(telemetry.AvatarMillis)}
	customAvatar := aiAgentUsesCustomAvatar(telemetry)

	var avatarCost float64
	if customAvatar {
		// The avatar ran on the room's own key, so only its duration counts.
		breakdown[aiAgentCustomAvatarBreakdownKey(telemetry)] = 1
	} else {
		// Only the first configured key is used, so a concrete provider name goes
		// first: it overrides the generic role key when the operator priced the
		// providers apart, while the role key still prices everything else.
		pricingKeys := make([]string, 0, 2)
		if provider := strings.ToLower(strings.TrimSpace(telemetry.AvatarProvider)); provider != "" {
			pricingKeys = append(pricingKeys, provider)
		}
		pricingKeys = append(pricingKeys, aiAgentAvatarPricingKey)
		avatarCost = estimateAudioMillisCost(insightsCfg, insights.ServiceTypeAIAgent, telemetry.AvatarMillis, log, pricingKeys...)
	}

	return &plugnmeet.RoomArtifactDurationUsage{
		DurationSec:              durationSec,
		Breakdown:                breakdown,
		DurationSecEstimatedCost: costPointer(avatarCost, customAvatar),
	}
}

// BuildAIAgentAvatarUsageMetadata wraps the avatar duration usage into the
// metadata of its own artifact, nil when the session had no avatar.
func BuildAIAgentAvatarUsageMetadata(insightsCfg *insights.InsightsConfig, telemetry *insightsstore.AIAgentSessionTelemetry, fileArtifactId *string, log *logrus.Entry) *plugnmeet.RoomArtifactMetadata {
	durationUsage := BuildAIAgentAvatarDurationUsage(insightsCfg, telemetry, log)
	if durationUsage == nil {
		return nil
	}
	return &plugnmeet.RoomArtifactMetadata{
		UsageDetails: &plugnmeet.RoomArtifactMetadata_DurationUsage{
			DurationUsage: durationUsage,
		},
		ReferenceArtifactId: fileArtifactId,
	}
}

// EstimateAIAgentLiveCost prices a running session exactly like its summary
// artifact will, so the live cost matches the billed cost. summaryModel and the
// end-of-session summary tokens are left out on purpose: they do not exist yet.
func EstimateAIAgentLiveCost(insightsCfg *insights.InsightsConfig, telemetry *insightsstore.AIAgentSessionTelemetry, log *logrus.Entry) (tokenCost, avatarCost float64) {
	if telemetry == nil {
		return 0, 0
	}
	if metadata := BuildAIAgentUsageMetadata(insightsCfg, telemetry, 0, 0, "", nil, log); metadata != nil {
		tokenCost = metadata.GetTokenUsage().GetTotalTokensEstimatedCost()
	}
	if usage := BuildAIAgentAvatarDurationUsage(insightsCfg, telemetry, log); usage != nil {
		avatarCost = usage.GetDurationSecEstimatedCost()
	}
	return tokenCost, avatarCost
}

// knowledgeTelemetryMu serializes the read-modify-write of the room telemetry,
// because the OCR pages of a knowledge prefetch run concurrently.
var knowledgeTelemetryMu sync.Mutex

// RecordAIAgentKnowledgeTokens books the tokens the knowledge digest calls of a
// room spent before any session existed, and refreshes its live cost. A room that
// brought its own provider records the tokens without a platform cost.
func RecordAIAgentKnowledgeTokens(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, customProvider, summarizeModel string, promptTokens, completionTokens uint32, log *logrus.Entry) {
	recordAIAgentPrefetchTokens(ctx, insightsCfg, store, roomId, customProvider, summarizeModel, promptTokens, completionTokens, log,
		func(t *insightsstore.AIAgentSessionTelemetry, prompt, completion uint64) {
			t.SummaryInputTokens += prompt
			t.SummaryOutputTokens += completion
		})
}

// RecordAIAgentVisionTokens books the tokens the knowledge image reading of a
// room spent before any session existed, priced apart from its text digest.
func RecordAIAgentVisionTokens(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, customProvider, summarizeModel string, promptTokens, completionTokens uint32, log *logrus.Entry) {
	recordAIAgentPrefetchTokens(ctx, insightsCfg, store, roomId, customProvider, summarizeModel, promptTokens, completionTokens, log,
		func(t *insightsstore.AIAgentSessionTelemetry, prompt, completion uint64) {
			t.VisionInputTokens += prompt
			t.VisionOutputTokens += completion
		})
}

// recordAIAgentPrefetchTokens adds the tokens of one prefetch role to the room
// telemetry and refreshes its live cost.
func recordAIAgentPrefetchTokens(ctx context.Context, insightsCfg *insights.InsightsConfig, store *insightsstore.Store, roomId, customProvider, summarizeModel string, promptTokens, completionTokens uint32, log *logrus.Entry, book func(*insightsstore.AIAgentSessionTelemetry, uint64, uint64)) {
	if store == nil || roomId == "" || (promptTokens == 0 && completionTokens == 0) {
		return
	}
	if log == nil {
		log = logrus.NewEntry(logrus.StandardLogger())
	}

	knowledgeTelemetryMu.Lock()
	defer knowledgeTelemetryMu.Unlock()

	telemetry, err := store.GetAIAgentSessionTelemetry(ctx, roomId)
	if err != nil {
		log.WithError(err).Debug("could not read the ai agent telemetry for the knowledge tokens")
	}
	if telemetry == nil {
		telemetry = &insightsstore.AIAgentSessionTelemetry{CustomProvider: customProvider}
	}
	book(telemetry, uint64(promptTokens), uint64(completionTokens))

	// Every role is priced at its own rate, exactly like the usage artifact will
	// price these tokens later. Without a config there is no pricing to read, so
	// only the tokens are booked.
	if insightsCfg != nil {
		if metadata := BuildAIAgentUsageMetadata(insightsCfg, telemetry, 0, 0, summarizeModel, nil, log); metadata != nil {
			telemetry.EstimatedTokenCost = metadata.GetTokenUsage().GetTotalTokensEstimatedCost()
		}
		if usage := BuildAIAgentAvatarDurationUsage(insightsCfg, telemetry, log); usage != nil {
			telemetry.EstimatedAvatarCost = usage.GetDurationSecEstimatedCost()
		}
	}
	telemetry.EstimatedTotalCost = telemetry.EstimatedTokenCost + telemetry.EstimatedAvatarCost

	if err := store.SaveAIAgentSessionTelemetry(ctx, roomId, *telemetry); err != nil {
		log.WithError(err).Debug("could not save the knowledge token usage")
	}
}

// estimateTokensCost returns the estimated price of tokens at the rate of the
// first pricing key that is configured for the service, 0 when no pricing
// block matches.
func estimateTokensCost(insightsCfg *insights.InsightsConfig, serviceType insights.ServiceType, tokens uint64, prompt bool, log *logrus.Entry, pricingKeys ...string) float64 {
	if tokens == 0 {
		return 0
	}
	pricing, err := insightsCfg.GetServiceModelPricing(serviceType, pricingKeys...)
	if err != nil {
		log.WithError(err).Warnf("could not calculate the cost for %s with pricing keys %v", serviceType, pricingKeys)
		return 0
	}
	if prompt {
		return (float64(tokens) / 1000000) * pricing.InputPricePerMillionTokens
	}
	return (float64(tokens) / 1000000) * pricing.OutputPricePerMillionTokens
}

// aiAgentTokenCounts is the token accounting of one role: the session itself or
// the delegated text model. Both are normalized and priced the same way.
type aiAgentTokenCounts struct {
	input, output, cachedInput, cacheWriteInput uint64
	// Only the media modalities are carried: a token the provider left
	// unattributed is text, which the totals already count.
	audioInput, imageInput      uint64
	audioOutput, thinkingOutput uint64
	// The cached and the cache-write subset of every modality, as reported.
	cachedTextInput, cachedAudioInput, cachedImageInput             uint64
	cacheWriteTextInput, cacheWriteAudioInput, cacheWriteImageInput uint64
}

// clamped keeps the cached part within the input it belongs to.
func (s aiAgentTokenCounts) clamped() aiAgentTokenCounts {
	if s.cachedInput > s.input {
		s.cachedInput = s.input
	}
	return s
}

// aiAgentSessionTokens is one telemetry snapshot: the session tokens plus the
// audio duration the live model reports.
type aiAgentSessionTokens struct {
	aiAgentTokenCounts
	audioMillis uint64
}

func newAIAgentSessionTokens(telemetry *insightsstore.AIAgentSessionTelemetry) aiAgentSessionTokens {
	if telemetry == nil {
		return aiAgentSessionTokens{}
	}
	return aiAgentSessionTokens{
		aiAgentTokenCounts: aiAgentTokenCounts{
			input: telemetry.InputTokens, output: telemetry.OutputTokens,
			cachedInput: telemetry.CachedInputTokens, cacheWriteInput: telemetry.CacheWriteInputTokens,
			audioInput: telemetry.AudioInputTokens, imageInput: telemetry.ImageInputTokens,
			cachedTextInput: telemetry.CachedTextInputTokens, cachedAudioInput: telemetry.CachedAudioInputTokens, cachedImageInput: telemetry.CachedImageInputTokens,
			cacheWriteTextInput: telemetry.CacheWriteTextInputTokens, cacheWriteAudioInput: telemetry.CacheWriteAudioInputTokens, cacheWriteImageInput: telemetry.CacheWriteImageInputTokens,
			audioOutput: telemetry.AudioOutputTokens, thinkingOutput: telemetry.ThinkingOutputTokens,
		}.clamped(),
		audioMillis: telemetry.AudioMillis,
	}
}

// aiAgentSpeechEvalAudioMillis reads the audio duration of a duration-priced
// pronunciation examiner.
func aiAgentSpeechEvalAudioMillis(telemetry *insightsstore.AIAgentSessionTelemetry) uint64 {
	if telemetry == nil {
		return 0
	}
	return telemetry.SpeechEvalAudioMillis
}

// newAIAgentSpeechEvalTokens reads the tokens of the pronunciation examiner,
// which is priced apart from every other role.
func newAIAgentSpeechEvalTokens(telemetry *insightsstore.AIAgentSessionTelemetry) aiAgentTokenCounts {
	if telemetry == nil {
		return aiAgentTokenCounts{}
	}
	return aiAgentTokenCounts{
		input: telemetry.SpeechEvalInputTokens, output: telemetry.SpeechEvalOutputTokens,
		cachedInput: telemetry.SpeechEvalCachedInputTokens, cacheWriteInput: telemetry.SpeechEvalCacheWriteInputTokens,
		audioInput: telemetry.SpeechEvalAudioInputTokens, cachedAudioInput: telemetry.SpeechEvalCachedAudioInputTokens,
		thinkingOutput: telemetry.SpeechEvalThinkingOutputTokens,
	}.clamped()
}

// newAIAgentVisionTokens reads the tokens of the image reading, which is priced
// apart from the text digest of the same knowledge prefetch.
func newAIAgentVisionTokens(telemetry *insightsstore.AIAgentSessionTelemetry) aiAgentTokenCounts {
	if telemetry == nil {
		return aiAgentTokenCounts{}
	}
	return aiAgentTokenCounts{input: telemetry.VisionInputTokens, output: telemetry.VisionOutputTokens}.clamped()
}

// newAIAgentDelegationTokens reads the tokens of the delegated text model, which
// is priced apart from the session model but accounted the same way.
func newAIAgentDelegationTokens(telemetry *insightsstore.AIAgentSessionTelemetry) aiAgentTokenCounts {
	if telemetry == nil {
		return aiAgentTokenCounts{}
	}
	return aiAgentTokenCounts{
		input: telemetry.DelegationInputTokens, output: telemetry.DelegationOutputTokens,
		cachedInput: telemetry.DelegationCachedInputTokens, cacheWriteInput: telemetry.DelegationCacheWriteInputTokens,
		audioInput: telemetry.DelegationAudioInputTokens, imageInput: telemetry.DelegationImageInputTokens,
		cachedTextInput: telemetry.DelegationCachedTextInputTokens, cachedAudioInput: telemetry.DelegationCachedAudioInputTokens, cachedImageInput: telemetry.DelegationCachedImageInputTokens,
		cacheWriteTextInput: telemetry.DelegationCacheWriteTextInputTokens, cacheWriteAudioInput: telemetry.DelegationCacheWriteAudioInputTokens, cacheWriteImageInput: telemetry.DelegationCacheWriteImageInputTokens,
		audioOutput: telemetry.DelegationAudioOutputTokens, thinkingOutput: telemetry.DelegationThinkingOutputTokens,
	}.clamped()
}

// aiAgentModalities is the token count of every billed modality, with the cached
// and the cache-write subset of each. Both subsets are part of the totals, never
// extra, so every token is billed exactly once.
type aiAgentModalities struct {
	text, textCached, textCacheWrite    uint64
	audio, audioCached, audioCacheWrite uint64
	image, imageCached, imageCacheWrite uint64
	textOutput, audioOutput             uint64
	thinkingOutput                      uint64
}

// modalities folds the reported detail into the totals: a token the provider did
// not attribute to a modality is text, so every token is billed exactly once.
func (s aiAgentTokenCounts) modalities() aiAgentModalities {
	var m aiAgentModalities
	m.audio = min(s.audioInput, s.input)
	m.image = min(s.imageInput, s.input-m.audio)
	m.text = s.input - m.audio - m.image

	// The details can be the only cached count a provider reports, so the larger
	// of the two is used; the subtractions cannot wrap because the cached audio
	// and image counts are clamped to their own modalities below and the total
	// covers both.
	cached := max(s.cachedInput, s.cachedTextInput+s.cachedAudioInput+s.cachedImageInput)
	m.audioCached = min(s.cachedAudioInput, m.audio)
	m.imageCached = min(s.cachedImageInput, m.image)
	m.textCached = min(cached-m.audioCached-m.imageCached, m.text)

	// A cache write is billed apart from both the cached and the uncached input,
	// so it is clamped to what is left of its modality, on the same reasoning.
	cacheWrite := max(s.cacheWriteInput, s.cacheWriteTextInput+s.cacheWriteAudioInput+s.cacheWriteImageInput)
	m.audioCacheWrite = min(s.cacheWriteAudioInput, m.audio-m.audioCached)
	m.imageCacheWrite = min(s.cacheWriteImageInput, m.image-m.imageCached)
	m.textCacheWrite = min(cacheWrite-m.audioCacheWrite-m.imageCacheWrite, m.text-m.textCached)

	m.audioOutput = min(s.audioOutput, s.output)
	m.textOutput = s.output - m.audioOutput
	m.thinkingOutput = min(s.thinkingOutput, m.textOutput)
	return m
}

// breakdown reports the totals and the modality split of one role under the
// given prefix ("session" or "delegation"), omitting everything that is zero so
// a text-only usage carries no audio or image keys.
func (s aiAgentTokenCounts) breakdown(prefix string) map[string]int64 {
	m := s.modalities()
	breakdown := make(map[string]int64, 16)
	for key, value := range map[string]uint64{
		prefix + "_prompt_tokens":                   s.input,
		prefix + "_completion_tokens":               s.output,
		prefix + "_cached_prompt_tokens":            s.cachedInput,
		prefix + "_cache_write_prompt_tokens":       s.cacheWriteInput,
		prefix + "_text_prompt_tokens":              m.text,
		prefix + "_audio_prompt_tokens":             m.audio,
		prefix + "_image_prompt_tokens":             m.image,
		prefix + "_cached_text_prompt_tokens":       m.textCached,
		prefix + "_cached_audio_prompt_tokens":      m.audioCached,
		prefix + "_cached_image_prompt_tokens":      m.imageCached,
		prefix + "_cache_write_text_prompt_tokens":  m.textCacheWrite,
		prefix + "_cache_write_audio_prompt_tokens": m.audioCacheWrite,
		prefix + "_cache_write_image_prompt_tokens": m.imageCacheWrite,
		prefix + "_text_completion_tokens":          m.textOutput,
		prefix + "_audio_completion_tokens":         m.audioOutput,
		prefix + "_thinking_completion_tokens":      m.thinkingOutput,
	} {
		if value > 0 {
			breakdown[key] = int64(value)
		}
	}
	return breakdown
}

// aiAgentRates is one pricing block resolved into the rate of every modality.
type aiAgentRates struct {
	textInput, textCachedInput, textCacheWriteInput    float64
	audioInput, audioCachedInput, audioCacheWriteInput float64
	imageInput, imageCachedInput, imageCacheWriteInput float64
	textOutput, audioOutput                            float64
}

// resolveAIAgentRates resolves the rates of one pricing block. A modality without
// a rate of its own is billed as text, and a cached rate is applied only when it
// is configured: a missing cached rate never implies a discount.
func resolveAIAgentRates(pricing *insights.ModelPricing) (aiAgentRates, bool) {
	if pricing == nil {
		return aiAgentRates{}, false
	}
	r := aiAgentRates{
		textInput:   pricing.InputPricePerMillionTokens,
		textOutput:  pricing.OutputPricePerMillionTokens,
		audioInput:  pricing.AudioInputPricePerMillionTokens,
		imageInput:  pricing.ImageInputPricePerMillionTokens,
		audioOutput: pricing.AudioOutputPricePerMillionTokens,
	}
	r.textCachedInput = pricing.CachedInputPricePerMillionTokens
	if r.textCachedInput <= 0 {
		r.textCachedInput = r.textInput
	}
	r.textCacheWriteInput = pricing.CacheWriteInputPricePerMillionTokens
	if r.textCacheWriteInput <= 0 {
		r.textCacheWriteInput = r.textInput
	}
	if r.audioInput <= 0 {
		r.audioInput = r.textInput
	}
	if r.imageInput <= 0 {
		r.imageInput = r.textInput
	}
	if r.audioOutput <= 0 {
		r.audioOutput = r.textOutput
	}

	// A modality with a rate of its own is discounted only by its own cached
	// rate; otherwise its cached tokens pay the uncached modality rate.
	switch {
	case pricing.AudioCachedInputPricePerMillionTokens > 0:
		r.audioCachedInput = pricing.AudioCachedInputPricePerMillionTokens
	case pricing.AudioInputPricePerMillionTokens > 0:
		r.audioCachedInput = r.audioInput
	default:
		r.audioCachedInput = r.textCachedInput
	}
	switch {
	case pricing.ImageCachedInputPricePerMillionTokens > 0:
		r.imageCachedInput = pricing.ImageCachedInputPricePerMillionTokens
	case pricing.ImageInputPricePerMillionTokens > 0:
		r.imageCachedInput = r.imageInput
	default:
		r.imageCachedInput = r.textCachedInput
	}

	// A cache write follows the same rule: its own rate, else the uncached rate
	// of its modality, else the text cache write rate.
	switch {
	case pricing.AudioCacheWriteInputPricePerMillionTokens > 0:
		r.audioCacheWriteInput = pricing.AudioCacheWriteInputPricePerMillionTokens
	case pricing.AudioInputPricePerMillionTokens > 0:
		r.audioCacheWriteInput = r.audioInput
	default:
		r.audioCacheWriteInput = r.textCacheWriteInput
	}
	switch {
	case pricing.ImageCacheWriteInputPricePerMillionTokens > 0:
		r.imageCacheWriteInput = pricing.ImageCacheWriteInputPricePerMillionTokens
	case pricing.ImageInputPricePerMillionTokens > 0:
		r.imageCacheWriteInput = r.imageInput
	default:
		r.imageCacheWriteInput = r.textCacheWriteInput
	}

	hasRate := r.textInput > 0 || r.textCachedInput > 0 || r.textOutput > 0 ||
		r.audioInput > 0 || r.imageInput > 0 || r.audioOutput > 0 || r.textCacheWriteInput > 0
	return r, hasRate
}

// cost returns the price of the prompt and of the completion tokens.
func (r aiAgentRates) cost(m aiAgentModalities) (prompt, completion float64) {
	prompt = (float64(m.text-m.textCached-m.textCacheWrite)*r.textInput +
		float64(m.textCached)*r.textCachedInput + float64(m.textCacheWrite)*r.textCacheWriteInput +
		float64(m.audio-m.audioCached-m.audioCacheWrite)*r.audioInput +
		float64(m.audioCached)*r.audioCachedInput + float64(m.audioCacheWrite)*r.audioCacheWriteInput +
		float64(m.image-m.imageCached-m.imageCacheWrite)*r.imageInput +
		float64(m.imageCached)*r.imageCachedInput + float64(m.imageCacheWrite)*r.imageCacheWriteInput) / 1000000
	completion = (float64(m.textOutput)*r.textOutput + float64(m.audioOutput)*r.audioOutput) / 1000000
	return prompt, completion
}

// estimateModalitiesTokenCost prices the tokens of one role per modality, 0 when
// no pricing block matches.
func estimateModalitiesTokenCost(insightsCfg *insights.InsightsConfig, modalities aiAgentModalities, log *logrus.Entry, pricingKeys ...string) (prompt, completion float64) {
	if modalities.text == 0 && modalities.audio == 0 && modalities.image == 0 &&
		modalities.textOutput == 0 && modalities.audioOutput == 0 {
		return 0, 0
	}
	pricing, err := insightsCfg.GetServiceModelPricing(insights.ServiceTypeAIAgent, pricingKeys...)
	if err != nil {
		log.WithError(err).Warnf("could not calculate the cost for %s with pricing keys %v", insights.ServiceTypeAIAgent, pricingKeys)
		return 0, 0
	}
	rates, ok := resolveAIAgentRates(pricing)
	if !ok {
		return 0, 0
	}
	return rates.cost(modalities)
}

// estimateAudioMillisCost returns the estimated price of an audio duration at
// the per-minute rate of the first pricing key that is configured for the
// service, falling back to its hourly rate.
func estimateAudioMillisCost(insightsCfg *insights.InsightsConfig, serviceType insights.ServiceType, audioMillis uint64, log *logrus.Entry, pricingKeys ...string) float64 {
	if audioMillis == 0 {
		return 0
	}
	pricing, err := insightsCfg.GetServiceModelPricing(serviceType, pricingKeys...)
	if err != nil {
		log.WithError(err).Warnf("could not calculate the audio cost for %s with pricing keys %v", serviceType, pricingKeys)
		return 0
	}
	if pricing.PricePerMinute > 0 {
		return (float64(audioMillis) / 60000.0) * pricing.PricePerMinute
	}
	if pricing.PricePerHour > 0 {
		return (float64(audioMillis) / 3600000.0) * pricing.PricePerHour
	}
	return 0
}

// roundAndPointer rounds a cost to the given precision so the artifact JSON
// carries readable prices instead of float noise.
func roundAndPointer(val float64, precision int) *float64 {
	multiplier := math.Pow10(precision)
	return new(math.Round(val*multiplier) / multiplier)
}

// clampToUint32 keeps a token or duration count within the proto field range.
func clampToUint32(v uint64) uint32 {
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}
