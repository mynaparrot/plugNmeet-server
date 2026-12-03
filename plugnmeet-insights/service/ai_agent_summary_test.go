package insightsservice

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
)

// fakeSummaryProvider answers AIChatTextSummarize from fixed values and records
// the call, so the synthesis path can be tested without a real model.
type fakeSummaryProvider struct {
	text    string
	err     error
	model   string
	history []*plugnmeet.InsightsAITextChatContent
}

func (f *fakeSummaryProvider) AIChatTextSummarize(_ context.Context, summarizeModel string, history []*plugnmeet.InsightsAITextChatContent) (string, uint32, uint32, error) {
	f.model = summarizeModel
	f.history = history
	if f.err != nil {
		return "", 7, 3, f.err
	}
	return f.text, 7, 3, nil
}

func (f *fakeSummaryProvider) CreateTranscription(context.Context, string, string, []byte) (insights.TranscriptionStream, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeSummaryProvider) TranslateText(context.Context, string, string, []string) (*plugnmeet.InsightsTextTranslationResult, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeSummaryProvider) SynthesizeText(context.Context, []byte) (io.ReadCloser, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeSummaryProvider) GetSupportedLanguages(insights.ServiceType) []*plugnmeet.InsightsSupportedLangInfo {
	return nil
}

func (f *fakeSummaryProvider) AITextChatStream(context.Context, string, []*plugnmeet.InsightsAITextChatContent) (<-chan *plugnmeet.InsightsAITextChatStreamResult, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeSummaryProvider) StartBatchSummarizeAudioFile(context.Context, string, string, string) (string, string, error) {
	return "", "", errors.New("not implemented")
}

func (f *fakeSummaryProvider) CheckBatchJobStatus(context.Context, string) (*insights.BatchJobResponse, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeSummaryProvider) DeleteUploadedFile(context.Context, string) error {
	return errors.New("not implemented")
}

func (f *fakeSummaryProvider) CreateRealtimeSession(context.Context, string, *insights.RealtimeSessionOptions) (insights.RealtimeSession, error) {
	return nil, insights.ErrRealtimeNotSupported
}

