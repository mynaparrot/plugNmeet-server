package models

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-protocol/utils"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/sirupsen/logrus"
)

// TestValidateRoomAIAgentFeaturesAutoGenUserId proves that a controlled-users
// room cannot auto-generate participant ids, because a generated id would
// bypass the pre-authorized roster.
func TestValidateRoomAIAgentFeaturesAutoGenUserId(t *testing.T) {
	newReq := func(mode plugnmeet.AIAgentSessionMode, autoGen *bool, cfg *plugnmeet.AIAgentAutoSessionConfig) *plugnmeet.CreateRoomReq {
		return &plugnmeet.CreateRoomReq{
			RoomId: "room-1",
			Metadata: &plugnmeet.RoomMetadata{
				RoomFeatures: &plugnmeet.RoomCreateFeatures{
					AutoGenUserId: autoGen,
					InsightsFeatures: &plugnmeet.InsightsFeatures{
						IsAllow: true,
						AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
							IsAllow:      true,
							SystemPrompt: "teach fractions",
							Topic:        "fractions",
							SessionMode:  mode,
							// a room-managed provider keeps the validator off the server config
							CustomProvider:    &plugnmeet.InsightsAIAgentCustomProvider{Provider: "google", ApiKey: "google-key"},
							AutoSessionConfig: cfg,
						},
					},
				},
			},
		}
	}
	m := &RoomModel{app: &config.AppConfig{}, aiAgentModel: new(AIAgentModel), logger: logrus.NewEntry(logrus.New())}
	ctx := context.Background()

	rejected := newReq(modeControlled, new(true), controlledConfig("learner-1"))
	if err := m.validateAIAgentFeatures(ctx, rejected, m.logger); !errors.Is(err, config.ErrAIAgentAutoGenUserIdUnsupported) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentAutoGenUserIdUnsupported)
	}

	allowed := []struct {
		name string
		req  *plugnmeet.CreateRoomReq
	}{
		{name: "normal room", req: newReq(modeNormalRoom, new(true), nil)},
		{name: "open per user", req: newReq(modeOpenPerUse, new(true), openPerUserConfig(3))},
		{name: "controlled with auto gen disabled", req: newReq(modeControlled, new(false), controlledConfig("learner-1"))},
		{name: "controlled with auto gen unset", req: newReq(modeControlled, nil, controlledConfig("learner-1"))},
	}

	for _, tt := range allowed {
		t.Run(tt.name, func(t *testing.T) {
			if err := m.validateAIAgentFeatures(ctx, tt.req, m.logger); err != nil {
				t.Fatalf("unexpected refusal: %v", err)
			}
		})
	}
}

