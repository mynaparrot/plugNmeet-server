package models

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	"github.com/mynaparrot/plugnmeet-insights/providers/fake"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
)

// metadataJetStream serves one room metadata document from the room bucket, so the
// models run without a NATS server.
type metadataJetStream struct {
	jetstream.JetStream
	raw []byte
}

func (j metadataJetStream) KeyValue(context.Context, string) (jetstream.KeyValue, error) {
	return metadataKV{raw: j.raw}, nil
}

type metadataKV struct {
	jetstream.KeyValue
	raw []byte
}

func (kv metadataKV) Get(context.Context, string) (jetstream.KeyValueEntry, error) {
	return metadataEntry{raw: kv.raw}, nil
}

type metadataEntry struct {
	jetstream.KeyValueEntry
	raw []byte
}

func (e metadataEntry) Value() []byte { return e.raw }

func newInsightsTestModelWithMetadata(t *testing.T, meta *plugnmeet.RoomMetadata) *InsightsModel {
	t.Helper()

	raw, err := protojson.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal room metadata: %v", err)
	}
	ttl := 2 * time.Hour
	m := newInsightsTestModel(newAIAgentTestRedis(t))
	m.natsService = natsservice.New(natsservice.Args{
		Ctx:    context.Background(),
		App:    &config.AppConfig{NatsInfo: config.NatsInfo{DefaultTTL: &ttl}},
		Js:     metadataJetStream{raw: raw},
		Logger: logrus.New(),
	})

	return m
}

func aiChatRequestFrom(src plugnmeet.InsightsAIRequestSource) *plugnmeet.InsightsAIRequestSource {
	return &src
}

// aiChatRoomMetadata builds the metadata of a room that carries the AI agent
// features, either as a 1-on-1 session room or as a normal room, plus an enabled
// AI text chat feature whose allow-list excludes the test user.
func aiChatRoomMetadata(isBreakoutRoom, isAgentAllowed bool) *plugnmeet.RoomMetadata {
	return &plugnmeet.RoomMetadata{
		IsBreakoutRoom: isBreakoutRoom,
		RoomFeatures: &plugnmeet.RoomCreateFeatures{
			InsightsFeatures: &plugnmeet.InsightsFeatures{
				IsAllow: true,
				AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
					IsAllow:          isAgentAllowed,
					AllowChatMessage: true,
				},
				AiFeatures: &plugnmeet.InsightsAIFeatures{
					IsAllow: true,
					AiTextChatFeatures: &plugnmeet.InsightsAITextChatFeatures{
						IsAllow:           true,
						IsEnabled:         true,
						IsAllowedEveryone: false,
					},
				},
			},
		},
	}
}

// TestExecuteAITextChatRouting locks in that only a 1-on-1 AI agent session room
// forwards an AI Chat message to the agent. A group room or the parent lobby of
// per-user sessions inherits ai_agent_features.is_allow but runs no agent, so its
// text chat must keep using the configured provider instead of failing with
// ai-agent.errors.session-not-started.
func TestExecuteAITextChatRouting(t *testing.T) {
	tests := []struct {
		name string
		meta *plugnmeet.RoomMetadata
		req  *plugnmeet.InsightsAITextChatContent
		want string
	}{
		{
			name: "1-on-1 agent session room routes to the agent",
			meta: aiChatRoomMetadata(true, true),
			req: &plugnmeet.InsightsAITextChatContent{
				Text:        "hello",
				RequestFrom: aiChatRequestFrom(plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT),
			},
			want: "ai-agent.errors.session-not-started",
		},
		{
			name: "normal room with agent features falls through to the provider",
			meta: aiChatRoomMetadata(false, true),
			req: &plugnmeet.InsightsAITextChatContent{
				Text:        "hello",
				RequestFrom: aiChatRequestFrom(plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT),
			},
			want: "insights.ai-text-chat.not-allowed",
		},
		{
			name: "breakout room without the agent falls through to the provider",
			meta: aiChatRoomMetadata(true, false),
			req: &plugnmeet.InsightsAITextChatContent{
				Text:        "hello",
				RequestFrom: aiChatRequestFrom(plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT),
			},
			want: "insights.ai-text-chat.not-allowed",
		},
		{
			name: "notepad request in a 1-on-1 room stays on its own surface",
			meta: aiChatRoomMetadata(true, true),
			req: &plugnmeet.InsightsAITextChatContent{
				Text:        "hello",
				RequestFrom: aiChatRequestFrom(plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_NOTEPAD),
			},
			want: "insights.ai-text-chat.not-allowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newInsightsTestModelWithMetadata(t, tt.meta)

			err := m.ExecuteAITextChat(tt.req, "room-1", "user-1")
			if err == nil {
				t.Fatalf("ExecuteAITextChat() returned no error, want %q", tt.want)
			}
			if err.Error() != tt.want {
				t.Fatalf("ExecuteAITextChat() error = %q, want %q", err.Error(), tt.want)
			}
		})
	}
}

