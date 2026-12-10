package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/connections"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

// activityRulesFeatures returns a minimal valid agent feature set where every
// workspace capability is enabled and the rules are attached.
func activityRulesFeatures(rules *plugnmeet.InsightsAIAgentActivityRules) *plugnmeet.InsightsAIAgentFeatures {
	return &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:              true,
		SystemPrompt:         "teach fractions",
		Topic:                "fractions",
		AllowWhiteboardWrite: true,
		AllowPolls:           true,
		AllowNotepadWrite:    true,
		ActivityRules:        rules,
		// a BYOK provider keeps the validator independent of the server config
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{
			Provider: aiAgentCustomProviderGoogle,
			ApiKey:   "google-key",
		},
	}
}

// An unusable knowledge prefix must survive normalization: dropping it would stop
// validateAiExternalUrls from refusing the room.
func TestNormalizeAIAgentFeaturesKeepsKnowledgeURLsForValidation(t *testing.T) {
	out := insightsservice.NormalizeAIAgentFeatures(&plugnmeet.InsightsAIAgentFeatures{
		AllowedKnowledgeUrls: []string{" https://docs.example.com/kb ", "https://docs.example.com/kb", "http://insecure.example.com/kb"},
	})

	want := []string{"https://docs.example.com/kb", "http://insecure.example.com/kb"}
	if got := out.GetAllowedKnowledgeUrls(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("knowledge urls = %v, want %v", got, want)
	}
}

func TestNormalizeAIAgentFeaturesActivityRules(t *testing.T) {
	long := strings.Repeat("m", maxAIAgentMilestoneRunes+10)
	milestones := []string{" warm up ", "", "warm up", long}
	for i := 0; i <= maxAIAgentMilestoneItems; i++ {
		milestones = append(milestones, fmt.Sprintf("step %d", i))
	}

	in := activityRulesFeatures(&plugnmeet.InsightsAIAgentActivityRules{
		MinWhiteboardDrawings: 2,
		MinQuizzes:            3,
		RequiredMilestones:    milestones,
	})
	out := insightsservice.NormalizeAIAgentFeatures(in)

	got := out.GetActivityRules().GetRequiredMilestones()
	if len(got) != maxAIAgentMilestoneItems {
		t.Fatalf("milestones = %d, want the cap of %d", len(got), maxAIAgentMilestoneItems)
	}
	if got[0] != "warm up" {
		t.Errorf("milestones[0] = %q, want the trimmed, deduped entry", got[0])
	}
	if runes := []rune(got[1]); len(runes) != maxAIAgentMilestoneRunes {
		t.Errorf("milestones[1] has %d runes, want the cap of %d", len(runes), maxAIAgentMilestoneRunes)
	}
	if last := got[len(got)-1]; last != fmt.Sprintf("step %d", maxAIAgentMilestoneItems-3) {
		t.Errorf("last milestone = %q, want the host order to survive the cap", last)
	}
	if out.GetActivityRules().GetMinWhiteboardDrawings() != 2 || out.GetActivityRules().GetMinQuizzes() != 3 {
		t.Errorf("quotas = %+v, want the host values to survive normalization", out.GetActivityRules())
	}

	// the stored metadata is never mutated
	if len(in.GetActivityRules().GetRequiredMilestones()) != len(milestones) {
		t.Errorf("normalization mutated the input: %d milestones left", len(in.GetActivityRules().GetRequiredMilestones()))
	}

	// a room without rules keeps none
	if rules := insightsservice.NormalizeAIAgentFeatures(activityRulesFeatures(nil)).GetActivityRules(); rules != nil {
		t.Errorf("rules = %+v, want nil for a room without activity rules", rules)
	}
}

func TestValidateAIAgentActivityRules(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	m.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{}}

	tests := []struct {
		name            string
		rules           *plugnmeet.InsightsAIAgentActivityRules
		whiteboardWrite bool
		polls           bool
		notepadWrite    bool
		wantErr         bool
	}{
		{
			name:            "every quota at its ceiling",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: aiAgentMaxActivityQuota, MinQuizzes: aiAgentMaxActivityQuota, MinNotepadEntries: aiAgentMaxActivityQuota, MinParticipantExercises: aiAgentMaxActivityQuota, RequiredMilestones: make([]string, maxAIAgentMilestoneItems)},
			whiteboardWrite: true,
			polls:           true,
			notepadWrite:    true,
		},
		{
			name:            "no rules",
			whiteboardWrite: true,
		},
		{
			name:            "whiteboard quota above the ceiling",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: aiAgentMaxActivityQuota + 1},
			whiteboardWrite: true,
			wantErr:         true,
		},
		{
			name:            "quiz quota above the ceiling",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinQuizzes: aiAgentMaxActivityQuota + 1},
			whiteboardWrite: true,
			polls:           true,
			wantErr:         true,
		},
		{
			name:            "notepad quota above the ceiling",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinNotepadEntries: aiAgentMaxActivityQuota + 1},
			whiteboardWrite: true,
			notepadWrite:    true,
			wantErr:         true,
		},
		{
			name:            "participant exercise quota above the ceiling",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinParticipantExercises: aiAgentMaxActivityQuota + 1},
			whiteboardWrite: true,
			wantErr:         true,
		},
		{
			name:            "too many milestones",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{RequiredMilestones: make([]string, maxAIAgentMilestoneItems+1)},
			whiteboardWrite: true,
			wantErr:         true,
		},
		{
			name:            "whiteboard quota without whiteboard write",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: 1},
			whiteboardWrite: false,
			polls:           true,
			notepadWrite:    true,
			wantErr:         true,
		},
		{
			name:            "quiz quota without polls",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinQuizzes: 1},
			whiteboardWrite: true,
			polls:           false,
			notepadWrite:    true,
			wantErr:         true,
		},
		{
			name:            "notepad quota without notepad write",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinNotepadEntries: 1},
			whiteboardWrite: true,
			polls:           true,
			notepadWrite:    false,
			wantErr:         true,
		},
		{
			name:            "exercise quota without a writable surface",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinParticipantExercises: 1},
			whiteboardWrite: false,
			polls:           true,
			notepadWrite:    false,
			wantErr:         true,
		},
		{
			name:            "exercise quota with only the notepad",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{MinParticipantExercises: 1},
			whiteboardWrite: false,
			polls:           true,
			notepadWrite:    true,
		},
		{
			name:            "milestones need no capability",
			rules:           &plugnmeet.InsightsAIAgentActivityRules{RequiredMilestones: []string{"warm up", "draw a diagram"}},
			whiteboardWrite: false,
			polls:           false,
			notepadWrite:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			features := activityRulesFeatures(tt.rules)
			features.AllowWhiteboardWrite = tt.whiteboardWrite
			features.AllowPolls = tt.polls
			features.AllowNotepadWrite = tt.notepadWrite

			err := m.ValidateAIAgentFeatures(features, nil, true, m.logger)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, config.ErrAIAgentInvalidRequest) {
				t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
			}
		})
	}
}

