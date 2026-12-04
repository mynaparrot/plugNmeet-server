package insightsservice

import (
	"math"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
)

// newPricedInsightsConfig builds an insights config whose ai_agent service prices
// the realtime and the summarize role, the way config_sample.yaml does.
func newPricedInsightsConfig() *insights.InsightsConfig {
	return &insights.InsightsConfig{
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderOpenAI: {{ID: "account-1"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderOpenAI,
				ID:       "account-1",
				Options:  map[string]interface{}{"realtime_model": "realtime-model"},
				Pricing: map[string]insights.ModelPricing{
					"realtime_model":  {InputPricePerMillionTokens: 2, OutputPricePerMillionTokens: 4},
					"summarize_model": {InputPricePerMillionTokens: 1, OutputPricePerMillionTokens: 3},
				},
			},
		},
	}
}

// newLiveInsightsConfig prices a live session per minute and its delegated text
// model and summary per token, the way an OpenAI Live config does.
func newLiveInsightsConfig() *insights.InsightsConfig {
	return &insights.InsightsConfig{
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderOpenAI: {{ID: "account-1"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderOpenAI,
				ID:       "account-1",
				Options: map[string]interface{}{
					"live_model":       "gpt-live-1",
					"delegation_model": "gpt-5.4-mini",
				},
				Pricing: map[string]insights.ModelPricing{
					"live_model":       {PricePerMinute: 1.5},
					"delegation_model": {InputPricePerMillionTokens: 0.25, OutputPricePerMillionTokens: 2},
					"summarize_model":  {InputPricePerMillionTokens: 1, OutputPricePerMillionTokens: 3},
				},
			},
		},
	}
}

func floatEquals(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

func TestBuildAIAgentSessionUsages(t *testing.T) {
	log := testLogger()

	t.Run("session and summary usage stay separate", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 1000, OutputTokens: 500, AudioMillis: 65000}

		usages := BuildAIAgentSessionUsages(cfg, telemetry, 200, 100, "summary-model", log)
		if len(usages) != 2 {
			t.Fatalf("usages = %d, want one session entry and one summary entry", len(usages))
		}
		if _, ok := usages[aiAgentUsageKeyDelegation]; ok {
			t.Error("no delegation tokens were reported, the delegation entry must be omitted")
		}

		session := usages[aiAgentUsageKeySession]
		if session == nil {
			t.Fatalf("the session entry is missing: %v", usages)
		}
		if session.GetPromptTokens() != 1000 || session.GetCompletionTokens() != 500 || session.GetTotalTokens() != 1500 {
			t.Errorf("session tokens = (%d, %d, %d), want (1000, 500, 1500)",
				session.GetPromptTokens(), session.GetCompletionTokens(), session.GetTotalTokens())
		}
		if got := session.GetBreakdown()["session_prompt_tokens"]; got != 1000 {
			t.Errorf("session_prompt_tokens = %d, want 1000", got)
		}
		if got := session.GetBreakdown()["session_completion_tokens"]; got != 500 {
			t.Errorf("session_completion_tokens = %d, want 500", got)
		}
		if got := session.GetBreakdown()["audio_millis"]; got != 65000 {
			t.Errorf("audio_millis = %d, want 65000", got)
		}
		// 1000/1M*2 and 500/1M*4 at the realtime model rate
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 0.002) {
			t.Errorf("session prompt cost = %v, want 0.002", session.GetPromptTokensEstimatedCost())
		}
		if !floatEquals(session.GetCompletionTokensEstimatedCost(), 0.002) {
			t.Errorf("session completion cost = %v, want 0.002", session.GetCompletionTokensEstimatedCost())
		}
		if !floatEquals(session.GetTotalTokensEstimatedCost(), 0.004) {
			t.Errorf("session total cost = %v, want 0.004", session.GetTotalTokensEstimatedCost())
		}

		summary := usages[aiAgentUsageKeySummary]
		if summary == nil {
			t.Fatalf("the summary entry is missing: %v", usages)
		}
		if summary.GetPromptTokens() != 200 || summary.GetCompletionTokens() != 100 || summary.GetTotalTokens() != 300 {
			t.Errorf("summary tokens = (%d, %d, %d), want (200, 100, 300)",
				summary.GetPromptTokens(), summary.GetCompletionTokens(), summary.GetTotalTokens())
		}
		if got := summary.GetBreakdown()["summary_prompt_tokens"]; got != 200 {
			t.Errorf("summary_prompt_tokens = %d, want 200", got)
		}
		if got := summary.GetBreakdown()["summary_completion_tokens"]; got != 100 {
			t.Errorf("summary_completion_tokens = %d, want 100", got)
		}
		if _, ok := summary.GetBreakdown()["audio_millis"]; ok {
			t.Error("the summary entry must not report the realtime audio duration")
		}
		// 200/1M*1 and 100/1M*3 at the summarize model rate
		if !floatEquals(summary.GetPromptTokensEstimatedCost(), 0.0002) {
			t.Errorf("summary prompt cost = %v, want 0.0002", summary.GetPromptTokensEstimatedCost())
		}
		if !floatEquals(summary.GetCompletionTokensEstimatedCost(), 0.0003) {
			t.Errorf("summary completion cost = %v, want 0.0003", summary.GetCompletionTokensEstimatedCost())
		}
		if !floatEquals(summary.GetTotalTokensEstimatedCost(), 0.0005) {
			t.Errorf("summary total cost = %v, want 0.0005", summary.GetTotalTokensEstimatedCost())
		}
	})

	t.Run("session usage only", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 10, OutputTokens: 5}

		usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
		if len(usages) != 1 {
			t.Fatalf("usages = %d, want only the session entry", len(usages))
		}
		session := usages[aiAgentUsageKeySession]
		if session == nil {
			t.Fatalf("the session entry is missing: %v", usages)
		}
		if _, ok := session.GetBreakdown()["audio_millis"]; ok {
			t.Error("audio_millis must be omitted when no audio was reported")
		}
	})

	t.Run("summary usage only", func(t *testing.T) {
		cfg := newPricedInsightsConfig()

		usages := BuildAIAgentSessionUsages(cfg, &insightsstore.AIAgentSessionTelemetry{}, 30, 0, "", log)
		if len(usages) != 1 {
			t.Fatalf("usages = %d, want only the summary entry", len(usages))
		}
		summary := usages[aiAgentUsageKeySummary]
		if summary == nil {
			t.Fatalf("the summary entry is missing: %v", usages)
		}
		// the summarize_model pricing entry applies even without a model name
		if !floatEquals(summary.GetTotalTokensEstimatedCost(), 0.00003) {
			t.Errorf("summary cost = %v, want 0.00003", summary.GetTotalTokensEstimatedCost())
		}
		if summary.GetTotalTokens() != 30 {
			t.Errorf("summary total tokens = %d, want 30", summary.GetTotalTokens())
		}
	})

	t.Run("pricing falls back to the model name and then to default", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		service := cfg.Services[insights.ServiceTypeAIAgent]

		service.Pricing = map[string]insights.ModelPricing{
			"summary-model": {InputPricePerMillionTokens: 5, OutputPricePerMillionTokens: 7},
		}
		usages := BuildAIAgentSessionUsages(cfg, &insightsstore.AIAgentSessionTelemetry{}, 1000, 0, "summary-model", log)
		if len(usages) != 1 {
			t.Fatalf("usages = %d, want only the summary entry", len(usages))
		}
		// 1000/1M*5 at the price of the concrete model name
		if got := usages[aiAgentUsageKeySummary].GetPromptTokensEstimatedCost(); !floatEquals(got, 0.005) {
			t.Errorf("summary prompt cost = %v, want 0.005", got)
		}

		service.Pricing = map[string]insights.ModelPricing{
			"default": {InputPricePerMillionTokens: 9, OutputPricePerMillionTokens: 11},
		}
		usages = BuildAIAgentSessionUsages(cfg, &insightsstore.AIAgentSessionTelemetry{}, 1000, 0, "", log)
		if len(usages) != 1 {
			t.Fatalf("usages = %d, want only the summary entry", len(usages))
		}
		// 1000/1M*9 at the "default" price
		if got := usages[aiAgentUsageKeySummary].GetPromptTokensEstimatedCost(); !floatEquals(got, 0.009) {
			t.Errorf("summary prompt cost = %v, want the default price 0.009", got)
		}
	})

	t.Run("usage entries are keyed by role", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:            10,
			OutputTokens:           5,
			DelegationInputTokens:  10,
			DelegationOutputTokens: 5,
		}

		usages := BuildAIAgentSessionUsages(cfg, telemetry, 10, 5, "", log)
		for _, key := range []string{"session", "delegation", "summary"} {
			if usages[key] == nil {
				t.Errorf("the usage map is missing the %q entry: %v", key, usages)
			}
		}
	})

	t.Run("no usage at all", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		for _, telemetry := range []*insightsstore.AIAgentSessionTelemetry{nil, {}} {
			if usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log); len(usages) != 0 {
				t.Fatalf("usages = %d, want none", len(usages))
			}
		}
	})
}

