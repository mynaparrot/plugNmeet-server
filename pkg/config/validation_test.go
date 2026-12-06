package config

import (
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
)

func TestValidateAppConfigValidatesInsights(t *testing.T) {
	appCnf := &AppConfig{
		LivekitInfo: LivekitInfo{Host: "http://127.0.0.1:7880"},
		NatsInfo:    NatsInfo{NatsUrls: []string{"nats://127.0.0.1:4222"}},
		Insights: &insights.InsightsConfig{
			Enabled: true,
			Providers: map[insights.ProviderType][]insights.ProviderAccount{
				insights.ProviderOpenAI: {{ID: "account-1"}},
			},
			Services: map[insights.ServiceType]*insights.ServiceConfig{
				insights.ServiceTypeAIAgent: {
					Provider: insights.ProviderOpenAI,
					ID:       "account-1",
					Options:  map[string]interface{}{"realtime_model": "gpt-live-1"},
				},
			},
		},
	}

	if err := validateAppConfig(appCnf); err == nil {
		t.Fatal("expected the missing delegation_model to fail validation")
	}
}