// TestRecordAITextChatUsageAndCostPricingPrecedence pins the live-cost pricing order: role key, then model, then default.
func TestRecordAITextChatUsageAndCostPricingPrecedence(t *testing.T) {
	const promptTokens, completionTokens uint32 = 1200, 800
	rate := func(in, out float64) insights.ModelPricing {
		return insights.ModelPricing{InputPricePerMillionTokens: in, OutputPricePerMillionTokens: out}
	}
	sharedModel := map[string]interface{}{"chat_model": "gemini-2.0-flash", "summarize_model": "gemini-2.0-flash"}

	tests := []struct {
		name     string
		provider insights.ProviderType
		roomId   string
		taskType insights.AITaskType
		model    string
		options  map[string]interface{}
		pricing  map[string]insights.ModelPricing
		wantIn   float64
		wantOut  float64
	}{
		{
			name:     "role key prices the task",
			roomId:   "room-cost-role",
			taskType: insights.AITaskTypeChat,
			model:    "gemini-2.5-pro",
			options:  map[string]interface{}{"chat_model": "gemini-2.5-pro"},
			pricing:  map[string]insights.ModelPricing{"chat_model": rate(3.50, 10.50)},
			wantIn:   3.50,
			wantOut:  10.50,
		},
		{
			name:     "concrete model prices an unset role key",
			roomId:   "room-cost-model",
			taskType: insights.AITaskTypeSummarize,
			model:    "gemini-2.0-flash",
			options:  map[string]interface{}{"summarize_model": "gemini-2.0-flash"},
			pricing:  map[string]insights.ModelPricing{"gemini-2.0-flash": rate(0.35, 0.70)},
			wantIn:   0.35,
			wantOut:  0.70,
		},
		{
			name:     "default prices an unpriced task",
			roomId:   "room-cost-default",
			taskType: insights.AITaskTypeChat,
			model:    "gemini-3.1-flash-lite",
			options:  map[string]interface{}{"chat_model": "gemini-3.1-flash-lite"},
			pricing:  map[string]insights.ModelPricing{"default": rate(1.00, 2.00)},
			wantIn:   1.00,
			wantOut:  2.00,
		},
		{
			name:     "role key wins over the concrete model and the default",
			roomId:   "room-cost-precedence",
			taskType: insights.AITaskTypeChat,
			model:    "gemini-2.5-pro",
			options:  map[string]interface{}{"chat_model": "gemini-2.5-pro"},
			pricing: map[string]insights.ModelPricing{
				"chat_model":     rate(3.50, 10.50),
				"gemini-2.5-pro": rate(9.00, 9.00),
				"default":        rate(7.00, 7.00),
			},
			wantIn:  3.50,
			wantOut: 10.50,
		},
		{
			name:     "chat role keeps its own rate for a shared model",
			roomId:   "room-cost-shared-chat",
			taskType: insights.AITaskTypeChat,
			model:    "gemini-2.0-flash",
			options:  sharedModel,
			pricing: map[string]insights.ModelPricing{
				"chat_model":      rate(3.50, 10.50),
				"summarize_model": rate(0.35, 0.70),
			},
			wantIn:  3.50,
			wantOut: 10.50,
		},
		{
			name:     "summarize role keeps its own rate for a shared model",
			roomId:   "room-cost-shared-summarize",
			taskType: insights.AITaskTypeSummarize,
			model:    "gemini-2.0-flash",
			options:  sharedModel,
			pricing: map[string]insights.ModelPricing{
				"chat_model":      rate(3.50, 10.50),
				"summarize_model": rate(0.35, 0.70),
			},
			wantIn:  0.35,
			wantOut: 0.70,
		},
		{
			name:     "the default keyword prices the built-in chat model",
			roomId:   "room-cost-built-in-chat",
			taskType: insights.AITaskTypeChat,
			model:    "default",
			options:  map[string]interface{}{"chat_model": "default"},
			pricing: map[string]insights.ModelPricing{
				"gemini-3.8-flash": rate(3.50, 10.50),
				"default":          rate(9.00, 9.00),
			},
			wantIn:  3.50,
			wantOut: 10.50,
		},
		{
			name:     "a blank chat model prices the built-in chat model",
			roomId:   "room-cost-blank-chat",
			taskType: insights.AITaskTypeChat,
			options:  map[string]interface{}{},
			pricing: map[string]insights.ModelPricing{
				"gemini-3.8-flash": rate(3.50, 10.50),
				"default":          rate(9.00, 9.00),
			},
			wantIn:  3.50,
			wantOut: 10.50,
		},
		{
			name:     "a blank summarize model prices the built-in summarize model",
			roomId:   "room-cost-blank-summarize",
			taskType: insights.AITaskTypeSummarize,
			options:  map[string]interface{}{},
			pricing: map[string]insights.ModelPricing{
				"gemini-3.8-flash": rate(0.35, 0.70),
				"default":          rate(9.00, 9.00),
			},
			wantIn:  0.35,
			wantOut: 0.70,
		},
		{
			name:     "the openai default keyword prices gpt-5.4",
			provider: insights.ProviderOpenAI,
			roomId:   "room-cost-openai-chat",
			taskType: insights.AITaskTypeChat,
			model:    "default",
			options:  map[string]interface{}{"chat_model": "default"},
			pricing: map[string]insights.ModelPricing{
				"gpt-5.4": rate(2.50, 15.00),
				"default": rate(9.00, 9.00),
			},
			wantIn:  2.50,
			wantOut: 15.00,
		},
		{
			name:     "the role key wins over the built-in model and the default",
			roomId:   "room-cost-role-over-built-in",
			taskType: insights.AITaskTypeChat,
			model:    "default",
			options:  map[string]interface{}{"chat_model": "default"},
			pricing: map[string]insights.ModelPricing{
				"chat_model":       rate(3.50, 10.50),
				"gemini-3.8-flash": rate(0.75, 3.75),
				"default":          rate(9.00, 9.00),
			},
			wantIn:  3.50,
			wantOut: 10.50,
		},
	}

	rc := newAIAgentTestRedis(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := tt.provider
			if provider == "" {
				provider = insights.ProviderGoogle
			}
			m := newInsightsServiceTestModel(t, rc, provider, insights.ServiceTypeAITextChat, tt.options, tt.pricing)

			m.recordAITextChatUsageAndCost(m.ctx, tt.roomId, "user-1", tt.taskType, tt.model, promptTokens, completionTokens, promptTokens+completionTokens)

			costs, err := m.redisService.GetInsightsLiveCost(m.ctx, tt.roomId)
			if err != nil {
				t.Fatalf("GetInsightsLiveCost() error = %v", err)
			}
			want := float64(promptTokens)/1000000*tt.wantIn + float64(completionTokens)/1000000*tt.wantOut
			if got := costs[insightsstore.LiveCostFieldAITextChat]; math.Abs(got-want) > 1e-12 {
				t.Fatalf("stored ai_text_chat cost = %v, want %v (all costs: %v)", got, want, costs)
			}
		})
	}
}