func TestBuildAIAgentSessionUsagesSeparatedRoles(t *testing.T) {
	log := testLogger()

	t.Run("live session is priced per minute", func(t *testing.T) {
		cfg := newLiveInsightsConfig()
		usages := BuildAIAgentSessionUsages(cfg, &insightsstore.AIAgentSessionTelemetry{AudioMillis: 90000}, 0, 0, "", log)
		if len(usages) != 1 {
			t.Fatalf("usages = %d, want only the live entry", len(usages))
		}

		live := usages[aiAgentUsageKeySession]
		if live == nil {
			t.Fatalf("the live session entry is missing: %v", usages)
		}
		if live.GetTotalTokens() != 0 {
			t.Errorf("a minute-based live session must not report tokens: %+v", live)
		}
		if got := live.GetBreakdown()["audio_millis"]; got != 90000 {
			t.Errorf("audio_millis = %d, want 90000", got)
		}
		// 1.5 minutes at 1.5 per minute
		if !floatEquals(live.GetTotalTokensEstimatedCost(), 2.25) {
			t.Errorf("live cost = %v, want 2.25", live.GetTotalTokensEstimatedCost())
		}
	})

	t.Run("live session falls back to an hourly price", func(t *testing.T) {
		cfg := newLiveInsightsConfig()
		cfg.Services[insights.ServiceTypeAIAgent].Pricing["live_model"] = insights.ModelPricing{PricePerHour: 9}

		usages := BuildAIAgentSessionUsages(cfg, &insightsstore.AIAgentSessionTelemetry{AudioMillis: 1800000}, 0, 0, "", log)
		if len(usages) != 1 {
			t.Fatalf("usages = %d, want only the live entry", len(usages))
		}
		// 30 minutes at 9 per hour
		if got := usages[aiAgentUsageKeySession].GetTotalTokensEstimatedCost(); !floatEquals(got, 4.5) {
			t.Errorf("live cost = %v, want 4.5", got)
		}
	})

	t.Run("delegation tokens are priced apart from the live minutes", func(t *testing.T) {
		cfg := newLiveInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			AudioMillis:            60000,
			DelegationInputTokens:  1000,
			DelegationOutputTokens: 500,
		}

		usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
		if len(usages) != 2 {
			t.Fatalf("usages = %d, want a live entry and a delegation entry", len(usages))
		}

		if got := usages[aiAgentUsageKeySession].GetTotalTokensEstimatedCost(); !floatEquals(got, 1.5) {
			t.Errorf("live cost = %v, want 1.5", got)
		}

		delegation := usages[aiAgentUsageKeyDelegation]
		if delegation == nil {
			t.Fatalf("the delegation entry is missing: %v", usages)
		}
		if delegation.GetPromptTokens() != 1000 || delegation.GetCompletionTokens() != 500 || delegation.GetTotalTokens() != 1500 {
			t.Errorf("delegation tokens = (%d, %d, %d), want (1000, 500, 1500)",
				delegation.GetPromptTokens(), delegation.GetCompletionTokens(), delegation.GetTotalTokens())
		}
		if got := delegation.GetBreakdown()["delegation_prompt_tokens"]; got != 1000 {
			t.Errorf("delegation_prompt_tokens = %d, want 1000", got)
		}
		if got := delegation.GetBreakdown()["delegation_completion_tokens"]; got != 500 {
			t.Errorf("delegation_completion_tokens = %d, want 500", got)
		}
		// 1000/1M*0.25 and 500/1M*2 at the delegation model rate
		if !floatEquals(delegation.GetPromptTokensEstimatedCost(), 0.00025) {
			t.Errorf("delegation prompt cost = %v, want 0.00025", delegation.GetPromptTokensEstimatedCost())
		}
		if !floatEquals(delegation.GetCompletionTokensEstimatedCost(), 0.001) {
			t.Errorf("delegation completion cost = %v, want 0.001", delegation.GetCompletionTokensEstimatedCost())
		}
		if !floatEquals(delegation.GetTotalTokensEstimatedCost(), 0.00125) {
			t.Errorf("delegation total cost = %v, want 0.00125", delegation.GetTotalTokensEstimatedCost())
		}
	})

	t.Run("realtime tokens are not priced as live minutes", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:            1000,
			OutputTokens:           500,
			AudioMillis:            60000,
			DelegationInputTokens:  10,
			DelegationOutputTokens: 5,
		}

		usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
		if len(usages) != 2 {
			t.Fatalf("usages = %d, want a session entry and a delegation entry", len(usages))
		}
		session := usages[aiAgentUsageKeySession]
		if session == nil {
			t.Fatalf("the session entry is missing: %v", usages)
		}
		if !floatEquals(session.GetTotalTokensEstimatedCost(), 0.004) {
			t.Errorf("session cost = %v, want 0.004 (tokens only)", session.GetTotalTokensEstimatedCost())
		}
		if got := session.GetBreakdown()["audio_millis"]; got != 60000 {
			t.Errorf("audio_millis = %d, want 60000", got)
		}
	})
}

func TestBuildAIAgentUsageMetadataSeparatedRoles(t *testing.T) {
	log := testLogger()

	t.Run("live minutes, delegation and summary add up", func(t *testing.T) {
		cfg := newLiveInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			AudioMillis:            120000,
			DelegationInputTokens:  1000,
			DelegationOutputTokens: 500,
		}

		usage := BuildAIAgentUsageMetadata(cfg, telemetry, 200, 100, "", nil, log).GetTokenUsage()
		if usage.GetPromptTokens() != 1200 || usage.GetCompletionTokens() != 600 || usage.GetTotalTokens() != 1800 {
			t.Errorf("tokens = (%d, %d, %d), want (1200, 600, 1800)",
				usage.GetPromptTokens(), usage.GetCompletionTokens(), usage.GetTotalTokens())
		}
		// 1000/1M*0.25 (delegation) + 200/1M*1 (summary)
		if !floatEquals(usage.GetPromptTokensEstimatedCost(), 0.00045) {
			t.Errorf("prompt cost = %v, want 0.00045", usage.GetPromptTokensEstimatedCost())
		}
		// 500/1M*2 (delegation) + 100/1M*3 (summary)
		if !floatEquals(usage.GetCompletionTokensEstimatedCost(), 0.0013) {
			t.Errorf("completion cost = %v, want 0.0013", usage.GetCompletionTokensEstimatedCost())
		}
		// 2 minutes at 1.5 plus the token costs
		if !floatEquals(usage.GetTotalTokensEstimatedCost(), 3.00175) {
			t.Errorf("total cost = %v, want 3.00175", usage.GetTotalTokensEstimatedCost())
		}

		// The delegated model reports no modality detail, so all of its tokens
		// are text, exactly like an unattributed session token.
		want := map[string]int64{
			"audio_millis":                      120000,
			"delegation_prompt_tokens":          1000,
			"delegation_completion_tokens":      500,
			"delegation_text_prompt_tokens":     1000,
			"delegation_text_completion_tokens": 500,
			"summary_prompt_tokens":             200,
			"summary_completion_tokens":         100,
		}
		if len(usage.GetBreakdown()) != len(want) {
			t.Fatalf("breakdown = %v, want %v", usage.GetBreakdown(), want)
		}
		for key, value := range want {
			if got := usage.GetBreakdown()[key]; got != value {
				t.Errorf("%s = %d, want %d", key, got, value)
			}
		}
	})

	t.Run("realtime tokens keep the audio duration out of the cost", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:  1000,
			OutputTokens: 500,
			AudioMillis:  60000,
		}

		usage := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
		if !floatEquals(usage.GetPromptTokensEstimatedCost(), 0.002) || !floatEquals(usage.GetCompletionTokensEstimatedCost(), 0.002) {
			t.Errorf("token costs = (%v, %v), want (0.002, 0.002)",
				usage.GetPromptTokensEstimatedCost(), usage.GetCompletionTokensEstimatedCost())
		}
		if !floatEquals(usage.GetTotalTokensEstimatedCost(), 0.004) {
			t.Errorf("total cost = %v, want 0.004", usage.GetTotalTokensEstimatedCost())
		}
	})
}

func TestResolveAIAgentRates(t *testing.T) {
	if _, ok := resolveAIAgentRates(nil); ok {
		t.Error("nil pricing must not report a rate")
	}

	// No token rate at all: minute-priced models report no token cost.
	if _, ok := resolveAIAgentRates(&insights.ModelPricing{PricePerMinute: 1.5}); ok {
		t.Error("a pricing block without a token rate must report false")
	}

	// A text-only block: no cached rate, so cached tokens pay the input rate.
	pricing := &insights.ModelPricing{InputPricePerMillionTokens: 2, OutputPricePerMillionTokens: 4}
	rates, ok := resolveAIAgentRates(pricing)
	if !ok {
		t.Fatal("a text rate is a usable rate")
	}
	if !floatEquals(rates.textCachedInput, 2) {
		t.Errorf("cached text rate = %v, want the input rate 2: a missing cached rate must not discount", rates.textCachedInput)
	}
	if !floatEquals(rates.audioInput, 2) || !floatEquals(rates.imageInput, 2) || !floatEquals(rates.audioOutput, 4) {
		t.Errorf("a modality without a rate must be billed as text: %+v", rates)
	}
	if !floatEquals(rates.audioCachedInput, 2) || !floatEquals(rates.imageCachedInput, 2) {
		t.Errorf("cached modality tokens must fall back to the text cached rate: %+v", rates)
	}

	// An explicit cached rate is the only way to discount cached tokens.
	explicit := &insights.ModelPricing{InputPricePerMillionTokens: 2, CachedInputPricePerMillionTokens: 0.25}
	if rates, _ := resolveAIAgentRates(explicit); !floatEquals(rates.textCachedInput, 0.25) {
		t.Errorf("explicit cached text rate = %v, want 0.25", rates.textCachedInput)
	}

	// Without a cache write rate, a cache write pays the uncached input rate.
	if !floatEquals(rates.textCacheWriteInput, 2) || !floatEquals(rates.audioCacheWriteInput, 2) ||
		!floatEquals(rates.imageCacheWriteInput, 2) {
		t.Errorf("a missing cache write rate must fall back to the input rate: %+v", rates)
	}

	// A cache write rate of its own is used per modality, in the same order as
	// the cached rates.
	luna := &insights.ModelPricing{
		InputPricePerMillionTokens:                0.10,
		CachedInputPricePerMillionTokens:          0.01,
		CacheWriteInputPricePerMillionTokens:      0.125,
		ImageInputPricePerMillionTokens:           0.80,
		AudioInputPricePerMillionTokens:           10,
		AudioCacheWriteInputPricePerMillionTokens: 1.5,
	}
	rates, _ = resolveAIAgentRates(luna)
	if !floatEquals(rates.textCacheWriteInput, 0.125) {
		t.Errorf("text cache write rate = %v, want 0.125", rates.textCacheWriteInput)
	}
	if !floatEquals(rates.audioCacheWriteInput, 1.5) {
		t.Errorf("audio cache write rate = %v, want 1.5", rates.audioCacheWriteInput)
	}
	if !floatEquals(rates.imageCacheWriteInput, 0.80) {
		t.Errorf("image cache write rate = %v, want the image input rate 0.80", rates.imageCacheWriteInput)
	}

	// A cached rate without an input rate is still a usable rate.
	if _, ok := resolveAIAgentRates(&insights.ModelPricing{CachedInputPricePerMillionTokens: 0.5}); !ok {
		t.Error("a cached rate alone is a usable rate")
	}

	// A modality with a rate of its own is discounted only by its own cached
	// rate; without one its cached tokens pay the uncached modality rate.
	multimodal := &insights.ModelPricing{
		InputPricePerMillionTokens:       0.60,
		CachedInputPricePerMillionTokens: 0.06,
		AudioInputPricePerMillionTokens:  10,
		OutputPricePerMillionTokens:      2.40,
	}
	rates, _ = resolveAIAgentRates(multimodal)
	if !floatEquals(rates.audioCachedInput, 10) {
		t.Errorf("audio cached rate = %v, want the uncached audio rate 10", rates.audioCachedInput)
	}
	if !floatEquals(rates.imageCachedInput, 0.06) {
		t.Errorf("image cached rate = %v, want the text cached rate 0.06", rates.imageCachedInput)
	}
	// 1000 prompt tokens, 400 of them cached, plus 500 completion tokens.
	prompt, completion := rates.cost(aiAgentModalities{text: 1000, textCached: 400, textOutput: 500})
	if !floatEquals(prompt, 600*0.60/1e6+400*0.06/1e6) {
		t.Errorf("prompt cost = %v, want 600*0.60/1M + 400*0.06/1M", prompt)
	}
	if !floatEquals(completion, 500*2.40/1e6) {
		t.Errorf("completion cost = %v, want 500*2.40/1M", completion)
	}
}

