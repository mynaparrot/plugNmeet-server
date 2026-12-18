package models

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-protocol/utils"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
	"github.com/sirupsen/logrus"
)

// newAvatarTestConfig returns a server configuration whose ai_agent service and
// avatar account are fully usable.
func newAvatarTestConfig() *config.AppConfig {
	return &config.AppConfig{Insights: &insights.InsightsConfig{
		Enabled: true,
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderGoogle: {
				{ID: "gemini", Credentials: insights.CredentialsConfig{APIKey: "google-key"}},
			},
			insights.ProviderBeyondPresence: {
				{
					ID:          "avatar",
					Credentials: insights.CredentialsConfig{APIKey: "avatar-key"},
					Options:     map[string]interface{}{"avatar_id": "server-avatar"},
				},
			},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderGoogle,
				ID:       "gemini",
				Options: map[string]interface{}{
					"avatar_provider":   "beyond_presence",
					"avatar_account_id": "avatar",
				},
			},
		},
	}}
}

// avatarFeatures returns an agent feature set with an enabled avatar.
func avatarFeatures(avatar *plugnmeet.InsightsAIAgentAvatarConfig) *plugnmeet.InsightsAIAgentFeatures {
	return &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:      true,
		SystemPrompt: "teach",
		Topic:        "fractions",
		Avatar:       avatar,
	}
}

// An avatar needs the agent's own audio, so a room-managed E2EE key is not
// enough: the server can never read the media.
func TestValidateAIAgentFeaturesRefusesAvatarWithE2EE(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	m.appConfig = newAvatarTestConfig()

	e2ee := &plugnmeet.EndToEndEncryptionFeatures{IsEnabled: true}
	features := avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Provider:  ptrTo("beyond_presence"),
		AvatarId:  ptrTo("avatar-1"),
		ApiKey:    ptrTo("avatar-secret"),
	})
	if err := m.ValidateAIAgentFeatures(features, e2ee, true, m.logger); !errors.Is(err, config.ErrAIAgentE2EEUnsupported) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentE2EEUnsupported)
	}

	// without the avatar the room-managed key stays acceptable
	features.Avatar = nil
	if err := m.ValidateAIAgentFeatures(features, e2ee, true, m.logger); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// a self-inserted per-device key is refused on its own: the server can never
	// read the media, with or without an avatar
	selfInsert := &plugnmeet.EndToEndEncryptionFeatures{IsEnabled: true, EnabledSelfInsertEncryptionKey: true}
	if err := m.ValidateAIAgentFeatures(features, selfInsert, true, m.logger); !errors.Is(err, config.ErrAIAgentE2EEUnsupported) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentE2EEUnsupported)
	}
}

func TestNormalizeAIAgentAvatarConfig(t *testing.T) {
	longID := strings.Repeat("a", aiAgentAvatarMaxID+20)
	out := insightsservice.NormalizeAIAgentAvatarConfig(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled:        true,
		Provider:         ptrTo("  Beyond_Presence  "),
		AvatarId:         ptrTo("  " + longID + "  "),
		MaxAvatarMinutes: ptrTo(uint32(1000)),
		ApiKey:           ptrTo("  avatar-secret  "),
		Endpoint:         ptrTo("  https://avatar-gw.example.com  "),
		AuthHeader:       ptrTo("  x-gateway-key  "),
	})
	if out.GetProvider() != "beyond_presence" {
		t.Errorf("provider = %q, want it lowercased and trimmed", out.GetProvider())
	}
	if got := len([]rune(out.GetAvatarId())); got != aiAgentAvatarMaxID {
		t.Errorf("avatar id length = %d, want the cap of %d", got, aiAgentAvatarMaxID)
	}
	if got := out.GetMaxAvatarMinutes(); got != aiAgentAvatarMaxMinutes {
		t.Errorf("max avatar minutes = %d, want the cap of %d", got, aiAgentAvatarMaxMinutes)
	}
	if out.GetApiKey() != "avatar-secret" {
		t.Errorf("api key = %q, want it trimmed", out.GetApiKey())
	}
	if out.GetEndpoint() != "https://avatar-gw.example.com" {
		t.Errorf("endpoint = %q, want it trimmed", out.GetEndpoint())
	}
	if out.GetAuthHeader() != "x-gateway-key" {
		t.Errorf("auth header = %q, want it trimmed", out.GetAuthHeader())
	}

	// the optional gateway fields are capped like the LLM provider ones
	capped := insightsservice.NormalizeAIAgentAvatarConfig(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled:  true,
		Endpoint:   ptrTo(strings.Repeat("e", aiAgentCustomProviderMaxEndpoint+50)),
		AuthHeader: ptrTo(strings.Repeat("h", aiAgentCustomProviderMaxHeader+50)),
	})
	if got := len([]rune(capped.GetEndpoint())); got != aiAgentCustomProviderMaxEndpoint {
		t.Errorf("endpoint length = %d, want the cap of %d", got, aiAgentCustomProviderMaxEndpoint)
	}
	if got := len([]rune(capped.GetAuthHeader())); got != aiAgentCustomProviderMaxHeader {
		t.Errorf("auth header length = %d, want the cap of %d", got, aiAgentCustomProviderMaxHeader)
	}

	// a disabled or missing avatar config is dropped, never kept around
	if insightsservice.NormalizeAIAgentAvatarConfig(nil) != nil {
		t.Error("a missing avatar must stay nil")
	}
	if out := insightsservice.NormalizeAIAgentAvatarConfig(&plugnmeet.InsightsAIAgentAvatarConfig{AvatarId: ptrTo("avatar-1")}); out != nil {
		t.Errorf("avatar = %+v, want a disabled one dropped", out)
	}
	// optional leftovers are dropped instead of sent empty
	sparse := insightsservice.NormalizeAIAgentAvatarConfig(&plugnmeet.InsightsAIAgentAvatarConfig{IsEnabled: true})
	if sparse.GetProvider() != "" || sparse.AvatarId != nil || sparse.ApiKey != nil ||
		sparse.Endpoint != nil || sparse.AuthHeader != nil {
		t.Errorf("avatar = %+v, want the empty optional fields dropped", sparse)
	}
	blank := insightsservice.NormalizeAIAgentAvatarConfig(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled:  true,
		Endpoint:   ptrTo("   "),
		AuthHeader: ptrTo("   "),
	})
	if blank.Endpoint != nil || blank.AuthHeader != nil {
		t.Errorf("avatar = %+v, want the blank gateway fields dropped", blank)
	}
}

// The avatar key never travels with the metadata: it is stored next to the LLM
// provider, in the same room key, and stripped like any other secret.
func TestPrepareRoomCustomProviderStripsAvatarKey(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()
	roomId := "room-avatar"

	features := &plugnmeet.InsightsAIAgentFeatures{
		MaxSessionSeconds: 1800,
		Avatar: &plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled:  true,
			Provider:   ptrTo("  Anam  "),
			ApiKey:     ptrTo("  avatar-secret  "),
			Endpoint:   ptrTo("  https://avatar-gw.example.com  "),
			AuthHeader: ptrTo("  x-gateway-key  "),
		},
	}
	m.PrepareRoomCustomProvider(ctx, roomId, features)
	if features.GetAvatar().ApiKey != nil {
		t.Fatal("the avatar key must be stripped from the features")
	}
	if features.GetAvatar().Endpoint != nil || features.GetAvatar().AuthHeader != nil {
		t.Fatal("the avatar gateway overrides must be stripped from the features")
	}
	stored, err := m.redisService.LoadAIAgentCustomProvider(ctx, roomId)
	if err != nil || stored == nil {
		t.Fatalf("stored = %+v (err %v)", stored, err)
	}
	if stored.AvatarAPIKey != "avatar-secret" {
		t.Errorf("stored avatar key = %q, want the trimmed key", stored.AvatarAPIKey)
	}
	if stored.AvatarProvider != "anam" {
		t.Errorf("stored avatar provider = %q, want it lowercased and trimmed", stored.AvatarProvider)
	}
	if stored.AvatarEndpoint != "https://avatar-gw.example.com" {
		t.Errorf("stored avatar endpoint = %q, want the trimmed one", stored.AvatarEndpoint)
	}
	if stored.AvatarAuthHeader != "x-gateway-key" {
		t.Errorf("stored avatar auth header = %q, want the trimmed one", stored.AvatarAuthHeader)
	}
	// an avatar-only room stores no LLM provider
	if stored.Provider != "" || stored.APIKey != "" {
		t.Errorf("stored provider = %q/%q, want none", stored.Provider, stored.APIKey)
	}
	if m.loadRoomCustomProvider(ctx, roomId) != nil {
		t.Error("an avatar key alone must not count as an LLM provider")
	}

	// the LLM provider and the avatar key share the room key
	m.PrepareRoomCustomProvider(ctx, roomId, &plugnmeet.InsightsAIAgentFeatures{
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{Provider: "google", ApiKey: "google-key"},
		Avatar:         &plugnmeet.InsightsAIAgentAvatarConfig{IsEnabled: true, ApiKey: ptrTo("avatar-secret")},
	})
	stored, err = m.redisService.LoadAIAgentCustomProvider(ctx, roomId)
	if err != nil || stored == nil {
		t.Fatalf("stored = %+v (err %v)", stored, err)
	}
	if stored.APIKey != "google-key" || stored.AvatarAPIKey != "avatar-secret" {
		t.Errorf("stored = %+v, want both keys", stored)
	}

	// an avatar gateway override alone is enough to keep the configuration
	m.PrepareRoomCustomProvider(ctx, "room-avatar-endpoint-only", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Endpoint:  ptrTo("https://avatar-gw.example.com"),
	}))
	if stored, err := m.redisService.LoadAIAgentCustomProvider(ctx, "room-avatar-endpoint-only"); err != nil ||
		stored == nil || stored.AvatarEndpoint != "https://avatar-gw.example.com" {
		t.Fatalf("stored = %+v (err %v), want the avatar endpoint kept", stored, err)
	}

	// a reused room id created without any secret drops both
	m.PrepareRoomCustomProvider(ctx, roomId, &plugnmeet.InsightsAIAgentFeatures{})
	if stored, err := m.redisService.LoadAIAgentCustomProvider(ctx, roomId); err != nil || stored != nil {
		t.Fatalf("stored = %+v (err %v), want it deleted", stored, err)
	}
}

