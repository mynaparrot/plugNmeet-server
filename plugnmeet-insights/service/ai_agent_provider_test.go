package insightsservice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
)

func ptrTo[T any](v T) *T { return &v }

func TestNormalizeAIAgentCustomProvider(t *testing.T) {
	longModel := strings.Repeat("m", AIAgentCustomProviderMaxModel+20)
	in := &plugnmeet.InsightsAIAgentCustomProvider{
		Provider:       "  OpenAI  ",
		ApiKey:         "  sk-secret  ",
		Endpoint:       ptrTo("  https://gw.example.com/v1  "),
		AuthHeader:     ptrTo("   "),
		RealtimeModel:  ptrTo("  gpt-live-1  "),
		SummarizeModel: ptrTo(longModel),
	}

	out := NormalizeAIAgentCustomProvider(in)
	if out.GetProvider() != "openai" {
		t.Errorf("provider = %q, want it lowercased and trimmed", out.GetProvider())
	}
	if out.GetApiKey() != "sk-secret" {
		t.Errorf("api key = %q, want it trimmed", out.GetApiKey())
	}
	if out.GetEndpoint() != "https://gw.example.com/v1" {
		t.Errorf("endpoint = %q", out.GetEndpoint())
	}
	// an optional field left blank is dropped, never sent empty
	if out.Endpoint == nil || out.AuthHeader != nil {
		t.Errorf("auth header = %v, want nil", out.AuthHeader)
	}
	if out.GetRealtimeModel() != "gpt-live-1" {
		t.Errorf("realtime model = %q", out.GetRealtimeModel())
	}
	if got := len([]rune(out.GetSummarizeModel())); got != AIAgentCustomProviderMaxModel {
		t.Errorf("summarize model length = %d, want the cap of %d", got, AIAgentCustomProviderMaxModel)
	}
	if in.GetProvider() != "  OpenAI  " || in.GetApiKey() != "  sk-secret  " {
		t.Error("the host's request must not be mutated")
	}
	if NormalizeAIAgentCustomProvider(nil) != nil {
		t.Error("a missing provider must stay nil")
	}
}

func TestValidateAIAgentCustomProviderRules(t *testing.T) {
	valid := func() *plugnmeet.InsightsAIAgentCustomProvider {
		return &plugnmeet.InsightsAIAgentCustomProvider{Provider: "openai", ApiKey: "sk-secret"}
	}

	cases := []struct {
		name string
		mut  func(cp *plugnmeet.InsightsAIAgentCustomProvider)
		ok   bool
	}{
		{name: "minimal", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) {}, ok: true},
		{name: "google", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.Provider = "google" }, ok: true},
		{name: "unknown provider", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.Provider = "azure" }},
		{name: "empty key", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.ApiKey = "   " }},
		{name: "key with a trailing newline", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.ApiKey = "sk-secret\n" }, ok: true},
		{name: "key with an injected header", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.ApiKey = "sk-secret\r\nX-Evil: 1" }},
		{
			name: "https gateway endpoint",
			mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) {
				cp.Endpoint = ptrTo("https://gw.example.com:8443/v1")
			},
			ok: true,
		},
		{name: "http endpoint", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.Endpoint = ptrTo("http://gw.example.com/v1") }},
		{name: "endpoint with userinfo", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) {
			cp.Endpoint = ptrTo("https://u:p@gw.example.com/v1")
		}},
		{name: "endpoint with query", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) {
			cp.Endpoint = ptrTo("https://gw.example.com/v1?key=1")
		}},
		{name: "endpoint with fragment", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.Endpoint = ptrTo("https://gw.example.com/v1#x") }},
		{name: "loopback endpoint", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.Endpoint = ptrTo("https://127.0.0.1/v1") }},
		{name: "private endpoint", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.Endpoint = ptrTo("https://10.0.0.5/v1") }},
		{name: "endpoint with a bad port", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) {
			cp.Endpoint = ptrTo("https://gw.example.com:99999/v1")
		}},
		{name: "custom header", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.AuthHeader = ptrTo("x-api-key") }, ok: true},
		{name: "space in header", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.AuthHeader = ptrTo("x api key") }},
		{name: "pseudo header", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.AuthHeader = ptrTo(":authority") }},
		{name: "forbidden header", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.AuthHeader = ptrTo("Cookie") }},
		{name: "hop-by-hop header", mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.AuthHeader = ptrTo("transfer-encoding") }},
		{
			// the provider default fills the delegation model a gpt-live session needs
			name: "gpt-live without a delegation model",
			mut:  func(cp *plugnmeet.InsightsAIAgentCustomProvider) { cp.RealtimeModel = ptrTo("gpt-live-1") },
			ok:   true,
		},
		{
			name: "gpt-live with a delegation model",
			mut: func(cp *plugnmeet.InsightsAIAgentCustomProvider) {
				cp.RealtimeModel = ptrTo("GPT-Live-1")
				cp.DelegationModel = ptrTo("gpt-5.4-mini")
			},
			ok: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := valid()
			tc.mut(cp)
			err := ValidateAIAgentCustomProvider(cp, logrus.NewEntry(logrus.New()))
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("the provider must be refused")
			}
		})
	}
}