func TestBuildDeterministicSessionSummary(t *testing.T) {
	telemetry := &insightsstore.AIAgentSessionTelemetry{
		SessionID:              "session-1",
		AgentName:              "Ms. Ava",
		Topic:                  "Grade 4 Fractions",
		AllowedSubtopics:       []string{"equivalent fractions", "adding fractions"},
		StartedAt:              1700000000000,
		EndedAt:                1700000600000,
		EndReason:              "room_ended",
		TurnsCount:             12,
		OffTopicRedirectsCount: 2,
		ToolsUsed: map[string]int{
			"whiteboard_write_content": 2,
			"notepad_write":            1,
		},
	}
	progress := []insightsstore.AIProgressEntry{
		{Concept: "equivalent fractions", Status: "mastered"},
		{Concept: "adding fractions", Status: "needs_review"},
		{Concept: "number line", Status: "practiced"},
	}
	quizzes := &plugnmeet.AIAgentSummaryQuizEvaluation{
		TotalQuizzes:     1,
		TotalResponses:   4,
		CorrectResponses: 3,
		AccuracyPercent:  75,
		Questions: []*plugnmeet.AIAgentSummaryQuizQuestion{
			{PollId: "poll-1", Question: "1/2 = 2/4?", Passed: true},
		},
	}

	summary := BuildDeterministicSessionSummary("room-1", "sid-1", telemetry, progress, quizzes)

	if summary.SummarySource != AIAgentSummarySourceLocalFallback {
		t.Errorf("summary = %+v, want the local fallback source", summary)
	}
	if summary.UserInfo == nil || summary.UserInfo.GetUserId() != "" {
		t.Errorf("user info = %+v, want it present and empty without telemetry", summary.UserInfo)
	}
	if summary.Session.DurationSeconds != 600 || summary.Session.RoomSid != "sid-1" || summary.Session.EndReason != "room_ended" {
		t.Errorf("session = %+v, want 600s of room-1/sid-1", summary.Session)
	}
	if summary.Evaluation.OverallScore != 75 || summary.Evaluation.MasteryLevel != "proficient" {
		t.Errorf("evaluation = %+v, want the 75%% quiz accuracy as proficient", summary.Evaluation)
	}
	if summary.Evaluation.ParticipationLevel != "high" {
		t.Errorf("participation = %q, want high for 12 turns", summary.Evaluation.ParticipationLevel)
	}
	if got := strings.Join(summary.Evaluation.ConceptsMastered, ","); got != "equivalent fractions" {
		t.Errorf("mastered = %q", got)
	}
	if got := strings.Join(summary.Evaluation.ConceptsPracticed, ","); got != "number line" {
		t.Errorf("practiced = %q", got)
	}
	if got := strings.Join(summary.Evaluation.StruggledWith, ","); got != "adding fractions" {
		t.Errorf("struggled = %q", got)
	}
	if got := strings.Join(summary.Continuation.UnfinishedSubtopics, ","); got != "adding fractions" {
		t.Errorf("unfinished = %q, want only the unmastered subtopic", got)
	}
	if !summary.WorkspaceActivity.WhiteboardUsed || !summary.WorkspaceActivity.NotepadUsed {
		t.Errorf("workspace activity = %+v, want both surfaces used", summary.WorkspaceActivity)
	}
	if summary.WorkspaceActivity.ToolsUsed["whiteboard_write_content"] != 2 {
		t.Errorf("tools used = %+v, want the whiteboard counter", summary.WorkspaceActivity.ToolsUsed)
	}
	if !strings.Contains(summary.Continuation.PreviousSessionContextPrompt, "previous session") {
		t.Errorf("prompt = %q, want the handoff sentence", summary.Continuation.PreviousSessionContextPrompt)
	}
	if !strings.Contains(summary.Continuation.PreviousSessionContextPrompt, "adding fractions") {
		t.Errorf("prompt = %q, want the concept to revisit", summary.Continuation.PreviousSessionContextPrompt)
	}
	if !strings.Contains(summary.NarrativeSummary, "Ms. Ava") || !strings.Contains(summary.NarrativeSummary, "75%") {
		t.Errorf("narrative = %q, want the agent name and the quiz accuracy", summary.NarrativeSummary)
	}

	// An empty telemetry must still produce a usable summary.
	empty := BuildDeterministicSessionSummary("room-2", "sid-2", nil, nil, nil)
	if empty == nil || empty.Session.RoomId != "room-2" {
		t.Fatalf("empty summary = %+v", empty)
	}
	if empty.Evaluation.MasteryLevel != "beginner" || empty.QuizEvaluation.Questions == nil {
		t.Errorf("empty summary = %+v, want a beginner level and an empty question list", empty.Evaluation)
	}
}