func TestResolveAIAgentAvatarConfig(t *testing.T) {
	ctx := context.Background()
	newModel := func() *AIAgentModel {
		m := newAIAgentTestModel(newAIAgentTestRedis(t))
		m.appConfig = newAvatarTestConfig()
		return m
	}
	byok := &plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled:  true,
		Provider:   ptrTo("Anam"),
		AvatarId:   ptrTo(" avatar-1 "),
		ApiKey:     ptrTo(" avatar-secret "),
		Endpoint:   ptrTo(" https://avatar-gw.example.com "),
		AuthHeader: ptrTo(" x-gateway-key "),
	}

	m := newModel()
	provider, avatarID, apiKey, endpoint, authHeader, isCustom, err := m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(byok))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if provider != insights.ProviderAnam || avatarID != "avatar-1" || apiKey != "avatar-secret" ||
		endpoint != "https://avatar-gw.example.com" || authHeader != "x-gateway-key" || !isCustom {
		t.Errorf("resolved = %q/%q/%q/%q/%q custom=%v, want the room's own avatar", provider, avatarID, apiKey, endpoint, authHeader, isCustom)
	}

	// a stored key answers for an already created room, whose metadata is stripped
	roomId := "room-avatar-start"
	m.PrepareRoomCustomProvider(ctx, roomId, avatarFeatures(byok))
	stripped := avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Provider:  ptrTo("anam"),
		AvatarId:  ptrTo("avatar-1"),
	})
	if err := m.ValidateRoomAIAgentFeatures(ctx, roomId, stripped, nil, true, m.logger); err != nil {
		t.Fatalf("a stored avatar key must validate at start time: %v", err)
	}
	if _, _, apiKey, endpoint, authHeader, isCustom, err = m.resolveAIAgentAvatarConfig(ctx, roomId, stripped); err != nil ||
		apiKey != "avatar-secret" || endpoint != "https://avatar-gw.example.com" || authHeader != "x-gateway-key" || !isCustom {
		t.Errorf("resolved key=%q endpoint=%q header=%q custom=%v (err %v), want the stored ones", apiKey, endpoint, authHeader, isCustom, err)
	}
	// the stored provider answers for a request that carries none
	storedProviderFeatures := avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		AvatarId:  ptrTo("avatar-1"),
	})
	if provider, _, apiKey, _, _, isCustom, err = m.resolveAIAgentAvatarConfig(ctx, roomId, storedProviderFeatures); err != nil {
		t.Fatalf("a stored avatar provider must be honoured: %v", err)
	}
	if provider != insights.ProviderAnam || apiKey != "avatar-secret" || !isCustom {
		t.Errorf("resolved = %q/%q custom=%v, want the stored provider and key", provider, apiKey, isCustom)
	}
	// a room without a stored key falls back to nothing
	if _, _, _, _, _, _, err = m.resolveAIAgentAvatarConfig(ctx, "room-no-key", stripped); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
	}

	// everything may come from the server configuration
	_, _, _, _, _, isCustom, err = m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Provider:  ptrTo("beyond_presence"),
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if isCustom {
		t.Error("a server-configured avatar key is not a room key")
	}
	provider, avatarID, apiKey, endpoint, authHeader, _, err = m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{IsEnabled: true}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if provider != insights.ProviderBeyondPresence || avatarID != "server-avatar" || apiKey != "avatar-key" {
		t.Errorf("resolved = %q/%q/%q, want the server configuration", provider, avatarID, apiKey)
	}
	if endpoint != "" || authHeader != "" {
		t.Errorf("endpoint = %q header = %q, want the account to leave them unset", endpoint, authHeader)
	}

	// an unsupported provider is refused, even when it is configured
	m.appConfig.Insights.Providers[insights.ProviderSimli] = []insights.ProviderAccount{
		{ID: "avatar", Credentials: insights.CredentialsConfig{APIKey: "avatar-key"}},
	}
	if provider, _, _, _, _, _, err = m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Provider:  ptrTo("simli"),
		AvatarId:  ptrTo("avatar-1"),
	})); err != nil {
		t.Fatalf("simli must be accepted: %v", err)
	}
	if provider != insights.ProviderSimli {
		t.Errorf("provider = %q, want simli", provider)
	}
	if _, _, _, _, _, _, err = m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Provider:  ptrTo("unknown"),
	})); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
	}
	// a key with a trailing newline could inject a header
	if _, _, _, _, _, _, err = m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
		IsEnabled: true,
		Provider:  ptrTo("beyond_presence"),
		AvatarId:  ptrTo("avatar-1"),
		ApiKey:    ptrTo("avatar\r\nX-Evil: 1"),
	})); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
	}
	// a disabled avatar has nothing to resolve
	if _, _, _, _, _, _, err = m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(nil)); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
	}
}

