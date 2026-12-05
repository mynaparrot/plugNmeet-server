package models

import (
	"context"
	"strings"
	"testing"
	"time"

	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
)

const pollHookTestRoomId = "room-1"

func pollHookTestModel(t *testing.T) (*AIAgentModel, *hostedTestAgent) {
	t.Helper()

	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	agent := newHostedTestAgent(t, pollHookTestRoomId)
	model.activeAgentLookup = func(string) (*insightsservice.AIAgent, bool) {
		return agent.agent, true
	}

	return model, agent
}

func createTestPoll(t *testing.T, model *AIAgentModel, info *plugnmeet.PollInfo) {
	t.Helper()

	info.IsRunning = true
	info.Created = time.Now().Unix()
	info.ExpiresAt = time.Now().Unix() + 600
	if err := model.redisService.CreateRoomPoll(info.RoomId, info); err != nil {
		t.Fatalf("create poll: %v", err)
	}
}

func answerTestPoll(t *testing.T, model *AIAgentModel, req *plugnmeet.SubmitPollResponseReq) {
	t.Helper()

	if err := model.redisService.AddPollResponse(req); err != nil {
		t.Fatalf("add poll response: %v", err)
	}
}

func newChoicePoll(roomID, pollID, question string) *plugnmeet.PollInfo {
	return &plugnmeet.PollInfo{
		Id:       pollID,
		RoomId:   roomID,
		Question: question,
		Options:  []*plugnmeet.CreatePollOptions{{Id: 1, Text: "3"}, {Id: 2, Text: "4"}},
	}
}

func TestOnPollResponseSubmittedSendsAProactiveContext(t *testing.T) {
	model, agent := pollHookTestModel(t)
	createTestPoll(t, model, newChoicePoll(pollHookTestRoomId, "poll-1", "What is 2+2?"))
	answerTestPoll(t, model, &plugnmeet.SubmitPollResponseReq{
		RoomId: pollHookTestRoomId, PollId: "poll-1", UserId: "u1", Name: "Sam",
		SelectedOptions: []uint64{2},
	})

	model.OnPollResponseSubmitted(context.Background(), pollHookTestRoomId, "poll-1", "u1", "", 2)

	notes := agent.proactiveTexts()
	if len(notes) != 1 {
		t.Fatalf("sent notes = %d, want 1", len(notes))
	}
	note := notes[0]
	if !strings.Contains(note, string(aiAgentContextSourcePoll)) {
		t.Errorf("note %q is not framed as a poll note", note)
	}
	for _, want := range []string{"Sam", "option 2", `"4"`, "What is 2+2?"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q does not mention %q", note, want)
		}
	}
}

func TestOnPollResponseSubmittedDescribesATextAnswer(t *testing.T) {
	model, agent := pollHookTestModel(t)
	newTextPoll := newChoicePoll(pollHookTestRoomId, "poll-2", "Explain your answer")
	newTextPoll.Options = nil
	newTextPoll.IsTextAnswer = true
	createTestPoll(t, model, newTextPoll)
	answerTestPoll(t, model, &plugnmeet.SubmitPollResponseReq{
		RoomId: pollHookTestRoomId, PollId: "poll-2", UserId: "u2", Name: "Lee",
		TextAnswer: "2 plus 2 equals 4",
	})

	model.OnPollResponseSubmitted(context.Background(), pollHookTestRoomId, "poll-2", "u2", "", 0)

	notes := agent.proactiveTexts()
	if len(notes) != 1 {
		t.Fatalf("sent notes = %d, want 1", len(notes))
	}
	note := notes[0]
	if !strings.Contains(note, string(aiAgentContextSourcePoll)) {
		t.Errorf("note %q is not framed as a poll note", note)
	}
	if !strings.Contains(note, `"2 plus 2 equals 4"`) {
		t.Errorf("note %q does not quote the answer", note)
	}
}