func newInsightsTestModel(rc redis.UniversalClient) *InsightsModel {
	aiAgent := newAIAgentTestModel(rc)

	return &InsightsModel{
		ctx:          context.Background(),
		redisService: aiAgent.redisService,
		logger:       aiAgent.logger,
	}
}

// newInsightsServiceTestModel configures one priced insights service of a room's model.
func newInsightsServiceTestModel(t *testing.T, rc redis.UniversalClient, provider insights.ProviderType, serviceType insights.ServiceType, options map[string]interface{}, pricing map[string]insights.ModelPricing) *InsightsModel {
	t.Helper()

	m := newInsightsTestModel(rc)
	m.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{
		Enabled: true,
		Providers: map[insights.ProviderType][]insights.ProviderAccount{
			provider: {{ID: "account-1"}},
		},
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			serviceType: {
				Provider: provider,
				ID:       "account-1",
				Options:  options,
				Pricing:  pricing,
			},
		},
	}}

	return m
}

// chatOnlyProvider hides the tool support of a provider, so the fallback path of
// textChatStream can be exercised.
type chatOnlyProvider struct {
	insights.Provider
}

func newPromptHistory() []*plugnmeet.InsightsAITextChatContent {
	return []*plugnmeet.InsightsAITextChatContent{
		{
			Role: plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_USER,
			Text: "prepare a quiz about the lesson",
		},
	}
}