// Shape limits of the host-supplied AI agent configuration. The insights service
// owns the values; the tests of this package build their inputs from them.
const (
	aiAgentMaxAllowedParticipantIds  = insightsservice.AIAgentMaxAllowedParticipantIds
	aiAgentMaxActivityQuota          = insightsservice.AIAgentMaxActivityQuota
	maxAIAgentMilestoneItems         = insightsservice.MaxAIAgentMilestoneItems
	maxAIAgentMilestoneRunes         = insightsservice.MaxAIAgentMilestoneRunes
	agentMCPMaxAllowedTools          = insightsservice.AgentMCPMaxAllowedTools
	agentMCPMaxAllowedToolChars      = insightsservice.AgentMCPMaxAllowedToolChars
	aiAgentCustomProviderGoogle      = insightsservice.AIAgentCustomProviderGoogle
	aiAgentCustomProviderMaxModel    = insightsservice.AIAgentCustomProviderMaxModel
	aiAgentCustomProviderMaxEndpoint = insightsservice.AIAgentCustomProviderMaxEndpoint
	aiAgentCustomProviderMaxHeader   = insightsservice.AIAgentCustomProviderMaxHeader
	aiAgentCustomOpenAILiveModel     = insightsservice.AIAgentCustomOpenAILiveModel
	aiAgentCustomOpenAITextModel     = insightsservice.AIAgentCustomOpenAITextModel
	aiAgentAvatarMaxID               = insightsservice.AIAgentAvatarMaxID
	aiAgentAvatarMaxMinutes          = insightsservice.AIAgentAvatarMaxMinutes
)

func newAIAgentTestRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	host := os.Getenv("TEST_REDIS_HOST")
	if host == "" {
		host = "localhost:6379"
	}
	ctx := context.Background()
	rc := redis.NewClient(&redis.Options{Addr: host, DB: 11})
	if err := rc.Ping(ctx).Err(); err != nil {
		t.Skipf("no redis fixture at %s: %v", host, err)
	}
	_ = rc.FlushDB(ctx).Err()
	t.Cleanup(func() {
		_ = rc.FlushDB(ctx).Err()
		_ = rc.Close()
	})
	return rc
}

// aiAgentTestKey mirrors the room-scoped Redis keys of the ai_agent and mcp
// packages.
func aiAgentTestKey(roomId, suffix string) string {
	return "pnm:ai_agent:" + roomId + ":" + suffix
}

// newAIAgentTestModel returns the model the ai agent tests share: a real Redis
// and a NATS service that finds no room, so nothing needs a NATS server.
func newAIAgentTestModel(rc redis.UniversalClient) *AIAgentModel {
	ttl := 2 * time.Hour
	logger := logrus.New()
	app := &config.AppConfig{
		RedisInfo: connections.RedisInfo{DefaultTTL: &ttl},
		NatsInfo:  config.NatsInfo{DefaultTTL: &ttl},
	}
	m := &AIAgentModel{
		ctx:          context.Background(),
		appConfig:    app,
		rds:          rc,
		redisService: redisservice.New(redisservice.Args{Ctx: context.Background(), Rc: rc, App: app, Logger: logger}),
		natsService:  newOfflineNatsService(),
		artifactModel: &ArtifactModel{
			app: app,
			log: logger.WithField("model", "artifact"),
		},
		logger: logrus.NewEntry(logger),
	}
	m.pollModel = &PollModel{natsService: m.natsService, logger: logger.WithField("model", "poll")}

	return m
}

// newOfflineNatsService builds a NATS service for the tests that run without a
// NATS server.
func newOfflineNatsService() *natsservice.NatsService {
	ttl := 2 * time.Hour
	return natsservice.New(natsservice.Args{
		Ctx:    context.Background(),
		App:    &config.AppConfig{NatsInfo: config.NatsInfo{DefaultTTL: &ttl}},
		Js:     offlineJetStream{},
		Logger: logrus.New(),
	})
}

// testModelWithJetStream returns a model whose NATS service serves the entries of
// js, so a test can pin the room info and read the broadcasts back.
func testModelWithJetStream(t *testing.T, js *memoryJetStream) *AIAgentModel {
	t.Helper()

	ttl := 2 * time.Hour
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	m.stopTimers = make(map[string]*time.Timer)
	m.activeAgentLookup = func(string) (*insightsservice.AIAgent, bool) { return nil, false }
	m.natsService = natsservice.New(natsservice.Args{
		Ctx:    memoryJetStreamContext(t),
		App:    &config.AppConfig{NatsInfo: config.NatsInfo{DefaultTTL: &ttl}},
		Js:     js,
		Logger: logrus.New(),
	})

	return m
}