func TestAIAgentCustomProviderTTL(t *testing.T) {
	// an unknown session length is left to the store default, which is what a
	// zero duration resolves to
	if got := AIAgentCustomProviderTTL(0); got != 0 {
		t.Errorf("ttl = %s, want 0 to fall back to the default", got)
	}
	if got := AIAgentCustomProviderTTL(1800); got != 90*time.Minute {
		t.Errorf("ttl = %s, want the session plus the buffer of 1h30m", got)
	}
	if got := AIAgentCustomProviderTTL(7200); got != 3*time.Hour {
		t.Errorf("ttl = %s, want 3h", got)
	}
	// a very long session must still be capped to a day
	if got := AIAgentCustomProviderTTL(uint32((48 * time.Hour).Seconds())); got != aiAgentCustomProviderKeyTTL {
		t.Errorf("ttl = %s, want the cap of %s", got, aiAgentCustomProviderKeyTTL)
	}
}

// fakeSpeechEvaluatorProvider answers EvaluateSpeech from fixed values, so the
// adapter can be tested without a model.
type fakeSpeechEvaluatorProvider struct {
	fakeSummaryProvider
	answer string
	usage  insights.SpeechEvalUsage
	err    error
}

func (f *fakeSpeechEvaluatorProvider) EvaluateSpeech(context.Context, insights.SpeechEvalRequest) (string, insights.SpeechEvalUsage, error) {
	return f.answer, f.usage, f.err
}

func TestAgentSpeechEvaluatorBooksTheUsageAndTheVerdict(t *testing.T) {
	provider := &fakeSpeechEvaluatorProvider{
		answer: "{}",
		usage:  insights.SpeechEvalUsage{PromptTokens: 100, AudioPromptTokens: 100, CompletionTokens: 10},
	}

	var usages []insights.SpeechEvalUsage
	var answers []string
	evaluate := AgentSpeechEvaluator(provider,
		func(usage insights.SpeechEvalUsage) { usages = append(usages, usage) },
		func(_ insights.SpeechEvalRequest, answer string) { answers = append(answers, answer) })

	if _, err := evaluate(context.Background(), insights.SpeechEvalRequest{WAVAudio: []byte("RIFF"), SpeakerUserID: "u1"}); err != nil {
		t.Fatalf("EvaluateSpeech() error = %v", err)
	}
	if len(usages) != 1 || usages[0].AudioPromptTokens != 100 {
		t.Errorf("usages = %+v, want the reported audio tokens", usages)
	}
	if len(answers) != 1 || answers[0] != "{}" {
		t.Errorf("answers = %+v, want the verdict", answers)
	}

	// A failed call is still billed, but it never records a verdict.
	provider.err = errors.New("no verdict")
	usages, answers = nil, nil
	if _, err := evaluate(context.Background(), insights.SpeechEvalRequest{WAVAudio: []byte("RIFF")}); err == nil {
		t.Fatal("a failed evaluation must be reported")
	}
	if len(usages) != 1 {
		t.Errorf("usages = %+v, want the billed call booked on the error path", usages)
	}
	if len(answers) != 0 {
		t.Errorf("answers = %+v, want no verdict from a failed call", answers)
	}
}