// newMultimodalInsightsConfig prices the realtime model of an ai_agent session
// with the given matrix, the way a provider price list does.
func newMultimodalInsightsConfig(pricing insights.ModelPricing) *insights.InsightsConfig {
	cfg := newPricedInsightsConfig()
	cfg.Services[insights.ServiceTypeAIAgent].Pricing["realtime_model"] = pricing
	return cfg
}

func TestBuildAIAgentSessionUsagesModalityPricing(t *testing.T) {
	log := testLogger()

	t.Run("gemini live bills every modality at its own rate", func(t *testing.T) {
		cfg := newMultimodalInsightsConfig(insights.ModelPricing{
			InputPricePerMillionTokens:       0.75,
			AudioInputPricePerMillionTokens:  3.00,
			ImageInputPricePerMillionTokens:  1.00,
			OutputPricePerMillionTokens:      4.50,
			AudioOutputPricePerMillionTokens: 12.00,
		})
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:          1000000,
			CachedInputTokens:    100000,
			TextInputTokens:      400000,
			AudioInputTokens:     550000,
			ImageInputTokens:     50000,
			OutputTokens:         200000,
			TextOutputTokens:     150000,
			AudioOutputTokens:    50000,
			ThinkingOutputTokens: 30000,
		}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if session == nil {
			t.Fatal("the session entry is missing")
		}

		// Text 0.4M uncached plus 0.1M cached, audio 0.55M, image 0.05M. No
		// cached rate is configured, so the cached text tokens pay 0.75 too.
		wantPrompt := 0.3*0.75 + 0.1*0.75 + 0.55*3.00 + 0.05*1.00
		if !floatEquals(session.GetPromptTokensEstimatedCost(), wantPrompt) {
			t.Errorf("session prompt cost = %v, want %v", session.GetPromptTokensEstimatedCost(), wantPrompt)
		}
		// Text 0.15M at the output rate, audio 0.05M at the audio output rate.
		wantCompletion := 0.15*4.50 + 0.05*12.00
		if !floatEquals(session.GetCompletionTokensEstimatedCost(), wantCompletion) {
			t.Errorf("session completion cost = %v, want %v", session.GetCompletionTokensEstimatedCost(), wantCompletion)
		}

		want := map[string]int64{
			"session_prompt_tokens":              1000000,
			"session_completion_tokens":          200000,
			"session_cached_prompt_tokens":       100000,
			"session_text_prompt_tokens":         400000,
			"session_audio_prompt_tokens":        550000,
			"session_image_prompt_tokens":        50000,
			"session_cached_text_prompt_tokens":  100000,
			"session_text_completion_tokens":     150000,
			"session_audio_completion_tokens":    50000,
			"session_thinking_completion_tokens": 30000,
		}
		if len(session.GetBreakdown()) != len(want) {
			t.Fatalf("breakdown = %v, want %v", session.GetBreakdown(), want)
		}
		for key, value := range want {
			if got := session.GetBreakdown()[key]; got != value {
				t.Errorf("%s = %d, want %d", key, got, value)
			}
		}

		usage := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
		if !floatEquals(usage.GetPromptTokensEstimatedCost(), wantPrompt) ||
			!floatEquals(usage.GetCompletionTokensEstimatedCost(), wantCompletion) {
			t.Errorf("metadata costs = (%v, %v), want (%v, %v)",
				usage.GetPromptTokensEstimatedCost(), usage.GetCompletionTokensEstimatedCost(), wantPrompt, wantCompletion)
		}
		if got := usage.GetBreakdown()["session_audio_prompt_tokens"]; got != 550000 {
			t.Errorf("metadata session_audio_prompt_tokens = %d, want 550000", got)
		}
	})

	t.Run("openai realtime bills the cached subset of every modality", func(t *testing.T) {
		cfg := newMultimodalInsightsConfig(insights.ModelPricing{
			InputPricePerMillionTokens:            0.60,
			CachedInputPricePerMillionTokens:      0.06,
			AudioInputPricePerMillionTokens:       10.00,
			AudioCachedInputPricePerMillionTokens: 0.30,
			ImageInputPricePerMillionTokens:       0.80,
			ImageCachedInputPricePerMillionTokens: 0.08,
			OutputPricePerMillionTokens:           2.40,
			AudioOutputPricePerMillionTokens:      20.00,
		})
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:            1000000,
			CachedInputTokens:      300000,
			TextInputTokens:        500000,
			AudioInputTokens:       450000,
			ImageInputTokens:       50000,
			CachedTextInputTokens:  200000,
			CachedAudioInputTokens: 90000,
			CachedImageInputTokens: 10000,
			OutputTokens:           200000,
			TextOutputTokens:       20000,
			AudioOutputTokens:      180000,
		}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if session == nil {
			t.Fatal("the session entry is missing")
		}

		wantPrompt := 0.3*0.60 + 0.2*0.06 + 0.36*10.00 + 0.09*0.30 + 0.04*0.80 + 0.01*0.08
		if !floatEquals(session.GetPromptTokensEstimatedCost(), wantPrompt) {
			t.Errorf("session prompt cost = %v, want %v", session.GetPromptTokensEstimatedCost(), wantPrompt)
		}
		wantCompletion := 0.02*2.40 + 0.18*20.00
		if !floatEquals(session.GetCompletionTokensEstimatedCost(), wantCompletion) {
			t.Errorf("session completion cost = %v, want %v", session.GetCompletionTokensEstimatedCost(), wantCompletion)
		}

		want := map[string]int64{
			"session_cached_text_prompt_tokens":  200000,
			"session_cached_audio_prompt_tokens": 90000,
			"session_cached_image_prompt_tokens": 10000,
			"session_text_prompt_tokens":         500000,
			"session_audio_prompt_tokens":        450000,
			"session_image_prompt_tokens":        50000,
			"session_text_completion_tokens":     20000,
			"session_audio_completion_tokens":    180000,
		}
		for key, value := range want {
			if got := session.GetBreakdown()[key]; got != value {
				t.Errorf("%s = %d, want %d", key, got, value)
			}
		}
		if _, ok := session.GetBreakdown()["session_thinking_completion_tokens"]; ok {
			t.Error("openai reports no thinking tokens, the key must be omitted")
		}
	})

	t.Run("an audio-only turn is not priced as text", func(t *testing.T) {
		cfg := newMultimodalInsightsConfig(insights.ModelPricing{
			InputPricePerMillionTokens:       0.75,
			AudioInputPricePerMillionTokens:  3.00,
			OutputPricePerMillionTokens:      4.50,
			AudioOutputPricePerMillionTokens: 12.00,
		})
		// The provider reported the split of the response, not of the prompt.
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:       1000000,
			AudioInputTokens:  600000,
			OutputTokens:      100000,
			AudioOutputTokens: 100000,
		}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if got := session.GetBreakdown()["session_audio_prompt_tokens"]; got != 600000 {
			t.Errorf("session_audio_prompt_tokens = %d, want 600000", got)
		}
		// The unattributed remainder is text, so no token goes unbilled.
		if got := session.GetBreakdown()["session_text_prompt_tokens"]; got != 400000 {
			t.Errorf("session_text_prompt_tokens = %d, want 400000", got)
		}
		wantPrompt := 0.4*0.75 + 0.6*3.00
		if !floatEquals(session.GetPromptTokensEstimatedCost(), wantPrompt) {
			t.Errorf("session prompt cost = %v, want %v", session.GetPromptTokensEstimatedCost(), wantPrompt)
		}
		if !floatEquals(session.GetCompletionTokensEstimatedCost(), 0.1*12.00) {
			t.Errorf("session completion cost = %v, want %v", session.GetCompletionTokensEstimatedCost(), 0.1*12.00)
		}
	})
}

// newLunaInsightsConfig prices a live session per minute and its delegated model
// with the full matrix of gpt-6-luna: text, cached, cache write, image and audio.
func newLunaInsightsConfig() *insights.InsightsConfig {
	cfg := newLiveInsightsConfig()
	service := cfg.Services[insights.ServiceTypeAIAgent]
	service.Options["delegation_model"] = "gpt-6-luna"
	service.Pricing["live_model"] = insights.ModelPricing{PricePerMinute: 0.05}
	service.Pricing["delegation_model"] = insights.ModelPricing{
		InputPricePerMillionTokens:            0.10,
		CachedInputPricePerMillionTokens:      0.01,
		CacheWriteInputPricePerMillionTokens:  0.125,
		OutputPricePerMillionTokens:           0.50,
		ImageInputPricePerMillionTokens:       0.80,
		ImageCachedInputPricePerMillionTokens: 0.08,
	}
	return cfg
}