func drainChatStream(t *testing.T, stream <-chan *plugnmeet.InsightsAITextChatStreamResult) string {
	t.Helper()

	var text strings.Builder
	last := false
	for res := range stream {
		text.WriteString(res.GetText())
		last = last || res.GetIsLastChunk()
	}
	if !last {
		t.Error("the stream must end with a last chunk")
	}

	return text.String()
}

func TestAITextChatAttachesToolsOnlyForAdmin(t *testing.T) {
	model := &InsightsModel{aiAgentModel: &AIAgentModel{}}
	runner := &insights.AITextChatToolRunner{
		Tools: []*insights.MCPToolSpec{{Name: "draft_quiz"}},
		Execute: func(ctx context.Context, callID, name, argsJSON string) (string, bool) {
			return `{"ok":true}`, false
		},
	}

	cases := []struct {
		name        string
		requestFrom plugnmeet.InsightsAIRequestSource
		ephemeral   bool
		userInfo    *plugnmeet.NatsKvUserInfo
		wantTools   bool
	}{
		{
			name:        "admin chat",
			requestFrom: plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT,
			userInfo:    &plugnmeet.NatsKvUserInfo{UserId: "admin-1", IsAdmin: true},
			wantTools:   true,
		},
		{
			name:        "non admin chat",
			requestFrom: plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT,
			userInfo:    &plugnmeet.NatsKvUserInfo{UserId: "user-1", IsAdmin: false},
		},
		{
			name:        "unknown user",
			requestFrom: plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT,
		},
		{
			name:        "admin notepad is ephemeral",
			requestFrom: plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_NOTEPAD,
			ephemeral:   true,
			userInfo:    &plugnmeet.NatsKvUserInfo{UserId: "admin-1", IsAdmin: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tools *insights.AITextChatToolRunner
			if model.shouldAttachAdminTools(tc.requestFrom, tc.ephemeral, tc.userInfo) {
				tools = runner
			}

			history := newPromptHistory()
			provider := fake.NewProvider()
			provider.ChatChunks = []string{"here you go"}

			stream, err := textChatStream(context.Background(), provider, "chat-model", history, tools)
			if err != nil {
				t.Fatalf("stream failed: %v", err)
			}
			if got := drainChatStream(t, stream); got != "here you go" {
				t.Errorf("streamed text = %q", got)
			}

			requests := provider.ChatRequests()
			if len(requests) != 1 {
				t.Fatalf("chat requests = %d, want 1", len(requests))
			}
			request := requests[0]
			if got := len(request.Tools) > 0; got != tc.wantTools {
				t.Fatalf("tools attached = %v, want %v (tools %+v)", got, tc.wantTools, request.Tools)
			}
			if !tc.wantTools {
				if got := request.History[0].GetText(); got != history[0].GetText() {
					t.Errorf("a request without tools must keep the stored history, first item = %q", got)
				}
				return
			}

			// The tool instructions travel to the provider only.
			if got := request.History[0].GetRole(); got != plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_SYSTEM {
				t.Errorf("first provider message role = %s, want system", got)
			}
			prompt := request.History[0].GetText()
			for _, want := range []string{"draft_quiz", "publish_quiz", "approval", "Speech-to-Text", "\"T\" icon", "spoken language", "ground the questions in the room's active context", "check connected ext_* question-bank or lesson/documentation tools first", "active whiteboard (whiteboard_capture_snapshot), existing polls (get_poll_results)", "meeting title and welcome message (get_room_info)", "connect the questions to both (e.g. PHP + HTML) so they stay anchored to the session"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("the admin tool instructions must mention %q", want)
				}
			}
			if got := request.History[len(request.History)-1].GetText(); got != history[0].GetText() {
				t.Errorf("the user prompt must stay last, got %q", got)
			}
			if got := history[0].GetRole(); got != plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_USER {
				t.Error("the stored history must not be mutated")
			}
			if got := history[0].GetText(); got != "prepare a quiz about the lesson" {
				t.Errorf("the stored prompt changed to %q", got)
			}
		})
	}
}