// The gateway endpoint and the header carrying the key follow the same
// fallback order as the rest of the configuration and are validated wherever
// they come from.
func TestResolveAIAgentAvatarGatewayOverrides(t *testing.T) {
	ctx := context.Background()

	t.Run("request endpoint and header win", func(t *testing.T) {
		m := newAIAgentTestModel(newAIAgentTestRedis(t))
		m.appConfig = newAvatarTestConfig()
		_, _, _, endpoint, authHeader, _, err := m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled:  true,
			Provider:   ptrTo("beyond_presence"),
			AvatarId:   ptrTo("avatar-1"),
			ApiKey:     ptrTo("avatar-secret"),
			Endpoint:   ptrTo("https://avatar-gw.example.com"),
			AuthHeader: ptrTo("x-gateway-key"),
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if endpoint != "https://avatar-gw.example.com" || authHeader != "x-gateway-key" {
			t.Errorf("endpoint = %q header = %q, want the request overrides", endpoint, authHeader)
		}
	})

	t.Run("stored endpoint and header answer for a stripped room", func(t *testing.T) {
		m := newAIAgentTestModel(newAIAgentTestRedis(t))
		m.appConfig = newAvatarTestConfig()
		roomId := "room-avatar-gateway"
		m.PrepareRoomCustomProvider(ctx, roomId, avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled:  true,
			Provider:   ptrTo("beyond_presence"),
			AvatarId:   ptrTo("avatar-1"),
			ApiKey:     ptrTo("avatar-secret"),
			Endpoint:   ptrTo("https://avatar-gw.example.com"),
			AuthHeader: ptrTo("x-gateway-key"),
		}))
		_, _, _, endpoint, authHeader, _, err := m.resolveAIAgentAvatarConfig(ctx, roomId, avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled: true,
			AvatarId:  ptrTo("avatar-1"),
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if endpoint != "https://avatar-gw.example.com" || authHeader != "x-gateway-key" {
			t.Errorf("endpoint = %q header = %q, want the stored ones", endpoint, authHeader)
		}
	})

	t.Run("server account is the last resort", func(t *testing.T) {
		m := newAIAgentTestModel(newAIAgentTestRedis(t))
		cfg := newAvatarTestConfig()
		cfg.Insights.Providers[insights.ProviderBeyondPresence] = []insights.ProviderAccount{
			{
				ID:          "avatar",
				Credentials: insights.CredentialsConfig{APIKey: "avatar-key"},
				Options: map[string]interface{}{
					"avatar_id":   "server-avatar",
					"endpoint":    "https://account-gw.example.com",
					"auth_header": "Authorization",
				},
			},
		}
		m.appConfig = cfg
		_, _, _, endpoint, authHeader, _, err := m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled: true,
			Provider:  ptrTo("beyond_presence"),
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if endpoint != "https://account-gw.example.com" || authHeader != "Authorization" {
			t.Errorf("endpoint = %q header = %q, want the account ones", endpoint, authHeader)
		}
	})

	t.Run("unsafe endpoint and header are refused", func(t *testing.T) {
		tests := []struct {
			name   string
			avatar *plugnmeet.InsightsAIAgentAvatarConfig
		}{
			{
				name: "plain http endpoint",
				avatar: &plugnmeet.InsightsAIAgentAvatarConfig{
					IsEnabled: true,
					Provider:  ptrTo("beyond_presence"),
					AvatarId:  ptrTo("avatar-1"),
					ApiKey:    ptrTo("avatar-secret"),
					Endpoint:  ptrTo("http://avatar-gw.example.com"),
				},
			},
			{
				name: "internal ip endpoint",
				avatar: &plugnmeet.InsightsAIAgentAvatarConfig{
					IsEnabled: true,
					Provider:  ptrTo("beyond_presence"),
					AvatarId:  ptrTo("avatar-1"),
					ApiKey:    ptrTo("avatar-secret"),
					Endpoint:  ptrTo("https://10.0.0.5"),
				},
			},
			{
				name: "endpoint with credentials",
				avatar: &plugnmeet.InsightsAIAgentAvatarConfig{
					IsEnabled: true,
					Provider:  ptrTo("beyond_presence"),
					AvatarId:  ptrTo("avatar-1"),
					ApiKey:    ptrTo("avatar-secret"),
					Endpoint:  ptrTo("https://user:pass@avatar-gw.example.com"),
				},
			},
			{
				name: "host header",
				avatar: &plugnmeet.InsightsAIAgentAvatarConfig{
					IsEnabled:  true,
					Provider:   ptrTo("beyond_presence"),
					AvatarId:   ptrTo("avatar-1"),
					ApiKey:     ptrTo("avatar-secret"),
					AuthHeader: ptrTo("Host"),
				},
			},
			{
				name: "header with a colon",
				avatar: &plugnmeet.InsightsAIAgentAvatarConfig{
					IsEnabled:  true,
					Provider:   ptrTo("beyond_presence"),
					AvatarId:   ptrTo("avatar-1"),
					ApiKey:     ptrTo("avatar-secret"),
					AuthHeader: ptrTo("X-Evil: 1"),
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				m := newAIAgentTestModel(newAIAgentTestRedis(t))
				m.appConfig = newAvatarTestConfig()
				if _, _, _, _, _, _, err := m.resolveAIAgentAvatarConfig(ctx, "", avatarFeatures(tt.avatar)); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
					t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
				}
			})
		}
	})

	t.Run("unsafe stored values are refused too", func(t *testing.T) {
		m := newAIAgentTestModel(newAIAgentTestRedis(t))
		m.appConfig = newAvatarTestConfig()
		roomId := "room-avatar-stored-unsafe"
		// the stored configuration is written directly: it can predate a rule
		if err := m.redisService.SaveAIAgentCustomProvider(ctx, roomId, insightsstore.AIAgentCustomProviderConfig{
			AvatarProvider:   "beyond_presence",
			AvatarAPIKey:     "avatar-secret",
			AvatarEndpoint:   "https://10.0.0.5",
			AvatarAuthHeader: "Host",
		}, time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, _, _, err := m.resolveAIAgentAvatarConfig(ctx, roomId, avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled: true,
			AvatarId:  ptrTo("avatar-1"),
		})); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
			t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
		}
	})
}

func TestValidateAIAgentFeaturesAvatarRules(t *testing.T) {
	newModel := func(insightsCfg *insights.InsightsConfig) *AIAgentModel {
		m := newAIAgentTestModel(newAIAgentTestRedis(t))
		m.appConfig = &config.AppConfig{Insights: insightsCfg}
		return m
	}

	valid := func() *plugnmeet.InsightsAIAgentAvatarConfig {
		return &plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled: true,
			Provider:  ptrTo("beyond_presence"),
			AvatarId:  ptrTo("avatar-1"),
			ApiKey:    ptrTo("avatar-secret"),
		}
	}

	t.Run("valid byok avatar", func(t *testing.T) {
		// the room brings both the LLM provider and the avatar key
		m := newModel(nil)
		features := avatarFeatures(valid())
		features.CustomProvider = &plugnmeet.InsightsAIAgentCustomProvider{Provider: "google", ApiKey: "google-key"}
		if err := m.ValidateAIAgentFeatures(features, nil, true, m.logger); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("valid server configured avatar", func(t *testing.T) {
		m := newModel(newAvatarTestConfig().Insights)
		// nothing but the switch: provider, avatar id and key all come from config
		if err := m.ValidateAIAgentFeatures(avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{IsEnabled: true}), nil, true, m.logger); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("unknown provider", func(t *testing.T) {
		m := newModel(newAvatarTestConfig().Insights)
		avatar := valid()
		avatar.Provider = ptrTo("not_a_provider")
		if err := m.ValidateAIAgentFeatures(avatarFeatures(avatar), nil, true, m.logger); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
			t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
		}
	})

	t.Run("missing avatar id", func(t *testing.T) {
		m := newModel(newAvatarTestConfig().Insights)
		avatar := valid()
		avatar.AvatarId = nil
		// the server account of beyond_presence carries an avatar id, so the
		// provider itself has to be unconfigured too
		m.appConfig.Insights.Providers[insights.ProviderBeyondPresence] = []insights.ProviderAccount{
			{ID: "avatar", Credentials: insights.CredentialsConfig{APIKey: "avatar-key"}},
		}
		if err := m.ValidateAIAgentFeatures(avatarFeatures(avatar), nil, true, m.logger); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
			t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
		}
	})

	t.Run("missing api key", func(t *testing.T) {
		m := newModel(newAvatarTestConfig().Insights)
		m.appConfig.Insights.Providers[insights.ProviderBeyondPresence] = []insights.ProviderAccount{
			{ID: "avatar", Options: map[string]interface{}{"avatar_id": "server-avatar"}},
		}
		avatar := valid()
		avatar.ApiKey = nil
		if err := m.ValidateAIAgentFeatures(avatarFeatures(avatar), nil, true, m.logger); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
			t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
		}
	})

	t.Run("no avatar account and no key", func(t *testing.T) {
		m := newModel(newAvatarTestConfig().Insights)
		delete(m.appConfig.Insights.Providers, insights.ProviderBeyondPresence)
		if err := m.ValidateAIAgentFeatures(avatarFeatures(&plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled: true,
			Provider:  ptrTo("beyond_presence"),
			AvatarId:  ptrTo("avatar-1"),
		}), nil, true, m.logger); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
			t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
		}
	})
}

// A generic avatar provider needs the endpoint of its server, and a websocket
// endpoint is checked through the https form of the same URL.
func TestResolveAIAgentAvatarConfigGenericProviders(t *testing.T) {
	ctx := context.Background()
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	m.appConfig = newAvatarTestConfig()

	features := func(provider, endpoint string) *plugnmeet.InsightsAIAgentFeatures {
		avatar := &plugnmeet.InsightsAIAgentAvatarConfig{
			IsEnabled: true,
			Provider:  ptrTo(provider),
			AvatarId:  ptrTo("avatar-1"),
			ApiKey:    ptrTo("avatar-secret"),
		}
		if endpoint != "" {
			avatar.Endpoint = ptrTo(endpoint)
		}
		return avatarFeatures(avatar)
	}

	for _, provider := range []insights.ProviderType{insights.ProviderLiveKitDataStream, insights.ProviderWebSocket} {
		if _, _, _, _, _, _, err := m.resolveAIAgentAvatarConfig(ctx, "", features(string(provider), "")); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
			t.Errorf("%s without endpoint: err = %v, want %v", provider, err, config.ErrAIAgentInvalidRequest)
		}
	}

	provider, _, _, endpoint, _, _, err := m.resolveAIAgentAvatarConfig(ctx, "", features("websocket", "wss://8.8.8.8/avatar"))
	if err != nil || provider != insights.ProviderWebSocket || endpoint != "wss://8.8.8.8/avatar" {
		t.Errorf("resolved = %q/%q (err %v), want the websocket endpoint kept", provider, endpoint, err)
	}

	// the same host check refuses a wss endpoint on a private address
	if _, _, _, _, _, _, err := m.resolveAIAgentAvatarConfig(ctx, "", features("websocket", "wss://127.0.0.1/avatar")); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Errorf("private wss endpoint: err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
	}

	// heygen has a base URL of its own, so it needs no endpoint
	if provider, _, _, _, _, _, err := m.resolveAIAgentAvatarConfig(ctx, "", features("heygen", "")); err != nil || provider != insights.ProviderHeyGen {
		t.Errorf("heygen resolved = %q (err %v), want the provider without an endpoint", provider, err)
	}
}