func TestBuildAIAgentDelegationModalityPricing(t *testing.T) {
	log := testLogger()

	t.Run("gpt-6-luna bills every delegated modality, cache read and cache write", func(t *testing.T) {
		cfg := newLunaInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			AudioMillis:                         60000,
			DelegationInputTokens:               1000000,
			DelegationCachedInputTokens:         200000,
			DelegationCacheWriteInputTokens:     100000,
			DelegationAudioInputTokens:          300000,
			DelegationImageInputTokens:          100000,
			DelegationCachedImageInputTokens:    50000,
			DelegationCacheWriteTextInputTokens: 100000,
			DelegationOutputTokens:              400000,
			DelegationTextOutputTokens:          280000,
			DelegationThinkingOutputTokens:      120000,
		}

		usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
		if got := usages[aiAgentUsageKeySession].GetTotalTokensEstimatedCost(); !floatEquals(got, 0.05) {
			t.Errorf("live cost = %v, want 0.05 (one minute)", got)
		}

		delegation := usages[aiAgentUsageKeyDelegation]
		if delegation == nil {
			t.Fatal("the delegation entry is missing")
		}
		// Text 0.35M uncached, 0.15M cached, 0.10M written to the cache; audio
		// 0.30M at the text input rate; image 0.05M uncached, 0.05M cached.
		wantPrompt := 0.35*0.10 + 0.15*0.01 + 0.10*0.125 + 0.30*0.10 + 0.05*0.80 + 0.05*0.08
		if !floatEquals(delegation.GetPromptTokensEstimatedCost(), wantPrompt) {
			t.Errorf("delegation prompt cost = %v, want %v", delegation.GetPromptTokensEstimatedCost(), wantPrompt)
		}
		// The reasoning tokens are part of the output tokens, not extra.
		if !floatEquals(delegation.GetCompletionTokensEstimatedCost(), 0.40*0.50) {
			t.Errorf("delegation completion cost = %v, want 0.2", delegation.GetCompletionTokensEstimatedCost())
		}

		want := map[string]int64{
			"delegation_prompt_tokens":                  1000000,
			"delegation_completion_tokens":              400000,
			"delegation_cached_prompt_tokens":           200000,
			"delegation_cache_write_prompt_tokens":      100000,
			"delegation_text_prompt_tokens":             600000,
			"delegation_audio_prompt_tokens":            300000,
			"delegation_image_prompt_tokens":            100000,
			"delegation_cached_text_prompt_tokens":      150000,
			"delegation_cached_image_prompt_tokens":     50000,
			"delegation_cache_write_text_prompt_tokens": 100000,
			"delegation_text_completion_tokens":         400000,
			"delegation_thinking_completion_tokens":     120000,
		}
		for key, value := range want {
			if got := delegation.GetBreakdown()[key]; got != value {
				t.Errorf("%s = %d, want %d", key, got, value)
			}
		}
		if _, ok := delegation.GetBreakdown()["delegation_audio_completion_tokens"]; ok {
			t.Error("no audio output was delegated, the key must be omitted")
		}

		// The combined usage metadata prices the same tokens the same way.
		usage := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
		if !floatEquals(usage.GetPromptTokensEstimatedCost(), wantPrompt) {
			t.Errorf("metadata prompt cost = %v, want %v", usage.GetPromptTokensEstimatedCost(), wantPrompt)
		}
		if !floatEquals(usage.GetCompletionTokensEstimatedCost(), 0.40*0.50) {
			t.Errorf("metadata completion cost = %v, want 0.2", usage.GetCompletionTokensEstimatedCost())
		}
		if !floatEquals(usage.GetTotalTokensEstimatedCost(), wantPrompt+0.40*0.50+0.05) {
			t.Errorf("metadata total cost = %v, want the live minute plus the delegated tokens", usage.GetTotalTokensEstimatedCost())
		}
		if got := usage.GetBreakdown()["delegation_cache_write_text_prompt_tokens"]; got != 100000 {
			t.Errorf("metadata delegation_cache_write_text_prompt_tokens = %d, want 100000", got)
		}
		if got := usage.GetBreakdown()["audio_millis"]; got != 60000 {
			t.Errorf("metadata audio_millis = %d, want 60000", got)
		}
	})
}

func TestBuildAIAgentSessionUsagesCacheWritePricing(t *testing.T) {
	log := testLogger()

	t.Run("session cache writes are billed at their own rate", func(t *testing.T) {
		cfg := newMultimodalInsightsConfig(insights.ModelPricing{
			InputPricePerMillionTokens:           0.60,
			CachedInputPricePerMillionTokens:     0.06,
			CacheWriteInputPricePerMillionTokens: 0.075,
			OutputPricePerMillionTokens:          2.40,
		})
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:           1000000,
			CachedInputTokens:     300000,
			CacheWriteInputTokens: 200000,
			OutputTokens:          500000,
		}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if session == nil {
			t.Fatal("the session entry is missing")
		}
		// 0.5M uncached, 0.3M cached and 0.2M written to the cache.
		wantPrompt := 0.5*0.60 + 0.3*0.06 + 0.2*0.075
		if !floatEquals(session.GetPromptTokensEstimatedCost(), wantPrompt) {
			t.Errorf("session prompt cost = %v, want %v", session.GetPromptTokensEstimatedCost(), wantPrompt)
		}
		want := map[string]int64{
			"session_prompt_tokens":                  1000000,
			"session_cached_prompt_tokens":           300000,
			"session_cache_write_prompt_tokens":      200000,
			"session_text_prompt_tokens":             1000000,
			"session_cached_text_prompt_tokens":      300000,
			"session_cache_write_text_prompt_tokens": 200000,
			"session_completion_tokens":              500000,
			"session_text_completion_tokens":         500000,
		}
		for key, value := range want {
			if got := session.GetBreakdown()[key]; got != value {
				t.Errorf("%s = %d, want %d", key, got, value)
			}
		}
	})

	t.Run("a model without a cache write rate bills cache writes as input", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 1000, CacheWriteInputTokens: 400, OutputTokens: 500}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if got := session.GetBreakdown()["session_cache_write_prompt_tokens"]; got != 400 {
			t.Errorf("session_cache_write_prompt_tokens = %d, want 400", got)
		}
		// the whole 1000 prompt tokens pay the input rate 2 per 1M
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 0.002) {
			t.Errorf("session prompt cost = %v, want 0.002", session.GetPromptTokensEstimatedCost())
		}
	})

	t.Run("cache writes never exceed the tokens they belong to", func(t *testing.T) {
		cfg := newMultimodalInsightsConfig(insights.ModelPricing{
			InputPricePerMillionTokens:           1,
			CachedInputPricePerMillionTokens:     0.5,
			CacheWriteInputPricePerMillionTokens: 0.25,
		})
		// More tokens are reported as written than exist: the cached and the
		// cache-write subsets are clamped to the 100 input tokens, so none is
		// billed twice and the uncached count never underflows.
		telemetry := &insightsstore.AIAgentSessionTelemetry{
			InputTokens:           100,
			CachedInputTokens:     60,
			CacheWriteInputTokens: 400,
		}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if got := session.GetBreakdown()["session_cache_write_prompt_tokens"]; got != 400 {
			t.Errorf("session_cache_write_prompt_tokens = %d, want the reported 400", got)
		}
		// 60 cached tokens and the remaining 40 written to the cache.
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 60*0.5/1e6+40*0.25/1e6) {
			t.Errorf("session prompt cost = %v, want 60*0.5/1M + 40*0.25/1M", session.GetPromptTokensEstimatedCost())
		}
	})
}

func TestBuildAIAgentUsageCachedPromptTokens(t *testing.T) {
	log := testLogger()

	t.Run("cached prompt tokens are reported but not discounted by default", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 1000, CachedInputTokens: 400, OutputTokens: 500}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if session == nil {
			t.Fatal("the session entry is missing")
		}
		if got := session.GetBreakdown()["session_cached_prompt_tokens"]; got != 400 {
			t.Errorf("session_cached_prompt_tokens = %d, want 400", got)
		}
		// No cached rate is configured, so all 1000 prompt tokens pay 2 per 1M.
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 0.002) {
			t.Errorf("session prompt cost = %v, want 0.002", session.GetPromptTokensEstimatedCost())
		}
		if !floatEquals(session.GetTotalTokensEstimatedCost(), 0.004) {
			t.Errorf("session total cost = %v, want 0.004", session.GetTotalTokensEstimatedCost())
		}
		if session.GetPromptTokens() != 1000 || session.GetTotalTokens() != 1500 {
			t.Errorf("cached tokens must stay part of the prompt tokens: %+v", session)
		}

		usage := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
		if got := usage.GetBreakdown()["session_cached_prompt_tokens"]; got != 400 {
			t.Errorf("metadata session_cached_prompt_tokens = %d, want 400", got)
		}
		if !floatEquals(usage.GetPromptTokensEstimatedCost(), 0.002) {
			t.Errorf("metadata prompt cost = %v, want 0.002", usage.GetPromptTokensEstimatedCost())
		}
		if !floatEquals(usage.GetTotalTokensEstimatedCost(), 0.004) {
			t.Errorf("metadata total cost = %v, want 0.004", usage.GetTotalTokensEstimatedCost())
		}
	})

	t.Run("an explicit cached rate discounts the cached tokens", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		cfg.Services[insights.ServiceTypeAIAgent].Pricing["realtime_model"] = insights.ModelPricing{
			InputPricePerMillionTokens:       2,
			OutputPricePerMillionTokens:      4,
			CachedInputPricePerMillionTokens: 0.25,
		}

		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 1000, CachedInputTokens: 1000}
		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 0.00025) {
			t.Errorf("session prompt cost = %v, want 0.00025", session.GetPromptTokensEstimatedCost())
		}
	})

	t.Run("cached tokens never exceed the input tokens", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 100, CachedInputTokens: 400}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if got := session.GetBreakdown()["session_cached_prompt_tokens"]; got != 100 {
			t.Errorf("session_cached_prompt_tokens = %d, want it clamped to 100", got)
		}
		// everything cached, at the input rate: 100/1M*2
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 0.0002) {
			t.Errorf("session prompt cost = %v, want 0.0002", session.GetPromptTokensEstimatedCost())
		}
	})

	t.Run("no cached tokens keeps the breakdown without the key", func(t *testing.T) {
		cfg := newPricedInsightsConfig()
		telemetry := &insightsstore.AIAgentSessionTelemetry{InputTokens: 1000, OutputTokens: 500}

		session := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySession]
		if _, ok := session.GetBreakdown()["session_cached_prompt_tokens"]; ok {
			t.Error("session_cached_prompt_tokens must be omitted when nothing was cached")
		}
		if !floatEquals(session.GetPromptTokensEstimatedCost(), 0.002) {
			t.Errorf("session prompt cost = %v, want 0.002", session.GetPromptTokensEstimatedCost())
		}
	})
}