// storeRoomState records the shared session state the fleet reads.
func storeRoomState(t *testing.T, m *AIAgentModel, roomId string, state *aiAgentRoomState) {
	t.Helper()

	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := m.rds.Set(context.Background(), aiAgentTestKey(roomId, aiAgentKeyState), raw, 0).Err(); err != nil {
		t.Fatalf("store state: %v", err)
	}
}

// offlineJetStream stands in for the JetStream client in unit tests, which run
// without a NATS server: no key-value bucket exists, so no room metadata is
// found, and a publish is acknowledged without a stream behind it.
type offlineJetStream struct{ jetstream.JetStream }

func (offlineJetStream) KeyValue(context.Context, string) (jetstream.KeyValue, error) {
	return nil, jetstream.ErrBucketNotFound
}

func (offlineJetStream) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return &jetstream.PubAck{}, nil
}

func TestNormalizeAIAgentFeaturesMCPServers(t *testing.T) {
	longTool := strings.Repeat("a", agentMCPMaxAllowedToolChars+20)
	features := &plugnmeet.InsightsAIAgentFeatures{
		IsAllow: true,
		McpServers: map[string]*plugnmeet.ExternalMCPServerConfig{
			"  b  ": {
				Url:          "  https://b.example.com/mcp  ",
				AllowedTools: []string{" search_docs ", "search_docs", "get_page", "", " a", " b", " c", " d", " e", " f", longTool},
				Headers: map[string]string{
					" Authorization ": " Bearer room-secret ",
					"Host":            "evil.example.com",
					"Content-Length":  "999",
					"X-Empty":         "   ",
				},
			},
			"a":          {Url: "https://a.example.com/mcp"},
			"c":          {Url: "https://c.example.com/mcp"},
			"nil_server": nil,
			"   ":        {Url: "https://blank.example.com/mcp"},
			"no_url":     {Url: "   "},
		},
	}

	out := insightsservice.NormalizeAIAgentFeatures(features)
	servers := out.GetMcpServers()
	if len(servers) != 2 {
		t.Fatalf("servers = %d, want the cap of 2 (%v)", len(servers), servers)
	}
	// The cap is applied to the sorted keys, so a and b win and c is dropped.
	if servers["a"] == nil || servers["b"] == nil {
		t.Fatalf("the cap must keep the sorted keys, got %v", servers)
	}
	b := servers["b"]
	if b.GetUrl() != "https://b.example.com/mcp" {
		t.Errorf("url = %q, want it trimmed", b.GetUrl())
	}
	if got, want := strings.Join(b.GetAllowedTools(), ","), "search_docs,get_page,a,b,c,d,e,f"; got != want {
		t.Errorf("allowed tools = %q, want %q", got, want)
	}
	if len(b.GetAllowedTools()) > agentMCPMaxAllowedTools {
		t.Errorf("allowed tools = %d, want at most %d", len(b.GetAllowedTools()), agentMCPMaxAllowedTools)
	}
	for _, header := range []string{"Host", "Content-Length", "X-Empty"} {
		if _, ok := b.GetHeaders()[header]; ok {
			t.Errorf("header %q must be dropped from the normalized config", header)
		}
	}
	if b.GetHeaders()["Authorization"] != "Bearer room-secret" {
		t.Errorf("headers = %v, want the trimmed authorization header", b.GetHeaders())
	}

	// A clone is returned: the caller's metadata must not be mutated.
	if len(features.GetMcpServers()) != 6 {
		t.Errorf("normalize mutated the source features: %d servers left", len(features.GetMcpServers()))
	}

	empty := insightsservice.NormalizeAIAgentFeatures(&plugnmeet.InsightsAIAgentFeatures{
		McpServers: map[string]*plugnmeet.ExternalMCPServerConfig{"bad": nil},
	})
	if len(empty.GetMcpServers()) != 0 {
		t.Errorf("servers = %v, want none", empty.GetMcpServers())
	}
}

func TestValidateAIAgentMCPServers(t *testing.T) {
	valid := map[string]*plugnmeet.ExternalMCPServerConfig{
		"docs": {Url: "https://mcp.example.com/mcp"},
		"kb":   {Url: "https://8.8.8.8:443/mcp"},
	}
	log := logrus.NewEntry(logrus.New())
	if err := insightsservice.ValidateExternalMCPServers(valid, log); err != nil {
		t.Errorf("valid servers were refused: %v", err)
	}

	tooMany := map[string]*plugnmeet.ExternalMCPServerConfig{}
	for _, key := range []string{"a", "b", "c"} {
		tooMany[key] = &plugnmeet.ExternalMCPServerConfig{Url: "https://mcp.example.com/mcp"}
	}

	blocked := map[string]map[string]*plugnmeet.ExternalMCPServerConfig{
		"too many servers": tooMany,
		"http url":         {"docs": {Url: "http://mcp.example.com/mcp"}},
		"other port":       {"docs": {Url: "https://mcp.example.com:8443/mcp"}},
		"credentials":      {"docs": {Url: "https://user:pw@mcp.example.com/mcp"}},
		"fragment":         {"docs": {Url: "https://mcp.example.com/mcp#frag"}},
		"empty url":        {"docs": {Url: "   "}},
		"nil config":       {"docs": nil},
		"empty key":        {"  ": {Url: "https://mcp.example.com/mcp"}},
		"loopback":         {"docs": {Url: "https://127.0.0.1/mcp"}},
		"metadata ip":      {"docs": {Url: "https://169.254.169.254/latest/meta-data"}},
		"private ip":       {"docs": {Url: "https://10.0.0.5/mcp"}},
		"ipv6 loopback":    {"docs": {Url: "https://[::1]/mcp"}},
	}
	for name, servers := range blocked {
		if err := insightsservice.ValidateExternalMCPServers(servers, log); !errors.Is(err, config.ErrAIAgentInvalidMCPServer) {
			t.Errorf("%s must be refused with ErrAIAgentInvalidMCPServer, got %v", name, err)
		}
	}
}