// The session normalization runs before the validation, so a room whose agent
// cannot write to the whiteboard is still accepted with the drawing quota that
// stays refused everywhere else.
func TestAIAgentSessionRoomNormalizationRunsBeforeValidation(t *testing.T) {
	newReq := func(mode plugnmeet.AIAgentSessionMode, cfg *plugnmeet.AIAgentAutoSessionConfig) *plugnmeet.CreateRoomReq {
		return &plugnmeet.CreateRoomReq{
			RoomId: "room-session",
			Metadata: &plugnmeet.RoomMetadata{
				RoomFeatures: &plugnmeet.RoomCreateFeatures{
					BreakoutRoomFeatures: &plugnmeet.BreakoutRoomFeatures{IsAllow: false},
					InsightsFeatures: &plugnmeet.InsightsFeatures{
						IsAllow: true,
						AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
							IsAllow:              true,
							SystemPrompt:         "teach fractions",
							Topic:                "fractions",
							SessionMode:          mode,
							AutoSessionConfig:    cfg,
							AllowWhiteboardWrite: false,
							AllowVisionCapture:   true,
							AllowPolls:           true,
							ActivityRules:        &plugnmeet.InsightsAIAgentActivityRules{MinWhiteboardDrawings: 2, MinQuizzes: 1},
							// a BYOK provider keeps the validator off the server config
							CustomProvider: &plugnmeet.InsightsAIAgentCustomProvider{Provider: "google", ApiKey: "google-key"},
						},
					},
				},
			},
		}
	}
	m := &RoomModel{app: &config.AppConfig{}, aiAgentModel: new(AIAgentModel), logger: logrus.NewEntry(logrus.New())}
	ctx := context.Background()

	// a controlled session room is normalized first, so the unreachable drawing
	// quota never reaches the validator
	session := newReq(modeControlled, controlledConfig("learner-1"))
	m.applyAIAgentRoomDefaults(session)
	if err := m.validateAIAgentFeatures(ctx, session, m.logger); err != nil {
		t.Fatalf("unexpected refusal: %v", err)
	}
	agent := session.GetMetadata().GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures()
	if agent.GetAllowVisionCapture() {
		t.Error("allow_vision_capture = true, want it disabled")
	}
	if got := agent.GetActivityRules().GetMinWhiteboardDrawings(); got != 0 {
		t.Errorf("min_whiteboard_drawings = %d, want it normalized to 0 before validation", got)
	}
	if got := agent.GetActivityRules().GetMinQuizzes(); got != 1 {
		t.Errorf("min_quizzes = %d, want the host value 1 untouched", got)
	}

	// a normal room carries no session normalization, so the validator keeps
	// refusing the quota of a whiteboard the agent may not write to
	normal := newReq(modeNormalRoom, nil)
	m.applyAIAgentRoomDefaults(normal)
	if got := normal.GetMetadata().GetRoomFeatures().GetInsightsFeatures().GetAiAgentFeatures().GetActivityRules().GetMinWhiteboardDrawings(); got != 2 {
		t.Errorf("min_whiteboard_drawings = %d, want the host value 2 kept", got)
	}
	if err := m.validateAIAgentFeatures(ctx, normal, m.logger); !errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
	}
}

// newExternalURLHookConfig returns a one-shot external_url_hook script. The script
// writes the request it received to recordFile, when given, and then answers with
// answer.
func newExternalURLHookConfig(t *testing.T, recordFile, answer string) *hooks.Config {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\n"
	if recordFile != "" {
		script += "cat > " + recordFile + "\n"
	}
	script += "echo '" + answer + "'\n"

	path := filepath.Join(dir, "external_url_hook.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &hooks.Config{ExternalUrlHook: &hooks.HookScriptConfig{
		Scripts: []hooks.HookScript{{Script: path, IsOneShot: true}},
	}}
	if err := cfg.Initialize(context.Background(), hooks.InitOptions{
		RootWorkingDir: dir,
		DefaultTimeout: 10 * time.Second,
		Logger:         logrus.New(),
	}, hooks.Category{Name: hooks.HookNameExternalUrl, Config: cfg.ExternalUrlHook}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newExternalURLRoomModel() *RoomModel {
	return &RoomModel{
		app:          &config.AppConfig{},
		aiAgentModel: new(AIAgentModel),
		logger:       logrus.NewEntry(logrus.New()),
	}
}

// externalURLRoomRequest builds a room creation request with an enabled AI agent
// that manages its own provider, so no server-side insights config is needed.
func externalURLRoomRequest(knowledgeURLs ...string) *plugnmeet.CreateRoomReq {
	return &plugnmeet.CreateRoomReq{
		RoomId: "room-ext-url",
		Metadata: &plugnmeet.RoomMetadata{
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				InsightsFeatures: &plugnmeet.InsightsFeatures{
					IsAllow: true,
					AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
						IsAllow:              true,
						SystemPrompt:         "teach fractions",
						Topic:                "fractions",
						AllowedKnowledgeUrls: knowledgeURLs,
						CustomProvider:       &plugnmeet.InsightsAIAgentCustomProvider{Provider: "google", ApiKey: "google-key"},
					},
				},
			},
		},
	}
}

func readHookRequest(t *testing.T, recordFile string) hooks.ExternalUrlHookData {
	t.Helper()

	raw, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("the external_url_hook was not called: %v", err)
	}
	var record hooks.ExternalUrlHookData
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("unmarshal hook request: %v", err)
	}
	return record
}