func TestOnPollResponseSubmittedSkipsWhatItCannotDescribe(t *testing.T) {
	model, agent := pollHookTestModel(t)
	createTestPoll(t, model, newChoicePoll(pollHookTestRoomId, "poll-1", "What is 2+2?"))
	answerTestPoll(t, model, &plugnmeet.SubmitPollResponseReq{
		RoomId: pollHookTestRoomId, PollId: "poll-1", UserId: "u1", Name: "Sam",
		SelectedOptions: []uint64{2},
	})

	// the agent's own synthetic participant never answers a poll
	model.OnPollResponseSubmitted(context.Background(), pollHookTestRoomId, "poll-1", config.AgentUserUserIdPrefix+"1", "", 2)
	// an unknown poll has no question to report
	model.OnPollResponseSubmitted(context.Background(), pollHookTestRoomId, "poll-404", "u1", "", 2)
	if notes := agent.proactiveTexts(); len(notes) != 0 {
		t.Fatalf("sent notes = %d, want none", len(notes))
	}

	// without a hosted agent there is no session to push the note into
	model.activeAgentLookup = func(string) (*insightsservice.AIAgent, bool) {
		return nil, false
	}
	model.OnPollResponseSubmitted(context.Background(), pollHookTestRoomId, "poll-1", "u1", "", 2)
	if notes := agent.proactiveTexts(); len(notes) != 0 {
		t.Fatalf("sent notes = %d, want none without a hosted agent", len(notes))
	}
}

func TestBuildPollNoteRemediatesAWrongQuizAnswer(t *testing.T) {
	model, _ := pollHookTestModel(t)
	createTestPoll(t, model, newChoicePoll(pollHookTestRoomId, "poll-1", "What is 2+2?"))
	// the answer key marks option index 1 ("4") as correct
	if err := model.redisService.SaveAIQuizMetadata(context.Background(), pollHookTestRoomId, "poll-1", 1, "four is 2+2"); err != nil {
		t.Fatalf("save quiz metadata: %v", err)
	}
	// the participant picked option index 0 ("3"), which is wrong
	answerTestPoll(t, model, &plugnmeet.SubmitPollResponseReq{
		RoomId: pollHookTestRoomId, PollId: "poll-1", UserId: "u1", Name: "Sam",
		SelectedOptions: []uint64{1},
	})

	note := model.buildPollNote(context.Background(), pollHookTestRoomId, "poll-1", "u1", "Sam", 1)

	for _, want := range []string{
		`option 2 ("4") is correct`,
		"explain clearly why their answer is wrong",
		"shared notepad notes",
		"whiteboard drawing",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q does not mention %q", note, want)
		}
	}
	if strings.Contains(note, "React in one short sentence") {
		t.Errorf("a wrong answer must not be brushed aside in one sentence: %q", note)
	}
}

func TestBuildPollNoteKeepsAShortReactionForACorrectAnswer(t *testing.T) {
	model, _ := pollHookTestModel(t)
	createTestPoll(t, model, newChoicePoll(pollHookTestRoomId, "poll-1", "What is 2+2?"))
	if err := model.redisService.SaveAIQuizMetadata(context.Background(), pollHookTestRoomId, "poll-1", 1, "four is 2+2"); err != nil {
		t.Fatalf("save quiz metadata: %v", err)
	}
	answerTestPoll(t, model, &plugnmeet.SubmitPollResponseReq{
		RoomId: pollHookTestRoomId, PollId: "poll-1", UserId: "u1", Name: "Sam",
		SelectedOptions: []uint64{2},
	})

	note := model.buildPollNote(context.Background(), pollHookTestRoomId, "poll-1", "u1", "Sam", 2)

	if !strings.Contains(note, "That is the correct answer.") || !strings.Contains(note, "React in one short sentence and continue the topic.") {
		t.Errorf("a correct answer keeps the short reaction: %q", note)
	}
}

func TestBuildPollNoteDropsAnAnswerThatIsNoOption(t *testing.T) {
	model, _ := pollHookTestModel(t)
	createTestPoll(t, model, newChoicePoll(pollHookTestRoomId, "poll-1", "What is 2+2?"))

	// the reported answer belongs to no option of this poll
	if note := model.buildPollNote(context.Background(), pollHookTestRoomId, "poll-1", "u9", "", 9); note != "" {
		t.Fatalf("buildPollNote() = %q, want an empty note", note)
	}
}

const emptyRoomTestRoomId = "room-1"

// emptyRoomTestModel returns a model whose hosted agent and breakout room
// teardown are both recorded.
func emptyRoomTestModel(t *testing.T) (*AIAgentModel, *hostedTestAgent, *[]string) {
	t.Helper()

	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	model.stopTimers = make(map[string]*time.Timer)
	agent := newHostedTestAgent(t, emptyRoomTestRoomId)
	model.activeAgentLookup = func(string) (*insightsservice.AIAgent, bool) {
		return agent.agent, true
	}
	closedWith := new([]string)
	model.closeBreakoutRoom = func(roomId, reason string) {
		*closedWith = append(*closedWith, reason)
	}
	t.Cleanup(func() { model.cancelStopTimer(emptyRoomTestRoomId) })

	return model, agent, closedWith
}