// TestBuildAIAgentSessionUsagesIncludesRollingSummaryTokens locks in that the
// tokens of the mid-session rolling summaries and the end-of-session synthesis
// share one summary entry and one model rate.
func TestBuildAIAgentSessionUsagesIncludesRollingSummaryTokens(t *testing.T) {
	log := testLogger()
	cfg := newPricedInsightsConfig()
	telemetry := &insightsstore.AIAgentSessionTelemetry{
		InputTokens:         1000,
		OutputTokens:        500,
		SummaryInputTokens:  2000,
		SummaryOutputTokens: 400,
	}

	// Only background rolling summaries ran, so no model name was decided here.
	usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
	summary := usages[aiAgentUsageKeySummary]
	if summary == nil {
		t.Fatalf("the summary entry is missing: %v", usages)
	}
	if summary.GetPromptTokens() != 2000 || summary.GetCompletionTokens() != 400 || summary.GetTotalTokens() != 2400 {
		t.Errorf("summary tokens = (%d, %d, %d), want (2000, 400, 2400)",
			summary.GetPromptTokens(), summary.GetCompletionTokens(), summary.GetTotalTokens())
	}
	if got := summary.GetBreakdown()["summary_prompt_tokens"]; got != 2000 {
		t.Errorf("summary_prompt_tokens = %d, want 2000", got)
	}
	// 2000/1M*1 and 400/1M*3 at the summarize rate of the configured pricing.
	if !floatEquals(summary.GetPromptTokensEstimatedCost(), 0.002) {
		t.Errorf("summary prompt cost = %v, want 0.002", summary.GetPromptTokensEstimatedCost())
	}
	if !floatEquals(summary.GetCompletionTokensEstimatedCost(), 0.0012) {
		t.Errorf("summary completion cost = %v, want 0.0012", summary.GetCompletionTokensEstimatedCost())
	}

	// The end-of-session synthesis adds to the same entry.
	usages = BuildAIAgentSessionUsages(cfg, telemetry, 200, 100, "summary-model", log)
	summary = usages[aiAgentUsageKeySummary]
	if summary.GetPromptTokens() != 2200 || summary.GetCompletionTokens() != 500 || summary.GetTotalTokens() != 2700 {
		t.Errorf("summary tokens = (%d, %d, %d), want (2200, 500, 2700)",
			summary.GetPromptTokens(), summary.GetCompletionTokens(), summary.GetTotalTokens())
	}

	// The metadata total counts both parts at the same rate.
	usage := BuildAIAgentUsageMetadata(cfg, telemetry, 200, 100, "summary-model", nil, log).GetTokenUsage()
	if usage.GetPromptTokens() != 3200 || usage.GetCompletionTokens() != 1000 {
		t.Errorf("metadata tokens = (%d, %d), want (3200, 1000)",
			usage.GetPromptTokens(), usage.GetCompletionTokens())
	}
	if got := usage.GetBreakdown()["summary_prompt_tokens"]; got != 2200 {
		t.Errorf("summary_prompt_tokens = %d, want 2200", got)
	}
	if got := usage.GetBreakdown()["summary_completion_tokens"]; got != 500 {
		t.Errorf("summary_completion_tokens = %d, want 500", got)
	}
	// 1000/1M*2 (session) + 2200/1M*1 (summary)
	if !floatEquals(usage.GetPromptTokensEstimatedCost(), 0.0042) {
		t.Errorf("prompt cost = %v, want 0.0042", usage.GetPromptTokensEstimatedCost())
	}
	// 500/1M*4 (session) + 500/1M*3 (summary)
	if !floatEquals(usage.GetCompletionTokensEstimatedCost(), 0.0035) {
		t.Errorf("completion cost = %v, want 0.0035", usage.GetCompletionTokensEstimatedCost())
	}
}

// newAvatarInsightsConfig prices a live session and its realtime avatar per
// minute, the way a config with an avatar does.
func newAvatarInsightsConfig() *insights.InsightsConfig {
	return &insights.InsightsConfig{
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderOpenAI: {{ID: "account-1"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderOpenAI,
				ID:       "account-1",
				Options:  map[string]interface{}{"live_model": "gpt-live-1"},
				Pricing: map[string]insights.ModelPricing{
					"live_model":   {PricePerMinute: 1.5},
					"avatar_model": {PricePerMinute: 0.6},
				},
			},
		},
	}
}

// avatarTelemetry returns a session that burned one minute of speech and two
// minutes of avatar video.
func avatarTelemetry() *insightsstore.AIAgentSessionTelemetry {
	return &insightsstore.AIAgentSessionTelemetry{
		AudioMillis:    60000,
		AvatarMillis:   120000,
		AvatarProvider: "beyond_presence",
	}
}

// hasAvatarUsageKey reports whether a token breakdown carries avatar data, which
// would mean the token usage is no longer pure LLM usage.
func hasAvatarUsageKey(breakdown map[string]int64) bool {
	for key := range breakdown {
		if strings.Contains(key, "avatar") {
			return true
		}
	}
	return false
}

// hasCustomAvatarFlag reports whether the breakdown carries a custom avatar flag.
func hasCustomAvatarFlag(breakdown map[string]int64) bool {
	for key := range breakdown {
		if strings.HasPrefix(key, aiAgentUsageKeyCustomAvatarProviderPrefix) {
			return true
		}
	}
	return false
}

// The token usage of the session stays strictly token/speech-LLM: the realtime
// avatar is a per-minute duration and never a role of the token map.
func TestBuildAIAgentSessionUsagesExcludesAvatar(t *testing.T) {
	log := testLogger()
	cfg := newAvatarInsightsConfig()

	usages := BuildAIAgentSessionUsages(cfg, avatarTelemetry(), 0, 0, "", log)

	if len(usages) != 1 {
		t.Fatalf("usages = %v, want only the speech session role", usages)
	}
	if _, ok := usages["avatar"]; ok {
		t.Errorf("the avatar must not be a token usage role: %v", usages)
	}
	// the speech model keeps its own per-minute entry, with no avatar cost mixed in
	session := usages[aiAgentUsageKeySession]
	if session == nil || !floatEquals(session.GetTotalTokensEstimatedCost(), 1.5) {
		t.Fatalf("session usage = %+v, want the speech cost of 1.5", session)
	}
	if hasAvatarUsageKey(session.GetBreakdown()) {
		t.Errorf("the session breakdown carries avatar data: %v", session.GetBreakdown())
	}
}

// The AI_AGENT_USAGE token usage never folds the avatar cost into its total or
// its breakdown.
func TestBuildAIAgentUsageMetadataExcludesAvatar(t *testing.T) {
	log := testLogger()
	cfg := newAvatarInsightsConfig()

	usage := BuildAIAgentUsageMetadata(cfg, avatarTelemetry(), 0, 0, "", nil, log).GetTokenUsage()
	if hasAvatarUsageKey(usage.GetBreakdown()) {
		t.Errorf("the token usage breakdown carries avatar data: %v", usage.GetBreakdown())
	}
	// only the minute of speech at 1.5, the two avatar minutes are not priced here
	if !floatEquals(usage.GetTotalTokensEstimatedCost(), 1.5) {
		t.Errorf("total cost = %v, want the speech cost of 1.5 alone", usage.GetTotalTokensEstimatedCost())
	}

	// A host-provided LLM leaves no platform token cost at all, so the avatar
	// minutes must not keep the total alive.
	customProvider := avatarTelemetry()
	customProvider.CustomProvider = "google"
	usage = BuildAIAgentUsageMetadata(cfg, customProvider, 0, 0, "", nil, log).GetTokenUsage()
	if usage.TotalTokensEstimatedCost != nil {
		t.Errorf("total cost = %v, want it omitted for a host-provided LLM", usage.GetTotalTokensEstimatedCost())
	}
	if got := usage.GetBreakdown()[aiAgentUsageKeyCustomProviderPrefix+"google"]; got != 1 {
		t.Errorf("the custom provider flag is missing: %v", usage.GetBreakdown())
	}
}