func TestValidateAiExternalUrlsRefusesUnusableKnowledgePrefixes(t *testing.T) {
	m := newExternalURLRoomModel()
	ctx := context.Background()

	for name, url := range map[string]string{
		"http scheme":      "http://docs.example.com/kb",
		"raw ip":           "https://1.2.3.4/docs",
		"loopback host":    "https://localhost/docs",
		"single label":     "https://intranet/docs",
		"non default port": "https://docs.example.com:8443/kb",
	} {
		t.Run(name, func(t *testing.T) {
			err := m.validateAiExternalUrls(ctx, externalURLRoomRequest(url), m.logger)
			if !errors.Is(err, config.ErrAIAgentInvalidRequest) {
				t.Fatalf("err = %v, want %v", err, config.ErrAIAgentInvalidRequest)
			}
		})
	}

	t.Run("public prefix", func(t *testing.T) {
		req := externalURLRoomRequest("https://docs.example.com/kb")
		if err := m.validateAiExternalUrls(ctx, req, m.logger); err != nil {
			t.Fatalf("a public prefix must pass: %v", err)
		}
	})

	t.Run("breakout room inherits its parent", func(t *testing.T) {
		req := externalURLRoomRequest("http://docs.example.com/kb")
		req.Metadata.IsBreakoutRoom = true
		if err := m.validateAiExternalUrls(ctx, req, m.logger); err != nil {
			t.Fatalf("a breakout room must not re-validate its parent's prefixes: %v", err)
		}
	})

	t.Run("agent disabled", func(t *testing.T) {
		req := externalURLRoomRequest("http://docs.example.com/kb")
		req.Metadata.RoomFeatures.InsightsFeatures.AiAgentFeatures.IsAllow = false
		if err := m.validateAiExternalUrls(ctx, req, m.logger); err != nil {
			t.Fatalf("a disabled agent approves nothing: %v", err)
		}
	})
}

func TestValidateAiExternalUrlsRunsTheKnowledgeHook(t *testing.T) {
	m := newExternalURLRoomModel()
	ctx := context.Background()
	recordFile := filepath.Join(t.TempDir(), "knowledge-hook.json")
	m.app.Hooks = newExternalURLHookConfig(t, recordFile, "{}")

	req := externalURLRoomRequest("https://docs.example.com/kb")
	if err := m.validateAiExternalUrls(ctx, req, m.logger); err != nil {
		t.Fatalf("unexpected refusal: %v", err)
	}

	record := readHookRequest(t, recordFile)
	if record.Stage != hooks.ExternalUrlHookStageValidate {
		t.Errorf("stage = %q, want %q", record.Stage, hooks.ExternalUrlHookStageValidate)
	}
	if record.Type != hooks.ExternalUrlHookTypeKnowledge {
		t.Errorf("type = %q, want %q", record.Type, hooks.ExternalUrlHookTypeKnowledge)
	}
	if record.RoomId != req.RoomId {
		t.Errorf("room id = %q, want %q", record.RoomId, req.RoomId)
	}
	if record.Url != "https://docs.example.com/kb" {
		t.Errorf("url = %q, want the approved prefix", record.Url)
	}
	if len(record.AllowedUrls) != 1 || record.AllowedUrls[0] != "https://docs.example.com/kb" {
		t.Errorf("allowed urls = %v, want the room's prefixes", record.AllowedUrls)
	}

	// a script that refuses the room rejects the creation with its own error and
	// is never reported as an invalid request
	m.app.Hooks = newExternalURLHookConfig(t, "", `{"error":"denied by policy"}`)
	err := m.validateAiExternalUrls(ctx, req, m.logger)
	if err == nil {
		t.Fatal("a refusing hook must reject the room")
	}
	if errors.Is(err, config.ErrAIAgentInvalidRequest) {
		t.Errorf("err = %v, must not be reported as an invalid request", err)
	}
	if !strings.Contains(err.Error(), "denied by policy") {
		t.Errorf("err = %v, want the hook's reason", err)
	}
}