const (
	modeNormalRoom = plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_NORMAL_ROOM
	modeControlled = plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS
	modeOpenPerUse = plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER
)

// agentFeatures builds the AI agent features of a room for the given mode.
func agentFeatures(isAllow bool, mode plugnmeet.AIAgentSessionMode, cfg *plugnmeet.AIAgentAutoSessionConfig) *plugnmeet.InsightsAIAgentFeatures {
	return &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:           isAllow,
		SystemPrompt:      "You are a tutor.",
		Topic:             "fractions",
		SessionMode:       mode,
		AutoSessionConfig: cfg,
	}
}

// agentRoomMetadata wraps features into the room metadata the helpers expect.
func agentRoomMetadata(features *plugnmeet.InsightsAIAgentFeatures) *plugnmeet.RoomMetadata {
	return &plugnmeet.RoomMetadata{RoomFeatures: &plugnmeet.RoomCreateFeatures{
		InsightsFeatures: &plugnmeet.InsightsFeatures{AiAgentFeatures: features},
	}}
}

func controlledConfig(ids ...string) *plugnmeet.AIAgentAutoSessionConfig {
	return &plugnmeet.AIAgentAutoSessionConfig{AllowedParticipantIds: ids}
}

func openPerUserConfig(maxConc uint32) *plugnmeet.AIAgentAutoSessionConfig {
	return &plugnmeet.AIAgentAutoSessionConfig{MaxConcurrentSessions: maxConc}
}

func TestNormalizeAIAgentFeaturesPerSessionMode(t *testing.T) {
	// a roster that is longer than the protocol's max_items cap
	ids := []string{" learner-1 ", "learner-1", "learner-2", "", "   "}
	for i := 0; i < aiAgentMaxAllowedParticipantIds+8; i++ {
		ids = append(ids, fmt.Sprintf("learner-%d", i))
	}

	t.Run("normal room drops the routing config", func(t *testing.T) {
		out := insightsservice.NormalizeAIAgentFeatures(&plugnmeet.InsightsAIAgentFeatures{
			IsAllow:           true,
			IsEnabled:         true,
			ActiveSessionId:   new("session-1"),
			SessionMode:       modeNormalRoom,
			AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{AllowedParticipantIds: ids},
		})

		if out.GetAutoSessionConfig() != nil {
			t.Fatalf("auto_session_config = %v, want nil", out.GetAutoSessionConfig())
		}
		if out.GetIsEnabled() || out.GetActiveSessionId() != "" {
			t.Errorf("runtime state is_enabled=%v active_session_id=%q, want both cleared", out.GetIsEnabled(), out.GetActiveSessionId())
		}
	})

	t.Run("controlled users keeps the cleaned roster only", func(t *testing.T) {
		out := insightsservice.NormalizeAIAgentFeatures(&plugnmeet.InsightsAIAgentFeatures{
			IsAllow:     true,
			SessionMode: modeControlled,
			AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{
				AllowedParticipantIds: ids,
				MaxConcurrentSessions: 5,
			},
		})

		got := out.GetAutoSessionConfig().GetAllowedParticipantIds()
		if len(got) != aiAgentMaxAllowedParticipantIds {
			t.Fatalf("allowed participant ids = %d, want the cap of %d", len(got), aiAgentMaxAllowedParticipantIds)
		}
		if got[0] != "learner-1" || got[1] != "learner-2" {
			t.Errorf("ids = %v, want the trimmed and deduped list to start with learner-1, learner-2", got)
		}
		if out.GetAutoSessionConfig().GetMaxConcurrentSessions() != 0 {
			t.Errorf("max_concurrent_sessions = %d, want it reset to 0 in controlled mode", out.GetAutoSessionConfig().GetMaxConcurrentSessions())
		}
		if out.GetAutoSessionConfig().AutoStartAgent == nil || !out.GetAutoSessionConfig().GetAutoStartAgent() {
			t.Error("auto_start_agent = nil/false, want the default true")
		}
	})

	t.Run("controlled users defaults the config in", func(t *testing.T) {
		out := insightsservice.NormalizeAIAgentFeatures(agentFeatures(true, modeControlled, nil))

		if out.GetAutoSessionConfig() == nil {
			t.Fatal("auto_session_config = nil, want it created")
		}
		if !out.GetAutoSessionConfig().GetAutoStartAgent() {
			t.Error("auto_start_agent = false, want the default true")
		}
	})

	t.Run("open per user drops the roster and keeps the limit", func(t *testing.T) {
		out := insightsservice.NormalizeAIAgentFeatures(&plugnmeet.InsightsAIAgentFeatures{
			IsAllow:     true,
			SessionMode: modeOpenPerUse,
			AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{
				AllowedParticipantIds: []string{"u1", "u2"},
				MaxConcurrentSessions: 4,
			},
		})

		if got := out.GetAutoSessionConfig().GetAllowedParticipantIds(); got != nil {
			t.Errorf("allowed participant ids = %v, want nil in open-per-user mode", got)
		}
		if got := out.GetAutoSessionConfig().GetMaxConcurrentSessions(); got != 4 {
			t.Errorf("max_concurrent_sessions = %d, want the host value 4", got)
		}
		if !out.GetAutoSessionConfig().GetAutoStartAgent() {
			t.Error("auto_start_agent = false, want the default true")
		}
	})

	t.Run("open per user above the cap is clamped", func(t *testing.T) {
		out := insightsservice.NormalizeAIAgentFeatures(agentFeatures(true, modeOpenPerUse, openPerUserConfig(utils.AIAgentMaxConcurrentSessionsCap+1)))

		if got := out.GetAutoSessionConfig().GetMaxConcurrentSessions(); got != utils.AIAgentMaxConcurrentSessionsCap {
			t.Errorf("max_concurrent_sessions = %d, want the cap of %d", got, utils.AIAgentMaxConcurrentSessionsCap)
		}
	})

	t.Run("an explicit auto_start_agent false is kept", func(t *testing.T) {
		for _, mode := range []plugnmeet.AIAgentSessionMode{modeControlled, modeOpenPerUse} {
			out := insightsservice.NormalizeAIAgentFeatures(&plugnmeet.InsightsAIAgentFeatures{
				IsAllow:     true,
				SessionMode: mode,
				AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{
					AllowedParticipantIds: []string{"u1"},
					AutoStartAgent:        new(false),
				},
			})
			if out.GetAutoSessionConfig().GetAutoStartAgent() {
				t.Errorf("%s: auto_start_agent = true, want the host value false", mode)
			}
		}
	})
}

func TestAIAgentSessionModeHelpers(t *testing.T) {
	t.Run("allowed participant ids", func(t *testing.T) {
		if got := insightsservice.AIAgentAllowedParticipantIds(nil); got != nil {
			t.Errorf("nil features = %v, want nil", got)
		}
		if got := insightsservice.AIAgentAllowedParticipantIds(agentFeatures(true, modeNormalRoom, controlledConfig("u1"))); got != nil {
			t.Errorf("normal room = %v, want nil", got)
		}
		if got := insightsservice.AIAgentAllowedParticipantIds(agentFeatures(true, modeOpenPerUse, controlledConfig("u1"))); got != nil {
			t.Errorf("open per user = %v, want nil", got)
		}
		got := insightsservice.AIAgentAllowedParticipantIds(agentFeatures(true, modeControlled, controlledConfig("u1", "u2")))
		if len(got) != 2 || got[0] != "u1" || got[1] != "u2" {
			t.Errorf("controlled users = %v, want [u1 u2]", got)
		}
	})

	t.Run("max concurrent sessions", func(t *testing.T) {
		if got := insightsservice.AIAgentMaxConcurrentSessions(nil); got != 0 {
			t.Errorf("nil features = %d, want 0", got)
		}
		if got := insightsservice.AIAgentMaxConcurrentSessions(agentFeatures(true, modeNormalRoom, openPerUserConfig(3))); got != 0 {
			t.Errorf("normal room = %d, want 0", got)
		}
		if got := insightsservice.AIAgentMaxConcurrentSessions(agentFeatures(true, modeControlled, openPerUserConfig(3))); got != 0 {
			t.Errorf("controlled users = %d, want 0", got)
		}
		if got := insightsservice.AIAgentMaxConcurrentSessions(agentFeatures(true, modeOpenPerUse, openPerUserConfig(3))); got != 3 {
			t.Errorf("open per user = %d, want 3", got)
		}
	})

	t.Run("auto start", func(t *testing.T) {
		if insightsservice.AIAgentAutoStart(nil) {
			t.Error("nil features = true, want false")
		}
		if insightsservice.AIAgentAutoStart(agentFeatures(true, modeNormalRoom, nil)) {
			t.Error("normal room = true, want false (an admin starts the agent explicitly)")
		}
		for _, mode := range []plugnmeet.AIAgentSessionMode{modeControlled, modeOpenPerUse} {
			if !insightsservice.AIAgentAutoStart(agentFeatures(true, mode, nil)) {
				t.Errorf("%s: auto start = false, want the default true", mode)
			}
			if insightsservice.AIAgentAutoStart(agentFeatures(true, mode, &plugnmeet.AIAgentAutoSessionConfig{AutoStartAgent: new(false)})) {
				t.Errorf("%s: auto start = true, want the host value false", mode)
			}
			if !insightsservice.AIAgentAutoStart(agentFeatures(true, mode, &plugnmeet.AIAgentAutoSessionConfig{})) {
				t.Errorf("%s: auto start = false for an empty config, want the default true", mode)
			}
		}
	})
}