func TestValidateAIAgentFeaturesRefusesInvalidMCPServers(t *testing.T) {
	model := &AIAgentModel{appConfig: &config.AppConfig{Insights: &insights.InsightsConfig{
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {Provider: insights.ProviderOpenAI, ID: "main"},
		},
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			insights.ProviderOpenAI: {{ID: "main"}},
		},
	}}, logger: logrus.NewEntry(logrus.New())}

	features := &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:      true,
		SystemPrompt: "You teach fractions.",
		Topic:        "Fractions",
		McpServers:   map[string]*plugnmeet.ExternalMCPServerConfig{"docs": {Url: "https://mcp.example.com/mcp"}},
	}
	if err := model.ValidateAIAgentFeatures(features, nil, true, model.logger); err != nil {
		t.Fatalf("valid features were refused: %v", err)
	}

	features.McpServers["docs"] = &plugnmeet.ExternalMCPServerConfig{Url: "https://127.0.0.1/mcp"}
	if err := model.ValidateAIAgentFeatures(features, nil, true, model.logger); !errors.Is(err, config.ErrAIAgentInvalidMCPServer) {
		t.Errorf("a blocked mcp endpoint must be refused, got %v", err)
	}
}

func TestPrepareRoomExternalMCPStripsServers(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	model := newAIAgentTestModel(rc)
	ctx := context.Background()
	roomId := "room-prepare"

	// A previous configuration must not survive a new one.
	for key, value := range map[string]string{
		aiAgentTestKey(roomId, "mcp_config"): "{}",
		aiAgentTestKey(roomId, "mcp_tools"):  "[]",
	} {
		if err := rc.Set(ctx, key, value, time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := rc.HSet(ctx, aiAgentTestKey(roomId, "mcp_cache"), "field", "value").Err(); err != nil {
		t.Fatal(err)
	}

	maxSession := uint32(600)
	features := &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:           true,
		MaxSessionSeconds: maxSession,
		McpServers: map[string]*plugnmeet.ExternalMCPServerConfig{
			"docs": {
				Url:     "https://127.0.0.1/mcp",
				Headers: map[string]string{"Authorization": "Bearer room-secret"},
			},
		},
	}

	model.PrepareRoomExternalMCP(ctx, roomId, features)

	// The endpoints and their credentials never reach the broadcast metadata.
	if got := features.GetMcpServers(); len(got) != 0 {
		t.Fatalf("mcp servers must be stripped from the room metadata, got %v", got)
	}
	if features.GetMaxSessionSeconds() != 600 {
		t.Errorf("max session seconds = %d, want it untouched", features.GetMaxSessionSeconds())
	}
	// The server is unreachable here, but its configuration must stay stored so
	// the session start can retry the discovery from Redis.
	if exists, err := rc.Exists(ctx, aiAgentTestKey(roomId, "mcp_config")).Result(); err != nil || exists != 1 {
		t.Errorf("the mcp config must survive a failed discovery (err %v)", err)
	}
	for _, key := range []string{
		aiAgentTestKey(roomId, "mcp_tools"),
		aiAgentTestKey(roomId, "mcp_cache"),
	} {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 0 {
			t.Errorf("%s still exists (err %v)", key, err)
		}
	}

	// A room recreated without servers drops the state of the older session.
	model.PrepareRoomExternalMCP(ctx, roomId, &plugnmeet.InsightsAIAgentFeatures{})
	for _, key := range []string{
		aiAgentTestKey(roomId, "mcp_config"),
		aiAgentTestKey(roomId, "mcp_tools"),
		aiAgentTestKey(roomId, "mcp_cache"),
	} {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 0 {
			t.Errorf("%s must be cleared without servers (err %v)", key, err)
		}
	}
}

func TestCleanupRoomStateRemovesExternalMCPKeys(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	model := newAIAgentTestModel(rc)
	ctx := context.Background()
	roomId := "room-cleanup"

	keys := map[string]string{
		aiAgentKey(roomId, aiAgentKeyState):         "{}",
		aiAgentKey(roomId, aiAgentKeyDelegate):      "user-1",
		aiAgentKey(roomId, aiAgentKeyPrevPresenter): "user-2",
		aiAgentTestKey(roomId, "mcp_config"):        "{}",
		aiAgentTestKey(roomId, "mcp_tools"):         "[]",
		aiAgentTestKey(roomId, "kbjob"):             "owner",
	}
	// The derived knowledge entries outlive the room: only their TTL drops them.
	retained := []string{
		aiAgentTestKey(roomId, "kb:doc"),
		aiAgentTestKey(roomId, "kbmeta:doc"),
	}
	for key, value := range keys {
		if err := rc.Set(ctx, key, value, time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range retained {
		if err := rc.Set(ctx, key, "cached", time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := rc.HSet(ctx, aiAgentTestKey(roomId, "mcp_cache"), "field", "value").Err(); err != nil {
		t.Fatal(err)
	}
	otherRoomKey := aiAgentTestKey("room-keep", "mcp_config")
	if err := rc.Set(ctx, otherRoomKey, "{}", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}

	model.cleanupRoomState(ctx, roomId)

	for key := range keys {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 0 {
			t.Errorf("%s still exists (err %v)", key, err)
		}
	}
	if exists, err := rc.Exists(ctx, aiAgentTestKey(roomId, "mcp_cache")).Result(); err != nil || exists != 0 {
		t.Errorf("mcp cache still exists (err %v)", err)
	}
	if exists, err := rc.Exists(ctx, otherRoomKey).Result(); err != nil || exists != 1 {
		t.Errorf("another room's key was removed (err %v)", err)
	}
	for _, key := range retained {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 1 {
			t.Errorf("the retained knowledge entry %s was removed (err %v)", key, err)
		}
	}
}

// TestChildSessionCleanupKeepsTheSharedKnowledge locks in that a 1-on-1 session
// room drops only its own state: the documents and guides its parent room shares
// survive the child cleanup and the end of the parent room too.
func TestChildSessionCleanupKeepsTheSharedKnowledge(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	model := newAIAgentTestModel(rc)
	ctx := context.Background()

	shared := []string{
		aiAgentTestKey("parent-1", "kb:doc"),
		aiAgentTestKey("parent-1", "kbmeta:doc"),
	}
	for _, key := range shared {
		if err := rc.Set(ctx, key, "shared", time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	runtime := []string{
		aiAgentTestKey("child-a", "kbjob"),
		aiAgentTestKey("parent-1", "kbjob"),
	}
	for _, key := range runtime {
		if err := rc.Set(ctx, key, "owner", time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}

	model.cleanupRoomState(ctx, "child-a")

	if exists, err := rc.Exists(ctx, runtime[0]).Result(); err != nil || exists != 0 {
		t.Errorf("the child's knowledge job lock must be cleaned (err %v)", err)
	}
	for _, key := range shared {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 1 {
			t.Errorf("the parent's shared knowledge was removed with the child (err %v)", err)
		}
	}

	model.cleanupRoomState(ctx, "parent-1")

	if exists, err := rc.Exists(ctx, runtime[1]).Result(); err != nil || exists != 0 {
		t.Errorf("the parent's knowledge job lock must be cleaned (err %v)", err)
	}
	for _, key := range shared {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 1 {
			t.Errorf("ending the parent room must keep %s until its TTL (err %v)", key, err)
		}
	}
}

// TestBuildToolDependenciesScopesTheKnowledgeCache locks in that only the
// knowledge cache follows a child session to its parent room: everything else of
// the session stays scoped to the room the tool calls run in.
func TestBuildToolDependenciesScopesTheKnowledgeCache(t *testing.T) {
	log := logrus.NewEntry(logrus.New())
	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	model.natsService = newOfflineNatsService()

	if deps := model.BuildToolDependencies("room-1", "user-1", nil, log); deps.KnowledgeCacheRoomID != "room-1" {
		t.Errorf("knowledge cache room = %q, want a standalone room to keep its own", deps.KnowledgeCacheRoomID)
	}

	meta := agentRoomMetadata(agentFeatures(true, modeControlled, controlledConfig("learner-1")))
	meta.IsBreakoutRoom = true
	meta.ParentRoomId = helpers.FormatBreakoutParentRoomRef("parent-1", 42)
	model.natsService = newDelegateRoomNatsService(t, meta)

	deps := model.BuildToolDependencies("child-a", "user-1", nil, log)
	if deps.KnowledgeCacheRoomID != "parent-1" {
		t.Errorf("knowledge cache room = %q, want the parent room", deps.KnowledgeCacheRoomID)
	}
	if deps.RoomID != "child-a" {
		t.Errorf("session room = %q, want the child room", deps.RoomID)
	}
}

// waitForPendingClientCall waits until CallClientToolForUser registered its call
// and returns the generated call id.
func waitForPendingClientCall(t *testing.T, model *AIAgentModel) string {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		model.pendingClientMu.Lock()
		for callID := range model.pendingClientCalls {
			model.pendingClientMu.Unlock()
			return callID
		}
		model.pendingClientMu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the client tool call was not registered")

	return ""
}

func pendingClientCallCount(model *AIAgentModel) int {
	model.pendingClientMu.Lock()
	defer model.pendingClientMu.Unlock()

	return len(model.pendingClientCalls)
}

type clientCallOutcome struct {
	res mcp.ToolResult
	err error
}

func TestCallClientToolForUserResolvesOnlyForTargetedUser(t *testing.T) {
	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()

	done := make(chan clientCallOutcome, 1)
	go func() {
		res, err := model.CallClientToolForUser(ctx, "admin-1", mcp.ToolCall{
			RoomID:   "room-1",
			ToolName: mcp.ToolNotepadRead,
		}, 5*time.Second)
		done <- clientCallOutcome{res: res, err: err}
	}()

	callID := waitForPendingClientCall(t, model)
	if callID == "" {
		t.Fatal("the call id must be generated when the caller left it empty")
	}

	// A result from another participant or another room must never resolve it.
	model.HandleClientToolResult(ctx, "room-1", "someone-else", &plugnmeet.AIAgentToolResultMsg{
		CallId: callID, Ok: true, ResultJson: `{"from":"wrong-user"}`,
	})
	model.HandleClientToolResult(ctx, "room-2", "admin-1", &plugnmeet.AIAgentToolResultMsg{
		CallId: callID, Ok: true, ResultJson: `{"from":"wrong-room"}`,
	})
	if pendingClientCallCount(model) != 1 {
		t.Fatal("a result from the wrong user or room must not resolve the call")
	}

	model.HandleClientToolResult(ctx, "room-1", "admin-1", &plugnmeet.AIAgentToolResultMsg{
		CallId: callID, Ok: true, ResultJson: `{"blocks":[]}`,
	})

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("the targeted call must resolve, got error %v", out.err)
		}
		if out.res.OutputJSON != `{"blocks":[]}` {
			t.Errorf("output = %q, want the browser's result", out.res.OutputJSON)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the targeted call was not resolved")
	}
	if pendingClientCallCount(model) != 0 {
		t.Error("a resolved call must be removed from the pending calls")
	}
}

func TestCallClientToolForUserReportsBrowserFailure(t *testing.T) {
	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()

	done := make(chan clientCallOutcome, 1)
	go func() {
		res, err := model.CallClientToolForUser(ctx, "admin-1", mcp.ToolCall{
			CallID:   "call-1",
			RoomID:   "room-1",
			ToolName: mcp.ToolWhiteboardCaptureSnapshot,
		}, 5*time.Second)
		done <- clientCallOutcome{res: res, err: err}
	}()

	waitForPendingClientCall(t, model)
	model.HandleClientToolResult(ctx, "room-1", "admin-1", &plugnmeet.AIAgentToolResultMsg{
		CallId: "call-1", Ok: false, Error: "the whiteboard is not ready",
	})

	select {
	case out := <-done:
		if out.err == nil || !strings.Contains(out.err.Error(), "the whiteboard is not ready") {
			t.Fatalf("a failed browser call must return its reason, got %v", out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the failed call was not resolved")
	}
}

func TestCallClientToolForUserRejectsBlankTarget(t *testing.T) {
	model := newAIAgentTestModel(newAIAgentTestRedis(t))

	if _, err := model.CallClientToolForUser(context.Background(), "", mcp.ToolCall{RoomID: "room-1"}, time.Second); err == nil {
		t.Error("a blank target user must be rejected")
	}
	if _, err := model.CallClientToolForUser(context.Background(), "admin-1", mcp.ToolCall{}, time.Second); err == nil {
		t.Error("a blank room id must be rejected")
	}
	if pendingClientCallCount(model) != 0 {
		t.Error("a rejected call must not be registered")
	}
}

func TestUserClientRPCSenderReachesTheTargetedUser(t *testing.T) {
	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()

	sender := model.NewUserClientRPCSender("admin-1")
	if sender == nil {
		t.Fatal("the sender must be wired to the model")
	}

	done := make(chan clientCallOutcome, 1)
	go func() {
		res, err := sender.CallClientTool(ctx, mcp.ToolCall{
			RoomID:   "room-1",
			ToolName: mcp.ToolNotepadWrite,
		}, 5*time.Second)
		done <- clientCallOutcome{res: res, err: err}
	}()

	callID := waitForPendingClientCall(t, model)
	model.HandleClientToolResult(ctx, "room-1", "admin-1", &plugnmeet.AIAgentToolResultMsg{
		CallId: callID, Ok: true, ResultJson: `{"ok":true}`,
	})

	select {
	case out := <-done:
		if out.err != nil || out.res.OutputJSON != `{"ok":true}` {
			t.Fatalf("the sender = (%+v, %v), want the browser's result", out.res, out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the sender did not resolve its call")
	}
}

func TestCallClientToolForUserStopsWhenTheContextIsDone(t *testing.T) {
	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan clientCallOutcome, 1)
	go func() {
		res, err := model.CallClientToolForUser(ctx, "admin-1", mcp.ToolCall{
			RoomID:   "room-1",
			ToolName: mcp.ToolNotepadRead,
		}, time.Minute)
		done <- clientCallOutcome{res: res, err: err}
	}()

	waitForPendingClientCall(t, model)
	cancel()

	select {
	case out := <-done:
		if out.err == nil {
			t.Fatalf("a cancelled request must fail, got %+v", out.res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the cancelled call did not return")
	}
	if pendingClientCallCount(model) != 0 {
		t.Error("a cancelled call must be removed from the pending calls")
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestValidateAIAgentFeaturesAcceptsACustomProviderAlone(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	// a BYOK room needs no ai_agent service in the server config at all
	m.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{}}

	features := &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:      true,
		SystemPrompt: "teach",
		Topic:        "fractions",
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{
			Provider: "google",
			ApiKey:   "google-key",
		},
	}
	if err := m.ValidateAIAgentFeatures(features, nil, true, m.logger); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// without a custom provider the missing server configuration is still fatal
	features.CustomProvider = nil
	if err := m.ValidateAIAgentFeatures(features, nil, true, m.logger); !errors.Is(err, config.ErrAIAgentProviderMissing) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentProviderMissing)
	}
}

// An existing BYOK room keeps its credentials in Redis only, so starting the
// agent on a server that has no services.ai_agent block must still validate.
func TestValidateRoomAIAgentFeaturesAcceptsStoredCustomProvider(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	// a BYOK room needs no ai_agent service in the server config at all
	m.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{}}
	ctx := context.Background()
	roomId := "room-byok-existing"

	features := &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:      true,
		SystemPrompt: "teach",
		Topic:        "fractions",
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{
			Provider: "google",
			ApiKey:   "google-key",
		},
	}
	// the room was created through the normal path: the provider is in Redis
	// and the metadata carries none of the credentials anymore
	m.PrepareRoomCustomProvider(ctx, roomId, features)
	if features.GetCustomProvider() != nil {
		t.Fatal("the custom provider must be stripped from the features")
	}

	if err := m.ValidateRoomAIAgentFeatures(ctx, roomId, features, nil, true, m.logger); err != nil {
		t.Fatalf("an existing byok room must validate without a configured ai_agent service: %v", err)
	}

	// a room without a stored provider still needs the server configuration
	if err := m.ValidateRoomAIAgentFeatures(ctx, "room-without-provider", features, nil, true, m.logger); !errors.Is(err, config.ErrAIAgentProviderMissing) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentProviderMissing)
	}
	// and the room-less validation of the creation path keeps refusing it too
	if err := m.ValidateAIAgentFeatures(features, nil, true, m.logger); !errors.Is(err, config.ErrAIAgentProviderMissing) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentProviderMissing)
	}
}

// A breakout room inherits the provider credentials of its parent through the
// Redis clone instead of its metadata, so creating the child must validate
// against the cloned configuration.
func TestValidateBreakoutAIAgentFeaturesUsesClonedProvider(t *testing.T) {
	aiModel := newAIAgentTestModel(newAIAgentTestRedis(t))
	// a byok breakout room needs no ai_agent service in the server config at all
	aiModel.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{}}
	m := &RoomModel{aiAgentModel: aiModel, logger: logrus.NewEntry(logrus.New())}
	ctx := context.Background()

	parentRoomId, childRoomId := "room-parent", "room-parent-1"
	aiModel.PrepareRoomCustomProvider(ctx, parentRoomId, &plugnmeet.InsightsAIAgentFeatures{
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{Provider: "google", ApiKey: "google-key"},
	})
	aiModel.redisService.CopyAIAgentRoomConfig(ctx, parentRoomId, childRoomId, time.Hour)

	newReq := func(roomId string, isBreakout bool) *plugnmeet.CreateRoomReq {
		return &plugnmeet.CreateRoomReq{
			RoomId: roomId,
			Metadata: &plugnmeet.RoomMetadata{
				IsBreakoutRoom: isBreakout,
				RoomFeatures: &plugnmeet.RoomCreateFeatures{
					InsightsFeatures: &plugnmeet.InsightsFeatures{
						IsAllow: true,
						AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
							IsAllow:      true,
							SystemPrompt: "teach",
							Topic:        "fractions",
							SessionMode:  plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS,
							AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{
								AllowedParticipantIds: []string{"user-1"},
							},
						},
					},
				},
			},
		}
	}

	// the child carries no credentials in its metadata, only the cloned Redis one
	if err := m.validateAIAgentFeatures(ctx, newReq(childRoomId, true), m.logger); err != nil {
		t.Fatalf("a breakout room must validate with its cloned provider: %v", err)
	}

	// a breakout room without a cloned provider still needs the server config
	if err := m.validateAIAgentFeatures(ctx, newReq("room-parent-2", true), m.logger); !errors.Is(err, config.ErrAIAgentProviderMissing) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentProviderMissing)
	}

	// a normal room is validated from its request, never from a stored provider
	if err := m.validateAIAgentFeatures(ctx, newReq(parentRoomId, false), m.logger); !errors.Is(err, config.ErrAIAgentProviderMissing) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentProviderMissing)
	}
}