func TestAgentSpeechEvaluatorBooksDurationOnlyUsage(t *testing.T) {
	provider := &fakeSpeechEvaluatorProvider{
		answer: "{}",
		usage:  insights.SpeechEvalUsage{AudioMillis: 2500},
	}

	var usages []insights.SpeechEvalUsage
	evaluate := AgentSpeechEvaluator(provider, func(usage insights.SpeechEvalUsage) {
		usages = append(usages, usage)
	}, nil)

	if _, err := evaluate(context.Background(), insights.SpeechEvalRequest{WAVAudio: []byte("RIFF")}); err != nil {
		t.Fatalf("EvaluateSpeech() error = %v", err)
	}
	if len(usages) != 1 || usages[0].AudioMillis != 2500 || usages[0].Total() != 0 {
		t.Errorf("usages = %+v, want the duration-only usage booked", usages)
	}
}

func TestAgentSpeechEvaluatorNeedsAnAudioProvider(t *testing.T) {
	if AgentSpeechEvaluator(&fakeProviderWithoutAudio{}, nil, nil) != nil {
		t.Error("a provider without audio input must not offer the speech evaluator")
	}
}

func newSpeechEvalResolverConfig() (*insights.InsightsConfig, *insights.ServiceConfig) {
	cfg := &insights.InsightsConfig{
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderGoogle: {{ID: "google-main"}},
			insights.ProviderAzure:  {{ID: "azure-first"}, {ID: "azure-named"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderGoogle,
				ID:       "google-main",
				Options:  map[string]interface{}{},
			},
		},
	}
	return cfg, cfg.Services[insights.ServiceTypeAIAgent]
}

func TestResolveAIAgentSpeechEvalProvider(t *testing.T) {
	cfg, service := newSpeechEvalResolverConfig()
	account := &cfg.Providers[insights.ProviderGoogle][0]

	t.Run("unset keeps the realtime provider", func(t *testing.T) {
		provider, gotAccount, gotService, err := resolveAIAgentSpeechEvalProvider(cfg, insights.ProviderGoogle, account, service, false)
		if err != nil || provider != insights.ProviderGoogle || gotAccount != account || gotService != service {
			t.Fatalf("resolved = (%q, %+v, %+v, %v), want the realtime provider", provider, gotAccount, gotService, err)
		}
	})

	t.Run("same provider keeps the realtime account", func(t *testing.T) {
		service.Options["speech_eval_provider"] = "google"
		service.Options["speech_eval_account_id"] = "missing"
		defer delete(service.Options, "speech_eval_provider")
		defer delete(service.Options, "speech_eval_account_id")

		provider, gotAccount, _, err := resolveAIAgentSpeechEvalProvider(cfg, insights.ProviderGoogle, account, service, false)
		if err != nil || provider != insights.ProviderGoogle || gotAccount != account {
			t.Fatalf("resolved = (%q, %+v, %v), want the realtime account", provider, gotAccount, err)
		}
	})

	t.Run("azure selects the first account", func(t *testing.T) {
		service.Options["speech_eval_provider"] = " AZURE "
		provider, gotAccount, gotService, err := resolveAIAgentSpeechEvalProvider(cfg, insights.ProviderGoogle, account, service, false)
		if err != nil || provider != insights.ProviderAzure || gotAccount.ID != "azure-first" || gotService != service {
			t.Fatalf("resolved = (%q, %+v, %+v, %v)", provider, gotAccount, gotService, err)
		}
	})

	t.Run("azure selects the named account", func(t *testing.T) {
		service.Options["speech_eval_provider"] = "azure"
		service.Options["speech_eval_account_id"] = "azure-named"
		provider, gotAccount, _, err := resolveAIAgentSpeechEvalProvider(cfg, insights.ProviderGoogle, account, service, false)
		if err != nil || provider != insights.ProviderAzure || gotAccount.ID != "azure-named" {
			t.Fatalf("resolved = (%q, %+v, %v)", provider, gotAccount, err)
		}
	})

	t.Run("missing account fails clearly", func(t *testing.T) {
		service.Options["speech_eval_provider"] = "azure"
		service.Options["speech_eval_account_id"] = "missing"
		if _, _, _, err := resolveAIAgentSpeechEvalProvider(cfg, insights.ProviderGoogle, account, service, false); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("error = %v, want the missing account", err)
		}
	})

	t.Run("unsupported override fails clearly", func(t *testing.T) {
		service.Options["speech_eval_provider"] = "openai"
		if _, _, _, err := resolveAIAgentSpeechEvalProvider(cfg, insights.ProviderGoogle, account, service, false); err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("error = %v, want an unsupported override refusal", err)
		}
	})
}