// The avatar is recorded as a duration usage of its own, priced per minute of
// generated video.
func TestBuildAIAgentAvatarDurationUsage(t *testing.T) {
	log := testLogger()
	cfg := newAvatarInsightsConfig()

	if usage := BuildAIAgentAvatarDurationUsage(cfg, nil, log); usage != nil {
		t.Errorf("usage = %+v, want nil without telemetry", usage)
	}
	if usage := BuildAIAgentAvatarDurationUsage(cfg, &insightsstore.AIAgentSessionTelemetry{AudioMillis: 60000}, log); usage != nil {
		t.Errorf("usage = %+v, want nil without avatar minutes", usage)
	}

	usage := BuildAIAgentAvatarDurationUsage(cfg, avatarTelemetry(), log)
	if usage == nil {
		t.Fatal("the avatar duration usage is missing")
	}
	if got := usage.GetDurationSec(); got != 120 {
		t.Errorf("duration_sec = %d, want 120", got)
	}
	if got := usage.GetBreakdown()["avatar_millis"]; got != 120000 {
		t.Errorf("avatar_millis = %d, want the exact duration 120000", got)
	}
	if hasCustomAvatarFlag(usage.GetBreakdown()) {
		t.Errorf("a platform avatar must not be flagged as custom: %v", usage.GetBreakdown())
	}
	if usage.DurationSecEstimatedCost == nil {
		t.Fatal("the avatar cost is missing")
	}
	// 120000ms / 60000 * 0.6
	if !floatEquals(usage.GetDurationSecEstimatedCost(), 1.2) {
		t.Errorf("avatar cost = %v, want 1.2", usage.GetDurationSecEstimatedCost())
	}

	// anything shorter than a second is still a started second
	short := BuildAIAgentAvatarDurationUsage(cfg, &insightsstore.AIAgentSessionTelemetry{AvatarMillis: 400}, log)
	if short == nil || short.GetDurationSec() != 1 {
		t.Fatalf("short usage = %+v, want a duration of 1 second", short)
	}
	if got := short.GetBreakdown()["avatar_millis"]; got != 400 {
		t.Errorf("avatar_millis = %d, want the exact duration 400", got)
	}

	// A provider priced apart from the generic avatar role wins over avatar_model.
	t.Run("a provider-specific price overrides the avatar role price", func(t *testing.T) {
		priced := newAvatarInsightsConfig()
		priced.Services[insights.ServiceTypeAIAgent].Pricing["simli"] = insights.ModelPricing{PricePerMinute: 2}

		telemetry := avatarTelemetry()
		telemetry.AvatarProvider = " Simli "

		usage := BuildAIAgentAvatarDurationUsage(priced, telemetry, log)
		if usage == nil {
			t.Fatal("the avatar duration usage is missing")
		}
		// 120000ms / 60000 * 2, the simli rate rather than avatar_model's 0.6
		if got := usage.GetDurationSecEstimatedCost(); !floatEquals(got, 4) {
			t.Errorf("avatar cost = %v, want the simli rate of 4", got)
		}
	})
}

// A room that brought its own avatar key records the duration but is never
// priced for it.
func TestBuildAIAgentAvatarDurationUsageCustomAvatarSkipsCost(t *testing.T) {
	log := testLogger()
	cfg := newAvatarInsightsConfig()

	telemetry := avatarTelemetry()
	telemetry.CustomAvatarProvider = "Beyond_Presence"

	usage := BuildAIAgentAvatarDurationUsage(cfg, telemetry, log)
	if usage == nil {
		t.Fatal("the avatar duration usage is missing")
	}
	if usage.DurationSecEstimatedCost != nil {
		t.Errorf("avatar cost = %v, want it omitted for a custom avatar", usage.GetDurationSecEstimatedCost())
	}
	if got := usage.GetDurationSec(); got != 120 {
		t.Errorf("duration_sec = %d, want the duration kept", got)
	}
	if got := usage.GetBreakdown()[aiAgentUsageKeyCustomAvatarProviderPrefix+"beyond_presence"]; got != 1 {
		t.Errorf("the custom avatar flag is missing: %v", usage.GetBreakdown())
	}
}

// The metadata wrapper is the AI_AGENT_AVATAR_USAGE artifact's metadata, and is
// absent when the session had no avatar.
func TestBuildAIAgentAvatarUsageMetadata(t *testing.T) {
	log := testLogger()
	cfg := newAvatarInsightsConfig()

	if metadata := BuildAIAgentAvatarUsageMetadata(cfg, nil, nil, log); metadata != nil {
		t.Errorf("metadata = %+v, want nil without telemetry", metadata)
	}
	if metadata := BuildAIAgentAvatarUsageMetadata(cfg, &insightsstore.AIAgentSessionTelemetry{AudioMillis: 60000}, nil, log); metadata != nil {
		t.Errorf("metadata = %+v, want nil without avatar minutes", metadata)
	}

	fileArtifactId := "file-artifact-1"
	metadata := BuildAIAgentAvatarUsageMetadata(cfg, avatarTelemetry(), &fileArtifactId, log)
	if metadata == nil {
		t.Fatal("the avatar usage metadata is missing")
	}
	if metadata.GetTokenUsage() != nil {
		t.Errorf("metadata = %+v, want a duration usage only", metadata)
	}
	duration := metadata.GetDurationUsage()
	if duration == nil || duration.GetDurationSec() != 120 || !floatEquals(duration.GetDurationSecEstimatedCost(), 1.2) {
		t.Fatalf("duration usage = %+v, want 120 seconds at 1.2", duration)
	}
	if got := metadata.GetReferenceArtifactId(); got != fileArtifactId {
		t.Errorf("reference artifact id = %q, want %q", got, fileArtifactId)
	}
}

// avatarSessionSummary returns a summary of a session that used an avatar, the
// way CreateAIAgentSessionSummaryArtifact splits the usage.
func avatarSessionSummary(cfg *insights.InsightsConfig, log *logrus.Entry) *plugnmeet.AIAgentSessionSummary {
	telemetry := avatarTelemetry()
	return &plugnmeet.AIAgentSessionSummary{
		SummarySource: "llm",
		UserInfo:      &plugnmeet.RoomArtifactUserInfo{UserId: "learner-1"},
		Usage:         BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log),
		AvatarUsage:   BuildAIAgentAvatarDurationUsage(cfg, telemetry, log),
	}
}