func TestAdminTextChatPromptCarriesApprovedSources(t *testing.T) {
	history := newPromptHistory()
	instruction := "[APPROVED KNOWLEDGE SOURCES]\n- https://docs.example.com/kb — kb (approved pages)"

	out := withAdminTextChatToolsPrompt(history, instruction)
	if len(out) != 2 {
		t.Fatalf("history = %d items, want the prompt plus the user turn", len(out))
	}
	prompt := out[0].GetText()
	for _, want := range []string{"draft_quiz", instruction} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the admin prompt must contain %q", want)
		}
	}
	if strings.Contains(history[0].GetText(), "[APPROVED KNOWLEDGE SOURCES]") {
		t.Error("the stored history must not be mutated")
	}
	if got := withAdminTextChatToolsPrompt(history, "   ")[0].GetText(); got != adminTextChatToolsPrompt {
		t.Error("an empty instruction must leave the built-in prompt unchanged")
	}
}

func TestAdminTextChatInstructionGroundingModes(t *testing.T) {
	docs := &plugnmeet.InsightsAIAgentFeatures{
		AllowWebFetch:        true,
		AllowedKnowledgeUrls: []string{"https://docs.example.com/kb/fractions.pdf"},
	}
	groundedPhrases := []string{
		"authoritative material and source of truth",
		"do NOT fall back to general knowledge",
		"retrieve that exact section and remain inside it",
	}
	freePhrases := []string{
		"No attached documents or external MCP sources are connected in this session",
		"general teaching knowledge within [SESSION SCOPE] and [HOST INSTRUCTION]",
	}

	cases := []struct {
		name        string
		features    *plugnmeet.InsightsAIAgentFeatures
		external    bool
		grounded    bool
		wantSources bool
	}{
		{"documents only", docs, false, true, true},
		{"mcp only", nil, true, true, false},
		{"both", docs, true, true, true},
		{"neither", nil, false, false, false},
		{"unusable documents only", &plugnmeet.InsightsAIAgentFeatures{
			AllowWebFetch:        true,
			AllowedKnowledgeUrls: []string{"http://insecure.example.com/doc.pdf"},
		}, false, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instruction := adminTextChatInstruction(tc.features, tc.external, "", nil)

			if tc.grounded {
				for _, want := range groundedPhrases {
					if !strings.Contains(instruction, want) {
						t.Errorf("grounded instruction is missing %q", want)
					}
				}
				for _, unwanted := range freePhrases {
					if strings.Contains(instruction, unwanted) {
						t.Errorf("grounded instruction must not contain %q", unwanted)
					}
				}
			} else {
				for _, want := range freePhrases {
					if !strings.Contains(instruction, want) {
						t.Errorf("source-free instruction is missing %q", want)
					}
				}
				if strings.Contains(instruction, "do NOT fall back to general knowledge") {
					t.Error("source-free instruction must not contain the no-training-fallback rule")
				}
			}

			if gotSources := strings.Contains(instruction, "[APPROVED KNOWLEDGE SOURCES]"); gotSources != tc.wantSources {
				t.Errorf("knowledge sources present = %v, want %v", gotSources, tc.wantSources)
			}
			if strings.Contains(strings.ToLower(instruction), "when no connected tool covers the topic") {
				t.Error("the old broad fallback wording must not survive")
			}

			prompt := withAdminTextChatToolsPrompt(newPromptHistory(), instruction)[0].GetText()
			if !strings.Contains(prompt, instruction) {
				t.Error("the room-specific instruction must be injected into the admin prompt")
			}
			if !strings.Contains(prompt, "draft_quiz") {
				t.Error("the built-in tool instructions must stay in the admin prompt")
			}
		})
	}
}

