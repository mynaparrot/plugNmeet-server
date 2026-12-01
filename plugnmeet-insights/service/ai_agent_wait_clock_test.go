package insightsservice

import (
	"testing"

	"github.com/livekit/media-sdk"
	"github.com/mynaparrot/plugnmeet-insights"
)

// testRoomAgent is a RoomAgent with nothing to connect, so the greeting gate can
// be exercised without a LiveKit room.
func testRoomAgent() *RoomAgent {
	return &RoomAgent{
		logger:  testLogger(),
		payload: &insights.InsightsTaskPayload{},
		cancel:  func() {},
	}
}

// Joining the room does not mean the participant is listening yet, so the
// greeting waits for the client's participant_ready.
func TestNotifyParticipantReadySchedulesTheOpeningGreeting(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	env.agent.roomAgent = testRoomAgent()
	env.agent.SetLearner(LearnerIdentity{UserID: "u1", UserName: "Sam"})
	t.Cleanup(env.agent.stopWaitClockTimers)

	wc := &env.agent.waitClock
	wc.mu.Lock()
	scheduled, greeted := wc.greetingTimer != nil, wc.greeted
	wc.mu.Unlock()
	if scheduled || greeted {
		t.Fatal("greeting scheduled before the participant was ready")
	}

	env.agent.NotifyParticipantReady()

	wc.mu.Lock()
	scheduled, greeted = wc.greetingTimer != nil, wc.greeted
	wc.mu.Unlock()
	if !scheduled || !greeted {
		t.Fatalf("greeting timer = %t, greeted = %t after participant_ready", scheduled, greeted)
	}
}

// Microphone frames that arrive before the opening greeting prompt would make the
// model answer them and the greeting in one turn, so they are dropped until then.
func TestParticipantAudioIsGatedUntilTheOpeningGreetingFires(t *testing.T) {
	env := newAgentTestEnv(t, nil, nil)
	env.agent.roomAgent = testRoomAgent()
	env.agent.SetLearner(LearnerIdentity{UserID: "u1", UserName: "Sam"})
	t.Cleanup(env.agent.stopWaitClockTimers)

	if env.agent.canAcceptParticipantAudio() {
		t.Fatal("participant audio accepted before the opening greeting")
	}
	env.agent.pushAudio(media.PCM16Sample{1000, -1000})
	if chunks := env.session.AudioChunks(); len(chunks) != 0 {
		t.Fatalf("audio reached the provider before the greeting: %d chunks", len(chunks))
	}

	env.agent.fireOpeningGreeting()

	if !env.agent.canAcceptParticipantAudio() {
		t.Fatal("participant audio still gated after the opening greeting prompt")
	}
	if contexts := env.session.Contexts(); len(contexts) != 1 {
		t.Fatalf("opening greeting prompt contexts = %d, want 1", len(contexts))
	}
	env.agent.pushAudio(media.PCM16Sample{1000, -1000})
	waitFor(t, func() bool {
		return len(env.session.AudioChunks()) == 1
	}, "participant audio forwarded after the greeting")
}