func TestValidateAiExternalUrlsRunsTheAIAgentMCPHook(t *testing.T) {
	m := newExternalURLRoomModel()
	ctx := context.Background()

	req := externalURLRoomRequest()
	req.Metadata.RoomFeatures.InsightsFeatures.AiAgentFeatures.McpServers = map[string]*plugnmeet.ExternalMCPServerConfig{
		"docs": {Url: "https://mcp.example.com/mcp"},
	}

	recordFile := filepath.Join(t.TempDir(), "mcp-hook.json")
	m.app.Hooks = newExternalURLHookConfig(t, recordFile, "{}")
	if err := m.validateAiExternalUrls(ctx, req, m.logger); err != nil {
		t.Fatalf("unexpected refusal: %v", err)
	}

	record := readHookRequest(t, recordFile)
	if record.Stage != hooks.ExternalUrlHookStageValidate {
		t.Errorf("stage = %q, want %q", record.Stage, hooks.ExternalUrlHookStageValidate)
	}
	if record.Type != hooks.ExternalUrlHookTypeMCP {
		t.Errorf("type = %q, want %q", record.Type, hooks.ExternalUrlHookTypeMCP)
	}
	if record.ServerKey != "docs" {
		t.Errorf("server key = %q, want docs", record.ServerKey)
	}
	if record.Url != "https://mcp.example.com/mcp" {
		t.Errorf("url = %q, want the configured endpoint", record.Url)
	}
	if record.RoomId != req.RoomId {
		t.Errorf("room id = %q, want %q", record.RoomId, req.RoomId)
	}

	m.app.Hooks = newExternalURLHookConfig(t, "", `{"error":"denied by policy"}`)
	err := m.validateAiExternalUrls(ctx, req, m.logger)
	if err == nil {
		t.Fatal("a refusing hook must reject the room")
	}
	if errors.Is(err, config.ErrAIAgentInvalidMCPServer) {
		t.Errorf("err = %v, must not be reported as an invalid mcp server", err)
	}
	if !strings.Contains(err.Error(), "denied by policy") {
		t.Errorf("err = %v, want the hook's reason", err)
	}
}

func TestValidateAiExternalUrlsRunsTheTextChatMCPHook(t *testing.T) {
	m := newExternalURLRoomModel()
	ctx := context.Background()
	req := &plugnmeet.CreateRoomReq{
		RoomId: "room-text-chat-hook",
		Metadata: &plugnmeet.RoomMetadata{
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				InsightsFeatures: &plugnmeet.InsightsFeatures{
					IsAllow: true,
					AiFeatures: &plugnmeet.InsightsAIFeatures{
						IsAllow: true,
						AiTextChatFeatures: &plugnmeet.InsightsAITextChatFeatures{
							IsAllow: true,
							McpServers: map[string]*plugnmeet.ExternalMCPServerConfig{
								"kb": {Url: "https://kb.example.com/mcp"},
							},
						},
					},
				},
			},
		},
	}

	recordFile := filepath.Join(t.TempDir(), "text-chat-hook.json")
	m.app.Hooks = newExternalURLHookConfig(t, recordFile, "{}")
	if err := m.validateAiExternalUrls(ctx, req, m.logger); err != nil {
		t.Fatalf("unexpected refusal: %v", err)
	}

	record := readHookRequest(t, recordFile)
	if record.Stage != hooks.ExternalUrlHookStageValidate || record.Type != hooks.ExternalUrlHookTypeMCP {
		t.Errorf("record = %+v, want the validate stage of an mcp url", record)
	}
	if record.ServerKey != "kb" || record.RoomId != req.RoomId {
		t.Errorf("record = %+v, want the room's server key", record)
	}

	m.app.Hooks = newExternalURLHookConfig(t, "", `{"error":"denied by policy"}`)
	if err := m.validateAiExternalUrls(ctx, req, m.logger); err == nil {
		t.Fatal("a refusing hook must reject the room")
	}
}

func TestValidateExternalUrl(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "https", url: "https://example.com/video.mp4"},
		{name: "http with port", url: "http://example.com:8080/video.mp4"},
		{name: "upper case scheme", url: "HTTPS://example.com/video.mp4"},
		{name: "missing scheme", url: "example.com/video.mp4", wantErr: true},
		{name: "empty host", url: "https:///video.mp4", wantErr: true},
		{name: "javascript", url: "javascript:alert(1)", wantErr: true},
		{name: "data", url: "data:text/html,<script>alert(1)</script>", wantErr: true},
		{name: "file", url: "file:///etc/passwd", wantErr: true},
		{name: "ftp", url: "ftp://example.com/video.mp4", wantErr: true},
		{name: "empty", url: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateExternalUrl(tt.url)
			if tt.wantErr != (err != nil) {
				t.Fatalf("validateExternalUrl(%q) error = %v, wantErr %v", tt.url, err, tt.wantErr)
			}
		})
	}
}