func TestAdminTextChatInstructionAppendsCachedGuide(t *testing.T) {
	features := &plugnmeet.InsightsAIAgentFeatures{
		AllowWebFetch:        true,
		AllowedKnowledgeUrls: []string{"https://docs.example.com/kb/fractions.pdf"},
	}
	guide := "AI-GENERATED NAVIGATION HINTS — NOT SOURCE TEXT\n" +
		"- https://docs.example.com/kb/fractions.pdf\n  summary: Fractions guide"

	instruction := adminTextChatInstruction(features, false, guide, nil)
	if !strings.Contains(instruction, "[APPROVED KNOWLEDGE SOURCES]") {
		t.Error("the approved sources must stay in the admin instruction")
	}
	if !strings.Contains(instruction, guide) {
		t.Error("the cached guide must be appended to the admin instruction")
	}
	if strings.Index(instruction, "AI-GENERATED NAVIGATION HINTS") < strings.Index(instruction, "[APPROVED KNOWLEDGE SOURCES]") {
		t.Error("the guide must follow the approved-source advertisement")
	}

	if got := adminTextChatInstruction(features, false, "   ", nil); strings.Contains(got, "AI-GENERATED NAVIGATION HINTS") {
		t.Error("an empty guide must leave the instruction unchanged")
	}
}

// The built-in admin prompt keeps the guidance its tool declarations cannot
// carry; the whiteboard layout, group and card-row prose now lives in the shared
// rules the declarations point at.
func TestAdminTextChatPromptKeepsOnlyItsOwnGuidance(t *testing.T) {
	for _, want := range []string{
		"never switch to the other surface just because a tool call failed once while opening; retry " +
			"the requested surface's tool once instead",
		"never use # (H1) headings",
		"### (H3) or ## (H2) for section titles and **bold** for sub-labels",
		"draft_quiz", "publish_quiz", `click the "T" icon`, "Speech-to-Text",
	} {
		if !strings.Contains(adminTextChatToolsPrompt, want) {
			t.Errorf("the admin prompt must keep %q", want)
		}
	}
	for _, gone := range []string{
		"every tool call creates one visual group",
		"choose cards_per_row from the content",
		"Place items that belong side-by-side",
		`Use layout="free_space" for a new or unrelated topic`,
		"which anchors to the group",
	} {
		if strings.Contains(adminTextChatToolsPrompt, gone) {
			t.Errorf("the admin prompt must not repeat the shared whiteboard rule %q", gone)
		}
	}
}