func TestApplyLLMSummarySynthesis(t *testing.T) {
	base := func() *plugnmeet.AIAgentSessionSummary {
		return BuildDeterministicSessionSummary("room-1", "sid-1",
			&insightsstore.AIAgentSessionTelemetry{Topic: "Fractions", TurnsCount: 4},
			[]insightsstore.AIProgressEntry{{Concept: "halves", Status: "practiced"}},
			nil)
	}
	transcript := &insightsstore.AIAgentSessionTelemetry{Transcript: []insightsstore.AISessionTranscriptTurn{
		{Role: "participant", Text: "what is a half"},
		{Role: "agent", Text: "one of two equal parts"},
	}}

	t.Run("valid JSON is merged", func(t *testing.T) {
		provider := &fakeSummaryProvider{text: "```json\n" + `{"evaluation":{"overall_score":90,"concepts_mastered":["halves"]},"continuation":{"next_session_focus":"quarters"},"narrative_summary":"Strong session."}` + "\n```"}
		summary := base()

		promptTokens, completionTokens, err := ApplyLLMSummarySynthesis(context.Background(), provider, "gpt-4o-mini", summary, transcript)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if promptTokens != 7 || completionTokens != 3 {
			t.Errorf("tokens = %d/%d, want 7/3 from the provider", promptTokens, completionTokens)
		}
		if summary.SummarySource != AIAgentSummarySourceLLM {
			t.Errorf("source = %q, want llm", summary.SummarySource)
		}
		if summary.Evaluation.OverallScore != 90 || summary.Evaluation.MasteryLevel != "advanced" {
			t.Errorf("evaluation = %+v, want the model score", summary.Evaluation)
		}
		if summary.Continuation.NextSessionFocus != "quarters" || summary.NarrativeSummary != "Strong session." {
			t.Errorf("continuation = %+v, narrative = %q", summary.Continuation, summary.NarrativeSummary)
		}
		if provider.model != "gpt-4o-mini" {
			t.Errorf("model = %q, want the configured one", provider.model)
		}
		if len(provider.history) == 0 || !strings.Contains(provider.history[len(provider.history)-1].GetText(), "Deterministic summary") {
			t.Errorf("history = %v, want the deterministic summary in the prompt", provider.history)
		}
	})

	t.Run("provider error keeps the fallback", func(t *testing.T) {
		summary := base()
		_, _, err := ApplyLLMSummarySynthesis(context.Background(), &fakeSummaryProvider{err: errors.New("boom")}, "gpt-4o-mini", summary, transcript)
		if err == nil {
			t.Fatal("expected the provider error")
		}
		if summary.SummarySource != AIAgentSummarySourceLocalFallback {
			t.Errorf("source = %q, want the untouched fallback", summary.SummarySource)
		}
	})

	t.Run("invalid JSON keeps the fallback", func(t *testing.T) {
		summary := base()
		if _, _, err := ApplyLLMSummarySynthesis(context.Background(), &fakeSummaryProvider{text: "not json"}, "gpt-4o-mini", summary, transcript); err == nil {
			t.Fatal("expected an invalid-JSON error")
		}
		if summary.SummarySource != AIAgentSummarySourceLocalFallback {
			t.Errorf("source = %q, want the untouched fallback", summary.SummarySource)
		}
	})

	t.Run("missing provider is an error", func(t *testing.T) {
		if _, _, err := ApplyLLMSummarySynthesis(context.Background(), nil, "gpt-4o-mini", base(), transcript); err == nil {
			t.Fatal("expected an error for a nil provider")
		}
	})

	t.Run("running summary reaches the prompt", func(t *testing.T) {
		provider := &fakeSummaryProvider{text: "{}"}
		telemetry := *transcript
		telemetry.RollingSummary = "Covered halves so far."

		if _, _, err := ApplyLLMSummarySynthesis(context.Background(), provider, "gpt-4o-mini", base(), &telemetry); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		prompt := provider.history[len(provider.history)-1].GetText()
		if !strings.Contains(prompt, "Running session summary:\nCovered halves so far.") {
			t.Errorf("prompt = %q, want the running summary", prompt)
		}
		if !strings.Contains(prompt, "participant: what is a half") {
			t.Errorf("prompt = %q, want the transcript next to it", prompt)
		}
	})
}