func TestPrepareRoomCustomProviderStoresAndStrips(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()
	roomId := "room-byok"

	features := &plugnmeet.InsightsAIAgentFeatures{
		IsAllow:           true,
		MaxSessionSeconds: 1800,
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{
			Provider:   "OpenAI",
			ApiKey:     "sk-secret",
			Endpoint:   ptrTo("https://gw.example.com/v1"),
			AuthHeader: ptrTo("x-api-key"),
		},
	}
	m.PrepareRoomCustomProvider(ctx, roomId, features)

	// credentials must never reach the metadata that is broadcast to everybody
	if features.GetCustomProvider() != nil {
		t.Fatal("the custom provider must be stripped from the features")
	}
	stored, err := m.redisService.LoadAIAgentCustomProvider(ctx, roomId)
	if err != nil || stored == nil {
		t.Fatalf("stored = %+v (err %v)", stored, err)
	}
	if stored.Provider != "openai" || stored.APIKey != "sk-secret" {
		t.Errorf("stored = %+v, want the normalized credentials", stored)
	}
	if stored.Endpoint != "https://gw.example.com/v1" || stored.AuthHeader != "x-api-key" {
		t.Errorf("stored endpoint/auth header = %q/%q", stored.Endpoint, stored.AuthHeader)
	}

	account, serviceCfg, isCustom, err := m.resolveAIAgentProvider(ctx, roomId)
	if err != nil || !isCustom {
		t.Fatalf("isCustom = %v (err %v), want true", isCustom, err)
	}
	if account.Credentials.APIKey != "sk-secret" {
		t.Errorf("account key = %q", account.Credentials.APIKey)
	}
	if account.GetOptionsString("endpoint", "") != "https://gw.example.com/v1" {
		t.Errorf("account endpoint = %q", account.GetOptionsString("endpoint", ""))
	}
	if account.GetOptionsString("auth_header", "") != "x-api-key" {
		t.Errorf("account auth header = %q", account.GetOptionsString("auth_header", ""))
	}
	if serviceCfg.Provider != insights.ProviderOpenAI {
		t.Errorf("provider = %q, want openai", serviceCfg.Provider)
	}
	if got := serviceCfg.GetOptionsString("realtime_model", ""); got != aiAgentCustomOpenAILiveModel {
		t.Errorf("realtime model = %q, want the openai default", got)
	}
	if got := serviceCfg.GetOptionsString("delegation_model", ""); got != aiAgentCustomOpenAITextModel {
		t.Errorf("delegation model = %q, want the openai default", got)
	}
	if got := serviceCfg.GetOptionsString("realtime_auth_header", ""); got != "x-api-key" {
		t.Errorf("realtime auth header = %q", got)
	}

	// a reused room id created without a provider must not keep the old secrets
	m.PrepareRoomCustomProvider(ctx, roomId, &plugnmeet.InsightsAIAgentFeatures{})
	if stored, err := m.redisService.LoadAIAgentCustomProvider(ctx, roomId); err != nil || stored != nil {
		t.Fatalf("stored = %+v (err %v), want it deleted", stored, err)
	}
}