func TestIsAutoPerUserAISessionRoom(t *testing.T) {
	tests := []struct {
		name     string
		features *plugnmeet.InsightsAIAgentFeatures
		want     bool
	}{
		{name: "no features", features: nil, want: false},
		{name: "agent not allowed", features: agentFeatures(false, modeOpenPerUse, nil), want: false},
		{name: "normal room", features: agentFeatures(true, modeNormalRoom, nil), want: false},
		{name: "controlled with one user", features: agentFeatures(true, modeControlled, controlledConfig("u1")), want: true},
		{name: "controlled with two users", features: agentFeatures(true, modeControlled, controlledConfig("u1", "u2")), want: true},
		{name: "controlled without users", features: agentFeatures(true, modeControlled, controlledConfig()), want: false},
		{name: "controlled without a config", features: agentFeatures(true, modeControlled, nil), want: false},
		{name: "open per user", features: agentFeatures(true, modeOpenPerUse, nil), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := insightsservice.IsAutoPerUserAISessionRoom(tt.features); got != tt.want {
				t.Fatalf("insightsservice.IsAutoPerUserAISessionRoom() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEffectiveMaxAISessions(t *testing.T) {
	withBreakouts := func(allowedRooms uint32, features *plugnmeet.InsightsAIAgentFeatures) *plugnmeet.RoomMetadata {
		return &plugnmeet.RoomMetadata{RoomFeatures: &plugnmeet.RoomCreateFeatures{
			BreakoutRoomFeatures: &plugnmeet.BreakoutRoomFeatures{IsAllow: true, AllowedNumberRooms: allowedRooms},
			InsightsFeatures:     &plugnmeet.InsightsFeatures{AiAgentFeatures: features},
		}}
	}

	tests := []struct {
		name     string
		metadata *plugnmeet.RoomMetadata
		want     uint32
	}{
		{
			name:     "no features at all",
			metadata: &plugnmeet.RoomMetadata{},
			want:     utils.AIAgentMaxConcurrentSessionsCap,
		},
		{
			name:     "open per user uses its configured sessions",
			metadata: withBreakouts(10, agentFeatures(true, modeOpenPerUse, openPerUserConfig(3))),
			want:     3,
		},
		{
			name:     "allowed rooms below the sessions are ignored",
			metadata: withBreakouts(2, agentFeatures(true, modeOpenPerUse, openPerUserConfig(9))),
			want:     9,
		},
		{
			name:     "allowed rooms above the sessions are ignored",
			metadata: withBreakouts(20, agentFeatures(true, modeOpenPerUse, openPerUserConfig(2))),
			want:     2,
		},
		{
			name:     "open per user is capped by the server",
			metadata: withBreakouts(10, agentFeatures(true, modeOpenPerUse, openPerUserConfig(utils.AIAgentMaxConcurrentSessionsCap+4))),
			want:     utils.AIAgentMaxConcurrentSessionsCap,
		},
		{
			name:     "open per user without a limit gets the cap",
			metadata: withBreakouts(4, agentFeatures(true, modeOpenPerUse, nil)),
			want:     utils.AIAgentMaxConcurrentSessionsCap,
		},
		{
			name:     "a controlled roster gets the cap",
			metadata: withBreakouts(10, agentFeatures(true, modeControlled, controlledConfig("u1", "u2"))),
			want:     utils.AIAgentMaxConcurrentSessionsCap,
		},
		{
			name:     "a controlled roster ignores the allowed rooms",
			metadata: withBreakouts(2, agentFeatures(true, modeControlled, controlledConfig("u1", "u2"))),
			want:     utils.AIAgentMaxConcurrentSessionsCap,
		},
		{
			name:     "a normal room ignores the concurrent sessions",
			metadata: withBreakouts(4, agentFeatures(true, modeNormalRoom, openPerUserConfig(2))),
			want:     utils.AIAgentMaxConcurrentSessionsCap,
		},
		{
			name: "a room without breakout features gets the cap",
			metadata: &plugnmeet.RoomMetadata{RoomFeatures: &plugnmeet.RoomCreateFeatures{
				InsightsFeatures: &plugnmeet.InsightsFeatures{AiAgentFeatures: agentFeatures(true, modeControlled, controlledConfig("u1"))},
			}},
			want: utils.AIAgentMaxConcurrentSessionsCap,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := effectiveMaxAISessions(tt.metadata); got != tt.want {
				t.Fatalf("effectiveMaxAISessions() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestContainsUserId(t *testing.T) {
	ids := []string{"a", "b"}
	if !containsUserId(ids, "b") {
		t.Error("containsUserId() = false for a listed id")
	}
	if containsUserId(ids, "c") {
		t.Error("containsUserId() = true for an unlisted id")
	}
	if containsUserId(nil, "a") {
		t.Error("containsUserId() = true for an empty list")
	}
}

func TestIsOneOnOneAIAgentRoom(t *testing.T) {
	breakout := func(meta *plugnmeet.RoomMetadata) *plugnmeet.RoomMetadata {
		meta.IsBreakoutRoom = true
		return meta
	}

	tests := []struct {
		name string
		meta *plugnmeet.RoomMetadata
		want bool
	}{
		{name: "no metadata", meta: nil, want: false},
		{name: "agent not allowed", meta: agentRoomMetadata(agentFeatures(false, modeControlled, controlledConfig("u1"))), want: false},
		{name: "breakout room with agent", meta: breakout(agentRoomMetadata(agentFeatures(true, modeControlled, controlledConfig("u1")))), want: true},
		{name: "breakout room without agent", meta: breakout(agentRoomMetadata(agentFeatures(false, modeNormalRoom, nil))), want: false},
		// a parent lobby never hosts a session, whatever its mode
		{name: "controlled lobby with one participant", meta: agentRoomMetadata(agentFeatures(true, modeControlled, controlledConfig("u1"))), want: false},
		{name: "controlled lobby with two participants", meta: agentRoomMetadata(agentFeatures(true, modeControlled, controlledConfig("u1", "u2"))), want: false},
		{name: "controlled lobby without participants", meta: agentRoomMetadata(agentFeatures(true, modeControlled, controlledConfig())), want: false},
		{name: "normal room", meta: agentRoomMetadata(agentFeatures(true, modeNormalRoom, nil)), want: false},
		{name: "parent lobby of per-user sessions", meta: agentRoomMetadata(agentFeatures(true, modeOpenPerUse, nil)), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := insightsservice.IsOneOnOneAIAgentRoom(tt.meta); got != tt.want {
				t.Fatalf("insightsservice.IsOneOnOneAIAgentRoom() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestIsInternalAgentPromotion locks in that AcquirePresenterForAgent can promote
// the agent inside a 1-on-1 agent room, while a human or a demotion stays blocked.
func TestIsInternalAgentPromotion(t *testing.T) {
	agentUserId := config.AgentUserUserIdPrefix + "ai_agent-uuid"

	tests := []struct {
		name string
		req  *plugnmeet.SwitchPresenterReq
		want bool
	}{
		{name: "agent promotes itself", req: &plugnmeet.SwitchPresenterReq{UserId: agentUserId, Task: plugnmeet.SwitchPresenterTask_PROMOTE}, want: true},
		{name: "tts agent promotes itself", req: &plugnmeet.SwitchPresenterReq{UserId: config.TTSAgentUserIdPrefix + "1", Task: plugnmeet.SwitchPresenterTask_PROMOTE}, want: true},
		{name: "ingress promotes itself", req: &plugnmeet.SwitchPresenterReq{UserId: config.IngressUserIdPrefix + "1", Task: plugnmeet.SwitchPresenterTask_PROMOTE}, want: true},
		{name: "human promotes itself", req: &plugnmeet.SwitchPresenterReq{UserId: "user-1", Task: plugnmeet.SwitchPresenterTask_PROMOTE}, want: false},
		{name: "agent demotes", req: &plugnmeet.SwitchPresenterReq{UserId: agentUserId, RequestedUserId: agentUserId, Task: plugnmeet.SwitchPresenterTask_DEMOTE}, want: false},
		// PROMOTE is the zero value of the enum.
		{name: "unset task is promote", req: &plugnmeet.SwitchPresenterReq{UserId: agentUserId}, want: true},
		{name: "nil request", req: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isInternalAgentPromotion(tt.req); got != tt.want {
				t.Fatalf("isInternalAgentPromotion() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestIsPerUserAISessionParent locks in that only the main room of an auto
// per-user AI session is treated as the owner of per-participant session rooms,
// so an unused pre-created room cannot keep it alive.
func TestIsPerUserAISessionParent(t *testing.T) {
	breakout := func(meta *plugnmeet.RoomMetadata) *plugnmeet.RoomMetadata {
		meta.IsBreakoutRoom = true
		return meta
	}

	tests := []struct {
		name string
		meta *plugnmeet.RoomMetadata
		want bool
	}{
		{name: "no metadata", meta: nil, want: false},
		{name: "controlled lobby with a roster", meta: agentRoomMetadata(agentFeatures(true, modeControlled, controlledConfig("u1"))), want: true},
		{name: "open per-user lobby", meta: agentRoomMetadata(agentFeatures(true, modeOpenPerUse, openPerUserConfig(3))), want: true},
		{name: "normal room", meta: agentRoomMetadata(agentFeatures(true, modeNormalRoom, nil)), want: false},
		{name: "agent not allowed", meta: agentRoomMetadata(agentFeatures(false, modeOpenPerUse, openPerUserConfig(3))), want: false},
		{name: "session room itself", meta: breakout(agentRoomMetadata(agentFeatures(true, modeOpenPerUse, openPerUserConfig(3)))), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := insightsservice.IsPerUserAISessionParent(tt.meta); got != tt.want {
				t.Fatalf("insightsservice.IsPerUserAISessionParent() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateAIAgentSessionMode(t *testing.T) {
	tests := []struct {
		name     string
		features *plugnmeet.InsightsAIAgentFeatures
		wantErr  error
	}{
		{name: "normal room", features: agentFeatures(true, modeNormalRoom, nil)},
		{name: "controlled users with a roster", features: agentFeatures(true, modeControlled, controlledConfig("u1"))},
		{
			name:     "controlled users without a roster",
			features: agentFeatures(true, modeControlled, nil),
			wantErr:  config.ErrAIAgentAllowedUsersRequired,
		},
		{
			name:     "controlled users with blank ids",
			features: agentFeatures(true, modeControlled, controlledConfig("  ", "")),
			wantErr:  config.ErrAIAgentAllowedUsersRequired,
		},
		{name: "open per user with a limit", features: agentFeatures(true, modeOpenPerUse, openPerUserConfig(3))},
		{name: "open per user at the cap", features: agentFeatures(true, modeOpenPerUse, openPerUserConfig(utils.AIAgentMaxConcurrentSessionsCap))},
		{
			name:     "open per user without a limit",
			features: agentFeatures(true, modeOpenPerUse, openPerUserConfig(0)),
			wantErr:  config.ErrAIAgentMaxConcurrentSessions,
		},
		{
			// the value is clamped by normalizeAIAgentAutoSessionConfig
			name:     "open per user above the cap",
			features: agentFeatures(true, modeOpenPerUse, openPerUserConfig(utils.AIAgentMaxConcurrentSessionsCap+1)),
		},
		{
			name:     "an unknown mode",
			features: agentFeatures(true, plugnmeet.AIAgentSessionMode(9), nil),
			wantErr:  config.ErrAIAgentInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := insightsservice.ValidateAIAgentSessionMode(tt.features, logrus.NewEntry(logrus.New()))
			if err != tt.wantErr {
				t.Fatalf("insightsservice.ValidateAIAgentSessionMode() = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestApplyAIAgentRoomDefaults(t *testing.T) {
	newRequest := func(features *plugnmeet.InsightsAIAgentFeatures) *plugnmeet.CreateRoomReq {
		return &plugnmeet.CreateRoomReq{Metadata: &plugnmeet.RoomMetadata{
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				BreakoutRoomFeatures: &plugnmeet.BreakoutRoomFeatures{IsAllow: false},
				InsightsFeatures:     &plugnmeet.InsightsFeatures{AiAgentFeatures: features},
			},
		}}
	}

	t.Run("a normal room only gets its breakout rooms enabled", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeNormalRoom, controlledConfig("u1", "u2")))
		req.Metadata.RoomFeatures.AllowWebcams = true
		req.Metadata.RoomFeatures.AllowScreenShare = true
		req.Metadata.RoomFeatures.AllowRaiseHand = new(true)
		req.Metadata.RoomFeatures.AllowReactions = new(true)
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		features := req.GetMetadata().GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
		if features.GetAutoSessionConfig() != nil {
			t.Errorf("auto_session_config = %v, want it dropped", features.GetAutoSessionConfig())
		}
		if req.GetMetadata().GetDefaultLockSettings() != nil {
			t.Error("default lock settings were applied to a normal room")
		}
		roomFeatures := req.GetMetadata().GetRoomFeatures()
		if !roomFeatures.GetAllowWebcams() || !roomFeatures.GetAllowScreenShare() ||
			!roomFeatures.GetAllowRaiseHand() || !roomFeatures.GetAllowReactions() {
			t.Errorf("room features = %v, want the host values untouched", roomFeatures)
		}
		if !req.GetMetadata().GetRoomFeatures().GetBreakoutRoomFeatures().GetIsAllow() {
			t.Error("breakout rooms = false, want them enabled for an AI agent room")
		}
	})

	t.Run("a controlled roster disables the unused room features", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeControlled, controlledConfig("u1")))
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		assertAIAgentSessionRoomFeatures(t, req.GetMetadata())
		if !req.GetMetadata().GetRoomFeatures().GetBreakoutRoomFeatures().GetIsAllow() {
			t.Error("breakout rooms = false, want them enabled for an AI agent room")
		}
	})

	t.Run("an agent writable notepad is pre-activated", func(t *testing.T) {
		features := agentFeatures(true, modeControlled, controlledConfig("u1"))
		features.AllowNotepadWrite = true
		req := newRequest(features)
		req.Metadata.RoomFeatures.SharedNotePadFeatures = &plugnmeet.SharedNotePadFeatures{IsAllow: true}
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		np := req.GetMetadata().GetRoomFeatures().GetSharedNotePadFeatures()
		if !np.GetIsActive() {
			t.Error("shared notepad is_active = false, want it pre-activated for the agent")
		}
		if np.GetNotePadId() == "" {
			t.Error("note_pad_id is empty, want a fresh pad id")
		}
		// it stays hidden until the agent opens or writes to it
		if np.GetVisible() {
			t.Error("shared notepad visible = true, want it hidden at session start")
		}
	})

	t.Run("a notepad the agent cannot write stays inactive", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeControlled, controlledConfig("u1")))
		req.Metadata.RoomFeatures.SharedNotePadFeatures = &plugnmeet.SharedNotePadFeatures{IsAllow: true}
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		if req.GetMetadata().GetRoomFeatures().GetSharedNotePadFeatures().GetIsActive() {
			t.Error("shared notepad is_active = true, want it untouched")
		}
	})

	t.Run("a disabled breakout room is enabled without a room limit", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeOpenPerUse, openPerUserConfig(2)))
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		assertAIAgentSessionRoomFeatures(t, req.GetMetadata())
		breakout := req.GetMetadata().GetRoomFeatures().GetBreakoutRoomFeatures()
		if !breakout.GetIsAllow() {
			t.Error("breakout rooms = false, want them enabled")
		}
		if breakout.GetAllowedNumberRooms() != 0 {
			t.Errorf("allowed_number_rooms = %d, want the host value 0 untouched", breakout.GetAllowedNumberRooms())
		}
	})

	t.Run("the host room limit is never touched", func(t *testing.T) {
		for _, allowed := range []uint32{2, 8} {
			req := newRequest(agentFeatures(true, modeOpenPerUse, openPerUserConfig(9)))
			req.Metadata.RoomFeatures.BreakoutRoomFeatures = &plugnmeet.BreakoutRoomFeatures{IsAllow: true, AllowedNumberRooms: allowed}
			(&RoomModel{}).applyAIAgentRoomDefaults(req)

			if got := req.GetMetadata().GetRoomFeatures().GetBreakoutRoomFeatures().GetAllowedNumberRooms(); got != allowed {
				t.Errorf("allowed_number_rooms = %d, want the host value %d", got, allowed)
			}
		}
	})

	t.Run("a breakout room keeps its features", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeOpenPerUse, openPerUserConfig(4)))
		req.Metadata.IsBreakoutRoom = true
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		if req.GetMetadata().GetRoomFeatures().GetBreakoutRoomFeatures().GetIsAllow() {
			t.Error("breakout rooms were enabled inside a breakout room")
		}
	})

	t.Run("an active waiting room is disabled", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeControlled, controlledConfig("u1")))
		req.Metadata.RoomFeatures.WaitingRoomFeatures = &plugnmeet.WaitingRoomFeatures{IsActive: true}
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		assertAIAgentSessionRoomFeatures(t, req.GetMetadata())
	})

	t.Run("an existing lock setting wins", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeControlled, controlledConfig("u1")))
		req.Metadata.DefaultLockSettings = &plugnmeet.LockSettings{LockWebcam: new(true)}
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		locks := req.GetMetadata().GetDefaultLockSettings()
		if !locks.GetLockWebcam() {
			t.Error("lock_webcam = false, want the host value true")
		}
		if !locks.GetLockPrivateChat() {
			t.Error("lock_private_chat = false, want the default true")
		}
	})

	t.Run("a host unlocked workspace is locked again", func(t *testing.T) {
		req := newRequest(agentFeatures(true, modeOpenPerUse, openPerUserConfig(2)))
		req.Metadata.DefaultLockSettings = &plugnmeet.LockSettings{
			LockWhiteboard:    new(false),
			LockSharedNotepad: new(false),
		}
		(&RoomModel{}).applyAIAgentRoomDefaults(req)

		locks := req.GetMetadata().GetDefaultLockSettings()
		if !locks.GetLockWhiteboard() {
			t.Error("lock_whiteboard = false, want the agent's locked default")
		}
		if !locks.GetLockSharedNotepad() {
			t.Error("lock_shared_notepad = false, want the agent's locked default")
		}
	})
}

// An agent that cannot write to the whiteboard never captures it and never asks
// for a drawing quota it could not fulfil, and a breakout child hides the board
// it would only inherit from its parent. The parent lobby keeps its whiteboard.
func TestApplyAIAgentSessionRoomFeaturesWhiteboardWrite(t *testing.T) {
	newMetadata := func(allowWrite bool, rules *plugnmeet.InsightsAIAgentActivityRules) *plugnmeet.RoomMetadata {
		features := agentFeatures(true, modeControlled, controlledConfig("u1"))
		features.AllowWhiteboardWrite = allowWrite
		features.AllowVisionCapture = true
		features.ActivityRules = rules

		return &plugnmeet.RoomMetadata{RoomFeatures: &plugnmeet.RoomCreateFeatures{
			WhiteboardFeatures: &plugnmeet.WhiteboardFeatures{IsAllow: true, Visible: true},
			InsightsFeatures:   &plugnmeet.InsightsFeatures{AiAgentFeatures: features},
		}}
	}

	t.Run("a read-only agent drops vision, the drawing quota and the breakout board", func(t *testing.T) {
		meta := newMetadata(false, &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: 2, MinQuizzes: 3})
		meta.IsBreakoutRoom = true

		applyAIAgentSessionRoomFeatures(meta)

		agent := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
		if agent.GetAllowVisionCapture() {
			t.Error("allow_vision_capture = true, want it disabled for a read-only agent")
		}
		if got := agent.GetActivityRules().GetMinWhiteboardDrawings(); got != 0 {
			t.Errorf("min_whiteboard_drawings = %d, want it reset to 0", got)
		}
		if got := agent.GetActivityRules().GetMinQuizzes(); got != 3 {
			t.Errorf("min_quizzes = %d, want the host value 3 untouched", got)
		}
		wb := meta.GetRoomFeatures().GetWhiteboardFeatures()
		if wb.GetIsAllow() || wb.GetVisible() {
			t.Errorf("whiteboard is_allow=%v visible=%v, want it disabled and hidden", wb.GetIsAllow(), wb.GetVisible())
		}
	})

	t.Run("a read-only agent keeps no activity rules", func(t *testing.T) {
		meta := newMetadata(false, nil)

		applyAIAgentSessionRoomFeatures(meta)

		if rules := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures().GetActivityRules(); rules != nil {
			t.Errorf("activity_rules = %+v, want nil: absent rules are never allocated", rules)
		}
	})

	t.Run("the parent lobby keeps its whiteboard", func(t *testing.T) {
		meta := newMetadata(false, &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: 2})

		applyAIAgentSessionRoomFeatures(meta)

		wb := meta.GetRoomFeatures().GetWhiteboardFeatures()
		if !wb.GetIsAllow() || !wb.GetVisible() {
			t.Errorf("whiteboard is_allow=%v visible=%v, want the parent lobby values kept", wb.GetIsAllow(), wb.GetVisible())
		}
		agent := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
		if agent.GetAllowVisionCapture() {
			t.Error("allow_vision_capture = true, want it disabled wherever the agent cannot write")
		}
		if got := agent.GetActivityRules().GetMinWhiteboardDrawings(); got != 0 {
			t.Errorf("min_whiteboard_drawings = %d, want it reset to 0", got)
		}
	})

	t.Run("a writable agent keeps vision, quota and board", func(t *testing.T) {
		meta := newMetadata(true, &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: 2})
		meta.IsBreakoutRoom = true

		applyAIAgentSessionRoomFeatures(meta)

		agent := meta.GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
		if !agent.GetAllowVisionCapture() {
			t.Error("allow_vision_capture = false, want the host value true")
		}
		if got := agent.GetActivityRules().GetMinWhiteboardDrawings(); got != 2 {
			t.Errorf("min_whiteboard_drawings = %d, want the host value 2", got)
		}
		wb := meta.GetRoomFeatures().GetWhiteboardFeatures()
		if !wb.GetIsAllow() || !wb.GetVisible() {
			t.Errorf("whiteboard is_allow=%v visible=%v, want the host values kept", wb.GetIsAllow(), wb.GetVisible())
		}
	})
}

// assertAIAgentSessionRoomFeatures checks the feature set an AI agent session
// room must carry: the unused features and the waiting room are disabled, and
// the private chat and both workspace surfaces are locked for everybody.
func assertAIAgentSessionRoomFeatures(t *testing.T, meta *plugnmeet.RoomMetadata) {
	t.Helper()
	rf := meta.GetRoomFeatures()
	if rf.GetAllowWebcams() {
		t.Error("allow_webcams = true, want it disabled")
	}
	if rf.GetWaitingRoomFeatures().GetIsActive() {
		t.Error("waiting_room_features.is_active = true, want it disabled")
	}
	if rf.GetAllowScreenShare() {
		t.Error("allow_screen_share = true, want it disabled")
	}
	if rf.GetAllowRaiseHand() {
		t.Error("allow_raise_hand = true, want it disabled")
	}
	if rf.GetAllowReactions() {
		t.Error("allow_reactions = true, want it disabled")
	}
	locks := meta.GetDefaultLockSettings()
	if !locks.GetLockPrivateChat() {
		t.Error("lock_private_chat = false, want it locked")
	}
	if locks.LockWhiteboard == nil || !locks.GetLockWhiteboard() {
		t.Error("lock_whiteboard = false, want it locked: only the agent hands out the pen")
	}
	if locks.LockSharedNotepad == nil || !locks.GetLockSharedNotepad() {
		t.Error("lock_shared_notepad = false, want it locked: only the agent hands out the pad")
	}
	if locks.GetLockWebcam() || locks.GetLockScreenSharing() {
		t.Errorf("locks = %v, want the webcam and screen share disabled via room features, not locked", locks)
	}
}

// TestPreviousSessionContextReachesTheInstruction locks in that the plain memory
// the start prepared becomes the boundary's memory block, and that a structured
// artifact the start never prepared stays out of the instruction.
func TestPreviousSessionContextReachesTheInstruction(t *testing.T) {
	boundary := insightsservice.BoundaryConfigFromFeatures(agentFeatures(true, modeControlled, controlledConfig("learner-1")))
	boundary.PreviousSessionSummary = aiSessionTestPrevCtx

	instruction := insightsservice.BuildLockedSystemInstruction(boundary)
	if !strings.Contains(instruction, aiSessionTestPrevCtx) {
		t.Errorf("instruction is missing the previous session context: %s", instruction)
	}
	if !strings.Contains(instruction, "PREVIOUS SESSION SUMMARY") {
		t.Error("instruction is missing the previous session summary block")
	}

	// A structured artifact the start never prepared never reaches the
	// instruction, neither known, unknown nor broken.
	for _, raw := range []string{
		`{"previous_session_context_prompt":"Stopped at exercise 3 of the fractions worksheet","exact_stopping_point":"exercise 3"}`,
		`{"foo":"bar"}`,
		`{"continuation":`,
	} {
		boundary.PreviousSessionSummary = raw
		instruction = insightsservice.BuildLockedSystemInstruction(boundary)
		if strings.Contains(instruction, raw) || strings.Contains(instruction, "PREVIOUS_SESSION_SUMMARY") {
			t.Errorf("instruction leaked the raw JSON %q: %s", raw, instruction)
		}
	}

	// Plain LMS text is never truncated, however long it is.
	long := strings.Repeat("We covered equivalent fractions. ", 300)
	boundary.PreviousSessionSummary = long
	instruction = insightsservice.BuildLockedSystemInstruction(boundary)
	if !strings.Contains(instruction, strings.TrimSpace(long)) {
		t.Error("the instruction truncated the plain previous session context")
	}
}

// TestPreparedPreviousSessionContextReachesTheInstruction locks in the path the
// start takes: the compiled memory, and never the artifact it came from, is what
// the Live instruction carries.
func TestPreparedPreviousSessionContextReachesTheInstruction(t *testing.T) {
	long := strings.Repeat("the participant asked why the pieces must match. ", 200)
	raw := fmt.Sprintf(`{"next_session_focus":"Finish adding fractions.","previous_session_context_prompt":%q}`, long)

	// No summarize model is configured for this room, so the record's own fields
	// are the memory.
	memory, promptTokens, completionTokens, err := insightsservice.PreparePreviousSessionContext(context.Background(), raw, nil, "")
	if err != nil {
		t.Fatalf("PreparePreviousSessionContext: %v", err)
	}
	if promptTokens != 0 || completionTokens != 0 {
		t.Errorf("tokens = (%d, %d), want none without a model call", promptTokens, completionTokens)
	}

	boundary := insightsservice.BoundaryConfigFromFeatures(agentFeatures(true, modeControlled, controlledConfig("learner-1")))
	boundary.PreviousSessionSummary = memory
	instruction := insightsservice.BuildLockedSystemInstruction(boundary)
	for _, want := range []string{
		"Next session focus: Finish adding fractions.",
		"Previous session summary: " + strings.TrimSpace(long),
		"Session Continuation Rule:",
	} {
		if !strings.Contains(instruction, want) {
			t.Errorf("instruction is missing %q", want)
		}
	}
	for _, unwanted := range []string{"next_session_focus", "previous_session_context_prompt", `{"`} {
		if strings.Contains(instruction, unwanted) {
			t.Errorf("instruction leaked the raw artifact (%q)", unwanted)
		}
	}
}

// TestStartRefusesAnUnrecoverablePreviousSessionContext locks in that the agent
// never joins when the earlier session's memory can be neither summarized nor
// recovered from the record itself: the participant can press Start again.
func TestStartRefusesAnUnrecoverablePreviousSessionContext(t *testing.T) {
	meta := &plugnmeet.RoomMetadata{
		IsBreakoutRoom: true,
		RoomFeatures: &plugnmeet.RoomCreateFeatures{
			InsightsFeatures: &plugnmeet.InsightsFeatures{
				IsAllow:         true,
				AiAgentFeatures: agentFeatures(true, modeControlled, controlledConfig("learner-1")),
			},
		},
	}
	m, js := newWorkspaceUnlockTestModel(t, meta)
	// The raw record has memory, but no summarize_model serves the room and the
	// record carries no focus or briefing to fall back on.
	m.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{
		Enabled: true,
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderGoogle: {{ID: "gemini", Credentials: insights.CredentialsConfig{APIKey: "google-key"}}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {Provider: insights.ProviderGoogle, ID: "gemini"},
		},
	}}

	ctx := context.Background()
	const raw = `{"what_was_covered":["halves"]}`
	if err := m.redisService.SaveAIAgentPreviousSessionContext(ctx, "room-1", "", raw); err != nil {
		t.Fatalf("could not store the previous session context: %v", err)
	}

	if err := m.Start(ctx, "room-1", &plugnmeet.AIAgentStartReq{}); !errors.Is(err, config.ErrAIAgentGeneric) {
		t.Fatalf("err = %v, want the start refused", err)
	}
	if js.publishedWith(config.AgentUserUserIdPrefix) {
		t.Error("the agent was added to the room although the start was refused")
	}
	// The stored context survives, so the next Start reads the same record.
	if got, err := m.redisService.GetAIAgentPreviousSessionContext(ctx, "room-1", "learner-1"); err != nil || got != raw {
		t.Errorf("context = %q (err %v), want it kept for the retry", got, err)
	}
}