// The summary JSON carries avatar_usage next to the token usage, and omits it
// entirely when the session had no avatar.
func TestMarshalAIAgentSessionSummaryAvatarUsage(t *testing.T) {
	log := testLogger()
	cfg := newAvatarInsightsConfig()

	content, err := MarshalAIAgentSessionSummary(avatarSessionSummary(cfg, log))
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(content)
	for _, want := range []string{
		`"avatar_usage"`,
		`"duration_sec"`,
		`"avatar_millis"`,
		`"duration_sec_estimated_cost"`,
		`"usage"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("summary JSON does not contain %s:\n%s", want, raw)
		}
	}
	// the avatar duration sits beside the token usage, never inside it
	if usageStart, avatarStart := strings.Index(raw, `"usage"`), strings.Index(raw, `"avatar_usage"`); usageStart < 0 || avatarStart < 0 || avatarStart < usageStart {
		t.Errorf("avatar_usage must follow the token usage:\n%s", raw)
	}
	// the avatar never leaks into the token usage of the summary
	if strings.Contains(raw, `"avatar": {`) {
		t.Errorf("summary JSON carries an avatar token role:\n%s", raw)
	}

	// The written avatar usage round trips into the protocol type.
	decoded := new(plugnmeet.AIAgentSessionSummary)
	if err = protojson.Unmarshal(content, decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if got := decoded.GetAvatarUsage().GetDurationSec(); got != 120 {
		t.Errorf("decoded duration_sec = %d, want 120", got)
	}
	if got := decoded.GetAvatarUsage().GetBreakdown()["avatar_millis"]; got != 120000 {
		t.Errorf("decoded avatar_millis = %d, want the exact duration 120000", got)
	}
	if got := decoded.GetAvatarUsage().GetDurationSecEstimatedCost(); !floatEquals(got, 1.2) {
		t.Errorf("decoded avatar cost = %v, want 1.2", got)
	}
	if got := decoded.GetUsage()[aiAgentUsageKeySession].GetTotalTokensEstimatedCost(); !floatEquals(got, 1.5) {
		t.Errorf("decoded session cost = %v, want the speech cost of 1.5", got)
	}

	// a session without an avatar omits the field instead of serializing a zero
	withoutAvatar := avatarSessionSummary(cfg, log)
	withoutAvatar.AvatarUsage = nil
	anonymous, err := MarshalAIAgentSessionSummary(withoutAvatar)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if body := string(anonymous); strings.Contains(body, `"avatar_usage"`) {
		t.Errorf("summary JSON must omit avatar_usage without an avatar:\n%s", body)
	}
}

// aiAgentUsageCostsAreOmitted reports whether a usage entry left every optional
// cost field unset, which is what a BYOK session must do.
func aiAgentUsageCostsAreOmitted(usage *plugnmeet.RoomArtifactTokenUsage) bool {
	return usage != nil && usage.PromptTokensEstimatedCost == nil &&
		usage.CompletionTokensEstimatedCost == nil && usage.TotalTokensEstimatedCost == nil
}

// A session that runs on the host's own provider reports its full usage but
// never a platform cost, and carries the flag for downstream billing.
func TestAIAgentUsageCustomProviderSkipsCost(t *testing.T) {
	log := testLogger()
	cfg := newLiveInsightsConfig()
	telemetry := &insightsstore.AIAgentSessionTelemetry{
		InputTokens:            1000,
		OutputTokens:           400,
		AudioInputTokens:       600,
		TextInputTokens:        400,
		AudioOutputTokens:      200,
		DelegationInputTokens:  300,
		DelegationOutputTokens: 100,
		AudioMillis:            60000,
		CustomProvider:         "google",
	}

	t.Run("session usages keep the tokens and drop the cost", func(t *testing.T) {
		usages := BuildAIAgentSessionUsages(cfg, telemetry, 200, 100, "gpt-5.4-mini", log)
		for _, key := range []string{aiAgentUsageKeySession, aiAgentUsageKeyDelegation, aiAgentUsageKeySummary} {
			usage, ok := usages[key]
			if !ok {
				t.Fatalf("usage %q is missing", key)
			}
			// the optional cost fields are omitted instead of reported as 0
			if !aiAgentUsageCostsAreOmitted(usage) {
				t.Errorf("usage %q carries a cost: %+v", key, usage)
			}
		}
		session := usages[aiAgentUsageKeySession]
		if session.GetPromptTokens() != 1000 || session.GetCompletionTokens() != 400 || session.GetTotalTokens() != 1400 {
			t.Errorf("tokens = (%d, %d, %d), want (1000, 400, 1400)",
				session.GetPromptTokens(), session.GetCompletionTokens(), session.GetTotalTokens())
		}
		if got := session.GetBreakdown()["audio_millis"]; got != 60000 {
			t.Errorf("audio_millis = %d, want the session audio", got)
		}
		if got := session.GetBreakdown()["session_audio_prompt_tokens"]; got != 600 {
			t.Errorf("session_audio_prompt_tokens = %d, want the modality split", got)
		}
		if got := usages[aiAgentUsageKeyDelegation].GetTotalTokens(); got != 400 {
			t.Errorf("delegation tokens = %d, want the delegated usage", got)
		}
		if got := usages[aiAgentUsageKeySummary].GetTotalTokens(); got != 300 {
			t.Errorf("summary tokens = %d, want the synthesis usage", got)
		}
	})

	t.Run("the usage metadata keeps the totals and flags the provider", func(t *testing.T) {
		usage := BuildAIAgentUsageMetadata(cfg, telemetry, 200, 100, "gpt-5.4-mini", nil, log).GetTokenUsage()
		if usage.GetPromptTokens() != 1500 || usage.GetCompletionTokens() != 600 || usage.GetTotalTokens() != 2100 {
			t.Errorf("tokens = (%d, %d, %d), want (1500, 600, 2100)",
				usage.GetPromptTokens(), usage.GetCompletionTokens(), usage.GetTotalTokens())
		}
		if !aiAgentUsageCostsAreOmitted(usage) {
			t.Errorf("a custom provider session must carry no cost: %+v", usage)
		}
		if got := usage.GetBreakdown()["custom_provider_google"]; got != 1 {
			t.Errorf("custom_provider_google = %d, want the provider flagged in the breakdown", got)
		}
		if got := usage.GetBreakdown()["delegation_prompt_tokens"]; got != 300 {
			t.Errorf("delegation_prompt_tokens = %d, want the delegated usage", got)
		}
	})

	t.Run("the breakdown key names an openai provider", func(t *testing.T) {
		openai := *telemetry
		openai.CustomProvider = "openai"
		usage := BuildAIAgentUsageMetadata(cfg, &openai, 200, 100, "gpt-5.4-mini", nil, log).GetTokenUsage()
		if got := usage.GetBreakdown()["custom_provider_openai"]; got != 1 {
			t.Errorf("custom_provider_openai = %d, want the provider flagged in the breakdown", got)
		}
		if _, ok := usage.GetBreakdown()["custom_provider_google"]; ok {
			t.Error("an openai session must not be flagged as a google provider")
		}
	})

	t.Run("a platform session keeps its cost", func(t *testing.T) {
		platform := *telemetry
		platform.CustomProvider = ""
		usage := BuildAIAgentUsageMetadata(cfg, &platform, 200, 100, "gpt-5.4-mini", nil, log).GetTokenUsage()
		if usage.GetTotalTokensEstimatedCost() <= 0 {
			t.Errorf("total cost = %v, want a priced session", usage.GetTotalTokensEstimatedCost())
		}
		if usage.TotalTokensEstimatedCost == nil || usage.PromptTokensEstimatedCost == nil || usage.CompletionTokensEstimatedCost == nil {
			t.Errorf("a platform session must always carry the cost fields: %+v", usage)
		}
		for _, key := range []string{"custom_provider", "custom_provider_google", "custom_provider_openai"} {
			if _, ok := usage.GetBreakdown()[key]; ok {
				t.Errorf("a platform session must not carry %q", key)
			}
		}
	})
}

func liveCostInsightsConfig() *insights.InsightsConfig {
	return &insights.InsightsConfig{
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderOpenAI: {{ID: "account-1"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderOpenAI,
				ID:       "account-1",
				Options:  map[string]interface{}{"live_model": "gpt-live-1"},
				Pricing: map[string]insights.ModelPricing{
					"gpt-live-1":   {InputPricePerMillionTokens: 2, OutputPricePerMillionTokens: 4},
					"avatar_model": {PricePerMinute: 0.6},
				},
			},
		},
	}
}

// The live estimate must price a running session exactly like its summary
// artifact does.
func TestEstimateAIAgentLiveCost(t *testing.T) {
	cfg := liveCostInsightsConfig()
	log := testLogger()
	telemetry := &insightsstore.AIAgentSessionTelemetry{
		InputTokens:    1000000,
		OutputTokens:   500000,
		AvatarMillis:   60000,
		AvatarProvider: "simli",
	}

	tokenCost, avatarCost := EstimateAIAgentLiveCost(cfg, telemetry, log)
	// one million input at 2 + half a million output at 4
	if !floatEquals(tokenCost, 4) {
		t.Errorf("token cost = %v, want 4", tokenCost)
	}
	if !floatEquals(avatarCost, 0.6) {
		t.Errorf("avatar cost = %v, want the one minute at 0.6", avatarCost)
	}
}

// A room that brought its own keys pays the provider directly, so it carries no
// platform cost.
func TestEstimateAIAgentLiveCostCustomKeys(t *testing.T) {
	cfg := liveCostInsightsConfig()
	log := testLogger()

	customProvider := &insightsstore.AIAgentSessionTelemetry{
		InputTokens:    1000000,
		OutputTokens:   500000,
		CustomProvider: "openai",
	}
	if tokenCost, avatarCost := EstimateAIAgentLiveCost(cfg, customProvider, log); tokenCost != 0 || avatarCost != 0 {
		t.Errorf("custom provider cost = (%v, %v), want none", tokenCost, avatarCost)
	}

	customAvatar := &insightsstore.AIAgentSessionTelemetry{
		AvatarMillis:         60000,
		AvatarProvider:       "simli",
		CustomAvatarProvider: "simli",
	}
	if tokenCost, avatarCost := EstimateAIAgentLiveCost(cfg, customAvatar, log); tokenCost != 0 || avatarCost != 0 {
		t.Errorf("custom avatar cost = (%v, %v), want none", tokenCost, avatarCost)
	}
}

// Without a session there is nothing to price.
func TestEstimateAIAgentLiveCostWithoutInput(t *testing.T) {
	cfg := liveCostInsightsConfig()
	log := testLogger()
	if tokenCost, avatarCost := EstimateAIAgentLiveCost(cfg, nil, log); tokenCost != 0 || avatarCost != 0 {
		t.Errorf("nil telemetry cost = (%v, %v), want none", tokenCost, avatarCost)
	}
}

// newSpeechEvalPricingConfig prices the pronunciation examiner and the summary
// role, the way config_sample.yaml does, and leaves the vision model unpriced so
// its summarize fallback is exercised.
func newSpeechEvalPricingConfig() *insights.InsightsConfig {
	return &insights.InsightsConfig{
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderGoogle: {{ID: "account-1"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderGoogle,
				ID:       "account-1",
				Options: map[string]interface{}{
					"speech_eval_model": "gemini-3.8-flash",
					"summarize_model":   "gemini-3.1-flash-lite",
				},
				Pricing: map[string]insights.ModelPricing{
					"speech_eval_model": {
						InputPricePerMillionTokens:      1,
						AudioInputPricePerMillionTokens: 10,
						OutputPricePerMillionTokens:     4,
						PricePerMinute:                  0.06,
						PricePerHour:                    3.6,
					},
					"summarize_model": {InputPricePerMillionTokens: 1, OutputPricePerMillionTokens: 3},
				},
			},
		},
	}
}

func TestBuildAIAgentSessionUsagesSpeechEvaluation(t *testing.T) {
	cfg := newSpeechEvalPricingConfig()
	log := testLogger()
	telemetry := &insightsstore.AIAgentSessionTelemetry{
		SpeechEvalInputTokens:          1000000,
		SpeechEvalAudioInputTokens:     1000000,
		SpeechEvalOutputTokens:         100000,
		SpeechEvalThinkingOutputTokens: 20000,
	}

	usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
	speechEval, ok := usages[aiAgentUsageKeySpeechEval]
	if !ok {
		t.Fatalf("usages = %+v, want a speech_eval entry", usages)
	}
	if speechEval.GetPromptTokens() != 1000000 || speechEval.GetCompletionTokens() != 100000 {
		t.Errorf("speech eval tokens = (%d, %d), want the reported totals", speechEval.GetPromptTokens(), speechEval.GetCompletionTokens())
	}
	if got := speechEval.GetBreakdown()["speech_eval_audio_prompt_tokens"]; got != 1000000 {
		t.Errorf("audio prompt tokens = %d, want the examiner audio rate split", got)
	}
	// 1M audio input at 10/M plus 100k output at 4/M.
	if got := speechEval.GetTotalTokensEstimatedCost(); !floatEquals(got, 10.4) {
		t.Errorf("speech eval cost = %v, want 10.4", got)
	}

	// The room total carries the same tokens and cost, so the platform bills the
	// examiner once.
	total := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
	if total.GetPromptTokens() != 1000000 || total.GetCompletionTokens() != 100000 {
		t.Errorf("room total = (%d, %d), want the speech eval tokens folded in", total.GetPromptTokens(), total.GetCompletionTokens())
	}
	if got := total.GetTotalTokensEstimatedCost(); !floatEquals(got, 10.4) {
		t.Errorf("room total cost = %v, want 10.4", got)
	}
	if got := total.GetBreakdown()["speech_eval_prompt_tokens"]; got != 1000000 {
		t.Errorf("breakdown = %+v, want the speech eval tokens", total.GetBreakdown())
	}

	// A room that brought its own provider records the tokens without a cost.
	telemetry.CustomProvider = "google"
	custom := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
	if custom.GetTotalTokensEstimatedCost() != 0 || custom.GetPromptTokens() != 1000000 {
		t.Errorf("custom provider usage = %+v, want the tokens without a platform cost", custom)
	}
}

// A duration-priced examiner is booked even without tokens: the duration is
// priced at the speech_eval_model role and folded into the same room total.
func TestBuildAIAgentSessionUsagesSpeechEvalDuration(t *testing.T) {
	cfg := newSpeechEvalPricingConfig()
	log := testLogger()
	telemetry := &insightsstore.AIAgentSessionTelemetry{SpeechEvalAudioMillis: 90000}

	usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
	speechEval, ok := usages[aiAgentUsageKeySpeechEval]
	if !ok {
		t.Fatalf("usages = %+v, want a duration-only speech_eval entry", usages)
	}
	if speechEval.GetPromptTokens() != 0 || speechEval.GetCompletionTokens() != 0 || speechEval.GetTotalTokens() != 0 {
		t.Errorf("speech eval tokens = (%d, %d, %d), want zero", speechEval.GetPromptTokens(), speechEval.GetCompletionTokens(), speechEval.GetTotalTokens())
	}
	if got := speechEval.GetBreakdown()["speech_eval_audio_millis"]; got != 90000 {
		t.Errorf("speech_eval_audio_millis = %d, want 90000", got)
	}
	// 90s at 0.06 per minute.
	if got := speechEval.GetTotalTokensEstimatedCost(); !floatEquals(got, 0.09) {
		t.Errorf("speech eval duration cost = %v, want 0.09", got)
	}

	total := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
	if total.GetPromptTokens() != 0 || total.GetCompletionTokens() != 0 {
		t.Errorf("room total tokens = (%d, %d), want zero", total.GetPromptTokens(), total.GetCompletionTokens())
	}
	if got := total.GetBreakdown()["speech_eval_audio_millis"]; got != 90000 {
		t.Errorf("room breakdown = %+v, want the duration", total.GetBreakdown())
	}
	if got := total.GetTotalTokensEstimatedCost(); !floatEquals(got, 0.09) {
		t.Errorf("room total cost = %v, want 0.09", got)
	}
	if tokenCost, avatarCost := EstimateAIAgentLiveCost(cfg, telemetry, log); !floatEquals(tokenCost, 0.09) || avatarCost != 0 {
		t.Errorf("live cost = (%v, %v), want the duration cost folded in", tokenCost, avatarCost)
	}
	if _, ok := usages[aiAgentUsageKeySession]; ok {
		t.Error("a duration-only examiner must not create a session entry")
	}

	// The hourly fallback prices the same duration when no per-minute rate exists.
	service := cfg.Services[insights.ServiceTypeAIAgent]
	service.Pricing[aiAgentSpeechEvalPricingKey] = insights.ModelPricing{PricePerHour: 3.6}
	if got := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval].GetTotalTokensEstimatedCost(); !floatEquals(got, 0.09) {
		t.Errorf("hourly speech eval cost = %v, want 0.09", got)
	}

	// A room that brought its own provider keeps the duration but carries no
	// platform cost.
	telemetry.CustomProvider = "azure"
	custom := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
	if custom.GetTotalTokensEstimatedCost() != 0 || custom.TotalTokensEstimatedCost != nil {
		t.Errorf("custom provider total cost = %v (%v), want nil", custom.GetTotalTokensEstimatedCost(), custom.TotalTokensEstimatedCost)
	}
	if got := custom.GetBreakdown()["speech_eval_audio_millis"]; got != 90000 {
		t.Errorf("custom provider breakdown = %+v, want the duration retained", custom.GetBreakdown())
	}
}

// A deployment that prices the concrete default examiner model but omits the
// speech_eval_model option is still billed at that model's rate.
func TestBuildAIAgentSessionUsagesSpeechEvalDefaultModel(t *testing.T) {
	log := testLogger()
	telemetry := &insightsstore.AIAgentSessionTelemetry{SpeechEvalInputTokens: 1000000, SpeechEvalOutputTokens: 100000}

	// Google prices the default examiner model: 1M input at 1/M and 100k output at 4/M.
	cfg := newSpeechEvalPricingConfig()
	service := cfg.Services[insights.ServiceTypeAIAgent]
	service.Pricing["gemini-3.8-flash"] = service.Pricing[aiAgentSpeechEvalPricingKey]
	delete(service.Options, aiAgentSpeechEvalPricingKey)
	delete(service.Pricing, aiAgentSpeechEvalPricingKey)
	if got := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval].GetTotalTokensEstimatedCost(); !floatEquals(got, 1.4) {
		t.Errorf("google speech eval cost = %v, want the default examiner rate 1.4", got)
	}
	if got := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage().GetTotalTokensEstimatedCost(); !floatEquals(got, 1.4) {
		t.Errorf("google room total cost = %v, want the default examiner rate 1.4", got)
	}

	// OpenAI prices its own default audio model the same way.
	cfg.Providers[insights.ProviderOpenAI] = cfg.Providers[insights.ProviderGoogle]
	service.Provider = insights.ProviderOpenAI
	service.Pricing["gpt-audio-1.5"] = service.Pricing["gemini-3.8-flash"]
	delete(service.Pricing, "gemini-3.8-flash")
	if got := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval].GetTotalTokensEstimatedCost(); !floatEquals(got, 1.4) {
		t.Errorf("openai speech eval cost = %v, want the default examiner rate 1.4", got)
	}

	// A provider without a default examiner model is not priced by name.
	cfg.Providers[insights.ProviderAzure] = cfg.Providers[insights.ProviderGoogle]
	service.Provider = insights.ProviderAzure
	delete(service.Pricing, "gpt-audio-1.5")
	if got := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval].GetTotalTokensEstimatedCost(); got != 0 {
		t.Errorf("speech eval cost = %v, want no cost for a provider without a default model", got)
	}
}

// An explicit speech_eval_provider=azure prices the examiner duration at the
// concrete "azure" key, not at the realtime Google model the session keeps.
func TestBuildAIAgentSessionUsagesSpeechEvalAzurePricingOverride(t *testing.T) {
	log := testLogger()
	telemetry := &insightsstore.AIAgentSessionTelemetry{SpeechEvalAudioMillis: 90000}

	cfg := newSpeechEvalPricingConfig()
	cfg.Providers[insights.ProviderAzure] = []insights.ProviderAccount{{ID: "azure-account"}}
	service := cfg.Services[insights.ServiceTypeAIAgent]
	service.Options["speech_eval_provider"] = "azure"
	service.Options["speech_eval_account_id"] = "azure-account"
	// Only concrete model names are priced, as a deployment without role-based
	// pricing does.
	delete(service.Pricing, aiAgentSpeechEvalPricingKey)
	// The realtime model of the session prices tokens only, so it must never be
	// asked for the Azure duration.
	service.Pricing["gemini-3.8-flash"] = insights.ModelPricing{
		InputPricePerMillionTokens:      1,
		AudioInputPricePerMillionTokens: 10,
		OutputPricePerMillionTokens:     4,
	}
	service.Pricing["azure"] = insights.ModelPricing{PricePerMinute: 2}

	// 90s at 2.00 per minute.
	speechEval, ok := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval]
	if !ok {
		t.Fatal("usages carry no speech_eval entry for the azure examiner")
	}
	if got := speechEval.GetBreakdown()["speech_eval_audio_millis"]; got != 90000 {
		t.Errorf("speech_eval_audio_millis = %d, want 90000", got)
	}
	if got := speechEval.GetTotalTokensEstimatedCost(); !floatEquals(got, 3) {
		t.Errorf("speech eval duration cost = %v, want the azure per-minute rate 3", got)
	}
	total := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
	if got := total.GetTotalTokensEstimatedCost(); !floatEquals(got, 3) {
		t.Errorf("room total cost = %v, want the azure per-minute rate 3", got)
	}
	if got := total.GetBreakdown()["speech_eval_audio_millis"]; got != 90000 {
		t.Errorf("room breakdown = %+v, want the duration", total.GetBreakdown())
	}

	// The hourly rate of the same key prices the duration too: 90s of 72.00/hour.
	service.Pricing["azure"] = insights.ModelPricing{PricePerHour: 72}
	if got := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval].GetTotalTokensEstimatedCost(); !floatEquals(got, 1.8) {
		t.Errorf("azure hourly speech eval cost = %v, want 1.8", got)
	}
	if got := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage().GetTotalTokensEstimatedCost(); !floatEquals(got, 1.8) {
		t.Errorf("azure hourly room total cost = %v, want 1.8", got)
	}

	// Without the override the configured model key stays in charge: the
	// token-only Gemini block prices no duration.
	delete(service.Options, "speech_eval_provider")
	if got := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeySpeechEval].GetTotalTokensEstimatedCost(); got != 0 {
		t.Errorf("speech eval cost without the override = %v, want the token-only model rate 0", got)
	}
}

func TestBuildAIAgentSessionUsagesVision(t *testing.T) {
	cfg := newSpeechEvalPricingConfig()
	log := testLogger()
	telemetry := &insightsstore.AIAgentSessionTelemetry{VisionInputTokens: 1000000, VisionOutputTokens: 100000}

	usages := BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)
	vision, ok := usages[aiAgentUsageKeyVision]
	if !ok {
		t.Fatalf("usages = %+v, want a vision entry", usages)
	}
	// Without a vision_model price the summarize_model rates apply: 1/M and 3/M.
	if got := vision.GetTotalTokensEstimatedCost(); !floatEquals(got, 1.3) {
		t.Errorf("vision cost = %v, want the summarize fallback 1.3", got)
	}
	if got := vision.GetBreakdown()["vision_prompt_tokens"]; got != 1000000 {
		t.Errorf("breakdown = %+v, want the vision prompt tokens", vision.GetBreakdown())
	}

	total := BuildAIAgentUsageMetadata(cfg, telemetry, 0, 0, "", nil, log).GetTokenUsage()
	if total.GetPromptTokens() != 1000000 || !floatEquals(total.GetTotalTokensEstimatedCost(), 1.3) {
		t.Errorf("room total = %+v, want the vision tokens folded in", total)
	}

	// An explicit vision_model price overrides the summarize fallback.
	cfg.Services[insights.ServiceTypeAIAgent].Pricing[aiAgentVisionPricingKey] = insights.ModelPricing{
		InputPricePerMillionTokens:  5,
		OutputPricePerMillionTokens: 10,
	}
	vision = BuildAIAgentSessionUsages(cfg, telemetry, 0, 0, "", log)[aiAgentUsageKeyVision]
	if got := vision.GetTotalTokensEstimatedCost(); !floatEquals(got, 6) {
		t.Errorf("vision cost = %v, want the explicit vision_model price 6", got)
	}
}

func TestBuildAIAgentSessionUsagesOmitsUnusedRoles(t *testing.T) {
	usages := BuildAIAgentSessionUsages(newSpeechEvalPricingConfig(), &insightsstore.AIAgentSessionTelemetry{InputTokens: 10}, 0, 0, "", testLogger())
	if _, ok := usages[aiAgentUsageKeySpeechEval]; ok {
		t.Error("a session without verdicts must not carry a speech_eval entry")
	}
	if _, ok := usages[aiAgentUsageKeyVision]; ok {
		t.Error("a session without image reading must not carry a vision entry")
	}
}