// An administrator's chat gets the canonical rules the tools of its own registry
// point at, so no pointer dangles.
func TestAdminTextChatInstructionCarriesTheRulesItsToolsPointAt(t *testing.T) {
	reg := mcp.BuildAdminTextChatToolRegistry(nil, mcp.ToolDependencies{})
	rules := reg.PromptRules()
	if len(rules) == 0 {
		t.Fatal("the admin registry points at shared rules, so it must ask for them")
	}

	instruction := adminTextChatInstruction(nil, reg.HasExternalTools(), "", rules)
	for _, rule := range append(mcp.WhiteboardPromptBlocks(), mcp.ExpectedUserWaitRule) {
		if !strings.Contains(instruction, strings.TrimSpace(rule)) {
			t.Errorf("the admin instruction must state the shared rule %q", rule)
		}
	}
	declarations := ""
	for _, spec := range reg.Specs() {
		declarations += fmt.Sprint(spec.Description, spec.InputSchema)
	}
	for _, pointer := range []string{
		"See the whiteboard placement rule in the system instruction.",
		"See the whiteboard anchor rule in the system instruction.",
		"See the whiteboard coordinate rule in the system instruction.",
		"See the whiteboard shape size rule in the system instruction.",
		"see the participant wait-time rule in the system instruction.",
	} {
		if !strings.Contains(declarations, pointer) {
			t.Errorf("the admin registry declarations must point with %q", pointer)
		}
	}

	prompt := withAdminTextChatToolsPrompt(newPromptHistory(), instruction)[0].GetText()
	if !strings.Contains(prompt, mcp.ExpectedUserWaitRule) || !strings.Contains(prompt, strings.TrimSpace(mcp.WhiteboardPromptBlocks()[0])) {
		t.Error("the shared rules must reach the admin system prompt")
	}

	// Without pointer-bearing tools the rule section stays out.
	if got := adminTextChatInstruction(nil, false, "", nil); strings.Contains(got, "Rules the tool declarations point at") {
		t.Error("an instruction without pointer-bearing tools must not add the rule section")
	}
}

func TestAITextChatFallsBackWhenTheProviderHasNoTools(t *testing.T) {
	history := newPromptHistory()
	provider := fake.NewProvider()
	provider.ChatChunks = []string{"plain answer"}

	// The wrapper hides AITextChatStreamWithTools.
	stream, err := textChatStream(context.Background(), chatOnlyProvider{Provider: provider}, "chat-model", history, &insights.AITextChatToolRunner{
		Tools:   []*insights.MCPToolSpec{{Name: "draft_quiz"}},
		Execute: func(context.Context, string, string, string) (string, bool) { return "{}", false },
	})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	if got := drainChatStream(t, stream); got != "plain answer" {
		t.Errorf("streamed text = %q", got)
	}

	requests := provider.ChatRequests()
	if len(requests) != 1 || len(requests[0].Tools) != 0 {
		t.Fatalf("the plain stream must be used, requests = %+v", requests)
	}
	if got := requests[0].History[0].GetRole(); got != plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_USER {
		t.Error("the fallback must not add the tool instructions")
	}
}

func TestAITextChatToolRunnerExecutesTools(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	aiAgent := newAIAgentTestModel(rc)
	model := newInsightsTestModel(rc)
	model.aiAgentModel = aiAgent

	runner := &insights.AITextChatToolRunner{
		Tools: []*insights.MCPToolSpec{{Name: mcp.ToolNotepadRead}},
		Execute: func(ctx context.Context, callID, name, argsJSON string) (string, bool) {
			return `{"ok":true}`, false
		},
	}

	provider := fake.NewProvider()
	provider.ChatToolCalls = []fake.ScriptedToolCall{{Name: mcp.ToolNotepadRead, ArgsJSON: "{}"}}
	provider.ChatChunks = []string{"done"}

	stream, err := textChatStream(context.Background(), provider, "chat-model", newPromptHistory(), runner)
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	_ = drainChatStream(t, stream)

	executions := provider.ToolExecutions()
	if len(executions) != 1 || executions[0].Name != mcp.ToolNotepadRead || executions[0].IsError {
		t.Fatalf("tool executions = %+v", executions)
	}
}

func TestShouldAttachAdminToolsNeedsTheAgentModel(t *testing.T) {
	userInfo := &plugnmeet.NatsKvUserInfo{UserId: "admin-1", IsAdmin: true}
	requestFrom := plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT

	if (&InsightsModel{}).shouldAttachAdminTools(requestFrom, false, userInfo) {
		t.Error("an unwired model must not attach tools")
	}
	if !(&InsightsModel{aiAgentModel: &AIAgentModel{}}).shouldAttachAdminTools(requestFrom, false, userInfo) {
		t.Error("an admin chat request must attach tools")
	}
}