// shorterLockRefresh makes the supervisor tick fast, so the tests never wait for
// the production interval.
func shorterLockRefresh(t *testing.T) {
	t.Helper()

	previous := aiAgentLockRefresh
	aiAgentLockRefresh = 10 * time.Millisecond
	t.Cleanup(func() { aiAgentLockRefresh = previous })
}

// takeTestLock takes the room's leadership lock, as a starting session would.
func takeTestLock(t *testing.T, m *AIAgentModel, roomId string) *redisservice.Lock {
	t.Helper()

	lock := m.redisService.NewLock(aiAgentLockKey(roomId), aiAgentLockTTL)
	acquired, err := lock.TryLock(context.Background())
	if err != nil || !acquired {
		t.Fatalf("TryLock() = %v, %v, want the lock", acquired, err)
	}

	return lock
}

// waitForLockRelease waits until the room's leadership lock is gone.
func waitForLockRelease(t *testing.T, m *AIAgentModel, roomId string) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		exists, err := m.rds.Exists(context.Background(), aiAgentLockKey(roomId)).Result()
		if err == nil && exists == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the ai agent lock was not released")
}

// TestSuperviseAgentStopsRefreshingAStoppingAgent proves that a stop releases the
// leadership lock at once, so the next start of the room is never blocked by a
// teardown that is still running.
func TestSuperviseAgentStopsRefreshingAStoppingAgent(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	agent := newHostedTestAgent(t, clusterTestRoomId)
	lock := takeTestLock(t, m, clusterTestRoomId)

	shorterLockRefresh(t)
	go m.superviseAgent(agent.agent, lock, "")

	agent.stop("host_stopped")
	waitForLockRelease(t, m, clusterTestRoomId)
}

