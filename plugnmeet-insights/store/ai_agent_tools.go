package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// AiAgentKnowledgeCacheKey is the key of one fetched knowledge document. The
// hash keeps the URL out of the key while staying stable per page.
func AiAgentKnowledgeCacheKey(roomId, rawURL string) string {
	return knowledgeCacheKey(roomId, "kb", rawURL)
}

// AiAgentKnowledgeMetadataCacheKey is the key of the small navigation guide of
// one knowledge document, so reading it never unmarshals the full text.
func AiAgentKnowledgeMetadataCacheKey(roomId, rawURL string) string {
	return knowledgeCacheKey(roomId, "kbmeta", rawURL)
}

// AiAgentKnowledgeJobKey locks the room's knowledge job. A child session room
// points it at its parent.
func AiAgentKnowledgeJobKey(roomId string) string {
	return fmt.Sprintf("%s:%s:kbjob", AiAgentRedisKey, roomId)
}

// aiKnowledgeJobReleaseScript drops the lock only while the caller still owns it.
var aiKnowledgeJobReleaseScript = redis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`)

func knowledgeCacheKey(roomId, kind, rawURL string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return fmt.Sprintf("%s:%s:%s:%s", AiAgentRedisKey, roomId, kind, hex.EncodeToString(sum[:]))
}

func aiAgentQuizKey(roomId, pollId string) string {
	return fmt.Sprintf("%s:%s:quiz:%s", AiAgentRedisKey, roomId, pollId)
}

func aiAgentProgressKey(roomId string) string {
	return fmt.Sprintf("%s:%s:progress", AiAgentRedisKey, roomId)
}

func aiAgentTelemetryKey(roomId string) string {
	return fmt.Sprintf("%s:%s:telemetry", AiAgentRedisKey, roomId)
}

// AIQuizMetadata is the answer key of a quiz poll.
type AIQuizMetadata struct {
	CorrectOptionIndex int    `json:"correct_option_index"`
	Explanation        string `json:"explanation,omitempty"`
}

// AIProgressEntry is one concept the participant worked on.
type AIProgressEntry struct {
	Concept string `json:"concept"`
	Status  string `json:"status"`
	Notes   string `json:"notes,omitempty"`
}

// AISessionTranscriptTurn is one spoken turn kept for the session summary.
type AISessionTranscriptTurn struct {
	Role string `json:"role"` // "participant" or "agent"
	Text string `json:"text"`
}

// AIPronunciationIssue is one sound the examiner reported as wrong.
type AIPronunciationIssue struct {
	Segment  string `json:"segment,omitempty"`
	Heard    string `json:"heard,omitempty"`
	Expected string `json:"expected,omitempty"`
	Tip      string `json:"tip,omitempty"`
}

// AISpeechEvaluationRecord is one spoken utterance the examiner judged, kept so
// the room summary can score the pronunciation instead of guessing it.
type AISpeechEvaluationRecord struct {
	UserID              string                 `json:"user_id,omitempty"`
	UserName            string                 `json:"user_name,omitempty"`
	Language            string                 `json:"language,omitempty"`
	ExpectedText        string                 `json:"expected_text,omitempty"`
	PhoneticHeard       string                 `json:"phonetic_heard,omitempty"`
	IntendedText        string                 `json:"intended_text,omitempty"`
	PronunciationScore  int32                  `json:"pronunciation_score"`
	Verdict             string                 `json:"verdict,omitempty"`
	PronunciationIssues []AIPronunciationIssue `json:"pronunciation_issues,omitempty"`
	GrammarIssues       []string               `json:"grammar_issues,omitempty"`
}

// AIAgentSessionTelemetry is the session's counters and transcript, flushed
// while the agent runs so an abrupt crash still leaves usable metadata.
type AIAgentSessionTelemetry struct {
	SessionID string `json:"session_id"`
	// Learner identity of the 1-on-1 session, so the summary artifact can still
	// name the participant after they left the room.
	UserID                 string   `json:"user_id,omitempty"`
	UserName               string   `json:"user_name,omitempty"`
	ExUserID               string   `json:"ex_user_id,omitempty"`
	ExtraData              string   `json:"extra_data,omitempty"`
	AgentName              string   `json:"agent_name"`
	Topic                  string   `json:"topic"`
	AllowedSubtopics       []string `json:"allowed_subtopics,omitempty"`
	StartedAt              int64    `json:"started_at"`
	EndedAt                int64    `json:"ended_at"`
	EndReason              string   `json:"end_reason,omitempty"`
	TurnsCount             int      `json:"turns_count"`
	OffTopicRedirectsCount int      `json:"off_topic_redirects_count"`
	InputTokens            uint64   `json:"input_tokens"`
	OutputTokens           uint64   `json:"output_tokens"`
	CachedInputTokens      uint64   `json:"cached_input_tokens,omitempty"`
	// Modality split of the session tokens; image_input_tokens also counts video
	// input, and text_output_tokens includes the thinking tokens.
	TextInputTokens        uint64 `json:"text_input_tokens,omitempty"`
	AudioInputTokens       uint64 `json:"audio_input_tokens,omitempty"`
	ImageInputTokens       uint64 `json:"image_input_tokens,omitempty"`
	CachedTextInputTokens  uint64 `json:"cached_text_input_tokens,omitempty"`
	CachedAudioInputTokens uint64 `json:"cached_audio_input_tokens,omitempty"`
	CachedImageInputTokens uint64 `json:"cached_image_input_tokens,omitempty"`
	TextOutputTokens       uint64 `json:"text_output_tokens,omitempty"`
	AudioOutputTokens      uint64 `json:"audio_output_tokens,omitempty"`
	ThinkingOutputTokens   uint64 `json:"thinking_output_tokens,omitempty"`
	// Cache write split of the input tokens, billed apart from cached input.
	CacheWriteInputTokens      uint64 `json:"cache_write_input_tokens,omitempty"`
	CacheWriteTextInputTokens  uint64 `json:"cache_write_text_input_tokens,omitempty"`
	CacheWriteAudioInputTokens uint64 `json:"cache_write_audio_input_tokens,omitempty"`
	CacheWriteImageInputTokens uint64 `json:"cache_write_image_input_tokens,omitempty"`
	// Tokens spent by the delegated text model of a live session, priced apart,
	// with the same modality and cache split as the session tokens above.
	DelegationInputTokens                uint64 `json:"delegation_input_tokens,omitempty"`
	DelegationOutputTokens               uint64 `json:"delegation_output_tokens,omitempty"`
	DelegationCachedInputTokens          uint64 `json:"delegation_cached_input_tokens,omitempty"`
	DelegationCacheWriteInputTokens      uint64 `json:"delegation_cache_write_input_tokens,omitempty"`
	DelegationTextInputTokens            uint64 `json:"delegation_text_input_tokens,omitempty"`
	DelegationAudioInputTokens           uint64 `json:"delegation_audio_input_tokens,omitempty"`
	DelegationImageInputTokens           uint64 `json:"delegation_image_input_tokens,omitempty"`
	DelegationCachedTextInputTokens      uint64 `json:"delegation_cached_text_input_tokens,omitempty"`
	DelegationCachedAudioInputTokens     uint64 `json:"delegation_cached_audio_input_tokens,omitempty"`
	DelegationCachedImageInputTokens     uint64 `json:"delegation_cached_image_input_tokens,omitempty"`
	DelegationCacheWriteTextInputTokens  uint64 `json:"delegation_cache_write_text_input_tokens,omitempty"`
	DelegationCacheWriteAudioInputTokens uint64 `json:"delegation_cache_write_audio_input_tokens,omitempty"`
	DelegationCacheWriteImageInputTokens uint64 `json:"delegation_cache_write_image_input_tokens,omitempty"`
	DelegationTextOutputTokens           uint64 `json:"delegation_text_output_tokens,omitempty"`
	DelegationAudioOutputTokens          uint64 `json:"delegation_audio_output_tokens,omitempty"`
	DelegationThinkingOutputTokens       uint64 `json:"delegation_thinking_output_tokens,omitempty"`

	AudioMillis uint64                    `json:"audio_millis"`
	ToolsUsed   map[string]int            `json:"tools_used,omitempty"`
	Transcript  []AISessionTranscriptTurn `json:"transcript,omitempty"`
	// RollingSummary is the running summary of the conversation, regenerated in
	// the background every context_window transcript turns.
	RollingSummary string `json:"rolling_summary,omitempty"`
	// SummarizedTurns is how many transcript turns had been recorded when
	// RollingSummary was last generated.
	SummarizedTurns int `json:"summarized_turns,omitempty"`
	// TotalTranscriptTurns counts every turn ever appended, so the unsummarized
	// tail stays known after the transcript ring buffer dropped the oldest ones.
	TotalTranscriptTurns int `json:"total_transcript_turns,omitempty"`
	// Cumulative tokens the rolling summaries spent during the session.
	SummaryInputTokens  uint64 `json:"summary_input_tokens,omitempty"`
	SummaryOutputTokens uint64 `json:"summary_output_tokens,omitempty"`

	// Tokens the speech evaluations spent, split by the modality the examiner
	// bills apart; they are priced at the speech_eval_model rate.
	SpeechEvalInputTokens            uint64 `json:"speech_eval_input_tokens,omitempty"`
	SpeechEvalOutputTokens           uint64 `json:"speech_eval_output_tokens,omitempty"`
	SpeechEvalAudioInputTokens       uint64 `json:"speech_eval_audio_input_tokens,omitempty"`
	SpeechEvalCachedInputTokens      uint64 `json:"speech_eval_cached_input_tokens,omitempty"`
	SpeechEvalCachedAudioInputTokens uint64 `json:"speech_eval_cached_audio_input_tokens,omitempty"`
	SpeechEvalCacheWriteInputTokens  uint64 `json:"speech_eval_cache_write_input_tokens,omitempty"`
	SpeechEvalThinkingOutputTokens   uint64 `json:"speech_eval_thinking_output_tokens,omitempty"`
	// SpeechEvalAudioMillis is the duration a duration-priced examiner billed.
	SpeechEvalAudioMillis uint64 `json:"speech_eval_audio_millis,omitempty"`

	// Tokens the image reading spent, priced at the vision_model rate.
	VisionInputTokens  uint64 `json:"vision_input_tokens,omitempty"`
	VisionOutputTokens uint64 `json:"vision_output_tokens,omitempty"`

	// SpeechEvaluations are the bounded verdicts of the session, the input of
	// the pronunciation scorecard of the summary.
	SpeechEvaluations []AISpeechEvaluationRecord `json:"speech_evaluations,omitempty"`

	// CustomProvider is the name of the host's own provider (BYOK) the session
	// ran on, so the platform never bills its tokens. It is empty when the
	// session used the server's platform provider.
	CustomProvider string `json:"custom_provider,omitempty"`

	// The realtime avatar of the session, billed per minute of generated video.
	// An avatar the room brought its own key for is recorded but never priced.
	AvatarMillis         uint64 `json:"avatar_millis,omitempty"`
	AvatarProvider       string `json:"avatar_provider,omitempty"`
	CustomAvatarProvider string `json:"custom_avatar_provider,omitempty"`

	// Live cost estimate of the session so far, refreshed with every flush.
	EstimatedTokenCost  float64 `json:"estimated_token_cost,omitempty"`
	EstimatedAvatarCost float64 `json:"estimated_avatar_cost,omitempty"`
	EstimatedTotalCost  float64 `json:"estimated_total_cost,omitempty"`
}

// GetAIKnowledgeDocument returns the cached document of rawURL, if any.
func (s *Store) GetAIKnowledgeDocument(ctx context.Context, roomId, rawURL string) (string, bool, error) {
	value, err := s.rc.Get(ctx, AiAgentKnowledgeCacheKey(roomId, rawURL)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", false, nil
		}
		return "", false, err
	}
	return value, true, nil
}

// SetAIKnowledgeDocument caches one knowledge document.
func (s *Store) SetAIKnowledgeDocument(ctx context.Context, roomId, rawURL, value string, ttl time.Duration) error {
	return s.rc.Set(ctx, AiAgentKnowledgeCacheKey(roomId, rawURL), value, s.resolveTTL(ttl)).Err()
}

// GetAIKnowledgeMetadata returns the cached navigation guide of rawURL, if any.
func (s *Store) GetAIKnowledgeMetadata(ctx context.Context, roomId, rawURL string) (string, bool, error) {
	value, err := s.rc.Get(ctx, AiAgentKnowledgeMetadataCacheKey(roomId, rawURL)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", false, nil
		}
		return "", false, err
	}
	return value, true, nil
}

// SetAIKnowledgeMetadata caches the navigation guide of one knowledge document with the same TTL as its text.
func (s *Store) SetAIKnowledgeMetadata(ctx context.Context, roomId, rawURL, value string, ttl time.Duration) error {
	return s.rc.Set(ctx, AiAgentKnowledgeMetadataCacheKey(roomId, rawURL), value, s.resolveTTL(ttl)).Err()
}

// AcquireAIKnowledgeJobLock claims the room's knowledge job lock for ownerToken.
func (s *Store) AcquireAIKnowledgeJobLock(ctx context.Context, roomId, ownerToken string, ttl time.Duration) (bool, error) {
	return s.rc.SetNX(ctx, AiAgentKnowledgeJobKey(roomId), ownerToken, s.resolveTTL(ttl)).Result()
}

// ReleaseAIKnowledgeJobLock drops the lock only when ownerToken still holds it.
func (s *Store) ReleaseAIKnowledgeJobLock(ctx context.Context, roomId, ownerToken string) error {
	err := aiKnowledgeJobReleaseScript.Run(ctx, s.rc, []string{AiAgentKnowledgeJobKey(roomId)}, ownerToken).Err()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	return err
}

// IsAIKnowledgeJobRunning reports whether a knowledge job holds the room's lock.
func (s *Store) IsAIKnowledgeJobRunning(ctx context.Context, roomId string) (bool, error) {
	count, err := s.rc.Exists(ctx, AiAgentKnowledgeJobKey(roomId)).Result()
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// SaveAIQuizMetadata stores the answer key of a quiz next to its poll. It
// outlives the poll only by the service's default TTL.
func (s *Store) SaveAIQuizMetadata(ctx context.Context, roomId, pollId string, correctOptionIndex int, explanation string) error {
	encoded, err := json.Marshal(AIQuizMetadata{CorrectOptionIndex: correctOptionIndex, Explanation: explanation})
	if err != nil {
		return err
	}
	return s.rc.Set(ctx, aiAgentQuizKey(roomId, pollId), encoded, s.defaultTTL).Err()
}

// GetAIQuizMetadata returns the stored answer key; found is false when the poll
// is not a quiz.
func (s *Store) GetAIQuizMetadata(ctx context.Context, roomId, pollId string) (int, string, bool, error) {
	encoded, err := s.rc.Get(ctx, aiAgentQuizKey(roomId, pollId)).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	meta := AIQuizMetadata{}
	if err := json.Unmarshal(encoded, &meta); err != nil {
		return 0, "", false, err
	}
	return meta.CorrectOptionIndex, meta.Explanation, true, nil
}

// RecordAILearningProgress upserts one concept of the room's progress hash.
func (s *Store) RecordAILearningProgress(ctx context.Context, roomId string, entry AIProgressEntry) error {
	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	key := aiAgentProgressKey(roomId)
	pipe := s.rc.TxPipeline()
	pipe.HSet(ctx, key, entry.Concept, encoded)
	pipe.Expire(ctx, key, s.defaultTTL)
	_, err = pipe.Exec(ctx)
	return err
}

// GetAILearningProgress returns the room's progress entries keyed by concept.
func (s *Store) GetAILearningProgress(ctx context.Context, roomId string) (map[string]AIProgressEntry, error) {
	raw, err := s.rc.HGetAll(ctx, aiAgentProgressKey(roomId)).Result()
	if err != nil {
		return nil, err
	}
	entries := make(map[string]AIProgressEntry, len(raw))
	for concept, encoded := range raw {
		entry := AIProgressEntry{}
		if json.Unmarshal([]byte(encoded), &entry) != nil {
			continue
		}
		entries[concept] = entry
	}
	return entries, nil
}

// SaveAIAgentSessionTelemetry stores the room's session telemetry and mirrors the
// session's live cost into the room's live cost hash while it is running.
func (s *Store) SaveAIAgentSessionTelemetry(ctx context.Context, roomId string, t AIAgentSessionTelemetry) error {
	encoded, err := json.Marshal(t)
	if err != nil {
		return err
	}

	pipe := s.rc.TxPipeline()
	pipe.Set(ctx, aiAgentTelemetryKey(roomId), encoded, s.defaultTTL)

	if t.EstimatedTokenCost > 0 || t.EstimatedAvatarCost > 0 || t.EndedAt == 0 {
		costKey := liveCostKey(roomId)
		pipe.HSet(ctx, costKey, LiveCostFieldAIAgent, formatLiveCost(t.EstimatedTokenCost))
		pipe.HSet(ctx, costKey, LiveCostFieldAIAgentAvatar, formatLiveCost(t.EstimatedAvatarCost))
		pipe.Expire(ctx, costKey, s.defaultTTL)
		pipe.SAdd(ctx, InsightsActiveRoomsKey, roomId)
		pipe.Expire(ctx, InsightsActiveRoomsKey, s.defaultTTL)
	}

	_, err = pipe.Exec(ctx)
	return err
}

// GetAIAgentSessionTelemetry returns the room's telemetry; a room without a
// session reports nil, nil.
func (s *Store) GetAIAgentSessionTelemetry(ctx context.Context, roomId string) (*AIAgentSessionTelemetry, error) {
	encoded, err := s.rc.Get(ctx, aiAgentTelemetryKey(roomId)).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	telemetry := &AIAgentSessionTelemetry{}
	if err := json.Unmarshal(encoded, telemetry); err != nil {
		return nil, err
	}
	return telemetry, nil
}

// DeleteAIAgentSessionData drops what one session left behind; the summary that
// follows reads it before calling this.
func (s *Store) DeleteAIAgentSessionData(ctx context.Context, roomId string) {
	if err := s.rc.Del(ctx, aiAgentTelemetryKey(roomId), aiAgentProgressKey(roomId)).Err(); err != nil {
		s.logger.WithError(err).Debug("failed to delete the ai agent session data")
	}
}