func TestCustomProviderModelOverrides(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()
	roomId := "room-overrides"

	m.PrepareRoomCustomProvider(ctx, roomId, &plugnmeet.InsightsAIAgentFeatures{
		MaxSessionSeconds: 600,
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{
			Provider:        "google",
			ApiKey:          "google-key",
			RealtimeModel:   ptrTo("gemini-custom-live"),
			DelegationModel: ptrTo("gemini-custom-text"),
			SummarizeModel:  ptrTo("gemini-custom-summary"),
		},
	})

	_, serviceCfg, isCustom, err := m.resolveAIAgentProvider(ctx, roomId)
	if err != nil || !isCustom {
		t.Fatalf("isCustom = %v (err %v)", isCustom, err)
	}
	if serviceCfg.Provider != insights.ProviderGoogle {
		t.Errorf("provider = %q, want google", serviceCfg.Provider)
	}
	for key, want := range map[string]string{
		"realtime_model":   "gemini-custom-live",
		"model":            "gemini-custom-live",
		"delegation_model": "gemini-custom-text",
		"summarize_model":  "gemini-custom-summary",
	} {
		if got := serviceCfg.GetOptionsString(key, ""); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// the host route must also drop a server live model, which the provider
	// would otherwise prefer
	if _, ok := serviceCfg.Options["live_model"]; ok {
		t.Error("live_model must not survive a host realtime override")
	}
}

// A gpt-live session delegates every text turn, so the host's realtime override
// must come with the provider's default delegation model.
func TestCustomProviderGPTLiveDelegationDefault(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	ctx := context.Background()

	m.PrepareRoomCustomProvider(ctx, "room-live", &plugnmeet.InsightsAIAgentFeatures{
		CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{
			Provider:      "openai",
			ApiKey:        "sk-secret",
			RealtimeModel: ptrTo("gpt-live-1"),
		},
	})

	_, serviceCfg, _, err := m.resolveAIAgentProvider(ctx, "room-live")
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceCfg.GetOptionsString("realtime_model", ""); got != "gpt-live-1" {
		t.Errorf("realtime model = %q, want the host override", got)
	}
	if got := serviceCfg.GetOptionsString("delegation_model", ""); got != aiAgentCustomOpenAITextModel {
		t.Errorf("delegation model = %q, want the openai default", got)
	}
	if got := serviceCfg.GetOptionsString("summarize_model", ""); got != aiAgentCustomOpenAITextModel {
		t.Errorf("summarize model = %q, want the openai default", got)
	}
}

// TestIsAgentActiveIgnoresAStoppedOrReplacedRoomState proves that a session that
// ended, or that belongs to a room instance LiveKit already replaced, never
// reports a running agent.
func TestIsAgentActiveIgnoresAStoppedOrReplacedRoomState(t *testing.T) {
	const roomId = "room-active"
	currentSid := "sid-current"

	cases := []struct {
		name  string
		state *aiAgentRoomState
		want  bool
	}{
		{
			name:  "running session of the current room",
			state: &aiAgentRoomState{SessionId: "s1", AgentUserId: "agent-1", RoomSid: currentSid, State: plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING},
			want:  true,
		},
		{
			name:  "paused session of the current room",
			state: &aiAgentRoomState{SessionId: "s1", AgentUserId: "agent-1", RoomSid: currentSid, State: plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_PAUSED},
			want:  true,
		},
		{
			name:  "stopped session",
			state: &aiAgentRoomState{SessionId: "s1", AgentUserId: "agent-1", RoomSid: currentSid, State: plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED},
			want:  false,
		},
		{
			name:  "session of a replaced room instance",
			state: &aiAgentRoomState{SessionId: "s1", AgentUserId: "agent-1", RoomSid: "sid-replaced", State: plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING},
			want:  false,
		},
		{
			name:  "no stored state",
			state: nil,
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := testModelWithJetStream(t, &memoryJetStream{entries: map[string][]byte{
				natsservice.RoomInfoKeyPrefix + natsservice.RoomSidKey: []byte(currentSid),
			}})
			if tc.state != nil {
				storeRoomState(t, m, roomId, tc.state)
			}

			if got := m.IsAgentActive(context.Background(), roomId); got != tc.want {
				t.Fatalf("IsAgentActive() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The agent is the presenter of its 1-on-1 AI agent session room, so only its
// human participant may export the workspace; observers and internal identities
// stay out.
func TestIsAgenticWorkspaceExportParticipant(t *testing.T) {
	roomMeta := func(isBreakout, isAllow bool, mode plugnmeet.AIAgentSessionMode, allowed []string) *plugnmeet.RoomMetadata {
		return &plugnmeet.RoomMetadata{
			IsBreakoutRoom: isBreakout,
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				InsightsFeatures: &plugnmeet.InsightsFeatures{
					AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
						IsAllow:     isAllow,
						SessionMode: mode,
						AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{
							AllowedParticipantIds: allowed,
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name   string
		meta   *plugnmeet.RoomMetadata
		userId string
		want   bool
	}{
		{
			name:   "session room allows its named participant",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"learner-1"}),
			userId: "learner-1",
			want:   true,
		},
		{
			name:   "session room rejects an observing admin",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"learner-1"}),
			userId: "admin-1",
		},
		{
			name:   "session room rejects an empty roster",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, nil),
			userId: "learner-1",
		},
		{
			name:   "session room rejects an internal agent identity",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"pnm_agent-ai_agent-1"}),
			userId: "pnm_agent-ai_agent-1",
		},
		{
			name:   "open-per-user session room allows its human participant without a roster",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER, nil),
			userId: "learner-1",
			want:   true,
		},
		{
			name:   "open-per-user session room rejects an internal agent identity",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER, nil),
			userId: "pnm_agent-ai_agent-1",
		},
		{
			name:   "open-per-user parent room is never a session room",
			meta:   roomMeta(false, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER, []string{"learner-1"}),
			userId: "learner-1",
		},
		{
			name:   "agent disabled room is never a session room",
			meta:   roomMeta(true, false, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"learner-1"}),
			userId: "learner-1",
		},
		{
			name:   "missing user id never qualifies",
			meta:   roomMeta(true, true, plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"learner-1"}),
			userId: "",
		},
		{
			name:   "missing metadata never qualifies",
			meta:   nil,
			userId: "learner-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAgenticWorkspaceExportParticipant(tt.meta, tt.userId); got != tt.want {
				t.Errorf("IsAgenticWorkspaceExportParticipant() = %v, want %v", got, tt.want)
			}
		})
	}
}
