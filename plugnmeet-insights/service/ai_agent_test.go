package insightsservice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/livekit/media-sdk"
	lkauth "github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	avatarservice "github.com/mynaparrot/plugnmeet-insights/providers/avatar"
	"github.com/mynaparrot/plugnmeet-insights/providers/fake"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

// recordingAppMessage is one app message sent to the avatar.
type recordingAppMessage struct {
	topic   string
	payload []byte
}

type recordingPublisher struct {
	mu              sync.Mutex
	written         []byte
	flushes         int
	segments        int
	closed          bool
	playoutUntil    time.Time
	appMessages     []recordingAppMessage
	failAppMessages bool
}

func (p *recordingPublisher) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.written = append(p.written, data...)
	return len(data), nil
}

// EndSegment records how often the agent closed an utterance, so the tests can
// assert that a turn boundary reaches the publisher.
func (p *recordingPublisher) EndSegment() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.segments++
}

func (p *recordingPublisher) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushes++
	p.playoutUntil = time.Time{}
}

// setPlayout fakes audio queued for duration.
func (p *recordingPublisher) setPlayout(duration time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.playoutUntil = time.Now().Add(duration)
}

func (p *recordingPublisher) RemainingDuration() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.playoutUntil.After(time.Now()) {
		return time.Until(p.playoutUntil)
	}
	return 0
}

func (p *recordingPublisher) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
}

// SendAppMessage records the app messages sent to the avatar; failAppMessages
// makes them fail, as an avatar that has not joined the room yet would.
func (p *recordingPublisher) SendAppMessage(topic string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failAppMessages {
		return errors.New("destination participant has not joined the room")
	}
	p.appMessages = append(p.appMessages, recordingAppMessage{topic: topic, payload: append([]byte(nil), payload...)})
	return nil
}

func (p *recordingPublisher) setAppMessageFailure(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failAppMessages = fail
}