func TestResolveAIAgentSummarizeModel(t *testing.T) {
	service := func(provider insights.ProviderType, model string) *insights.ServiceConfig {
		options := map[string]interface{}{}
		if model != "" {
			options["summarize_model"] = model
		}
		return &insights.ServiceConfig{Provider: provider, Options: options}
	}

	if got := ResolveAIAgentSummarizeModel(nil); got != "" {
		t.Errorf("model = %q, want none without a config", got)
	}
	if got := ResolveAIAgentSummarizeModel(&insights.InsightsConfig{}); got != "" {
		t.Errorf("model = %q, want none without the ai_agent service", got)
	}

	// Other text services of the same provider are configured, but none of their
	// models may be borrowed.
	cfg := &insights.InsightsConfig{Services: map[insights.ServiceType]*insights.ServiceConfig{
		insights.ServiceTypeAIAgent:            service(insights.ProviderOpenAI, "gpt-4o"),
		insights.ServiceTypeAITextChat:         service(insights.ProviderOpenAI, "gpt-4o-mini"),
		insights.ServiceTypeMeetingSummarizing: service(insights.ProviderOpenAI, "gpt-4o-audio"),
	}}
	if got := ResolveAIAgentSummarizeModel(cfg); got != "gpt-4o" {
		t.Errorf("model = %q, want the ai_agent summarize_model", got)
	}

	// Without an ai_agent summarize_model there is no synthesis at all.
	cfg.Services[insights.ServiceTypeAIAgent] = service(insights.ProviderOpenAI, "")
	if got := ResolveAIAgentSummarizeModel(cfg); got != "" {
		t.Errorf("model = %q, want no fallback to ai_text_chat or meeting_summarizing", got)
	}

	// The same applies when the ai_agent service is not configured at all.
	delete(cfg.Services, insights.ServiceTypeAIAgent)
	if got := ResolveAIAgentSummarizeModel(cfg); got != "" {
		t.Errorf("model = %q, want none without the ai_agent service", got)
	}
}

// TestMergeAIAgentUserInfo locks in that a later partial lookup never erases a
// known identity.
func TestMergeAIAgentUserInfo(t *testing.T) {
	info := &plugnmeet.RoomArtifactUserInfo{UserId: "learner-1", Name: optionalNonEmptyString("Learner One")}
	MergeAIAgentUserInfo(info, nil)
	MergeAIAgentUserInfo(info, &plugnmeet.RoomArtifactUserInfo{
		UserId:    "other",
		Name:      optionalNonEmptyString("Other"),
		ExUserId:  optionalNonEmptyString("external-1"),
		ExtraData: optionalNonEmptyString(`{"grade":"4"}`),
	})

	if info.GetUserId() != "learner-1" || info.GetName() != "Learner One" {
		t.Fatalf("info = %+v, want the already known identity", info)
	}
	if info.GetExUserId() != "external-1" || info.GetExtraData() != `{"grade":"4"}` {
		t.Fatalf("info = %+v, want the missing fields filled", info)
	}
}

// TestApplyAIAgentSessionLearner locks in that the artifact's session block
// carries the resolved learner.
func TestApplyAIAgentSessionLearner(t *testing.T) {
	summary := BuildDeterministicSessionSummary("room-1", "sid-1", nil, nil, nil)
	ApplyAIAgentSessionLearner(summary, &plugnmeet.RoomArtifactUserInfo{
		UserId:    "learner-1",
		Name:      optionalNonEmptyString("Learner One"),
		ExUserId:  optionalNonEmptyString("external-1"),
		ExtraData: optionalNonEmptyString(`{"grade":"4"}`),
	})

	if summary.GetUserInfo().GetUserId() != "learner-1" || summary.GetUserInfo().GetName() != "Learner One" {
		t.Fatalf("user info = %+v, want the learner identity", summary.GetUserInfo())
	}
	if summary.GetUserInfo().GetExUserId() != "external-1" {
		t.Fatalf("user info = %+v, want the external id", summary.GetUserInfo())
	}
	if summary.GetUserInfo().GetExtraData() != `{"grade":"4"}` {
		t.Fatalf("user info = %+v, want the extra data", summary.GetUserInfo())
	}

	// A missing learner still leaves an empty, non-nil user_info behind.
	untouched := BuildDeterministicSessionSummary("room-2", "sid-2", nil, nil, nil)
	ApplyAIAgentSessionLearner(untouched, &plugnmeet.RoomArtifactUserInfo{})
	if untouched.GetUserInfo() == nil || untouched.GetUserInfo().GetUserId() != "" {
		t.Fatalf("user info = %+v, want an empty but present identity", untouched.GetUserInfo())
	}
}