// TestSuperviseAgentStopsTheAgentOfAReplacedRoomInstance proves that a session
// whose room instance is gone stops itself instead of talking into a dead room.
func TestSuperviseAgentStopsTheAgentOfAReplacedRoomInstance(t *testing.T) {
	m := testModelWithJetStream(t, &memoryJetStream{entries: map[string][]byte{
		natsservice.RoomInfoKeyPrefix + natsservice.RoomSidKey: []byte("sid-current"),
	}})
	agent := newHostedTestAgent(t, clusterTestRoomId)
	lock := takeTestLock(t, m, clusterTestRoomId)

	shorterLockRefresh(t)
	go m.superviseAgent(agent.agent, lock, "sid-replaced")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if reasons := agent.stopReasons(); len(reasons) > 0 {
			if reasons[0] != "room_replaced" {
				t.Fatalf("stop reason = %q, want room_replaced", reasons[0])
			}
			waitForLockRelease(t, m, clusterTestRoomId)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the agent of the replaced room instance was not stopped")
}

// TestAfterAgentStoppedKeepsTheNewerSession proves that the cleanup of a stopped
// session never wipes the state, the delegate or the participant of the session
// that replaced it.
func TestAfterAgentStoppedKeepsTheNewerSession(t *testing.T) {
	const roomId = "room-replaced"
	const newerAgentId = "pnm_agent-ai_agent-new"
	const stoppedAgentId = "pnm_agent-ai_agent-stopped"

	js := &memoryJetStream{entries: map[string][]byte{}}
	m := testModelWithJetStream(t, js)
	storeRoomState(t, m, roomId, &aiAgentRoomState{
		SessionId:   "session-2",
		AgentUserId: newerAgentId,
		AgentName:   "Agent",
		State:       plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING,
	})
	if err := m.rds.Set(context.Background(), aiAgentTestKey(roomId, aiAgentKeyDelegate), "learner-1", 0).Err(); err != nil {
		t.Fatalf("store delegate: %v", err)
	}

	m.afterAgentStopped(roomId, "host_stopped", &aiAgentSession{AgentUserId: stoppedAgentId, Name: "Agent"})

	state, err := m.readState(context.Background(), roomId)
	if err != nil || state == nil {
		t.Fatalf("readState() = %v, %v, want the state of the newer session", state, err)
	}
	if state.SessionId != "session-2" || state.AgentUserId != newerAgentId {
		t.Fatalf("state = %+v, want the newer session kept", state)
	}
	if delegate, err := m.rds.Get(context.Background(), aiAgentTestKey(roomId, aiAgentKeyDelegate)).Result(); err != nil || delegate != "learner-1" {
		t.Fatalf("delegate = %q, %v, want the newer session's delegate kept", delegate, err)
	}
	if js.publishedWith(newerAgentId) {
		t.Fatalf("the newer session's agent %q was taken out of the room", newerAgentId)
	}
	// the stopped session still leaves with its own identity
	if !js.publishedWith(stoppedAgentId) {
		t.Fatalf("the stopped session's agent %q was not taken out of the room", stoppedAgentId)
	}
}