func TestExternalMediaHandlersRejectUnsafeUrls(t *testing.T) {
	m := &RoomModel{logger: logrus.NewEntry(logrus.New())}
	unsafe := []string{"javascript:alert(1)", "data:text/html,<script>alert(1)</script>", "file:///etc/passwd"}

	for _, url := range unsafe {
		linkReq := &plugnmeet.ExternalDisplayLinkReq{
			RoomId: "room-id",
			UserId: "user-id",
			Url:    &url,
		}
		if _, err := m.startExternalDisplay(linkReq); err == nil {
			t.Errorf("startExternalDisplay accepted unsafe url %q", url)
		}

		mediaReq := &plugnmeet.ExternalMediaPlayerReq{
			RoomId: "room-id",
			UserId: "user-id",
			Url:    &url,
		}
		if _, err := m.startExternalMediaPlayBack(mediaReq); err == nil {
			t.Errorf("startExternalMediaPlayBack accepted unsafe url %q", url)
		}
	}
}

// TestValidatePreassignedBreakoutRoomsUsesNormalizedServerMax proves the
// server-wide breakout cap still bounds pre-assignments now that request
// defaulting no longer mutates the shared room default settings.
func TestValidatePreassignedBreakoutRoomsUsesNormalizedServerMax(t *testing.T) {
	newModel := func(maxRooms uint32) *RoomModel {
		return &RoomModel{
			app:    &config.AppConfig{RoomDefaultSettings: &utils.RoomDefaultSettings{MaxNumBreakoutRooms: new(maxRooms)}},
			logger: logrus.NewEntry(logrus.New()),
		}
	}
	newReq := func(count int) *plugnmeet.CreateRoomReq {
		rooms := make([]*plugnmeet.PreassignedBreakoutRoom, count)
		for i := range rooms {
			rooms[i] = new(plugnmeet.PreassignedBreakoutRoom)
		}
		return &plugnmeet.CreateRoomReq{
			RoomId: "room-1",
			Metadata: &plugnmeet.RoomMetadata{
				RoomFeatures: &plugnmeet.RoomCreateFeatures{
					BreakoutRoomFeatures: &plugnmeet.BreakoutRoomFeatures{
						IsAllow:            false,
						AllowedNumberRooms: 0,
						PreassignedRooms:   rooms,
					},
				},
			},
		}
	}

	t.Run("cap is enforced when the request allows no rooms", func(t *testing.T) {
		m := newModel(utils.BreakoutRoomMaxCap)
		r := newReq(int(utils.BreakoutRoomMaxCap) + 1)
		m.setRoomDefaults(r)
		if err := m.validatePreassignedBreakoutRooms(r, m.logger); !errors.Is(err, config.ErrRoomPreassignedLimit) {
			t.Fatalf("err = %v, want %v", err, config.ErrRoomPreassignedLimit)
		}
		if got := *m.app.RoomDefaultSettings.MaxNumBreakoutRooms; got != utils.BreakoutRoomMaxCap {
			t.Fatalf("shared MaxNumBreakoutRooms = %d, want %d", got, utils.BreakoutRoomMaxCap)
		}
	})

	t.Run("configured lower max is enforced", func(t *testing.T) {
		m := newModel(2)
		r := newReq(3)
		m.setRoomDefaults(r)
		if err := m.validatePreassignedBreakoutRooms(r, m.logger); !errors.Is(err, config.ErrRoomPreassignedLimit) {
			t.Fatalf("err = %v, want %v", err, config.ErrRoomPreassignedLimit)
		}
	})

	t.Run("count within max is accepted", func(t *testing.T) {
		m := newModel(2)
		r := newReq(2)
		m.setRoomDefaults(r)
		if err := m.validatePreassignedBreakoutRooms(r, m.logger); err != nil {
			t.Fatalf("unexpected refusal: %v", err)
		}
	})
}