// TestMarshalAIAgentSessionSummary locks in the artifact JSON: proto names,
// zero values, empty lists and empty maps are emitted, while unset optional
// fields stay omitted.
func TestMarshalAIAgentSessionSummary(t *testing.T) {
	summary := BuildDeterministicSessionSummary("room-1", "sid-1",
		&insightsstore.AIAgentSessionTelemetry{
			SessionID:        "session-1",
			UserID:           "learner-1",
			Topic:            "Fractions",
			AllowedSubtopics: []string{"halves"},
			StartedAt:        1700000000000,
			EndedAt:          1700000600000,
			ToolsUsed:        map[string]int{"whiteboard_write_content": 2},
		},
		[]insightsstore.AIProgressEntry{{Concept: "halves", Status: "mastered"}},
		nil,
	)
	ApplyAIAgentSessionLearner(summary, &plugnmeet.RoomArtifactUserInfo{
		UserId: "learner-1",
		Name:   optionalNonEmptyString("Learner One"),
	})

	content, err := MarshalAIAgentSessionSummary(summary)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(content)
	for _, want := range []string{
		`"summary_source"`,
		`"generated_at"`,
		`"user_info"`,
		`"user_id"`,
		`"name"`,
		`"session"`,
		`"room_id"`,
		`"allowed_subtopics"`,
		`"tools_used"`,
		`"whiteboard_used"`,
		`"notepad_used"`,
		`"concepts_practiced"`,
		`"questions"`,
		`"unfinished_subtopics"`,
		`"narrative_summary"`,
		`"usage":`,
		`"local_fallback"`,
		`"learner-1"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("summary JSON does not contain %s:\n%s", want, raw)
		}
	}
	// The learner sits at the top level, right before the session it describes.
	if info, session := strings.Index(raw, `"user_info"`), strings.Index(raw, `"session"`); info < 0 || session < 0 || info > session {
		t.Errorf("user_info must come before session:\n%s", raw)
	}
	// The structure is the protobuf, so no schema version and no optional
	// duplicates of the identity are serialized.
	for _, unwanted := range []string{`"schema_version"`, `"user_name"`, `"ex_user_id"`, `"notes"`, `"null"`} {
		if strings.Contains(raw, unwanted) {
			t.Errorf("summary JSON must not contain %s:\n%s", unwanted, raw)
		}
	}

	// The artifact must round trip into the protocol type.
	decoded := new(plugnmeet.AIAgentSessionSummary)
	if err = protojson.Unmarshal(content, decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if decoded.GetUserInfo().GetUserId() != "learner-1" || decoded.GetUserInfo().GetName() != "Learner One" {
		t.Fatalf("decoded summary = %+v, want the learner identity at the top level", decoded)
	}
	if decoded.GetWorkspaceActivity().GetToolsUsed()["whiteboard_write_content"] != 2 {
		t.Fatalf("decoded tools used = %+v, want the whiteboard counter", decoded.GetWorkspaceActivity().GetToolsUsed())
	}
	if decoded.GetWorkspaceActivity().GetNotepadUsed() {
		t.Error("notepad must stay unused when the agent never used it")
	}
	if len(decoded.GetEvaluation().GetConceptsPracticed()) != 0 || len(decoded.GetQuizEvaluation().GetQuestions()) != 0 {
		t.Errorf("decoded summary = %+v, want the empty lists kept", decoded)
	}

	// A session without a learner keeps an empty user_info instead of dropping it.
	anonymous, err := MarshalAIAgentSessionSummary(BuildDeterministicSessionSummary("room-2", "sid-2", nil, nil, nil))
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if anon := string(anonymous); !strings.Contains(anon, `"user_info"`) ||
		strings.Index(anon, `"user_info"`) > strings.Index(anon, `"session"`) {
		t.Errorf("anonymous summary must keep an empty user_info before the session:\n%s", anon)
	}
	for _, unwanted := range []string{`"schema_version"`, `"user_name"`, `"ex_user_id"`} {
		if strings.Contains(string(anonymous), unwanted) {
			t.Errorf("anonymous summary must not contain %s:\n%s", unwanted, anonymous)
		}
	}
	if !strings.Contains(string(anonymous), `"tools_used"`) || !strings.Contains(string(anonymous), `{}`) {
		t.Errorf("anonymous summary must keep the empty tool map:\n%s", anonymous)
	}
}

// speechEvalTelemetry is a short language session the examiner judged three times.
func speechEvalTelemetry() *insightsstore.AIAgentSessionTelemetry {
	return &insightsstore.AIAgentSessionTelemetry{
		SessionID:  "session-1",
		UserID:     "learner-1",
		AgentName:  "Ms. Ava",
		Topic:      "Spanish pronunciation",
		StartedAt:  1700000000000,
		EndedAt:    1700000600000,
		TurnsCount: 6,
		SpeechEvaluations: []insightsstore.AISpeechEvaluationRecord{
			{
				UserID:             "u1",
				Language:           "es",
				Verdict:            "needs_practice",
				PronunciationScore: 40,
				PronunciationIssues: []insightsstore.AIPronunciationIssue{
					{Segment: "rr", Expected: "perro", Heard: "pero", Tip: "trill the r"},
					{Segment: "vowels", Expected: "perro"},
				},
				GrammarIssues: []string{"missing article"},
			},
			{
				UserID:             "u1",
				Language:           "es",
				Verdict:            "acceptable",
				PronunciationScore: 70,
				ExpectedText:       "perro",
				PronunciationIssues: []insightsstore.AIPronunciationIssue{
					{Segment: "RR", Expected: "perro", Heard: "pero"},
				},
			},
			{
				UserID:             "u2",
				Language:           "en-US",
				Verdict:            "native_like",
				PronunciationScore: 95,
			},
		},
	}
}

func TestBuildDeterministicSessionSummarySpeechEvaluation(t *testing.T) {
	summary := BuildDeterministicSessionSummary("room-1", "sid-1", speechEvalTelemetry(), nil, nil)

	speech := summary.GetSpeechEvaluation()
	if speech == nil {
		t.Fatal("speech evaluation is missing")
	}
	if speech.GetTotalEvaluations() != 3 || len(speech.GetAttempts()) != 3 {
		t.Errorf("evaluations = %d, attempts = %d, want 3", speech.GetTotalEvaluations(), len(speech.GetAttempts()))
	}
	if speech.GetAveragePronunciationScore() != 68 || speech.GetOverallVerdict() != "acceptable" {
		t.Errorf("average = %d (%s), want the rounded 68 as acceptable", speech.GetAveragePronunciationScore(), speech.GetOverallVerdict())
	}
	if got := strings.Join(speech.GetLanguages(), ","); got != "en-US,es" {
		t.Errorf("languages = %q, want the deduplicated sorted tags", got)
	}
	for verdict, want := range map[string]int32{"native_like": 1, "acceptable": 1, "needs_practice": 1} {
		if got := speech.GetVerdictCounts()[verdict]; got != want {
			t.Errorf("verdict %q = %d, want %d", verdict, got, want)
		}
	}

	// The same issue reported twice is one recurring issue, most frequent first.
	issues := speech.GetRecurringIssues()
	if len(issues) != 2 {
		t.Fatalf("recurring issues = %d, want 2: %+v", len(issues), issues)
	}
	if issues[0].GetSegment() != "rr" || issues[0].GetOccurrences() != 2 {
		t.Errorf("first issue = %+v, want the twice-reported rr", issues[0])
	}

	// The per-participant rollup of a class keeps every speaker apart.
	participants := speech.GetParticipants()
	if len(participants) != 2 {
		t.Fatalf("participants = %d, want 2", len(participants))
	}
	if participants[0].GetUserId() != "u1" || participants[0].GetEvaluationsCount() != 2 ||
		participants[0].GetAveragePronunciationScore() != 55 || participants[0].GetOverallVerdict() != "needs_practice" {
		t.Errorf("participant = %+v, want u1 averaged at 55", participants[0])
	}

	// A session without quizzes or progress entries is scored by the examiner.
	if summary.Evaluation.GetOverallScore() != 68 || summary.Evaluation.GetMasteryLevel() != "developing" {
		t.Errorf("evaluation = %+v, want the 68 average pronunciation score as developing", summary.Evaluation)
	}

	// A repeatedly mispronounced segment is a real weakness of the session.
	if got := strings.Join(summary.Evaluation.GetStruggledWith(), ","); !strings.Contains(got, "Pronunciation: rr") {
		t.Errorf("struggled with = %q, want the recurring segment", got)
	}
	if notes := summary.Evaluation.GetRubricNotes(); !strings.Contains(notes, "3 speech evaluations averaged 68/100 (acceptable).") {
		t.Errorf("rubric notes = %q, want the speech evaluation summary", notes)
	}
}

func TestMarshalAIAgentSessionSummarySpeechEvaluation(t *testing.T) {
	content, err := MarshalAIAgentSessionSummary(BuildDeterministicSessionSummary("room-1", "sid-1", speechEvalTelemetry(), nil, nil))
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(content)
	for _, want := range []string{
		`"speech_evaluation"`,
		`"total_evaluations"`,
		`"average_pronunciation_score"`,
		`"overall_verdict"`,
		`"verdict_counts"`,
		`"recurring_issues"`,
		`"participants"`,
		`"attempts"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("summary JSON does not contain %s:\n%s", want, raw)
		}
	}
	// The artifact round trips, so a client reads the same scorecard back.
	decoded := new(plugnmeet.AIAgentSessionSummary)
	if err := protojson.Unmarshal(content, decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if got := decoded.GetSpeechEvaluation(); got.GetTotalEvaluations() != 3 || got.GetOverallVerdict() != "acceptable" {
		t.Errorf("decoded speech evaluation = %+v, want 3 evaluations as acceptable", got)
	}

	// A non-language session must not carry an empty scorecard at all.
	plain, err := MarshalAIAgentSessionSummary(BuildDeterministicSessionSummary("room-2", "sid-2",
		&insightsstore.AIAgentSessionTelemetry{Topic: "Fractions", TurnsCount: 3}, nil, nil))
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if strings.Contains(string(plain), "speech_evaluation") {
		t.Errorf("a session without verdicts must omit speech_evaluation:\n%s", plain)
	}
}

func TestMergeAIAgentSummaryOverlayKeepsTheSpeechEvaluation(t *testing.T) {
	summary := BuildDeterministicSessionSummary("room-1", "sid-1", speechEvalTelemetry(), nil, nil)
	MergeAIAgentSummaryOverlay(summary, &plugnmeet.AIAgentSessionSummary{
		Evaluation:       &plugnmeet.AIAgentSummaryEvaluation{RubricNotes: "the model's notes"},
		NarrativeSummary: "the model's story",
	})

	speech := summary.GetSpeechEvaluation()
	if speech == nil || speech.GetTotalEvaluations() != 3 {
		t.Fatalf("speech evaluation = %+v, want the deterministic scorecard intact", speech)
	}
	if summary.Evaluation.GetRubricNotes() != "the model's notes" || summary.NarrativeSummary != "the model's story" {
		t.Errorf("summary = %+v, want the overlay applied around the scorecard", summary)
	}
}