func TestResolveAIAgentSpeechEvalProviderBypassesBYOP(t *testing.T) {
	cfg, service := newSpeechEvalResolverConfig()
	// The host runs the same provider as the server, so the copied service
	// options carry the platform override.
	service.Options["speech_eval_provider"] = "azure"
	service.Options["speech_eval_account_id"] = "azure-named"

	custom := &insightsstore.AIAgentCustomProviderConfig{Provider: "google", APIKey: "room-key"}
	customAccount, customService := buildCustomProviderConfig(cfg, custom)
	if customService.Options["speech_eval_provider"] != "azure" {
		t.Fatalf("precondition: the copied options must carry the override: %+v", customService.Options)
	}

	provider, gotAccount, gotService, err := resolveAIAgentSpeechEvalProvider(cfg, customService.Provider, customAccount, customService, true)
	if err != nil || provider != insights.ProviderGoogle || gotAccount != customAccount || gotService != customService {
		t.Fatalf("resolved = (%q, %+v, %+v, %v), want the room provider", provider, gotAccount, gotService, err)
	}
	if gotAccount.ID == "azure-named" || gotAccount.Credentials.APIKey != "room-key" {
		t.Errorf("account = %+v, the platform Azure account must never serve BYOP", gotAccount)
	}
}

func TestNewAIAgentSpeechEvalProviderDisabledBypassesResolution(t *testing.T) {
	log := logrus.NewEntry(logrus.New())
	args := &AIAgentArgs{ServiceConfig: &insights.ServiceConfig{Options: map[string]interface{}{"speech_eval_model": "none"}}}
	if provider, err := newAIAgentSpeechEvalProvider(args, nil, log); err != nil || provider != nil {
		t.Fatalf("disabled provider = (%v, %v), want no provider and no resolution", provider, err)
	}

	args.ServiceConfig.Options["speech_eval_model"] = "gpt-audio-1.5"
	realtime := &fakeSpeechEvaluatorProvider{}
	if provider, err := newAIAgentSpeechEvalProvider(args, realtime, log); err != nil || provider != realtime {
		t.Fatalf("default provider = (%v, %v), want the realtime provider", provider, err)
	}

	args.ServiceConfig.Options["speech_eval_provider"] = "azure"
	if _, err := newAIAgentSpeechEvalProvider(args, realtime, log); err == nil {
		t.Fatal("a configured override without a usable account must fail instead of falling back silently")
	}
}

// fakeProviderWithoutAudio implements insights.Provider only.
type fakeProviderWithoutAudio struct{ fakeSummaryProvider }