func TestOnRoomEmptyClosesAnIntentionalLeaveAtOnce(t *testing.T) {
	model, agent, closedWith := emptyRoomTestModel(t)
	model.onRoomEmpty(emptyRoomTestRoomId, true)

	if reasons := agent.stopReasons(); len(reasons) != 1 || reasons[0] != aiAgentStopReasonEmptyRoom {
		t.Fatalf("stop reasons = %v, want one %q", reasons, aiAgentStopReasonEmptyRoom)
	}
	if got := agent.state(); got != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_STOPPED {
		t.Errorf("agent state = %v, want it stopped", got)
	}
	// the stopped agent closes the room itself, via afterAgentStopped
	if len(*closedWith) != 0 {
		t.Errorf("closed rooms = %v, want none closing the room twice", *closedWith)
	}
	if len(model.stopTimers) != 0 {
		t.Errorf("pending stop timers = %d, want none", len(model.stopTimers))
	}
}

func TestOnRoomEmptyKeepsTheGracePeriodForADropout(t *testing.T) {
	model, agent, closedWith := emptyRoomTestModel(t)
	model.onRoomEmpty(emptyRoomTestRoomId, false)

	if reasons := agent.stopReasons(); len(reasons) != 0 {
		t.Errorf("stop reasons = %v, want the agent to keep running", reasons)
	}
	if len(*closedWith) != 0 {
		t.Errorf("closed rooms = %v, want none during the grace period", *closedWith)
	}
	if len(model.stopTimers) != 1 {
		t.Errorf("pending stop timers = %d, want the empty-room grace timer", len(model.stopTimers))
	}
}

func TestStopEmptyRoomClosesTheRoomWithoutAHostedAgent(t *testing.T) {
	model, _, closedWith := emptyRoomTestModel(t)
	model.activeAgentLookup = func(string) (*insightsservice.AIAgent, bool) {
		return nil, false
	}
	model.startStopTimer(emptyRoomTestRoomId)

	model.stopEmptyRoom(emptyRoomTestRoomId)

	if len(*closedWith) != 1 || (*closedWith)[0] != aiAgentStopReasonEmptyRoom {
		t.Fatalf("closed rooms = %v, want one %q", *closedWith, aiAgentStopReasonEmptyRoom)
	}
	if len(model.stopTimers) != 0 {
		t.Errorf("pending stop timers = %d, want the timer cancelled", len(model.stopTimers))
	}
}

func TestStopEndsOnlyTheHostedAgent(t *testing.T) {
	model, agent, closedWith := emptyRoomTestModel(t)

	if err := model.Stop(context.Background(), emptyRoomTestRoomId, "room_ended"); err != nil {
		t.Fatalf("Stop() = %v, want nil", err)
	}
	if reasons := agent.stopReasons(); len(reasons) != 1 || reasons[0] != "room_ended" {
		t.Fatalf("stop reasons = %v, want one room_ended", reasons)
	}

	model.activeAgentLookup = func(string) (*insightsservice.AIAgent, bool) {
		return nil, false
	}
	if err := model.Stop(context.Background(), emptyRoomTestRoomId, aiAgentStopReasonEmptyRoom); err != nil {
		t.Errorf("Stop() without a hosted agent = %v, want nil", err)
	}
	if reasons := agent.stopReasons(); len(reasons) != 1 {
		t.Errorf("stop reasons = %v, want no new reason", reasons)
	}
	// stopping is not a teardown: only the empty-room path closes the room
	if len(*closedWith) != 0 {
		t.Errorf("closed rooms = %v, want none", *closedWith)
	}
}

func TestOnUserLeftIgnoresInternalUsers(t *testing.T) {
	model, agent, closedWith := emptyRoomTestModel(t)

	model.OnUserLeft(context.Background(), emptyRoomTestRoomId, config.AgentUserUserIdPrefix+"1", true)

	if len(agent.stopReasons()) != 0 || len(*closedWith) != 0 || len(model.stopTimers) != 0 {
		t.Errorf("internal user stopped the session: reasons=%v closed=%v timers=%d", agent.stopReasons(), *closedWith, len(model.stopTimers))
	}
}
