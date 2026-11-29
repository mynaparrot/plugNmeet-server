package models

import (
	"context"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
)

// newSummaryQuizPoll registers one running quiz poll with the given options.
func newSummaryQuizPoll(t *testing.T, rs *redisservice.RedisService, rc redis.UniversalClient, roomID, pollID, question string, options ...*plugnmeet.CreatePollOptions) {
	t.Helper()
	info := &plugnmeet.PollInfo{
		Id:        pollID,
		RoomId:    roomID,
		Question:  question,
		Options:   options,
		IsRunning: true,
		Created:   time.Now().Unix(),
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
	if err := rs.CreateRoomPoll(roomID, info); err != nil {
		t.Fatalf("could not create the poll %s: %v", pollID, err)
	}
	t.Cleanup(func() {
		_ = rc.FlushDB(context.Background()).Err()
	})
}

func TestCollectQuizEvaluation(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	m := newAIAgentTestModel(rc)
	ctx := context.Background()

	newSummaryQuizPoll(t, m.redisService, rc, "room-quiz", "poll-1", "2 + 2?",
		&plugnmeet.CreatePollOptions{Id: 1, Text: "3"},
		&plugnmeet.CreatePollOptions{Id: 2, Text: "4"},
	)
	// The AI knows the answer key of a quiz it asked itself.
	if err := m.redisService.SaveAIQuizMetadata(ctx, "room-quiz", "poll-1", 1, "two plus two"); err != nil {
		t.Fatal(err)
	}
	for _, vote := range []struct {
		user   string
		option uint64
	}{
		{"u1", 2}, {"u2", 2}, {"u3", 1},
	} {
		if err := m.redisService.AddPollResponse(&plugnmeet.SubmitPollResponseReq{
			RoomId: "room-quiz", PollId: "poll-1", UserId: vote.user, Name: vote.user,
			SelectedOptions: []uint64{vote.option},
		}); err != nil {
			t.Fatalf("vote of %s failed: %v", vote.user, err)
		}
	}

	// A plain, non-quiz poll must be ignored.
	newSummaryQuizPoll(t, m.redisService, rc, "room-quiz", "poll-2", "favourite colour?",
		&plugnmeet.CreatePollOptions{Id: 1, Text: "blue"},
	)

	evaluation := collectQuizEvaluation(ctx, m.redisService, "room-quiz")
	if evaluation.TotalQuizzes != 1 || len(evaluation.Questions) != 1 {
		t.Fatalf("evaluation = %+v, want only the quiz poll", evaluation)
	}
	question := evaluation.Questions[0]
	if question.PollId != "poll-1" || question.CorrectOption != "4" {
		t.Errorf("question = %+v, want poll-1 with the key answer 4", question)
	}
	if question.TotalVotes != 3 || question.CorrectVotes != 2 {
		t.Errorf("votes = %d/%d, want 2 of 3", question.CorrectVotes, question.TotalVotes)
	}
	if !question.Passed {
		t.Error("a majority of correct answers must pass the question")
	}
	if evaluation.TotalResponses != 3 || evaluation.CorrectResponses != 2 || evaluation.AccuracyPercent != 67 {
		t.Errorf("evaluation counters = %+v, want 2 of 3 (67%%)", evaluation)
	}

	if empty := collectQuizEvaluation(ctx, nil, "room-quiz"); len(empty.Questions) != 0 || empty.TotalQuizzes != 0 {
		t.Errorf("a missing service must yield an empty evaluation, got %+v", empty)
	}
}

// TestAIAgentSummarizeModelUsesOnlyTheResolvedService locks in that the room's
// resolved ai_agent service is the only source, so a BYOP room without its own
// summarize_model keeps the local summary instead of borrowing the platform's.
func TestAIAgentSummarizeModelUsesOnlyTheResolvedService(t *testing.T) {
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	m.appConfig = &config.AppConfig{Insights: &insights.InsightsConfig{
		Services: map[insights.ServiceType]*insights.ServiceConfig{
			insights.ServiceTypeAIAgent: {
				Provider: insights.ProviderOpenAI,
				Options:  map[string]interface{}{"summarize_model": "gpt-4o"},
			},
			insights.ServiceTypeAITextChat: {
				Provider: insights.ProviderOpenAI,
				Options:  map[string]interface{}{"summarize_model": "gpt-4o-mini"},
			},
			insights.ServiceTypeMeetingSummarizing: {
				Provider: insights.ProviderOpenAI,
				Options:  map[string]interface{}{"summarize_model": "gpt-4o-audio"},
			},
		},
	}}

	// The server-configured ai_agent service, as returned by resolveAIAgentProvider.
	if got := m.aiAgentSummarizeModel(m.appConfig.Insights.Services[insights.ServiceTypeAIAgent]); got != "gpt-4o" {
		t.Errorf("model = %q, want the ai_agent summarize_model", got)
	}
	// Without a resolved service the server configuration is read directly.
	if got := m.aiAgentSummarizeModel(nil); got != "gpt-4o" {
		t.Errorf("model = %q, want the server ai_agent summarize_model", got)
	}

	// A BYOP room's own service config never falls back to the platform config.
	byop := &insights.ServiceConfig{
		Provider: insights.ProviderGoogle,
		Options:  map[string]interface{}{"realtime_model": "gemini-live"},
	}
	if got := m.aiAgentSummarizeModel(byop); got != "" {
		t.Errorf("model = %q, want no fallback to the platform ai_agent service", got)
	}

	byop.Options["summarize_model"] = " gemini-summary "
	if got := m.aiAgentSummarizeModel(byop); got != "gemini-summary" {
		t.Errorf("model = %q, want the trimmed BYOP summarize_model", got)
	}
}

func TestFinalizeSession(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	m := newAIAgentTestModel(rc)
	ctx := context.Background()

	// A room where no agent ran has nothing to summarize.
	if summary := m.FinalizeSession(ctx, 0, "room-idle", ""); summary != nil {
		t.Fatalf("summary = %+v, want nil for a room without a session", summary)
	}

	if err := m.redisService.SaveAIAgentSessionTelemetry(ctx, "room-final", insightsstore.AIAgentSessionTelemetry{
		SessionID:        "session-1",
		AgentName:        "Ms. Ava",
		Topic:            "Fractions",
		AllowedSubtopics: []string{"halves", "quarters"},
		StartedAt:        1700000000000,
		EndedAt:          1700000300000,
		TurnsCount:       8,
		ToolsUsed:        map[string]int{"whiteboard_write_content": 1},
	}); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []insightsstore.AIProgressEntry{
		{Concept: "quarters", Status: "practiced"},
		{Concept: "halves", Status: "mastered"},
	} {
		if err := m.redisService.RecordAILearningProgress(ctx, "room-final", entry); err != nil {
			t.Fatal(err)
		}
	}
	newSummaryQuizPoll(t, m.redisService, rc, "room-final", "poll-1", "1/2 = 2/4?",
		&plugnmeet.CreatePollOptions{Id: 1, Text: "true"},
		&plugnmeet.CreatePollOptions{Id: 2, Text: "false"},
	)
	if err := m.redisService.SaveAIQuizMetadata(ctx, "room-final", "poll-1", 0, "equivalent"); err != nil {
		t.Fatal(err)
	}
	if err := m.redisService.AddPollResponse(&plugnmeet.SubmitPollResponseReq{
		RoomId: "room-final", PollId: "poll-1", UserId: "u1", Name: "u1",
		SelectedOptions: []uint64{1},
	}); err != nil {
		t.Fatal(err)
	}

	summary := m.FinalizeSession(ctx, 0, "room-final", "sid-final")
	if summary == nil {
		t.Fatal("no summary was built for a room with a session")
	}
	if summary.Session.RoomId != "room-final" || summary.Session.RoomSid != "sid-final" {
		t.Errorf("session = %+v, want the room identity", summary.Session)
	}
	if summary.Evaluation.MasteryLevel == "" || summary.Session.DurationSeconds != 300 {
		t.Errorf("summary = %+v, want the telemetry derived duration", summary)
	}
	// The progress hash is unordered in Redis, the artifact must not be.
	if len(summary.ProgressLog) != 2 || summary.ProgressLog[0].Concept != "halves" {
		t.Errorf("progress log = %+v, want the entries sorted by concept", summary.ProgressLog)
	}
	if summary.QuizEvaluation.TotalQuizzes != 1 || summary.QuizEvaluation.AccuracyPercent != 100 {
		t.Errorf("quiz evaluation = %+v, want the single correct answer", summary.QuizEvaluation)
	}
	if summary.SummarySource != insightsservice.AIAgentSummarySourceLocalFallback {
		t.Errorf("source = %q, want the local fallback without a provider", summary.SummarySource)
	}

	for _, key := range []string{aiAgentTestKey("room-final", "telemetry"), aiAgentTestKey("room-final", "progress")} {
		if exists, err := rc.Exists(ctx, key).Result(); err != nil || exists != 0 {
			t.Errorf("key %q survived the finalize (exists %d, err %v)", key, exists, err)
		}
	}
}

// TestAIAgentSessionLearnerTelemetry locks in that the learner recorded in the
// telemetry wins: it is the only identity that survives a participant leaving
// the room before the summary is built.
func TestAIAgentSessionLearnerTelemetry(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	m := newAIAgentTestModel(rc)
	ctx := context.Background()

	telemetry := &insightsstore.AIAgentSessionTelemetry{
		UserID:    "learner-1",
		UserName:  "Learner One",
		ExUserID:  "external-1",
		ExtraData: `{"grade":"4"}`,
	}
	// The identity must survive the Redis round trip of the telemetry.
	if err := m.redisService.SaveAIAgentSessionTelemetry(ctx, "room-learner", *telemetry); err != nil {
		t.Fatal(err)
	}
	stored, err := m.redisService.GetAIAgentSessionTelemetry(ctx, "room-learner")
	if err != nil || stored == nil {
		t.Fatalf("stored telemetry = %+v, err %v", stored, err)
	}
	if stored.UserID != "learner-1" || stored.UserName != "Learner One" || stored.ExUserID != "external-1" || stored.ExtraData != `{"grade":"4"}` {
		t.Fatalf("stored learner = %+v, want the whole identity", stored)
	}

	info := m.aiAgentSessionLearner(ctx, "room-learner", stored)
	if info.GetUserId() != "learner-1" || info.GetName() != "Learner One" ||
		info.GetExUserId() != "external-1" || info.GetExtraData() != `{"grade":"4"}` {
		t.Fatalf("learner info = %+v, want the identity of the telemetry", info)
	}

	// Without NATS and telemetry the delegate is the only source left.
	if err := rc.Set(ctx, aiAgentTestKey("room-delegate", "delegate"), "learner-2", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if got := m.aiAgentSessionLearner(ctx, "room-delegate", nil); got.GetUserId() != "learner-2" {
		t.Fatalf("learner = %+v, want the stored delegate", got)
	}

	// A room without any trace reports no learner instead of a wrong one.
	if got := m.aiAgentSessionLearner(ctx, "room-empty", nil); got.GetUserId() != "" {
		t.Fatalf("learner = %+v, want no learner", got)
	}
}

// TestAIAgentBreakoutUserId pins the per-user breakout room naming convention
// used to recover the learner of a session whose participant already left.
func TestAIAgentBreakoutUserId(t *testing.T) {
	cases := []struct {
		name     string
		roomId   string
		expected string
	}{
		{"per-user room", "parent-room-learner-1", "learner-1"},
		{"numbered room", "parent-room-2", ""},
		{"other parent", "other-room-learner-1", ""},
		{"the parent itself", "parent-room", ""},
		{"empty suffix", "parent-room-", ""},
	}
	for _, c := range cases {
		if got := aiAgentBreakoutUserId("parent-room", c.roomId); got != c.expected {
			t.Errorf("%s: learner = %q, want %q", c.name, got, c.expected)
		}
	}
}

// TestAIAgentBreakoutUserInfo covers the Redis record that still names the
// participant of a per-user session after their NATS entry is gone.
func TestAIAgentBreakoutUserInfo(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	m := newAIAgentTestModel(rc)

	room := &plugnmeet.BreakoutRoom{
		Id:    "parent-room-learner-1",
		Title: "Learner One",
		Users: []*plugnmeet.BreakoutRoomUser{{Id: "learner-1", Name: "Learner One"}},
	}
	encoded, err := protojson.Marshal(room)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.redisService.InsertOrUpdateBreakoutRoom("parent-room", room.Id, encoded); err != nil {
		t.Fatal(err)
	}

	info := m.aiAgentBreakoutUserInfo("parent-room", room.Id, "")
	if info.GetUserId() != "learner-1" || info.GetName() != "Learner One" {
		t.Fatalf("breakout learner = %+v, want learner-1 / Learner One", info)
	}
	// A different participant must not be attributed to another session.
	if info := m.aiAgentBreakoutUserInfo("parent-room", room.Id, "learner-9"); info != nil {
		t.Fatalf("breakout learner = %+v, want none for an unassigned user", info)
	}
	if info := m.aiAgentBreakoutUserInfo("unknown-parent", room.Id, ""); info != nil {
		t.Fatalf("breakout learner = %+v, want none without a record", info)
	}
}
