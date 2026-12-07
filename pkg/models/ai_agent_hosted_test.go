package models

import (
	"sync"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights/providers/fake"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
)

// agentTestStopReason ends the agent of a test that is already torn down.
const agentTestStopReason = "test_done"

// hostedTestAgent is a real room agent backed by the fake realtime session. The
// model layer drives the same *insightsservice.AIAgent it drives in production,
// and the assertions read what actually reached the provider session.
//
// The agent is not started on purpose: Start also registers it in the process
// wide registry, which would make every model in the test process believe it
// hosts the room.
type hostedTestAgent struct {
	agent   *insightsservice.AIAgent
	session *fake.Session
	mu      sync.Mutex
	stops   []string
}

func newHostedTestAgent(t *testing.T, roomId string) *hostedTestAgent {
	t.Helper()

	hosted := &hostedTestAgent{session: fake.NewSession()}
	agent, err := insightsservice.NewTestAIAgent(roomId, hosted.session, func(reason string) {
		// The stop may run beside the test, so the reasons are recorded under a lock.
		hosted.mu.Lock()
		defer hosted.mu.Unlock()
		hosted.stops = append(hosted.stops, reason)
	})
	if err != nil {
		t.Fatalf("NewTestAIAgent: %v", err)
	}
	hosted.agent = agent
	t.Cleanup(func() { agent.Stop(agentTestStopReason) })

	return hosted
}

// stop ends the agent, as a provider session that died would.
func (h *hostedTestAgent) stop(reason string) { h.agent.Stop(reason) }

// stopReasons returns the reasons the agent was ended with.
func (h *hostedTestAgent) stopReasons() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string(nil), h.stops...)
}

// state returns the runtime state the agent reports.
func (h *hostedTestAgent) state() plugnmeet.AIAgentRuntimeState {
	return h.agent.Status().GetState().GetState()
}

// contexts returns every text injected into the provider session.
func (h *hostedTestAgent) contexts() []fake.ContextText { return h.session.Contexts() }

// proactiveTexts returns the notes the agent was asked to answer.
func (h *hostedTestAgent) proactiveTexts() []string {
	return h.textsWhere(func(note fake.ContextText) bool { return note.TriggerResponse })
}

// plainTexts returns the notes injected without asking for a reply.
func (h *hostedTestAgent) plainTexts() []string {
	return h.textsWhere(func(note fake.ContextText) bool { return !note.TriggerResponse })
}

func (h *hostedTestAgent) textsWhere(match func(fake.ContextText) bool) []string {
	var texts []string
	for _, note := range h.session.Contexts() {
		if match(note) {
			texts = append(texts, note.Text)
		}
	}
	return texts
}