func (p *recordingPublisher) emotionMessages() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	emotions := make([]string, 0, len(p.appMessages))
	for _, msg := range p.appMessages {
		var payload struct {
			Properties struct {
				Emotion string `json:"emotion"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(msg.payload, &payload); err != nil {
			continue
		}
		emotions = append(emotions, msg.topic+":"+payload.Properties.Emotion)
	}
	return emotions
}

func (p *recordingPublisher) snapshot() (written []byte, flushes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.written...), p.flushes
}

func (p *recordingPublisher) segmentCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.segments
}

type recordingTransport struct {
	mu     sync.Mutex
	states []*plugnmeet.AIAgentStateMsg
}

func (t *recordingTransport) BroadcastAIAgentState(_ string, msg *plugnmeet.AIAgentStateMsg) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.states = append(t.states, msg)
	return nil
}

func (t *recordingTransport) lastState() plugnmeet.AIAgentRuntimeState {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.states) == 0 {
		return plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_UNSPECIFIED
	}
	return t.states[len(t.states)-1].GetState()
}

func (t *recordingTransport) lastStateMsg() *plugnmeet.AIAgentStateMsg {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.states) == 0 {
		return nil
	}
	return t.states[len(t.states)-1]
}

type agentTestEnv struct {
	agent     *AIAgent
	session   *fake.Session
	publisher *recordingPublisher
	transport *recordingTransport
}

func newAgentTestEnv(t *testing.T, registry *mcp.Registry, modify func(*aiAgentCoreArgs)) *agentTestEnv {
	t.Helper()

	env := newUnstartedAgentTestEnv(t, registry, modify)
	env.agent.Start()

	return env
}

// newUnstartedAgentTestEnv builds the agent without starting it, as the real
// path does while the knowledge warmup still runs.
func newUnstartedAgentTestEnv(t *testing.T, registry *mcp.Registry, modify func(*aiAgentCoreArgs)) *agentTestEnv {
	t.Helper()

	session := fake.NewSession()
	transport := &recordingTransport{}
	publisher := &recordingPublisher{}

	args := &aiAgentCoreArgs{
		Ctx:      context.Background(),
		Payload:  &insights.InsightsTaskPayload{RoomId: "room-" + t.Name(), ServiceType: insights.ServiceTypeAIAgent},
		Features: &plugnmeet.InsightsAIAgentFeatures{},
		Boundary: BoundaryConfig{
			AgentDisplayName:    "Ms. Ava",
			Topic:               "Grade 4 Fractions",
			StrictEnforcement:   true,
			AnchorIntervalTurns: 3,
		},
		Session:     session,
		Transport:   transport,
		Logger:      logrus.NewEntry(logrus.StandardLogger()),
		Registry:    registry,
		SessionId:   "session-1",
		AgentUserId: "pnm_agent-ai_agent-test",
	}
	if modify != nil {
		modify(args)
	}

	agent, err := newAIAgent(args)
	if err != nil {
		t.Fatalf("newAIAgent: %v", err)
	}
	agent.publisher = publisher
	t.Cleanup(func() { agent.Stop("test_done") })

	return &agentTestEnv{agent: agent, session: session, publisher: publisher, transport: transport}
}

func waitFor(t *testing.T, check func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

// echoTool is a server tool that returns the arguments it received.
func echoTool(name string) *mcp.Tool {
	return &mcp.Tool{
		Kind: mcp.ToolKindServer,
		Spec: &insights.MCPToolSpec{
			Name:        name,
			Description: "echo",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Handler: func(_ context.Context, call mcp.ToolCall) (mcp.ToolResult, error) {
			return mcp.ToolResult{OutputJSON: `{"echo":true}`}, nil
		},
	}
}

// The LiveKit identity must be the id the model layer registered in NATS;
// browsers look the agent up by it when its audio track arrives.
func TestNewAIAgentKeepsProvidedAgentUserId(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	if got := env.agent.AgentUserID(); got != "pnm_agent-ai_agent-test" {
		t.Fatalf("expected the provided agent user id, got %q", got)
	}
}

// The provider reads its tool list when the session is dialed later, so the
// late registrations must be in the options it receives.
func TestAIAgentSessionOptionsCarryLateRegisteredTools(t *testing.T) {
	var opts *insights.RealtimeSessionOptions
	newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		opts = &insights.RealtimeSessionOptions{}
		args.SessionOptions = opts
	})

	names := make(map[string]bool, len(opts.Tools))
	for _, spec := range opts.Tools {
		names[spec.Name] = true
	}
	for _, want := range []string{mcp.ToolManageUserWaitClock, toolNameReportOffTopic} {
		if !names[want] {
			t.Errorf("provider-facing tool list is missing %q: %v", want, names)
		}
	}
}

func TestAIAgentAudioDeltaWritesToPublisherAndMarksSpeaking(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})

	waitFor(t, func() bool {
		written, _ := env.publisher.snapshot()
		return len(written) == 4
	}, "agent audio written")
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING
	}, "speaking state broadcast")
}

// A provider that streams audio and then goes quiet without a turn-complete
// must not leave the status pill on SPEAKING.
func TestAIAgentSpeakingFallsBackToListeningWhenAudioStops(t *testing.T) {
	previous := aiAgentSpeakingIdle
	aiAgentSpeakingIdle = 30 * time.Millisecond
	t.Cleanup(func() { aiAgentSpeakingIdle = previous })

	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING
	}, "speaking state broadcast")
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING
	}, "listening state after the audio stopped")
}

func TestAIAgentBargeInFlushesQueuedAudio(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(
		insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4, 5, 6}},
		insights.RealtimeEvent{Type: insights.RealtimeEventInterrupted},
	)

	waitFor(t, func() bool {
		_, flushes := env.publisher.snapshot()
		return flushes == 1
	}, "publisher flush on barge-in")
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING
	}, "listening state after barge-in")
}

func TestAIAgentToolCallRunsExecutorAndAnswersProvider(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(echoTool("whiteboard_write_content"))
	env := newAgentTestEnv(t, registry, nil)

	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   "call-1",
		ToolName: "whiteboard_write_content",
		ArgsJSON: `{}`,
	})

	waitFor(t, func() bool {
		return len(env.session.ToolResults()) == 1
	}, "tool result sent")

	result := env.session.ToolResults()[0]
	if result.CallID != "call-1" || result.IsError || !strings.Contains(result.ResultJSON, "echo") {
		t.Fatalf("unexpected tool result: %+v", result)
	}
	// The answer is the provider's decision: the fake one resumes no turn, so
	// the finished tool only gives up its label instead of forcing THINKING.
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the tool result")
	if msg := env.transport.lastStateMsg(); msg.GetToolInProgress() != "" {
		t.Fatalf("a finished tool must give way, got tool %q", msg.GetToolInProgress())
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventThinking})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "thinking state while the answer is composed")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING
	}, "listening after the turn completed")
}

func TestAIAgentReportOffTopicRecordsStrike(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   "call-2",
		ToolName: toolNameReportOffTopic,
		ArgsJSON: `{"category":"unrelated_subject","user_request_summary":"asked about an election"}`,
	})

	waitFor(t, func() bool {
		return len(env.session.ToolResults()) == 1
	}, "off-topic tool result")

	result := env.session.ToolResults()[0]
	if result.ToolName != toolNameReportOffTopic || result.IsError {
		t.Fatalf("unexpected tool result: %+v", result)
	}
	if !strings.Contains(result.ResultJSON, `"recorded":true`) || !strings.Contains(result.ResultJSON, `"strikes":1`) {
		t.Fatalf("strikes were not reported: %s", result.ResultJSON)
	}
	if got := env.agent.guard.OffTopicRedirectsCount(); got != 1 {
		t.Fatalf("expected 1 recorded off-topic attempt, got %d", got)
	}
}

func TestAIAgentTurnCompleteInjectsAnchor(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	for i := 0; i < 3; i++ {
		env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	}

	waitFor(t, func() bool {
		for _, injected := range env.session.Contexts() {
			if strings.Contains(injected.Text, "[SYSTEM ANCHOR") && strings.Contains(injected.Text, "Grade 4 Fractions") {
				return true
			}
		}
		return false
	}, "topic anchor injection")
}

func TestAIAgentToolTurnDoesNotAdvanceAnchorCadence(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	// A tool-call turn ends silently, so it must not count as a spoken turn.
	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   "call-1",
		ToolName: "get_poll_results",
		ArgsJSON: `{}`,
	})
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})

	waitFor(t, func() bool {
		return env.agent.guard.TurnCount() == 0
	}, "the tool turn to be skipped")
	for _, injected := range env.session.Contexts() {
		if strings.Contains(injected.Text, "[SYSTEM ANCHOR") {
			t.Fatalf("a silent tool turn must not inject the anchor: %q", injected.Text)
		}
	}

	for i := 0; i < 3; i++ {
		env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	}

	waitFor(t, func() bool {
		for _, injected := range env.session.Contexts() {
			if strings.Contains(injected.Text, "[SYSTEM ANCHOR") && strings.Contains(injected.Text, "TURN 3") {
				return true
			}
		}
		return false
	}, "the anchor after three spoken turns")

	if got := env.agent.guard.TurnCount(); got != 3 {
		t.Fatalf("TurnCount = %d, want 3", got)
	}
}

func TestAIAgentPauseAndResume(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	if err := env.agent.Pause(); err != nil {
		t.Fatalf("pause: %v", err)
	}
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{9, 9, 9, 9}})
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_PAUSED
	}, "paused state")

	if written, _ := env.publisher.snapshot(); len(written) != 0 {
		t.Fatalf("paused agent must not write audio, wrote %d bytes", len(written))
	}

	if err := env.agent.Resume(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitFor(t, func() bool {
		return len(env.session.Contexts()) > 0
	}, "anchor injected on resume")
}

// A finished session must not be paused or resumed: both would flip its state
// back and report a success the caller mirrors into the shared store.
func TestAIAgentPauseAndResumeFailOnceStopped(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	env.agent.Stop("test_done")

	if err := env.agent.Pause(); !errors.Is(err, errAIAgentStopped) {
		t.Fatalf("Pause() = %v, want %v", err, errAIAgentStopped)
	}
	if err := env.agent.Resume(); !errors.Is(err, errAIAgentStopped) {
		t.Fatalf("Resume() = %v, want %v", err, errAIAgentStopped)
	}
	if got := env.agent.Status().GetState().GetState(); got != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED {
		t.Fatalf("state = %v, want the session left stopped", got)
	}
}

func TestAIAgentWhiteboardSceneBecomesUntrustedImage(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	err := env.agent.HandleWhiteboardScene(&plugnmeet.AIAgentWhiteboardSceneMsg{
		RoomId:         "room",
		Reason:         "participant_edit",
		WebpImage:      []byte{0x52, 0x49, 0x46, 0x46},
		SceneGraphJson: `{"elements":[]}`,
	})
	if err != nil {
		t.Fatalf("handle whiteboard scene: %v", err)
	}

	images := env.session.Images()
	if len(images) != 1 {
		t.Fatalf("expected 1 image, got %d", len(images))
	}
	if images[0].MIMEType != "image/webp" {
		t.Fatalf("unexpected mime type: %s", images[0].MIMEType)
	}
	if !strings.Contains(images[0].Caption, untrustedWorkspaceTag) {
		t.Fatalf("caption was not framed as untrusted: %s", images[0].Caption)
	}
}

func TestAIAgentWhiteboardImageWithoutMetadataIsFlagged(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	err := env.agent.HandleWhiteboardScene(&plugnmeet.AIAgentWhiteboardSceneMsg{
		RoomId:    "room",
		Reason:    "page_change",
		WebpImage: []byte{0x52, 0x49, 0x46, 0x46},
	})
	if err != nil {
		t.Fatalf("handle whiteboard scene: %v", err)
	}

	images := env.session.Images()
	if len(images) != 1 {
		t.Fatalf("expected 1 image, got %d", len(images))
	}
	if !strings.Contains(images[0].Caption, untrustedWorkspaceTag) {
		t.Fatalf("caption was not framed as untrusted: %s", images[0].Caption)
	}
	if !strings.Contains(images[0].Caption, "without element metadata") {
		t.Fatalf("an image without metadata must be flagged: %s", images[0].Caption)
	}
}

func TestAIAgentWhiteboardSceneWithoutImageSendsContextText(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	err := env.agent.HandleWhiteboardScene(&plugnmeet.AIAgentWhiteboardSceneMsg{
		RoomId: "room",
		Reason: "tool_request",
		SceneGraphJson: `{"elements":[` +
			`{"id":"ai_1","type":"text","author":"agent","text":"Prompt: write the past tense","x":0,"y":0},` +
			`{"id":"el_1","type":"text","author":"participant","text":"I goed to school","x":0,"y":40}]}`,
	})
	if err != nil {
		t.Fatalf("handle whiteboard scene: %v", err)
	}

	if images := env.session.Images(); len(images) != 0 {
		t.Fatalf("a scene-graph-only snapshot must not send an image, got %d", len(images))
	}

	contexts := env.session.Contexts()
	if len(contexts) != 1 {
		t.Fatalf("expected 1 injected context, got %d", len(contexts))
	}
	if contexts[0].Role != "user" || contexts[0].TriggerResponse {
		t.Fatalf("unexpected context role/trigger: %+v", contexts[0])
	}
	if !strings.Contains(contexts[0].Text, untrustedWorkspaceTag) {
		t.Fatalf("scene graph was not framed as untrusted: %s", contexts[0].Text)
	}
	if !strings.Contains(contexts[0].Text, "I goed to school") ||
		!strings.Contains(contexts[0].Text, "Prompt: write the past tense") {
		t.Fatalf("scene graph authorship was lost: %s", contexts[0].Text)
	}
}

func TestAIAgentWhiteboardSceneIgnoresEmptySnapshot(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	if err := env.agent.HandleWhiteboardScene(nil); err != nil {
		t.Fatalf("nil message: %v", err)
	}
	if err := env.agent.HandleWhiteboardScene(&plugnmeet.AIAgentWhiteboardSceneMsg{RoomId: "room"}); err != nil {
		t.Fatalf("empty message: %v", err)
	}

	if contexts, images := env.session.Contexts(), env.session.Images(); len(contexts) != 0 || len(images) != 0 {
		t.Fatalf("empty snapshot must be ignored, got %d contexts and %d images", len(contexts), len(images))
	}
}

func TestAIAgentParticipantChatMessageTriggersAnAnswer(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	if err := env.agent.HandleParticipantChatMessage("user-7", "Sam", "How do I spell necessary?"); err != nil {
		t.Fatalf("handle participant chat message: %v", err)
	}

	contexts := env.session.Contexts()
	if len(contexts) != 1 {
		t.Fatalf("expected 1 injected context, got %d", len(contexts))
	}
	if contexts[0].Role != "user" || !contexts[0].TriggerResponse {
		t.Fatalf("a chat message must trigger an answer: %+v", contexts[0])
	}
	if !strings.Contains(contexts[0].Text, participantChatTag) ||
		!strings.Contains(contexts[0].Text, "> How do I spell necessary?") {
		t.Fatalf("chat message was not framed as untrusted data: %s", contexts[0].Text)
	}

	// A typed message counts as a participant turn in the telemetry.
	snapshot := env.agent.TelemetrySnapshot("")
	if snapshot.TurnsCount != 1 {
		t.Errorf("turnsCount = %d, want 1", snapshot.TurnsCount)
	}
	if len(snapshot.Transcript) != 1 || snapshot.Transcript[0].Role != "participant" ||
		snapshot.Transcript[0].Text != "How do I spell necessary?" {
		t.Fatalf("the typed chat message was not recorded: %+v", snapshot.Transcript)
	}

	if err := env.agent.HandleParticipantChatMessage("user-7", "Sam", "   "); err == nil {
		t.Fatal("an empty chat message must be rejected")
	}
	if contexts := env.session.Contexts(); len(contexts) != 1 {
		t.Fatalf("an empty chat message must not reach the provider, got %d contexts", len(contexts))
	}
	if snapshot := env.agent.TelemetrySnapshot(""); snapshot.TurnsCount != 1 || len(snapshot.Transcript) != 1 {
		t.Fatalf("an empty chat message must not be recorded: %+v", snapshot)
	}

	env.agent.Stop("test_done")
	if err := env.agent.HandleParticipantChatMessage("user-7", "Sam", "still there?"); err == nil {
		t.Fatal("a stopped agent must reject chat messages")
	}
}

func TestAIAgentSendProactiveContextTriggersAnAnswer(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	if err := env.agent.SendProactiveContext("The countdown timer has finished.", "countdown_timer"); err != nil {
		t.Fatalf("send proactive context: %v", err)
	}

	contexts := env.session.Contexts()
	if len(contexts) != 1 {
		t.Fatalf("expected 1 injected context, got %d", len(contexts))
	}
	if contexts[0].Role != "user" || !contexts[0].TriggerResponse {
		t.Fatalf("a proactive context must trigger an answer: %+v", contexts[0])
	}
	waitFor(t, func() bool {
		return env.transport.lastState() == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING
	}, "thinking state while the triggered answer is composed")
	if !strings.Contains(contexts[0].Text, "[SYSTEM CONTEXT — countdown_timer]") ||
		!strings.Contains(contexts[0].Text, "The countdown timer has finished.") {
		t.Fatalf("unexpected proactive context: %s", contexts[0].Text)
	}

	if err := env.agent.SendProactiveContext("   ", "countdown_timer"); err != nil {
		t.Fatalf("empty proactive context: %v", err)
	}
	if contexts := env.session.Contexts(); len(contexts) != 1 {
		t.Fatalf("an empty proactive context must be ignored, got %d contexts", len(contexts))
	}

	// The note is kept in the transcript as context, and it is not a participant
	// turn: only speech and typed messages count.
	snapshot := env.agent.TelemetrySnapshot("")
	if snapshot.TurnsCount != 0 {
		t.Errorf("turnsCount = %d, want 0", snapshot.TurnsCount)
	}
	if len(snapshot.Transcript) != 1 || snapshot.Transcript[0].Role != "context" ||
		!strings.Contains(snapshot.Transcript[0].Text, "The countdown timer has finished.") {
		t.Fatalf("the proactive context was not recorded: %+v", snapshot.Transcript)
	}
}

func TestAIAgentAudioInputIsForwardedToProvider(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	if err := env.agent.ctx.Err(); err != nil {
		t.Fatalf("agent context already done: %v", err)
	}
	env.agent.pushAudio("u1", media.PCM16Sample{1000, -1000})

	waitFor(t, func() bool {
		return len(env.session.AudioChunks()) == 1
	}, "participant audio forwarded")

	chunk := env.session.AudioChunks()[0]
	if len(chunk) != 4 {
		t.Fatalf("unexpected chunk length: %d", len(chunk))
	}
	want := []byte{0xE8, 0x03, 0x18, 0xFC} // little-endian 1000 and -1000
	for i := range want {
		if chunk[i] != want[i] {
			t.Fatalf("unexpected pcm bytes: %v", chunk)
		}
	}
}

func TestAIAgentRedialsOnGoAway(t *testing.T) {
	next := fake.NewSession()
	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.NewSession = func(context.Context) (insights.RealtimeSession, error) { return next, nil }
	})

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventGoAway})

	waitFor(t, func() bool {
		return env.agent.currentSession() == next
	}, "session replaced on go away")

	// The new session drives the audio path.
	next.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{7, 7}})
	waitFor(t, func() bool {
		written, _ := env.publisher.snapshot()
		return len(written) == 2
	}, "agent audio from the redialled session")
}

func TestAIAgentRegistersAndRemovesItself(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	found, ok := GetActiveAIAgent(env.agent.RoomID())
	if !ok || found != env.agent {
		t.Fatal("agent was not registered as the room's active agent")
	}

	env.agent.Stop("test_done")
	waitFor(t, func() bool {
		_, still := GetActiveAIAgent(env.agent.RoomID())
		return !still
	}, "agent unregistered")

	select {
	case <-env.agent.Done():
	default:
		t.Fatal("Done channel was not closed after Stop")
	}
}

func TestAIAgentStopsOnSessionError(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	// A terminal provider error must stop the agent without deadlocking on the
	// event loop that reported it.
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventError, Err: context.DeadlineExceeded})

	select {
	case <-env.agent.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("agent did not stop after a session error")
	}
}

func TestAIAgentTelemetrySnapshot(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(echoTool("whiteboard_write_content"))
	env := newAgentTestEnv(t, registry, nil)

	env.session.Push(
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "what is a quarter", Final: true},
		// Partials and blanks are not turns.
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "what is a qu", Final: false},
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "   ", Final: true},
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: "one of four equal parts", Final: true},
		insights.RealtimeEvent{Type: insights.RealtimeEventUsage, InputTokens: 120, OutputTokens: 40, AudioMillis: 2500},
		insights.RealtimeEvent{Type: insights.RealtimeEventUsage, DelegationInputTokens: 300, DelegationOutputTokens: 90},
	)
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").TurnsCount == 1
	}, "participant turn counted")

	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   "call-t1",
		ToolName: "whiteboard_write_content",
		ArgsJSON: `{}`,
	})
	waitFor(t, func() bool {
		return len(env.session.ToolResults()) == 1
	}, "tool result sent")

	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   "call-t2",
		ToolName: toolNameReportOffTopic,
		ArgsJSON: `{"category":"unrelated_subject","user_request_summary":"asked about an election"}`,
	})
	waitFor(t, func() bool {
		return env.agent.guard.OffTopicRedirectsCount() == 1
	}, "off-topic redirect recorded")

	snapshot := env.agent.TelemetrySnapshot("budget")
	if snapshot.SessionID != "session-1" || snapshot.AgentName != "Ms. Ava" {
		t.Fatalf("unexpected session identity: %+v", snapshot)
	}
	if snapshot.Topic != "Grade 4 Fractions" || len(snapshot.AllowedSubtopics) != 0 {
		t.Fatalf("unexpected topic: %q (%v)", snapshot.Topic, snapshot.AllowedSubtopics)
	}
	if snapshot.StartedAt != env.agent.startedAt.UnixMilli() || snapshot.EndedAt == 0 || snapshot.EndReason != "budget" {
		t.Fatalf("unexpected timing: %+v", snapshot)
	}
	if snapshot.TurnsCount != 1 {
		t.Errorf("turnsCount = %d, want 1", snapshot.TurnsCount)
	}
	if snapshot.InputTokens != 120 || snapshot.OutputTokens != 40 || snapshot.AudioMillis != 2500 {
		t.Errorf("usage = (%d, %d, %d), want (120, 40, 2500)", snapshot.InputTokens, snapshot.OutputTokens, snapshot.AudioMillis)
	}
	// Delegated tokens are tracked apart from the session tokens.
	if snapshot.DelegationInputTokens != 300 || snapshot.DelegationOutputTokens != 90 {
		t.Errorf("delegation usage = (%d, %d), want (300, 90)", snapshot.DelegationInputTokens, snapshot.DelegationOutputTokens)
	}
	// The sentinel is a redirect, never a tool the agent ran.
	if got := snapshot.ToolsUsed; len(got) != 1 || got["whiteboard_write_content"] != 1 {
		t.Errorf("toolsUsed = %v, want only whiteboard_write_content", got)
	}
	if snapshot.OffTopicRedirectsCount != 1 {
		t.Errorf("offTopicRedirectsCount = %d, want 1", snapshot.OffTopicRedirectsCount)
	}

	want := []insightsstore.AISessionTranscriptTurn{
		{Role: "participant", Text: "what is a quarter"},
		{Role: "agent", Text: "one of four equal parts"},
	}
	if !reflect.DeepEqual(snapshot.Transcript, want) {
		t.Fatalf("transcript = %+v, want %+v", snapshot.Transcript, want)
	}

	// A still-running session reports no end time.
	if running := env.agent.TelemetrySnapshot(""); running.EndedAt != 0 || running.EndReason != "" {
		t.Errorf("a running session must leave EndedAt zero: %+v", running)
	}
}

func TestAIAgentTelemetryTranscriptKeepsTheTailAndClipsTurns(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	total := maxSessionTranscriptTurns + 5
	for i := 0; i < total; i++ {
		env.session.Push(insights.RealtimeEvent{
			Type:  insights.RealtimeEventTranscriptUser,
			Text:  fmt.Sprintf("turn-%d", i),
			Final: true,
		})
	}
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").TurnsCount == total
	}, "every participant turn counted")

	long := strings.Repeat("a", maxTranscriptTurnChars*2)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: long, Final: true})
	waitFor(t, func() bool {
		transcript := env.agent.TelemetrySnapshot("").Transcript
		return len(transcript) == maxSessionTranscriptTurns && transcript[len(transcript)-1].Role == "agent"
	}, "clipped agent turn appended")

	snapshot := env.agent.TelemetrySnapshot("done")
	if len(snapshot.Transcript) != maxSessionTranscriptTurns {
		t.Fatalf("transcript length = %d, want %d", len(snapshot.Transcript), maxSessionTranscriptTurns)
	}
	if snapshot.TurnsCount != total {
		t.Errorf("turnsCount = %d, want %d", snapshot.TurnsCount, total)
	}
	if first := snapshot.Transcript[0].Text; first != fmt.Sprintf("turn-%d", total-maxSessionTranscriptTurns+1) {
		t.Errorf("the oldest kept turn is %q", first)
	}
	clipped := snapshot.Transcript[len(snapshot.Transcript)-1].Text
	if !strings.HasPrefix(clipped, strings.Repeat("a", maxTranscriptTurnChars)) || len([]rune(clipped)) >= len(long) {
		t.Errorf("the agent turn was not clipped to %d runes: %q", maxTranscriptTurnChars, clipped)
	}
}

func TestAIAgentTelemetryPersistsToRedis(t *testing.T) {
	store := newLiveCostStore(t)

	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) { args.Store = store })
	ctx := context.Background()

	// The opening snapshot survives a crash, so identity and topic are on record.
	initial, err := store.GetAIAgentSessionTelemetry(ctx, env.agent.RoomID())
	if err != nil || initial == nil {
		t.Fatalf("the opening snapshot was not saved (%+v, err %v)", initial, err)
	}
	if initial.SessionID != "session-1" || initial.Topic != "Grade 4 Fractions" || initial.EndedAt != 0 {
		t.Fatalf("unexpected opening snapshot: %+v", initial)
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "hello there", Final: true})
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").TurnsCount == 1
	}, "participant turn counted")

	// Stop cancels the session context first; the flush must still land.
	env.agent.Stop("budget")

	saved, err := store.GetAIAgentSessionTelemetry(ctx, env.agent.RoomID())
	if err != nil || saved == nil {
		t.Fatalf("the closing snapshot was not saved (%+v, err %v)", saved, err)
	}
	if saved.EndReason != "budget" || saved.EndedAt == 0 || saved.TurnsCount != 1 {
		t.Fatalf("unexpected closing snapshot: %+v", saved)
	}
	if len(saved.Transcript) != 1 || saved.Transcript[0].Text != "hello there" {
		t.Fatalf("unexpected transcript: %+v", saved.Transcript)
	}
}

// TestAIAgentSetLearnerPersistsImmediately locks in that pairing a participant
// flushes the telemetry at once, so Redis knows the learner long before the
// session stops.
func TestAIAgentSetLearnerPersistsImmediately(t *testing.T) {
	store := newLiveCostStore(t)

	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) { args.Store = store })
	ctx := context.Background()

	initial, err := store.GetAIAgentSessionTelemetry(ctx, env.agent.RoomID())
	if err != nil || initial == nil || initial.UserID != "" {
		t.Fatalf("unexpected opening snapshot (%+v, err %v)", initial, err)
	}

	env.agent.SetLearner(LearnerIdentity{UserID: "learner-1", UserName: "Learner One", ExUserID: "external-1"})

	// No Stop: the pairing alone must be enough for Redis to know the learner.
	saved, err := store.GetAIAgentSessionTelemetry(ctx, env.agent.RoomID())
	if err != nil || saved == nil {
		t.Fatalf("the learner was not flushed (%+v, err %v)", saved, err)
	}
	if saved.UserID != "learner-1" || saved.UserName != "Learner One" || saved.ExUserID != "external-1" {
		t.Fatalf("saved learner = %+v, want the paired participant", saved)
	}
	if saved.EndedAt != 0 {
		t.Errorf("endedAt = %d, want a still running session", saved.EndedAt)
	}
}

func TestAIAgentStatusReportsRuntimeState(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	status := env.agent.Status()
	if !status.GetStatus() {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.GetState().GetSessionId() != "session-1" || status.GetState().GetAgentUserId() != "pnm_agent-ai_agent-test" {
		t.Fatalf("unexpected state: %+v", status.GetState())
	}
}

// TestAIAgentTelemetryLearner locks in that the learner identity given at start
// reaches the telemetry, and that a later partial lookup only fills the gaps.
func TestAIAgentTelemetryLearner(t *testing.T) {
	env := newAgentTestEnv(t, mcp.NewRegistry(), func(args *aiAgentCoreArgs) {
		args.Learner = LearnerIdentity{UserID: "learner-1", UserName: "Learner One"}
	})

	snapshot := env.agent.TelemetrySnapshot("")
	if snapshot.UserID != "learner-1" || snapshot.UserName != "Learner One" {
		t.Fatalf("learner = %q/%q, want the identity given at start", snapshot.UserID, snapshot.UserName)
	}

	// Only missing details of the same participant are accepted.
	env.agent.SetLearner(LearnerIdentity{UserID: "learner-1", ExUserID: "external-1"})
	snapshot = env.agent.TelemetrySnapshot("")
	if snapshot.UserID != "learner-1" || snapshot.UserName != "Learner One" {
		t.Fatalf("learner = %q/%q, want the known identity kept", snapshot.UserID, snapshot.UserName)
	}
	if snapshot.ExUserID != "external-1" {
		t.Fatalf("external id = %q, want the later lookup to fill it", snapshot.ExUserID)
	}

	// A supervisor joining to observe must not become the learner.
	env.agent.SetLearner(LearnerIdentity{UserID: "supervisor-1", UserName: "Supervisor"})
	snapshot = env.agent.TelemetrySnapshot("")
	if snapshot.UserID != "learner-1" || snapshot.UserName != "Learner One" {
		t.Fatalf("learner = %q/%q, want the pinned learner", snapshot.UserID, snapshot.UserName)
	}
}

// TestAIAgentRollingSummaryRunsInBackground locks in that the conversation is
// summarized in the background once the window fills, and that the summary and
// its tokens are carried by the telemetry.
func TestAIAgentRollingSummaryRunsInBackground(t *testing.T) {
	var mu sync.Mutex
	var histories [][]*plugnmeet.InsightsAITextChatContent

	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.SummarizeWindow = 2
		args.Summarize = func(_ context.Context, history []*plugnmeet.InsightsAITextChatContent) (string, uint32, uint32, error) {
			mu.Lock()
			histories = append(histories, history)
			mu.Unlock()
			return "the learner practised halves", 30, 10, nil
		}
	})

	env.session.Push(
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "what is a half", Final: true},
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: "one of two equal parts", Final: true},
	)
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").RollingSummary != ""
	}, "rolling summary stored")

	snapshot := env.agent.TelemetrySnapshot("")
	if snapshot.RollingSummary != "the learner practised halves" {
		t.Errorf("rolling summary = %q", snapshot.RollingSummary)
	}
	if snapshot.SummarizedTurns != 2 || snapshot.TotalTranscriptTurns != 2 {
		t.Errorf("turns = %d/%d, want (2, 2)", snapshot.SummarizedTurns, snapshot.TotalTranscriptTurns)
	}
	if snapshot.SummaryInputTokens != 30 || snapshot.SummaryOutputTokens != 10 {
		t.Errorf("summary tokens = (%d, %d), want (30, 10)", snapshot.SummaryInputTokens, snapshot.SummaryOutputTokens)
	}

	mu.Lock()
	first := histories[0]
	mu.Unlock()
	if len(first) != 2 {
		t.Fatalf("history = %d entries, want the two turns", len(first))
	}
	if first[0].GetRole() != plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_USER ||
		first[1].GetRole() != plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_MODEL {
		t.Errorf("roles = %v/%v, want USER/MODEL", first[0].GetRole(), first[1].GetRole())
	}

	// The next window folds into the previous summary instead of starting over.
	env.session.Push(
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "what is a quarter", Final: true},
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: "one of four equal parts", Final: true},
	)
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").SummarizedTurns == 4
	}, "the second window summarized")

	mu.Lock()
	last := histories[len(histories)-1]
	mu.Unlock()
	if last[0].GetRole() != plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_SYSTEM ||
		!strings.Contains(last[0].GetText(), "the learner practised halves") {
		t.Fatalf("history = %v, want the running summary first", last[0])
	}
	if snapshot := env.agent.TelemetrySnapshot(""); snapshot.SummaryInputTokens != 60 || snapshot.SummaryOutputTokens != 20 {
		t.Errorf("summary tokens = (%d, %d), want the cumulative (60, 20)",
			snapshot.SummaryInputTokens, snapshot.SummaryOutputTokens)
	}
}

// TestAIAgentRedialInjectsReconnectHandoff locks in that a provider reconnect
// hands the new socket the conversation so far, so the agent does not start over.
func TestAIAgentRedialInjectsReconnectHandoff(t *testing.T) {
	next := fake.NewSession()
	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.NewSession = func(context.Context) (insights.RealtimeSession, error) { return next, nil }
	})

	env.session.Push(
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "what is a quarter", Final: true},
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: "one of four equal parts", Final: true},
	)
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").TotalTranscriptTurns == 2
	}, "turns recorded")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventGoAway})
	waitFor(t, func() bool {
		return env.agent.currentSession() == next
	}, "session replaced")

	waitFor(t, func() bool {
		for _, injected := range next.Contexts() {
			if len(injected.Text) > 0 && strings.Contains(injected.Text, reconnectHandoffHeader) &&
				strings.Contains(injected.Text, "participant: what is a quarter") &&
				strings.Contains(injected.Text, "agent: one of four equal parts") {
				return true
			}
		}
		return false
	}, "reconnect handoff injected")
}

// TestAIAgentResumesPreviousSession locks in that a restart in the same room
// carries the earlier usage and conversation forward instead of wiping them.
func TestAIAgentResumesPreviousSession(t *testing.T) {
	previous := &insightsstore.AIAgentSessionTelemetry{
		SessionID:            "session-0",
		TurnsCount:           3,
		InputTokens:          1200,
		OutputTokens:         400,
		CachedInputTokens:    300,
		AudioMillis:          45000,
		ToolsUsed:            map[string]int{"whiteboard_write_content": 2},
		Transcript:           []insightsstore.AISessionTranscriptTurn{{Role: "participant", Text: "earlier question"}, {Role: "agent", Text: "earlier answer"}},
		RollingSummary:       "the session covered halves",
		SummarizedTurns:      2,
		TotalTranscriptTurns: 6,
		SummaryInputTokens:   50,
		SummaryOutputTokens:  20,
	}

	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) { args.PreviousTelemetry = previous })

	snapshot := env.agent.TelemetrySnapshot("")
	if snapshot.TurnsCount != 3 || snapshot.InputTokens != 1200 || snapshot.OutputTokens != 400 ||
		snapshot.CachedInputTokens != 300 || snapshot.AudioMillis != 45000 {
		t.Errorf("usage = %+v, want the earlier session's counters", snapshot)
	}
	if snapshot.SummaryInputTokens != 50 || snapshot.SummaryOutputTokens != 20 {
		t.Errorf("summary tokens = (%d, %d), want (50, 20)", snapshot.SummaryInputTokens, snapshot.SummaryOutputTokens)
	}
	if snapshot.RollingSummary != "the session covered halves" || snapshot.SummarizedTurns != 2 ||
		snapshot.TotalTranscriptTurns != 6 {
		t.Errorf("summary state = %+v, want the earlier session's", snapshot)
	}
	if len(snapshot.Transcript) != 2 || snapshot.ToolsUsed["whiteboard_write_content"] != 2 {
		t.Errorf("transcript/tools = %+v/%+v, want the earlier session's", snapshot.Transcript, snapshot.ToolsUsed)
	}

	waitFor(t, func() bool {
		for _, injected := range env.session.Contexts() {
			if len(injected.Text) > 0 && strings.Contains(injected.Text, reconnectHandoffHeader) &&
				strings.Contains(injected.Text, "the session covered halves") &&
				strings.Contains(injected.Text, "agent: earlier answer") {
				return true
			}
		}
		return false
	}, "reconnect handoff injected on start")
}

// A turn boundary is where one agent utterance ends, so the publisher has to be
// told: a datastream client can only tell two utterances apart by that.
func TestAIAgentEndsAudioSegmentAtTurnComplete(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})

	waitFor(t, func() bool {
		return env.publisher.segmentCount() == 1
	}, "the audio segment ended on turn complete")
}

// A tool call can arrive while the sentence announcing it is still being heard,
// so only a completed turn closes the audio segment.
func TestAIAgentKeepsAudioSegmentOpenDuringToolCall(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(echoTool("whiteboard_write_content"))
	env := newAgentTestEnv(t, registry, nil)

	env.session.Push(insights.RealtimeEvent{
		Type:        insights.RealtimeEventAudioDelta,
		AudioPCM24k: []byte{1, 2, 3, 4},
	})
	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   "call-segment",
		ToolName: "whiteboard_write_content",
		ArgsJSON: `{}`,
	})

	waitFor(t, func() bool {
		return len(env.session.ToolResults()) == 1
	}, "tool result sent")
	if got := env.publisher.segmentCount(); got != 0 {
		t.Fatalf("segment ends = %d, want the segment to stay open across the tool call", got)
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitFor(t, func() bool {
		return env.publisher.segmentCount() == 1
	}, "the completed turn closed the segment")
}

// The avatar provider reaches the browser, so the session pill can show which
// avatar is talking.
func TestAIAgentReportsAvatarProvider(t *testing.T) {
	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.Avatar = &AIAgentAvatarConfig{
			Provider: insights.ProviderAnam,
			AvatarID: "avatar-1",
		}
	})

	if got := env.agent.Status().GetState().GetAvatarProvider(); got != string(insights.ProviderAnam) {
		t.Fatalf("status avatar provider = %q, want %q", got, insights.ProviderAnam)
	}
	waitFor(t, func() bool {
		return env.transport.lastStateMsg().GetAvatarProvider() == string(insights.ProviderAnam)
	}, "the avatar provider was broadcast")

	// without an avatar the optional field stays absent
	plain := newAgentTestEnv(t, nil, nil)
	if got := plain.agent.Status().GetState().GetAvatarProvider(); got != "" {
		t.Fatalf("status avatar provider = %q, want it empty without an avatar", got)
	}
	if plain.agent.Status().GetState().AvatarProvider != nil {
		t.Fatal("the avatar provider must stay unset without an avatar")
	}
}

// The avatar budget is spent across restarts of the same room, and the duration
// it burned reaches the telemetry with the provider that served it.
func TestAIAgentAvatarBudgetStopsSession(t *testing.T) {
	store := newLiveCostStore(t)

	// The earlier session already spent almost the whole minute, so this one has
	// a couple of hundred milliseconds left.
	previous := &insightsstore.AIAgentSessionTelemetry{SessionID: "session-0", AvatarMillis: 59800}

	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.Store = store
		args.PreviousTelemetry = previous
		args.Avatar = &AIAgentAvatarConfig{
			Provider:   insights.ProviderBeyondPresence,
			AvatarID:   "avatar-1",
			IsCustom:   true,
			MaxMinutes: 1,
		}
	})

	var saved *insightsstore.AIAgentSessionTelemetry
	waitFor(t, func() bool {
		telemetry, err := store.GetAIAgentSessionTelemetry(context.Background(), env.agent.RoomID())
		if err != nil || telemetry == nil {
			return false
		}
		saved = telemetry
		return telemetry.EndReason == "budget"
	}, "the avatar budget stopped the session")

	if saved.AvatarMillis < 59800 {
		t.Errorf("avatar_millis = %d, want the earlier session's duration continued", saved.AvatarMillis)
	}
	if saved.AvatarProvider != string(insights.ProviderBeyondPresence) || saved.CustomAvatarProvider != string(insights.ProviderBeyondPresence) {
		t.Errorf("avatar providers = (%q, %q), want the custom beyond_presence avatar",
			saved.AvatarProvider, saved.CustomAvatarProvider)
	}
}

// The avatar twin is the participant the provider joins the room as, so its token
// must name the agent in both places the proxy and the webhooks look: the
// plugNmeet attribute and LiveKit's publish-on-behalf attribute.
func TestMintAvatarLiveKitAccessTokenCarriesTheOriginalUserId(t *testing.T) {
	const (
		apiKey       = "test-api-key"
		secret       = "test-secret-that-is-long-enough-for-hmac-sha256"
		roomId       = "room-01"
		twinIdentity = "pnm_agent-ai_agent-01-native"
		displayName  = "Arjun"
		agentUserId  = "pnm_agent-ai_agent-01"
	)

	// go-jose refuses HMAC keys shorter than 32 bytes, and a real LiveKit
	// secret is much longer than that anyway.
	token, err := mintAvatarLiveKitAccessToken(apiKey, secret, time.Hour, roomId, twinIdentity, displayName, agentUserId)
	if err != nil {
		t.Fatalf("mint the avatar token: %v", err)
	}

	cl, grants := decodeLiveKitTokenClaims(t, token, secret)

	if err := cl.Validate(jwt.Expected{Issuer: apiKey, Subject: twinIdentity, Time: time.Now().UTC()}); err != nil {
		t.Fatalf("the avatar token is not valid: %v", err)
	}
	if cl.Expiry == nil || time.Until(cl.Expiry.Time()) < 30*time.Minute {
		t.Errorf("expiry = %v, want the requested hour", cl.Expiry)
	}

	if grants.Identity != twinIdentity {
		t.Errorf("identity = %q, want %q", grants.Identity, twinIdentity)
	}
	if grants.Name != displayName {
		t.Errorf("name = %q, want %q", grants.Name, displayName)
	}
	if grants.Video == nil {
		t.Fatal("the token carries no video grant")
	}
	if grants.Video.Room != roomId || !grants.Video.RoomJoin {
		t.Errorf("video grant = %+v, want room join for %q", grants.Video, roomId)
	}
	if grants.Video.CanPublish == nil || !*grants.Video.CanPublish {
		t.Error("the twin must be allowed to publish")
	}
	if grants.Video.CanPublishData == nil || !*grants.Video.CanPublishData {
		t.Error("the twin must be allowed to publish its data stream")
	}
	// The twin only plays the voice of the agent; room administration is not its job.
	if grants.Video.RoomAdmin {
		t.Error("the avatar twin must not be a room admin")
	}
	for _, key := range []string{"original_user_id", "lk.publish_on_behalf"} {
		if got := grants.Attributes[key]; got != agentUserId {
			t.Errorf("attribute %q = %q, want %q", key, got, agentUserId)
		}
	}
	// livekit-plugins-bey sets .with_kind("agent") on the avatar token; a
	// STANDARD twin would not be recognised as an agent participant.
	if got := grants.GetParticipantKind(); got != livekit.ParticipantInfo_AGENT {
		t.Errorf("participant kind = %v, want %v", got, livekit.ParticipantInfo_AGENT)
	}
}

// The RoomAgent itself has to join with kind AGENT: agent SDK workers (such as
// livekit-agents' DataStreamAudioReceiver) wait for a remote participant of
// that kind and time out when only a STANDARD participant joins.
func TestMintRoomAgentLiveKitAccessTokenJoinsAsAgent(t *testing.T) {
	const (
		apiKey        = "test-api-key"
		secret        = "test-secret-that-is-long-enough-for-hmac-sha256"
		roomId        = "room-01"
		agentUserId   = "pnm_agent-ai_agent-01"
		agentName     = "Arjun"
		tokenValidity = time.Hour
	)

	token, err := mintRoomAgentLiveKitAccessToken(apiKey, secret, tokenValidity, &plugnmeet.PlugNmeetTokenClaims{
		RoomId:   roomId,
		UserId:   agentUserId,
		Name:     agentName,
		IsAdmin:  true,
		IsHidden: true,
	})
	if err != nil {
		t.Fatalf("mint the room agent token: %v", err)
	}

	cl, grants := decodeLiveKitTokenClaims(t, token, secret)

	if err := cl.Validate(jwt.Expected{Issuer: apiKey, Subject: agentUserId, Time: time.Now().UTC()}); err != nil {
		t.Fatalf("the room agent token is not valid: %v", err)
	}
	if cl.Expiry == nil || time.Until(cl.Expiry.Time()) < 30*time.Minute {
		t.Errorf("expiry = %v, want the requested hour", cl.Expiry)
	}
	if got := grants.GetParticipantKind(); got != livekit.ParticipantInfo_AGENT {
		t.Errorf("participant kind = %v, want %v", got, livekit.ParticipantInfo_AGENT)
	}
	if grants.Identity != agentUserId {
		t.Errorf("identity = %q, want %q", grants.Identity, agentUserId)
	}
	if grants.Name != agentName {
		t.Errorf("name = %q, want %q", grants.Name, agentName)
	}
	if grants.Video == nil {
		t.Fatal("the token carries no video grant")
	}
	if grants.Video.Room != roomId || !grants.Video.RoomJoin {
		t.Errorf("video grant = %+v, want room join for %q", grants.Video, roomId)
	}
	if !grants.Video.RoomAdmin {
		t.Error("the room agent must be a room admin")
	}
	if !grants.Video.Hidden {
		t.Error("the room agent must stay hidden")
	}
	if grants.Video.CanPublish == nil || !*grants.Video.CanPublish {
		t.Error("the room agent must be allowed to publish")
	}
	if grants.Video.CanSubscribe == nil || !*grants.Video.CanSubscribe {
		t.Error("the room agent must be allowed to subscribe")
	}
}

// decodeLiveKitTokenClaims verifies a token signature with the LiveKit secret
// and returns both the standard claims and the LiveKit grant claims.
func decodeLiveKitTokenClaims(t *testing.T, token, secret string) (*jwt.Claims, *lkauth.ClaimGrants) {
	t.Helper()

	tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
	if err != nil {
		t.Fatalf("parse the LiveKit token: %v", err)
	}

	var cl jwt.Claims
	var grants lkauth.ClaimGrants
	// passing the secret as the key verifies the signature as it decodes
	if err := tok.Claims([]byte(secret), &cl, &grants); err != nil {
		t.Fatalf("verify the LiveKit token: %v", err)
	}

	return &cl, &grants
}

// TestAIAgentCooldownsBursts locks in that a burst of typed messages or server
// notes cannot force a model turn each. A throttled note still reaches the
// record, it just does not ask for a reply.
func TestAIAgentCooldownsBursts(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	if err := env.agent.HandleParticipantChatMessage("user-7", "Sam", "first"); err != nil {
		t.Fatalf("first chat message: %v", err)
	}
	if err := env.agent.HandleParticipantChatMessage("user-7", "Sam", "second"); err == nil {
		t.Fatal("a chat message inside the cooldown must not force another turn")
	}

	if err := env.agent.SendProactiveContext("The countdown timer has finished.", "countdown_timer"); err != nil {
		t.Fatalf("first proactive note: %v", err)
	}
	if err := env.agent.SendProactiveContext("The poll has closed.", "poll_closed"); err != nil {
		t.Fatalf("a throttled proactive note must not fail: %v", err)
	}

	contexts := env.session.Contexts()
	last := contexts[len(contexts)-1]
	if last.TriggerResponse || !strings.Contains(last.Text, "The poll has closed.") {
		t.Errorf("throttled note = %+v, want it delivered without a forced turn", last)
	}
}

// newLiveCostStore returns a telemetry store backed by miniredis.
func newLiveCostStore(t *testing.T) *insightsstore.Store {
	t.Helper()
	mr := miniredis.RunT(t)
	ctx := context.Background()
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = rc.Close()
	})
	return insightsstore.New(insightsstore.Args{
		Ctx:        ctx,
		Rc:         rc,
		DefaultTTL: time.Hour,
		Logger:     logrus.New().WithField("service", "redis"),
	})
}

// A usage event must reach the live cost of the room at once, and so must the
// periodic flush of a session without any new turn.
func TestAIAgentLiveCostFollowsUsageAndFlush(t *testing.T) {
	store := newLiveCostStore(t)
	ctx := context.Background()

	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.Store = store
		// A dollar per million input tokens, a dollar per minute of avatar.
		args.EstimateCost = func(snap *insightsstore.AIAgentSessionTelemetry) (float64, float64) {
			return float64(snap.InputTokens) / 1000000, float64(snap.AvatarMillis) / 60000
		}
	})
	roomId := env.agent.RoomID()

	// The opening flush registers the room with a zero cost.
	costs, err := store.GetInsightsLiveCost(ctx, roomId)
	if err != nil {
		t.Fatal(err)
	}
	if len(costs) == 0 {
		t.Fatalf("the opening flush did not register the session cost: %v", costs)
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventUsage, InputTokens: 2000000})
	waitFor(t, func() bool {
		costs, err := store.GetInsightsLiveCost(ctx, roomId)
		return err == nil && math.Abs(costs[insightsstore.LiveCostFieldAIAgent]-2) < 1e-6
	}, "the live cost of the usage event")

	saved, err := store.GetAIAgentSessionTelemetry(ctx, roomId)
	if err != nil || saved == nil {
		t.Fatalf("the telemetry was not saved (%+v, err %v)", saved, err)
	}
	if saved.EstimatedTokenCost != 2 || saved.EstimatedTotalCost != 2 {
		t.Fatalf("saved estimate = %+v, want 2 token cost", saved)
	}

	// A flush alone must push the current state, e.g. an avatar running silently.
	env.agent.avatarStartedAt = time.Now().Add(-2 * time.Minute)
	env.agent.FlushTelemetry()

	costs, err = store.GetInsightsLiveCost(ctx, roomId)
	if err != nil {
		t.Fatal(err)
	}
	if avatar := costs[insightsstore.LiveCostFieldAIAgentAvatar]; math.Abs(avatar-2) > 1e-3 {
		t.Fatalf("avatar cost = %v, want the 2 minutes of generated video", avatar)
	}

	saved, err = store.GetAIAgentSessionTelemetry(ctx, roomId)
	if err != nil || saved == nil {
		t.Fatalf("the telemetry was not saved (%+v, err %v)", saved, err)
	}
	if saved.EstimatedAvatarCost < 1.99 || saved.EstimatedTotalCost < 3.99 {
		t.Fatalf("saved estimate = %+v, want the avatar minutes added", saved)
	}
}

// webpFrame is a minimal RIFF/WEBP header.
func webpFrame() []byte {
	return []byte("RIFF\x00\x00\x00\x00WEBP")
}

// TestAIAgentThrottlesAutomaticVisionPushes locks in that a participant drawing
// quickly cannot flood the session, while explicit snapshots always arrive.
func TestAIAgentThrottlesAutomaticVisionPushes(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	push := func(reason string) {
		t.Helper()
		if err := env.agent.HandleWhiteboardScene(&plugnmeet.AIAgentWhiteboardSceneMsg{
			RoomId:         "room",
			Reason:         reason,
			WebpImage:      webpFrame(),
			SceneGraphJson: `{"elements":[]}`,
		}); err != nil {
			t.Fatalf("handle whiteboard scene: %v", err)
		}
	}

	push("participant_edit")
	if got := len(env.session.Images()); got != 1 {
		t.Fatalf("images = %d, want 1", got)
	}

	push("participant_edit")
	if got := len(env.session.Images()); got != 1 {
		t.Fatalf("images = %d, want the second automatic push to be dropped", got)
	}

	// A forged reason must not buy a faster channel than the automatic push.
	time.Sleep(aiAgentMinVisionInterval + 50*time.Millisecond)
	push("tool_request")
	push("page_change")
	if got := len(env.session.Images()); got != 2 {
		t.Fatalf("images = %d, want the burst behind the forged reason to be floored", got)
	}

	time.Sleep(aiAgentMinVisionInterval + 50*time.Millisecond)
	push("page_change")
	if got := len(env.session.Images()); got != 3 {
		t.Fatalf("images = %d, want the push past the floor to be delivered", got)
	}
}

// TestAIAgentGivesUpWhenTheProviderKeepsClosingTheSession locks in that a
// flapping provider stops the agent instead of redialling forever.
func TestAIAgentGivesUpWhenTheProviderKeepsClosingTheSession(t *testing.T) {
	next := fake.NewSession()
	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.NewSession = func(context.Context) (insights.RealtimeSession, error) { return next, nil }
	})

	// The provider already closed the allowed number of fresh sessions.
	env.agent.redialMu.Lock()
	env.agent.consecutiveRedials = maxConsecutiveRedials
	env.agent.sessionOpenedAt = time.Now()
	env.agent.redialMu.Unlock()

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventGoAway})

	select {
	case <-env.agent.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the agent must stop instead of redialling forever")
	}
	if env.agent.currentSession() != env.session {
		t.Error("no new session may be opened once the redial budget is spent")
	}
}

// TestAIAgentBacksOffBeforeRediallingAgain locks in the wait between rapid
// redials, so a flapping provider is not hammered.
func TestAIAgentBacksOffBeforeRediallingAgain(t *testing.T) {
	next := fake.NewSession()
	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.NewSession = func(context.Context) (insights.RealtimeSession, error) { return next, nil }
	})

	// One redial already happened, so the next one has to wait.
	env.agent.redialMu.Lock()
	env.agent.consecutiveRedials = 1
	env.agent.sessionOpenedAt = time.Now()
	env.agent.redialMu.Unlock()

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventGoAway})

	time.Sleep(200 * time.Millisecond)
	if env.agent.currentSession() == next {
		t.Fatal("a rapid second go away must wait before redialling")
	}
	waitFor(t, func() bool {
		return env.agent.currentSession() == next
	}, "session replaced after the backoff")
}

func waitForAgentState(t *testing.T, env *agentTestEnv, want plugnmeet.AIAgentRuntimeState, what string) {
	t.Helper()
	waitFor(t, func() bool {
		return env.transport.lastState() == want
	}, what)
}

// The turn-complete arrives before the queued audio reached the listener, so the
// status must stay SPEAKING until the playout drained.
func TestAIAgentHoldsSpeakingUntilPlayoutDrains(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(120 * time.Millisecond)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	time.Sleep(50 * time.Millisecond)
	if got := env.transport.lastState(); got != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING {
		t.Fatalf("the state must stay SPEAKING while the audio plays out, got %s", got)
	}

	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the playout drained")
}

// A THINKING report that arrives while the filler acknowledgement is still being
// heard must not cut the audio: SPEAKING holds, then the status moves to THINKING
// instead of LISTENING once the playout drained.
func TestAIAgentDefersThinkingUntilPlayoutDrains(t *testing.T) {
	previous := aiAgentSpeakingIdle
	aiAgentSpeakingIdle = 100 * time.Millisecond
	t.Cleanup(func() { aiAgentSpeakingIdle = previous })

	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(250 * time.Millisecond)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")
	segments := env.publisher.segmentCount()

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventThinking})
	time.Sleep(100 * time.Millisecond)
	if got := env.transport.lastState(); got != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING {
		t.Fatalf("the state must stay SPEAKING while the filler plays out, got %s", got)
	}

	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "thinking after the playout drained")
	// The filler segment stays open: only a completed turn closes it, so an
	// avatar stream is never chopped mid-sentence.
	if got := env.publisher.segmentCount(); got != segments {
		t.Fatalf("segment ends = %d, want %d before the turn completed", got, segments)
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state of the answer")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the turn completed")
}

// A tool that finished while its audio still plays must not leave the name in
// progress: the THINKING the provider reported for the turn the result resumes
// takes over once the playout drained.
func TestAIAgentDefersToolThinkingUntilPlayoutDrains(t *testing.T) {
	previous := aiAgentSpeakingIdle
	aiAgentSpeakingIdle = 100 * time.Millisecond
	t.Cleanup(func() { aiAgentSpeakingIdle = previous })

	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(250 * time.Millisecond)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_DRAWING, "get_poll_results")
	// The result is handed back first, then the provider reports the turn it
	// resumed: a THINKING that arrives earlier belongs to the running tool.
	env.agent.finishToolCall("get_poll_results")
	env.agent.markThinking()

	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "thinking after the finished tool drained")
	if msg := env.transport.lastStateMsg(); msg.GetToolInProgress() != "" {
		t.Fatalf("a finished tool must not stay in progress, got %s", msg.GetToolInProgress())
	}
}

// A THINKING report that arrives while a tool still runs belongs to the tool:
// the silence fallback that drains the queued playout must not take it as a
// deferred turn and clear the label, only finishToolCall gives way.
func TestAIAgentThinkingWhileToolRunsKeepsTheToolThroughPlayout(t *testing.T) {
	previous := aiAgentSpeakingIdle
	aiAgentSpeakingIdle = 50 * time.Millisecond
	t.Cleanup(func() { aiAgentSpeakingIdle = previous })

	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(300 * time.Millisecond)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "evaluate_speech")
	if rem := env.publisher.RemainingDuration(); rem <= 0 {
		t.Fatalf("the test needs queued playout, got %s", rem)
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventThinking})
	// The queued playout drains through the existing silence fallback, which is
	// the branch that used to clear the tool of the deferred turn.
	waitFor(t, func() bool {
		return !env.transport.lastStateMsg().GetIsSpeaking()
	}, "speaking cleared after the playout drained")

	msg := env.transport.lastStateMsg()
	if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING || msg.GetToolInProgress() != "evaluate_speech" {
		t.Fatalf("the running tool must survive the drained playout, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}

	env.agent.finishToolCall("evaluate_speech")
	if msg := env.transport.lastStateMsg(); msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING || msg.GetToolInProgress() != "" {
		t.Fatalf("the finished call must move on to LISTENING, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}
}

// A tool result that resumes no turn must not leave the status on THINKING: the
// speech of the turn that called the tool keeps it, then LISTENING.
func TestAIAgentFinishToolCallFallsBackToListening(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "notepad_write")
	env.agent.finishToolCall("notepad_write")

	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the silent tool result")
	if msg := env.transport.lastStateMsg(); msg.GetToolInProgress() != "" {
		t.Fatalf("a finished tool must not stay in progress, got %s", msg.GetToolInProgress())
	}
}

// The turn that called the tool is still being heard, so the cleared label
// leaves SPEAKING to the audio and falls back to LISTENING once it drained.
func TestAIAgentFinishToolCallKeepsSpeakingUntilPlayoutDrains(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(200 * time.Millisecond)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_DRAWING, "whiteboard_draw_diagram")
	env.agent.finishToolCall("whiteboard_draw_diagram")

	msg := env.transport.lastStateMsg()
	if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING || msg.GetToolInProgress() != "" {
		t.Fatalf("a finished tool must give way to the speech, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}

	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the playout drained")
}

// A tool call that arrives while the announcing sentence is still playing must
// not cut the speech short: the label becomes the tool, speaking holds until the
// queued audio drained.
func TestAIAgentToolCallKeepsSpeakingUntilPlayoutDrains(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(300 * time.Millisecond)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_DRAWING, "whiteboard_write_content")
	if msg := env.transport.lastStateMsg(); !msg.GetIsSpeaking() || msg.GetToolInProgress() != "whiteboard_write_content" {
		t.Fatalf("the tool label must keep the queued speech, got speaking=%v tool=%q", msg.GetIsSpeaking(), msg.GetToolInProgress())
	}

	waitFor(t, func() bool {
		return !env.transport.lastStateMsg().GetIsSpeaking()
	}, "speaking cleared after the playout drained")
	if got := env.transport.lastState(); got != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_DRAWING {
		t.Fatalf("the tool state must survive the playout, got %s", got)
	}
}

func TestAIAgentInterruptedFlushesPlayout(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.publisher.setPlayout(2 * time.Second)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventInterrupted})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening right after barge-in")

	if _, flushes := env.publisher.snapshot(); flushes != 1 {
		t.Fatalf("barge-in must flush the queued audio, got %d flushes", flushes)
	}
	if rem := env.publisher.RemainingDuration(); rem != 0 {
		t.Fatalf("barge-in must drop the remaining playout, got %s", rem)
	}
}

// A tool turns its own turn silent, so the turn-complete of that turn must keep
// the THINKING label and the tool name until the call finished.
func TestAIAgentToolTurnCompleteKeepsTheRunningTool(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "evaluate_speech")
	segments := env.publisher.segmentCount()

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitFor(t, func() bool {
		return env.publisher.segmentCount() > segments
	}, "the turn-complete reached the publisher")

	msg := env.transport.lastStateMsg()
	if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING || msg.GetToolInProgress() != "evaluate_speech" {
		t.Fatalf("a turn-complete must keep a running tool, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}

	env.agent.finishToolCall("evaluate_speech")
	msg = env.transport.lastStateMsg()
	if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING || msg.GetToolInProgress() != "" {
		t.Fatalf("the finished call must move on to LISTENING, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}
}

// Filler audio that trails a tool call marks the speech, but the THINKING label
// and the tool name stay until the call is finished.
func TestAIAgentTrailingAudioKeepsTheRunningTool(t *testing.T) {
	previous := aiAgentSpeakingIdle
	aiAgentSpeakingIdle = 100 * time.Millisecond
	t.Cleanup(func() { aiAgentSpeakingIdle = previous })

	env := newAgentTestEnv(t, nil, nil)

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "evaluate_speech")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitFor(t, func() bool {
		return env.transport.lastStateMsg().GetIsSpeaking()
	}, "speaking for the trailing audio")

	msg := env.transport.lastStateMsg()
	if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING || msg.GetToolInProgress() != "evaluate_speech" {
		t.Fatalf("trailing audio must keep a running tool, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}

	// The silence fallback clears the speech flag, never the tool label.
	waitFor(t, func() bool {
		return !env.transport.lastStateMsg().GetIsSpeaking()
	}, "speaking cleared after the trailing audio stopped")
	msg = env.transport.lastStateMsg()
	if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING || msg.GetToolInProgress() != "evaluate_speech" {
		t.Fatalf("the silence fallback must keep a running tool, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
	}
}

// Barge-in always cuts the speech, but only a turn without a running tool falls
// back to LISTENING: a tool keeps its label because its execution continues.
func TestAIAgentInterruptedKeepsOnlyARunningTool(t *testing.T) {
	t.Run("running tool", func(t *testing.T) {
		env := newAgentTestEnv(t, nil, nil)

		env.publisher.setPlayout(2 * time.Second)
		env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "evaluate_speech")

		env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventInterrupted})
		waitFor(t, func() bool {
			return !env.transport.lastStateMsg().GetIsSpeaking()
		}, "the barge-in cut the speech")

		if _, flushes := env.publisher.snapshot(); flushes != 1 {
			t.Fatalf("barge-in must flush the queued audio, got %d flushes", flushes)
		}
		msg := env.transport.lastStateMsg()
		if msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING || msg.GetToolInProgress() != "evaluate_speech" {
			t.Fatalf("barge-in must keep a running tool, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
		}

		env.agent.finishToolCall("evaluate_speech")
		if msg := env.transport.lastStateMsg(); msg.GetState() != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING || msg.GetToolInProgress() != "" {
			t.Fatalf("the finished call must move on to LISTENING, got state=%s tool=%q", msg.GetState(), msg.GetToolInProgress())
		}
	})

	t.Run("no tool", func(t *testing.T) {
		env := newAgentTestEnv(t, nil, nil)

		env.publisher.setPlayout(2 * time.Second)
		env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
		waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

		env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventInterrupted})
		waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening right after barge-in")
	})
}

// A cleared tool label must not stick: the transitions of the turn it resumed
// keep working.
func TestAIAgentFinishedToolCallIsNotStuck(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.agent.setToolState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_DRAWING, "whiteboard_write_content")
	env.agent.finishToolCall("whiteboard_write_content")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventThinking})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "thinking of the follow-up turn")
	if msg := env.transport.lastStateMsg(); msg.GetToolInProgress() != "" {
		t.Fatalf("a finished tool must not stay in progress, got %s", msg.GetToolInProgress())
	}

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking of the answer")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the answer")
}

func TestAIAgentThinkingTransitions(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventThinking})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "thinking state")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state on the first audio chunk")

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the turn completed")
}

// A provider that never emits audio nor a turn-complete must not leave the
// status stuck on THINKING.
func TestAIAgentThinkingFallsBackToListening(t *testing.T) {
	previous := aiAgentThinkingIdle
	aiAgentThinkingIdle = 200 * time.Millisecond
	t.Cleanup(func() { aiAgentThinkingIdle = previous })

	env := newAgentTestEnv(t, nil, nil)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventThinking})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "thinking state")
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening after the thinking timeout")
}

// newTavusAgentEnv builds an agent whose avatar runs on Tavus.
func newTavusAgentEnv(t *testing.T) *agentTestEnv {
	t.Helper()
	return newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.Avatar = &AIAgentAvatarConfig{Provider: insights.ProviderTavus}
	})
}

// The Tavus avatar follows the runtime state as an emotion: it smiles while the
// agent speaks and stays neutral otherwise.
func TestAIAgentSyncsTavusEmotion(t *testing.T) {
	env := newTavusAgentEnv(t)
	wantTopic := avatarservice.TavusAppMessagesTopic + ":"

	// The listening state of the start already reached the avatar.
	started := len(env.publisher.emotionMessages())

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	emotions := env.publisher.emotionMessages()
	if len(emotions) != started+1 || emotions[started] != wantTopic+avatarservice.TavusEmotionHappiness {
		t.Fatalf("emotion messages = %v, want the happiness emotion", emotions)
	}

	// The rest of the turn keeps the state, so the emotion is not repeated.
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening state")

	emotions = env.publisher.emotionMessages()
	if len(emotions) != started+2 || emotions[started+1] != wantTopic+avatarservice.TavusEmotionNeutral {
		t.Fatalf("emotion messages = %v, want a single neutral emotion after the turn", emotions)
	}
}

// An avatar that has not joined the room drops the message, so the emotion must
// be sent again on the next state change instead of being considered delivered.
func TestAIAgentRetriesTavusEmotionAfterAvatarJoins(t *testing.T) {
	env := newTavusAgentEnv(t)
	happiness := avatarservice.TavusAppMessagesTopic + ":" + avatarservice.TavusEmotionHappiness
	env.publisher.setAppMessageFailure(true)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "listening state")

	for _, emotion := range env.publisher.emotionMessages() {
		if emotion == happiness {
			t.Fatalf("emotion messages = %v, want the failed emotion to be dropped", env.publisher.emotionMessages())
		}
	}

	env.publisher.setAppMessageFailure(false)
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state after the avatar joined")

	emotions := env.publisher.emotionMessages()
	if emotions[len(emotions)-1] != happiness {
		t.Fatalf("emotion messages = %v, want the happiness emotion once the avatar joined", emotions)
	}
}

// Only a Tavus avatar understands the emotion messages of the agent.
func TestAIAgentSkipsEmotionForOtherAvatarProviders(t *testing.T) {
	env := newAgentTestEnv(t, nil, func(args *aiAgentCoreArgs) {
		args.Avatar = &AIAgentAvatarConfig{Provider: insights.ProviderAnam}
	})

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: []byte{1, 2, 3, 4}})
	waitForAgentState(t, env, plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING, "speaking state")

	if emotions := env.publisher.emotionMessages(); len(emotions) != 0 {
		t.Fatalf("emotion messages = %v, want none for another provider", emotions)
	}
}

// pushToolCall hands one tool call to the event loop and waits for its result.
func pushToolCall(t *testing.T, env *agentTestEnv, callID, toolName, argsJSON string) {
	t.Helper()
	before := len(env.session.ToolResults())
	env.session.Push(insights.RealtimeEvent{
		Type:     insights.RealtimeEventToolCall,
		CallID:   callID,
		ToolName: toolName,
		ArgsJSON: argsJSON,
	})
	waitFor(t, func() bool {
		return len(env.session.ToolResults()) > before
	}, "result of "+toolName)
}

// finishTurn ends the agent's turn, which is what lets the clock arm.
func finishTurn(t *testing.T, env *agentTestEnv) {
	t.Helper()
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	waitFor(t, func() bool {
		env.agent.waitClock.mu.Lock()
		defer env.agent.waitClock.mu.Unlock()
		return env.agent.waitClock.hasTurnCompleted
	}, "recorded turn completion")
}

// waitForClockArmed waits until the clock holds a pending check-in.
func waitForClockArmed(t *testing.T, agent *AIAgent) {
	t.Helper()
	waitFor(t, func() bool {
		agent.waitClock.mu.Lock()
		defer agent.waitClock.mu.Unlock()
		return agent.waitClock.timer != nil
	}, "armed wait clock")
}

func armedWait(agent *AIAgent) time.Duration {
	agent.waitClock.mu.Lock()
	defer agent.waitClock.mu.Unlock()
	return agent.waitClock.armedDuration
}

func hasWaitClockContext(env *agentTestEnv, needle string) bool {
	for _, text := range env.session.Contexts() {
		if strings.Contains(text.Text, needle) {
			return true
		}
	}
	return false
}

func TestAIAgentWaitClockChecksInTwiceThenStaysQuiet(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	pushToolCall(t, env, "call-1", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":4,"reason":"greeting_reply"}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	if got := armedWait(env.agent); got != 4*time.Second {
		t.Fatalf("expected the model wait to pace the silence, got %s", got)
	}

	env.agent.onWaitClockFired()
	if !hasWaitClockContext(env, "expected wait time") || !hasWaitClockContext(env, "manage_user_wait_clock") {
		t.Fatalf("check-in #1 did not ask for a nudge: %v", env.session.Contexts())
	}
	env.agent.waitClock.mu.Lock()
	if env.agent.waitClock.consecutiveIdle != 1 {
		t.Fatalf("expected the idle count to move to 1, got %d", env.agent.waitClock.consecutiveIdle)
	}
	env.agent.waitClock.mu.Unlock()

	// The check-in turn is over, so the agent listens again.
	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	env.agent.armWaitClock()
	if got := armedWait(env.agent); got < secondIdleCheckInDuration {
		t.Fatalf("expected the second check-in to wait at least %s, got %s", secondIdleCheckInDuration, got)
	}

	env.agent.onWaitClockFired()
	if !hasWaitClockContext(env, "still quiet") {
		t.Fatalf("check-in #2 did not hand the turn back: %v", env.session.Contexts())
	}
	env.agent.waitClock.mu.Lock()
	idle, modelWait := env.agent.waitClock.consecutiveIdle, env.agent.waitClock.modelWait
	env.agent.waitClock.mu.Unlock()
	if idle != maxConsecutiveIdleCheckIns || modelWait != 0 {
		t.Fatalf("expected the clock to settle after two check-ins, got idle=%d modelWait=%s", idle, modelWait)
	}

	// Two unanswered check-ins are the cap: the agent waits for the participant.
	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	env.agent.armWaitClock()
	env.agent.waitClock.mu.Lock()
	armed := env.agent.waitClock.timer != nil
	env.agent.waitClock.mu.Unlock()
	if armed {
		t.Fatal("expected no third check-in after the cap")
	}
}

// waitClockIdle reads the silence counter under the clock's lock.
func waitClockIdle(agent *AIAgent) int {
	agent.waitClock.mu.Lock()
	defer agent.waitClock.mu.Unlock()
	return agent.waitClock.consecutiveIdle
}

// The check-in prompts ask the model to re-arm the wait for the next window, so
// re-arming must keep the silence counter: otherwise a silent participant gets
// check-in #1 forever and never reaches the two-check-in cap.
func TestAIAgentWaitClockReArmingKeepsTheIdleCount(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	pushToolCall(t, env, "call-1", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":4,"reason":"greeting_reply"}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.agent.onWaitClockFired()
	if !hasWaitClockContext(env, "expected wait time") {
		t.Fatalf("check-in #1 did not run: %v", env.session.Contexts())
	}

	// Check-in #1 asks the model for the next wait window of the same silence.
	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	pushToolCall(t, env, "call-2", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":6,"reason":"waiting_for_answer"}`)
	if idle := waitClockIdle(env.agent); idle != 1 {
		t.Fatalf("expected the model's wait to keep the idle count at 1, got %d", idle)
	}

	waitFor(t, func() bool {
		env.agent.waitClock.mu.Lock()
		defer env.agent.waitClock.mu.Unlock()
		return env.agent.waitClock.timer != nil
	}, "re-armed wait clock")
	if got := armedWait(env.agent); got < secondIdleCheckInDuration {
		t.Fatalf("expected check-in #2 to still wait at least %s, got %s", secondIdleCheckInDuration, got)
	}

	env.agent.onWaitClockFired()
	if !hasWaitClockContext(env, "still quiet") {
		t.Fatalf("check-in #2 did not run: %v", env.session.Contexts())
	}
	if idle := waitClockIdle(env.agent); idle != maxConsecutiveIdleCheckIns {
		t.Fatalf("expected the silent participant to hit the cap, got idle=%d", idle)
	}

	// The cap holds: re-arming the clock again must not open a third check-in.
	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	env.agent.setModelWait(6, "waiting_for_answer", false)
	env.agent.waitClock.mu.Lock()
	armed := env.agent.waitClock.timer != nil
	env.agent.waitClock.mu.Unlock()
	if armed {
		t.Fatal("expected no third check-in after the cap")
	}
}

// A tool that carries its own expected_user_wait_seconds paces the next turn
// without counting as participant activity either.
func TestAIAgentInlineExpectedWaitKeepsTheIdleCount(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(echoTool(mcp.ToolWhiteboardWriteContent))
	env := newAgentTestEnv(t, registry, nil)

	pushToolCall(t, env, "call-1", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":4,"reason":"greeting_reply"}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.agent.onWaitClockFired()
	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	pushToolCall(t, env, "call-2", mcp.ToolWhiteboardWriteContent, `{"blocks":[],"expected_user_wait_seconds":6}`)

	if idle := waitClockIdle(env.agent); idle != 1 {
		t.Fatalf("expected the tool's wait to keep the idle count at 1, got %d", idle)
	}
	if got := armedWait(env.agent); got < secondIdleCheckInDuration {
		t.Fatalf("expected the second check-in to still wait at least %s, got %s", secondIdleCheckInDuration, got)
	}
}

// A visible countdown paces the turn; its timer is only the backup for a tab
// that was throttled and never reported 00:00.
func TestAIAgentWaitClockArmsCountdownFallback(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.agent.onToolCallWaitClock(mcp.ToolManageCountdownTimer, `{"action":"start","duration_seconds":30}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	got, want := armedWait(env.agent), 30*time.Second+countdownFallbackGrace
	if got < want-time.Second || got > want+time.Second {
		t.Fatalf("expected the backup timer just after the countdown (%s), got %s", want, got)
	}

	// The browser reported 00:00, so no countdown is pacing the turn any more.
	env.agent.onWaitClockExternalActivity()
	env.agent.waitClock.mu.Lock()
	countdownUntil := env.agent.waitClock.countdownUntil
	env.agent.waitClock.mu.Unlock()
	if !countdownUntil.IsZero() {
		t.Fatalf("expected the countdown expiry to clear the countdown, got %s", countdownUntil)
	}
}

// Once the countdown is over the clock falls back to the normal lesson pace.
func TestAIAgentWaitClockIgnoresAnElapsedCountdown(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.agent.waitClock.mu.Lock()
	env.agent.waitClock.countdownUntil = time.Now().Add(-time.Second)
	env.agent.waitClock.mu.Unlock()

	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	if got := armedWait(env.agent); got != defaultVoiceWaitDuration {
		t.Fatalf("expected the default voice wait after the countdown, got %s", got)
	}
	env.agent.waitClock.mu.Lock()
	countdownUntil := env.agent.waitClock.countdownUntil
	env.agent.waitClock.mu.Unlock()
	if !countdownUntil.IsZero() {
		t.Fatalf("expected the elapsed countdown to be cleared, got %s", countdownUntil)
	}
}

func TestAIAgentInlineExpectedWaitSetsTheClock(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(echoTool(mcp.ToolWhiteboardWriteContent))
	env := newAgentTestEnv(t, registry, nil)

	pushToolCall(t, env, "call-1", mcp.ToolWhiteboardWriteContent, `{"blocks":[],"expected_user_wait_seconds":12}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.agent.waitClock.mu.Lock()
	defer env.agent.waitClock.mu.Unlock()
	if env.agent.waitClock.modelWait != 12*time.Second || env.agent.waitClock.armedDuration != 12*time.Second {
		t.Fatalf("expected the tool's own wait to be used, got modelWait=%s armed=%s",
			env.agent.waitClock.modelWait, env.agent.waitClock.armedDuration)
	}
	if env.agent.waitClock.reason != mcp.ToolWhiteboardWriteContent {
		t.Fatalf("expected the tool name as the reason, got %q", env.agent.waitClock.reason)
	}
}

// A tool whose result carries the group it just drew, like the whiteboard tools.
func anchoredTool(name, outputJSON string) *mcp.Tool {
	return &mcp.Tool{
		Kind: mcp.ToolKindServer,
		Spec: &insights.MCPToolSpec{
			Name:        name,
			Description: "echo",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Handler: func(_ context.Context, _ mcp.ToolCall) (mcp.ToolResult, error) {
			return mcp.ToolResult{OutputJSON: outputJSON}, nil
		},
	}
}

// The check-in must stay on the item already on the board instead of writing a
// new question while the participant has not answered it.
func TestAIAgentWaitClockStaysOnTheActiveItem(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(anchoredTool(mcp.ToolWhiteboardWriteContent, `{"groupId":"group-7","anchorElementId":"el-42"}`))
	env := newAgentTestEnv(t, registry, nil)

	pushToolCall(t, env, "call-1", mcp.ToolWhiteboardWriteContent,
		`{"blocks":[{"text":"What is 1/2 + 1/4?"}],"expected_user_wait_seconds":12}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.agent.waitClock.mu.Lock()
	activeText, anchorID := env.agent.waitClock.activeTaskText, env.agent.waitClock.activeAnchorID
	env.agent.waitClock.mu.Unlock()
	if activeText != "What is 1/2 + 1/4?" || anchorID != "el-42" {
		t.Fatalf("expected the written question to be tracked, got text=%q anchor=%q", activeText, anchorID)
	}

	env.agent.onWaitClockFired()
	for _, needle := range []string{"What is 1/2 + 1/4?", `target_element_id:"el-42"`, "STRICT RULE"} {
		if !hasWaitClockContext(env, needle) {
			t.Fatalf("check-in #1 did not stay on the active item (%q): %v", needle, env.session.Contexts())
		}
	}

	env.agent.onToolCallWaitClock(mcp.ToolWhiteboardManageBoard, `{"action":"clear_board","confirm":true}`)
	env.agent.waitClock.mu.Lock()
	activeText, anchorID = env.agent.waitClock.activeTaskText, env.agent.waitClock.activeAnchorID
	env.agent.waitClock.mu.Unlock()
	if activeText != "" || anchorID != "" {
		t.Fatalf("expected a cleared board to drop the active item, got text=%q anchor=%q", activeText, anchorID)
	}
}

func TestAIAgentParticipantEditSettlesBeforeTheReview(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	err := env.agent.HandleWhiteboardScene(&plugnmeet.AIAgentWhiteboardSceneMsg{
		RoomId:         "room",
		Reason:         waitClockWhiteboardEditReason,
		SceneGraphJson: `{"elements":[]}`,
	})
	if err != nil {
		t.Fatalf("handle whiteboard scene: %v", err)
	}
	if got := armedWait(env.agent); got != postEditSettleDuration {
		t.Fatalf("expected the post-edit settle window, got %s", got)
	}

	env.agent.onWaitClockFired()
	if !hasWaitClockContext(env, "Check their latest workspace content now") {
		t.Fatalf("expected a review of the participant's work, got %v", env.session.Contexts())
	}
	env.agent.waitClock.mu.Lock()
	defer env.agent.waitClock.mu.Unlock()
	if env.agent.waitClock.participantEdited || env.agent.waitClock.consecutiveIdle != 1 {
		t.Fatalf("expected the edit to be reviewed once, got edited=%t idle=%d",
			env.agent.waitClock.participantEdited, env.agent.waitClock.consecutiveIdle)
	}
}

func TestAIAgentSpeechWhileWaitingInjectsClockContext(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	pushToolCall(t, env, "call-1", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":10,"reason":"reading_diagram"}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.session.Push(insights.RealtimeEvent{
		Type:  insights.RealtimeEventTranscriptUser,
		Text:  "is this a fraction?",
		Final: true,
	})

	waitFor(t, func() bool {
		return hasWaitClockContext(env, "Active wait clock:")
	}, "wait clock context beside the participant's speech")

	for _, text := range env.session.Contexts() {
		if !strings.Contains(text.Text, "Active wait clock:") {
			continue
		}
		if !strings.Contains(text.Text, "[SYSTEM CONTEXT") || !strings.Contains(text.Text, `reason="reading_diagram"`) {
			t.Fatalf("unexpected wait clock context frame: %s", text.Text)
		}
		return
	}
	t.Fatal("no wait clock context was injected")
}

func waitClockActiveItem(agent *AIAgent) (string, string, bool) {
	agent.waitClock.mu.Lock()
	defer agent.waitClock.mu.Unlock()
	return agent.waitClock.activeTaskText, agent.waitClock.activeAnchorID, agent.waitClock.participantSpokeSinceItem
}

// A board item the participant already answered by voice must not hold the next
// check-in: the tutor moved on to a different task in the same turn.
func TestAIAgentWaitClockDropsAnsweredItemWhenMovingOn(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(anchoredTool(mcp.ToolWhiteboardWriteContent, `{"groupId":"group-7","anchorElementId":"el-42"}`))
	env := newAgentTestEnv(t, registry, nil)

	pushToolCall(t, env, "call-1", mcp.ToolWhiteboardWriteContent,
		`{"blocks":[{"text":"My name is _____"}],"expected_user_wait_seconds":30}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "my name is Jon", Final: true})
	waitFor(t, func() bool {
		_, _, spoke := waitClockActiveItem(env.agent)
		return spoke
	}, "participant answered the active item")

	// The note beside their speech stays advisory instead of locking the item.
	waitFor(t, func() bool {
		return hasWaitClockContext(env, "Current workspace item on screen:")
	}, "wait clock context beside the participant's speech")
	if hasWaitClockContext(env, "active_item=") {
		t.Fatalf("the clock note must not lock the item: %v", env.session.Contexts())
	}

	pushToolCall(t, env, "call-2", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":15,"reason":"try_coffee_sentence"}`)
	activeText, anchorID, spoke := waitClockActiveItem(env.agent)
	if activeText != "" || anchorID != "" || spoke {
		t.Fatalf("expected moving on to drop the answered item, got text=%q anchor=%q spoke=%t", activeText, anchorID, spoke)
	}

	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING, "")
	before := len(env.session.Contexts())
	env.agent.onWaitClockFired()
	contexts := env.session.Contexts()[before:]
	if len(contexts) == 0 {
		t.Fatalf("the check-in did not run: %v", env.session.Contexts())
	}
	checkIn := contexts[len(contexts)-1].Text
	for _, needle := range []string{"try_coffee_sentence", "do NOT restart"} {
		if !strings.Contains(checkIn, needle) {
			t.Fatalf("the check-in must follow up on the new task (%q): %s", needle, checkIn)
		}
	}
	for _, needle := range []string{"My name is _____", "target_element_id", "introduce the first step"} {
		if strings.Contains(checkIn, needle) {
			t.Fatalf("the check-in must not resurrect the answered item (%q): %s", needle, checkIn)
		}
	}
}

// A real retry on the same board item keeps it: extending the wait says the task
// is still open.
func TestAIAgentWaitClockExtendKeepsTheAnsweredItem(t *testing.T) {
	registry := mcp.NewRegistry()
	registry.Register(anchoredTool(mcp.ToolWhiteboardWriteContent, `{"groupId":"group-7","anchorElementId":"el-42"}`))
	env := newAgentTestEnv(t, registry, nil)

	pushToolCall(t, env, "call-1", mcp.ToolWhiteboardWriteContent,
		`{"blocks":[{"text":"My name is _____"}],"expected_user_wait_seconds":20}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "hmm", Final: true})
	waitFor(t, func() bool {
		_, _, spoke := waitClockActiveItem(env.agent)
		return spoke
	}, "participant answered the active item")

	pushToolCall(t, env, "call-2", mcp.ToolManageUserWaitClock,
		`{"action":"extend","expected_user_wait_seconds":20,"reason":"writing_name"}`)
	activeText, anchorID, spoke := waitClockActiveItem(env.agent)
	if activeText != "My name is _____" || anchorID != "el-42" || spoke {
		t.Fatalf("expected the extended task to keep the item, got text=%q anchor=%q spoke=%t", activeText, anchorID, spoke)
	}
}

// VAD often moves the agent to THINKING before STT finalizes, so a note sent then
// would only flush into a later turn: it must be skipped.
func TestAIAgentSpeechWhileThinkingSkipsClockContext(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	pushToolCall(t, env, "call-1", mcp.ToolManageUserWaitClock,
		`{"action":"set","expected_user_wait_seconds":10,"reason":"reading_diagram"}`)
	finishTurn(t, env)
	waitForClockArmed(t, env.agent)

	env.agent.setState(plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING, "")
	// The second turn is handled after the first one, so its count proves the
	// first speech already passed the clock.
	env.session.Push(
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "is this a fraction?", Final: true},
		insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: "hello?", Final: true},
	)
	waitFor(t, func() bool {
		return env.agent.TelemetrySnapshot("").TurnsCount == 2
	}, "both participant turns counted")

	if hasWaitClockContext(env, "Active wait clock:") {
		t.Fatalf("a running reply must not get a stale clock note: %v", env.session.Contexts())
	}
}

func TestLearnerSpeechBuffer(t *testing.T) {
	const frameSize = 1600 // 100 ms at 16 kHz
	speechFrame := make(media.PCM16Sample, frameSize)
	for i := range speechFrame {
		speechFrame[i] = 2000
	}
	silenceFrame := make(media.PCM16Sample, frameSize)

	t.Run("pre-roll keeps the onset", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 3; i++ {
			buffer.add("u1", silenceFrame)
		}
		buffer.add("u1", speechFrame)

		// The 300 ms before the first speech frame is kept, so the first
		// consonants are not clipped.
		if got, want := len(buffer.utterance), learnerSpeechPreRollSamples+frameSize; got != want {
			t.Fatalf("utterance = %d samples, want %d", got, want)
		}
	})

	t.Run("turn complete starts a new clip", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 10; i++ {
			buffer.add("u1", speechFrame)
		}
		buffer.onTurnComplete()
		buffer.add("u1", speechFrame)

		if got, want := len(buffer.utterance), learnerSpeechPreRollSamples+frameSize; got != want {
			t.Fatalf("utterance = %d samples, want a fresh clip of %d", got, want)
		}
	})

	t.Run("trailing silence is dropped", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 3; i++ {
			buffer.add("u1", speechFrame)
		}
		for i := 0; i < 6; i++ {
			buffer.add("u1", silenceFrame)
		}

		wav, _, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}
		if got, want := len(wav), 44+3*frameSize*2; got != want {
			t.Fatalf("wav = %d bytes, want %d without the dead microphone tail", got, want)
		}
	})

	t.Run("pause between words keeps its pacing", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 3; i++ {
			buffer.add("u1", speechFrame)
		}
		// A full second of silence inside the turn, longer than the clip keeps.
		for i := 0; i < 10; i++ {
			buffer.add("u1", silenceFrame)
		}
		for i := 0; i < 3; i++ {
			buffer.add("u1", speechFrame)
		}

		wav, _, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}

		const burst = 3 * frameSize
		wantSamples := burst + learnerSpeechTrailingSilenceSamples + burst
		if got, want := len(wav), 44+wantSamples*2; got != want {
			t.Fatalf("wav = %d bytes, want %d: the two bursts must not be concatenated", got, want)
		}

		sample := func(i int) int16 { return int16(binary.LittleEndian.Uint16(wav[44+i*2:])) }
		if got := sample(burst); got != 0 {
			t.Fatalf("sample at the start of the pause = %d, want silence", got)
		}
		if got := sample(burst + learnerSpeechTrailingSilenceSamples - 1); got != 0 {
			t.Fatalf("sample at the end of the pause = %d, want silence", got)
		}
		if got := sample(burst + learnerSpeechTrailingSilenceSamples); got != speechFrame[0] {
			t.Fatalf("sample after the pause = %d, want the second burst (%d)", got, speechFrame[0])
		}
	})

	t.Run("clip is capped at 15 seconds", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 200; i++ {
			buffer.add("u1", speechFrame)
		}

		if got := len(buffer.utterance); got != learnerSpeechMaxSamples {
			t.Fatalf("utterance = %d samples, want %d", got, learnerSpeechMaxSamples)
		}

		// Trailing silence must still be trimmed once the clip rolled over.
		for i := 0; i < 4; i++ {
			buffer.add("u1", silenceFrame)
		}
		wav, _, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}
		wantSamples := learnerSpeechMaxSamples - learnerSpeechTrailingSilenceSamples
		if got, want := len(wav), 44+wantSamples*2; got != want {
			t.Fatalf("wav = %d bytes, want %d after rollover", got, want)
		}
	})

	t.Run("encodes a mono 16 kHz WAV", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 4; i++ {
			buffer.add("u1", speechFrame)
		}
		wav, _, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}

		dataSize := 4 * frameSize * 2
		if got, want := len(wav), 44+dataSize; got != want {
			t.Fatalf("wav = %d bytes, want %d", got, want)
		}
		if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || string(wav[36:40]) != "data" {
			t.Fatalf("unexpected wav header: %q", wav[:44])
		}
		if got := binary.LittleEndian.Uint32(wav[24:]); got != learnerSpeechSampleRate {
			t.Fatalf("sample rate = %d, want %d", got, learnerSpeechSampleRate)
		}
		if got := binary.LittleEndian.Uint16(wav[22:]); got != 1 {
			t.Fatalf("channels = %d, want mono", got)
		}
		if got := binary.LittleEndian.Uint16(wav[34:]); got != 16 {
			t.Fatalf("bits per sample = %d, want 16", got)
		}
		if got := int(binary.LittleEndian.Uint32(wav[40:])); got != dataSize {
			t.Fatalf("data size = %d, want %d", got, dataSize)
		}
		if got := int16(binary.LittleEndian.Uint16(wav[44:])); got != speechFrame[0] {
			t.Fatalf("first sample = %d, want %d", got, speechFrame[0])
		}
	})

	t.Run("a single speaker is attributed", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		for i := 0; i < 3; i++ {
			buffer.add("u1", speechFrame)
		}

		_, speakerID, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}
		if speakerID != "u1" {
			t.Fatalf("speaker = %q, want u1", speakerID)
		}
	})

	t.Run("a new clip is attributed again", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		buffer.add("u1", speechFrame)
		buffer.add("u2", speechFrame)
		buffer.onTurnComplete()
		buffer.add("u2", speechFrame)

		_, speakerID, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}
		if speakerID != "u2" {
			t.Fatalf("speaker = %q, want u2", speakerID)
		}
	})

	t.Run("an unknown speaker stays unattributed", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		buffer.add("", speechFrame)

		_, speakerID, err := buffer.wav()
		if err != nil {
			t.Fatalf("wav: %v", err)
		}
		if speakerID != "" {
			t.Fatalf("speaker = %q, want no attribution", speakerID)
		}
	})

	t.Run("clip too short to judge is refused", func(t *testing.T) {
		var buffer learnerSpeechBuffer
		buffer.add("u1", speechFrame[:800])

		if _, _, err := buffer.wav(); err == nil {
			t.Fatal("a 50 ms clip must not be evaluated")
		}
	})
}

// A duration-priced examiner reports no tokens, but its duration is still
// booked and carried across a session restart.
func TestRecordSpeechEvalDurationUsage(t *testing.T) {
	newAgent := func() *AIAgent {
		return &AIAgent{
			guard: NewBoundaryGuard(BoundaryConfig{}),
			state: aiAgentRuntimeState{toolsUsed: map[string]int{}},
		}
	}

	agent := newAgent()
	agent.recordSpeechEvalUsage(insights.SpeechEvalUsage{AudioMillis: 2500})
	if got := agent.TelemetrySnapshot("").SpeechEvalAudioMillis; got != 2500 {
		t.Errorf("speech eval audio millis = %d, want 2500", got)
	}

	agent.recordSpeechEvalUsage(insights.SpeechEvalUsage{})
	if got := agent.TelemetrySnapshot("").SpeechEvalAudioMillis; got != 2500 {
		t.Errorf("an empty usage must not change the duration: %d", got)
	}

	restored := newAgent()
	restored.seedStateFromTelemetry(&insightsstore.AIAgentSessionTelemetry{SpeechEvalAudioMillis: 7200})
	if got := restored.TelemetrySnapshot("").SpeechEvalAudioMillis; got != 7200 {
		t.Errorf("restored speech eval audio millis = %d, want 7200", got)
	}
}

// The examiner answer is untrusted model text: it is parsed, clamped and kept
// for the room summary.
func TestRecordSpeechEvaluation(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	env.agent.SetLearner(LearnerIdentity{UserID: "u1", UserName: "Sam"})

	env.agent.recordSpeechEvaluation(
		insights.SpeechEvalRequest{Language: "es", ExpectedText: "perro", SpeakerUserID: "u2"},
		"```json\n{\"language\":\"es-MX\",\"phonetic_heard\":\"pero\",\"intended_text\":\"perro\","+
			"\"pronunciation_score\":140,\"verdict\":\"score_high\",\"pronunciation_issues\":[{\"segment\":\"rr\",\"heard\":\"r\","+
			"\"expected\":\"rr\",\"tip\":\"trill it\"}],\"grammar_issues\":[\"missing article\"]}\n```")
	// An unidentified clip of a single-learner session belongs to that learner.
	env.agent.recordSpeechEvaluation(insights.SpeechEvalRequest{Language: "es"}, `{"pronunciation_score":70,"verdict":"acceptable"}`)
	// Anything but a JSON verdict is ignored instead of stored half parsed.
	env.agent.recordSpeechEvaluation(insights.SpeechEvalRequest{Language: "es"}, "not a verdict")

	snapshot := env.agent.TelemetrySnapshot("")
	if len(snapshot.SpeechEvaluations) != 2 {
		t.Fatalf("records = %d, want 2: %+v", len(snapshot.SpeechEvaluations), snapshot.SpeechEvaluations)
	}

	spoken := snapshot.SpeechEvaluations[0]
	if spoken.UserID != "u2" || spoken.Language != "es-MX" || spoken.ExpectedText != "perro" {
		t.Errorf("record = %+v, want the clip attributed to u2 in es-MX", spoken)
	}
	if spoken.PronunciationScore != 100 || spoken.Verdict != "native_like" {
		t.Errorf("score = %d (%s), want the clamped 100 as native_like", spoken.PronunciationScore, spoken.Verdict)
	}
	if len(spoken.PronunciationIssues) != 1 || spoken.PronunciationIssues[0].Segment != "rr" ||
		spoken.PronunciationIssues[0].Tip != "trill it" || len(spoken.GrammarIssues) != 1 {
		t.Errorf("issues = %+v, want the reported pronunciation and grammar issues", spoken)
	}

	fallback := snapshot.SpeechEvaluations[1]
	if fallback.UserID != "u1" || fallback.UserName != "Sam" || fallback.Verdict != "acceptable" {
		t.Errorf("record = %+v, want the clip attributed to the learner", fallback)
	}
	// The verdict is missing here, so it is derived from the score.
	if fallback.PronunciationScore != 70 {
		t.Errorf("score = %d, want the reported 70", fallback.PronunciationScore)
	}
}

// A clip nobody can be attributed to stays unattributed, so a group session never
// scores one participant for another one's speech.
func TestRecordSpeechEvaluationWithoutAttribution(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)

	env.agent.recordSpeechEvaluation(insights.SpeechEvalRequest{Language: "es"}, `{"pronunciation_score":20,"verdict":"needs_practice"}`)

	snapshot := env.agent.TelemetrySnapshot("")
	if len(snapshot.SpeechEvaluations) != 1 {
		t.Fatalf("records = %d, want 1", len(snapshot.SpeechEvaluations))
	}
	if got := snapshot.SpeechEvaluations[0].UserID; got != "" {
		t.Errorf("user id = %q, want no attribution", got)
	}
}

// A snapshot taken while the retention ring trims must see a stable slice: go
// test -race guards the copy and the fresh-slice trim.
func TestRecordSpeechEvaluationConcurrentSnapshot(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	env.agent.SetLearner(LearnerIdentity{UserID: "u1"})
	answer := `{"language":"es","phonetic_heard":"pero","intended_text":"perro","pronunciation_score":70,"verdict":"acceptable","pronunciation_issues":[{"segment":"rr","heard":"r","expected":"rr","tip":"trill it"}],"grammar_issues":["missing article"]}`

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < aiAgentMaxSpeechEvaluations+20; i++ {
			env.agent.recordSpeechEvaluation(insights.SpeechEvalRequest{Language: "es", ExpectedText: "perro"}, answer)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < aiAgentMaxSpeechEvaluations+20; i++ {
			snapshot := env.agent.TelemetrySnapshot("")
			if len(snapshot.SpeechEvaluations) > aiAgentMaxSpeechEvaluations {
				t.Errorf("records = %d, want at most %d", len(snapshot.SpeechEvaluations), aiAgentMaxSpeechEvaluations)
				return
			}
			for _, record := range snapshot.SpeechEvaluations {
				if record.Verdict != "acceptable" || record.ExpectedText != "perro" {
					t.Errorf("record = %+v, want an intact verdict", record)
					return
				}
			}
		}
	}()
	wg.Wait()

	if kept := len(env.agent.TelemetrySnapshot("").SpeechEvaluations); kept != aiAgentMaxSpeechEvaluations {
		t.Errorf("records = %d, want the ring capped at %d", kept, aiAgentMaxSpeechEvaluations)
	}
}
