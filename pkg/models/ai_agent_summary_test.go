package models

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	dbservice "github.com/mynaparrot/plugnmeet-server/pkg/services/db"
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

func finalizeTestLockKey(roomId string) string {
	return fmt.Sprintf(redisservice.AIAgentFinalizeLockKey, roomId)
}

// saveFinalizeTestSession records the telemetry and the progress of a learner
// session that the finalize path must summarize.
func saveFinalizeTestSession(t *testing.T, m *AIAgentModel, roomId string) {
	t.Helper()
	ctx := context.Background()
	if err := m.redisService.SaveAIAgentSessionTelemetry(ctx, roomId, insightsstore.AIAgentSessionTelemetry{
		SessionID:  "session-" + roomId,
		Topic:      "Fractions",
		StartedAt:  1700000000000,
		EndedAt:    1700000300000,
		TurnsCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.redisService.RecordAILearningProgress(ctx, roomId, insightsstore.AIProgressEntry{Concept: "halves", Status: "practiced"}); err != nil {
		t.Fatal(err)
	}
}

func assertFinalizeTestSessionKeys(t *testing.T, rc redis.UniversalClient, roomId string, wantPresent bool) {
	t.Helper()
	for _, suffix := range []string{"telemetry", "progress"} {
		key := aiAgentTestKey(roomId, suffix)
		exists, err := rc.Exists(context.Background(), key).Result()
		if err != nil {
			t.Fatalf("could not check the key %q: %v", key, err)
		}
		if present := exists == 1; present != wantPresent {
			t.Errorf("key %q exists = %t, want %t", key, present, wantPresent)
		}
	}
}

func assertFinalizeTestLockReleased(t *testing.T, rc redis.UniversalClient, key string) {
	t.Helper()
	if exists, err := rc.Exists(context.Background(), key).Result(); err != nil || exists != 0 {
		t.Fatalf("lock key %q still exists (exists %d, err %v)", key, exists, err)
	}
}

// TestFinalizeSessionReleasesTheLock locks in that every return path releases
// the finalize lock, so a later session of the same room id can be finalized.
func TestFinalizeSessionReleasesTheLock(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	m := newAIAgentTestModel(rc)
	ctx := context.Background()
	roomId := "room-lock"

	// A room without any session takes and releases the lock as well.
	if summary := m.FinalizeSession(ctx, 0, roomId, ""); summary != nil {
		t.Fatalf("summary = %+v, want nil for a room without a session", summary)
	}
	assertFinalizeTestLockReleased(t, rc, finalizeTestLockKey(roomId))

	saveFinalizeTestSession(t, m, roomId)
	if summary := m.FinalizeSession(ctx, 0, roomId, ""); summary == nil {
		t.Fatal("no summary was built for a room with a session")
	}
	assertFinalizeTestLockReleased(t, rc, finalizeTestLockKey(roomId))
	assertFinalizeTestSessionKeys(t, rc, roomId, false)

	// A later, legitimate session of the same room must not be blocked.
	saveFinalizeTestSession(t, m, roomId)
	if summary := m.FinalizeSession(ctx, 0, roomId, ""); summary == nil {
		t.Fatal("no summary was built for the second session of the room")
	}
	assertFinalizeTestSessionKeys(t, rc, roomId, false)
}

// TestFinalizeSessionKeepsTheSessionWhenAnotherNodeHoldsTheLock locks in the
// fail closed path: a node that does not own the lock must neither summarize the
// session nor drop its state, which would bill the provider twice or lose the
// session before the owner summarizes it.
func TestFinalizeSessionKeepsTheSessionWhenAnotherNodeHoldsTheLock(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	owner := newAIAgentTestModel(rc)
	m := newAIAgentTestModel(rc)
	ctx := context.Background()
	roomId := "room-held"

	saveFinalizeTestSession(t, m, roomId)

	otherLock := owner.redisService.NewLock(finalizeTestLockKey(roomId), aiAgentFinalizeLockTTL)
	if acquired, err := otherLock.TryLock(ctx); err != nil || !acquired {
		t.Fatalf("could not hold the lock of the other node: %v", err)
	}
	if summary := m.FinalizeSession(ctx, 0, roomId, ""); summary != nil {
		t.Fatalf("summary = %+v, want nil while another node finalizes", summary)
	}
	assertFinalizeTestSessionKeys(t, rc, roomId, true)

	if err := otherLock.Unlock(ctx); err != nil {
		t.Fatalf("could not release the lock of the other node: %v", err)
	}
	if summary := m.FinalizeSession(ctx, 0, roomId, ""); summary == nil {
		t.Fatal("no summary was built after the other node released the lock")
	}
	assertFinalizeTestLockReleased(t, rc, finalizeTestLockKey(roomId))
	assertFinalizeTestSessionKeys(t, rc, roomId, false)
}

// TestFinalizeSessionRunsOnceForConcurrentNodes locks in single flight: two
// independent models that share one Redis finalize a room exactly once.
func TestFinalizeSessionRunsOnceForConcurrentNodes(t *testing.T) {
	rc := newAIAgentTestRedis(t)
	models := []*AIAgentModel{newAIAgentTestModel(rc), newAIAgentTestModel(rc)}
	ctx := context.Background()
	roomId := "room-cluster"

	saveFinalizeTestSession(t, models[0], roomId)

	start := make(chan struct{})
	results := make([]*plugnmeet.AIAgentSessionSummary, len(models))
	var wg sync.WaitGroup
	for i, model := range models {
		wg.Add(1)
		go func(i int, model *AIAgentModel) {
			defer wg.Done()
			<-start
			results[i] = model.FinalizeSession(ctx, 0, roomId, "")
		}(i, model)
	}
	close(start)
	wg.Wait()

	finalized := 0
	for _, summary := range results {
		if summary != nil {
			finalized++
		}
	}
	if finalized != 1 {
		t.Fatalf("finalized sessions = %d, want exactly one of %d nodes", finalized, len(models))
	}
	assertFinalizeTestLockReleased(t, rc, finalizeTestLockKey(roomId))
	assertFinalizeTestSessionKeys(t, rc, roomId, false)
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

// newAIAgentArtifactTestModel wires an artifact model onto an in-memory database
// and a temporary artifact directory, with a parent room and its breakout child.
func newAIAgentArtifactTestModel(t *testing.T) (*ArtifactModel, *dbmodels.RoomInfo, *dbmodels.RoomInfo) {
	t.Helper()

	ctx := context.Background()
	dsn := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatalf("failed to open sqlite test db: %v", err)
	}
	createTestSchemaFromInstallDump(t, gdb, "room_info", "room_artifacts")
	ds := dbservice.New(dbservice.Args{Ctx: ctx, Db: gdb, Logger: logrus.New()})

	parent := createTestRoomRow(t, gdb, "parent-room", false, "")
	child := createTestRoomRow(t, gdb, "parent-room-learner-1", true, helpers.FormatBreakoutParentRoomRef(parent.RoomId, parent.ID))

	dir := t.TempDir()
	m := &ArtifactModel{
		ctx: ctx,
		app: &config.AppConfig{ArtifactsSettings: &config.ArtifactsSettings{StoragePath: &dir}},
		ds:  ds,
		log: logrus.New().WithField("model", "artifact"),
	}
	return m, parent, child
}

func aiAgentTranscriptTestSummary() *plugnmeet.AIAgentSessionSummary {
	return &plugnmeet.AIAgentSessionSummary{
		UserInfo: &plugnmeet.RoomArtifactUserInfo{UserId: "learner-1", Name: optionalString("Ana")},
	}
}

// TestCreateAIAgentTranscriptArtifact locks in that the transcript is written as
// an artifact of the parent room, that the learner is named both in the file and
// in the metadata, and that an empty session writes no file.
func TestCreateAIAgentTranscriptArtifact(t *testing.T) {
	m, parent, child := newAIAgentArtifactTestModel(t)
	log := logrus.NewEntry(logrus.New())

	entries := []insightsstore.AISessionTranscriptEntry{
		{Sequence: 1, Role: "participant", Text: "what is a fraction?"},
		{Sequence: 2, Role: "assistant", Text: "a part of a whole"},
	}
	summary := aiAgentTranscriptTestSummary()
	artifact, err := m.CreateAIAgentTranscriptArtifact(child.ID, child.RoomId, child.Sid, summary, nil, entries, log)
	if err != nil {
		t.Fatalf("CreateAIAgentTranscriptArtifact() error = %v", err)
	}
	if artifact == nil {
		t.Fatal("transcript artifact is nil, want one for a recorded session")
	}

	// breakout sessions report under their parent room
	if artifact.RoomId != parent.RoomId || artifact.RoomTableID != parent.ID {
		t.Errorf("artifact room = %q/%d, want the parent %q/%d", artifact.RoomId, artifact.RoomTableID, parent.RoomId, parent.ID)
	}
	if artifact.Type != dbmodels.RoomArtifactType(plugnmeet.RoomArtifactType_AI_AGENT_TRANSCRIPT) {
		t.Errorf("artifact type = %v, want AI_AGENT_TRANSCRIPT", artifact.Type)
	}

	metadata := new(plugnmeet.RoomArtifactMetadata)
	if err = protojson.Unmarshal([]byte(artifact.Metadata), metadata); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if metadata.GetUserInfo().GetUserId() != "learner-1" {
		t.Errorf("metadata user_info = %v, want the learner", metadata.GetUserInfo())
	}
	if !metadata.GetOccurredInBreakoutRoom() || metadata.GetSourceRoomTableId() != child.ID {
		t.Errorf("provenance = %v/%d, want the breakout session %d", metadata.GetOccurredInBreakoutRoom(), metadata.GetSourceRoomTableId(), child.ID)
	}

	content, err := os.ReadFile(filepath.Join(*m.app.ArtifactsSettings.StoragePath, metadata.GetFileInfo().GetFilePath()))
	if err != nil {
		t.Fatalf("read transcript file: %v", err)
	}
	transcript := new(plugnmeet.AIAgentTranscript)
	if err = protojson.Unmarshal(content, transcript); err != nil {
		t.Fatalf("unmarshal transcript: %v", err)
	}
	// user_info is field 3 of the artifact, so it must always be emitted
	if transcript.GetUserInfo().GetUserId() != "learner-1" {
		t.Errorf("transcript user_info = %v, want the learner", transcript.GetUserInfo())
	}
	if transcript.GetSession().GetRoomId() != child.RoomId || len(transcript.GetEntries()) != len(entries) {
		t.Errorf("transcript = %v, want the breakout session and both entries", transcript.GetSession())
	}

	// a session without a recorded line writes no empty file
	if empty, err := m.CreateAIAgentTranscriptArtifact(child.ID, child.RoomId, child.Sid, summary, nil, nil, log); err != nil || empty != nil {
		t.Fatalf("CreateAIAgentTranscriptArtifact() = %v/%v, want nil/nil without entries", empty, err)
	}
}

// TestCreateAIAgentSessionSummaryArtifactLinksTheTranscript locks in that the
// summary artifact points at the transcript of its session.
func TestCreateAIAgentSessionSummaryArtifactLinksTheTranscript(t *testing.T) {
	m, parent, child := newAIAgentArtifactTestModel(t)
	log := logrus.NewEntry(logrus.New())

	transcriptId := "transcript-artifact-1"
	summary := aiAgentTranscriptTestSummary()
	summary.TranscriptArtifactId = &transcriptId

	artifact, err := m.CreateAIAgentSessionSummaryArtifact(child.ID, child.RoomId, child.Sid, summary, nil, 0, 0, "", log)
	if err != nil {
		t.Fatalf("CreateAIAgentSessionSummaryArtifact() error = %v", err)
	}
	if artifact.RoomId != parent.RoomId || artifact.RoomTableID != parent.ID {
		t.Errorf("artifact room = %q/%d, want the parent %q/%d", artifact.RoomId, artifact.RoomTableID, parent.RoomId, parent.ID)
	}

	metadata := new(plugnmeet.RoomArtifactMetadata)
	if err = protojson.Unmarshal([]byte(artifact.Metadata), metadata); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if metadata.GetReferenceArtifactId() != transcriptId {
		t.Errorf("reference_artifact_id = %q, want %q", metadata.GetReferenceArtifactId(), transcriptId)
	}
	if metadata.GetUserInfo().GetUserId() != "learner-1" {
		t.Errorf("metadata user_info = %v, want the learner", metadata.GetUserInfo())
	}
}
