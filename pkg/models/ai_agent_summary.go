package models

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
)

// FinalizeSession stops the room's agent, writes the session summary artifact and drops the Redis state
// the summary was built from. A room without any agent activity returns nil.
func (m *AIAgentModel) FinalizeSession(ctx context.Context, roomTableId uint64, roomId, roomSid string) *plugnmeet.AIAgentSessionSummary {
	log := m.logger.WithFields(logrus.Fields{"roomId": roomId, "roomSid": roomSid, "method": "FinalizeSession"})

	// The agent flushes its telemetry to Redis while stopping.
	m.StopForRoomEnd(ctx, roomId)

	cleanupCtx, cancel := context.WithTimeout(ctx, aiAgentCleanupTimeout)
	defer cancel()

	// Only one node finalizes a room session: a duplicate run would summarize the same telemetry,
	// bill the provider twice and write a second set of artifacts.
	finalizeLock := m.redisService.NewLock(fmt.Sprintf(redisservice.AIAgentFinalizeLockKey, roomId), aiAgentFinalizeLockTTL)
	acquired, err := finalizeLock.TryLock(cleanupCtx)
	if err != nil {
		// Fail closed: without the lock a second run could charge the provider twice.
		log.WithError(err).Error("could not acquire the ai agent finalize lock")
		return nil
	}
	if !acquired {
		log.Info("another node is finalizing the ai agent session")
		return nil
	}
	// The release must not be skipped by an already cancelled caller context,
	// which would keep the room locked until the TTL expires.
	defer func() {
		unlockCtx, unlockCancel := context.WithTimeout(context.WithoutCancel(ctx), aiAgentFinalizeUnlockTimeout)
		defer unlockCancel()
		if err := finalizeLock.Unlock(unlockCtx); err != nil {
			log.WithError(err).Error("could not release the ai agent finalize lock")
		}
	}()

	telemetry, err := m.redisService.GetAIAgentSessionTelemetry(cleanupCtx, roomId)
	if err != nil {
		log.WithError(err).Debug("could not read the ai agent session telemetry")
	}
	progressMap, err := m.redisService.GetAILearningProgress(cleanupCtx, roomId)
	if err != nil {
		log.WithError(err).Debug("could not read the ai learning progress")
	}
	if telemetry == nil && len(progressMap) == 0 {
		m.cleanupRoomState(cleanupCtx, roomId)
		return nil
	}

	// A lobby room where only the knowledge prefetch ran has no learner session,
	// so it must not receive an empty session summary: its tokens become a usage artifact of their own.
	hasSession := telemetry != nil && (telemetry.SessionID != "" || telemetry.StartedAt > 0 || telemetry.TurnsCount > 0 ||
		telemetry.InputTokens > 0 || telemetry.OutputTokens > 0 || telemetry.AudioMillis > 0 || len(progressMap) > 0)
	if !hasSession {
		// The knowledge prefetch and the pre-session image reading both spend
		// tokens before the learner arrives, so either one alone is billed.
		if roomTableId > 0 && telemetry != nil &&
			(telemetry.SummaryInputTokens > 0 || telemetry.SummaryOutputTokens > 0 ||
				telemetry.VisionInputTokens > 0 || telemetry.VisionOutputTokens > 0) {
			if err := m.artifactModel.CreateAIAgentTokenUsageArtifact(roomTableId, roomId, roomSid, telemetry, m.logger); err != nil {
				log.WithError(err).Error("failed to create the ai agent token usage artifact")
			}
		}
		m.redisService.DeleteAIAgentSessionData(cleanupCtx, roomId)
		m.cleanupRoomState(cleanupCtx, roomId)
		return nil
	}

	quizzes := collectQuizEvaluation(cleanupCtx, m.redisService, roomId)
	summary := insightsservice.BuildDeterministicSessionSummary(roomId, roomSid, telemetry, insightsservice.SortedProgressEntries(progressMap), quizzes)

	// The learner identity is resolved once, so the artifact, the file metadata
	// and the usage artifact all carry the same participant.
	learner := m.aiAgentSessionLearner(cleanupCtx, roomId, telemetry)
	insightsservice.ApplyAIAgentSessionLearner(summary, learner)
	// The names are resolved before the synthesis, so the model summarizes a
	// class or a breakout room by who actually spoke, not by user id.
	m.resolveSpeechEvaluationNames(roomId, summary)

	transcriptEntries, terr := m.redisService.GetAIAgentTranscriptEntries(cleanupCtx, roomId)
	if terr != nil {
		log.WithError(terr).Debug("could not read the ai agent transcript")
	}

	// The transcript is persisted first, so the record of the session survives a
	// failed or timed out model call, and the summary can link to it.
	if roomTableId > 0 {
		if transcriptArtifact, err := m.artifactModel.CreateAIAgentTranscriptArtifact(roomTableId, roomId, roomSid, summary, telemetry, transcriptEntries, m.logger); err != nil {
			log.WithError(err).Error("failed to create the ai agent transcript artifact")
		} else if transcriptArtifact != nil {
			summary.TranscriptArtifactId = &transcriptArtifact.ArtifactId
		}
	}

	var promptTokens, completionTokens uint32
	summarizeModel := m.synthesizeSessionSummary(cleanupCtx, roomId, summary, telemetry, transcriptEntries, &promptTokens, &completionTokens, log)

	if roomTableId > 0 {
		if _, err := m.artifactModel.CreateAIAgentSessionSummaryArtifact(roomTableId, roomId, roomSid, summary, telemetry, promptTokens, completionTokens, summarizeModel, m.logger); err != nil {
			log.WithError(err).Error("failed to create the ai agent session summary artifact")
		}
	}

	m.redisService.DeleteAIAgentSessionData(cleanupCtx, roomId)
	m.cleanupRoomState(cleanupCtx, roomId)
	return summary
}

// resolveSpeechEvaluationNames fills the participant names of the speech
// scorecard, so both the summary artifact and the model that synthesizes it see
// the real student names.
func (m *AIAgentModel) resolveSpeechEvaluationNames(roomId string, summary *plugnmeet.AIAgentSessionSummary) {
	speech := summary.GetSpeechEvaluation()
	if speech == nil {
		return
	}

	// A student with several attempts is resolved once, not once per attempt and
	// participant entry.
	names := make(map[string]*string, len(speech.GetParticipants())+len(speech.GetAttempts()))
	nameFor := func(userId string) *string {
		if userId == "" {
			return nil
		}
		if name, ok := names[userId]; ok {
			return name
		}
		var name *string
		if learner := summary.GetUserInfo(); learner.GetUserId() == userId && learner.GetName() != "" {
			name = optionalString(learner.GetName())
		} else {
			name = optionalString(m.aiAgentParticipantInfo(roomId, userId).GetName())
		}
		names[userId] = name
		return name
	}
	for _, participant := range speech.GetParticipants() {
		if participant.GetName() == "" {
			participant.Name = nameFor(participant.GetUserId())
		}
	}
	for _, attempt := range speech.GetAttempts() {
		if attempt.GetName() == "" {
			attempt.Name = nameFor(attempt.GetUserId())
		}
	}
}

// aiAgentSessionLearner resolves the participant of a 1-on-1 AI session. The telemetry comes first:
// it is flushed while the agent runs, so the identity survives a participant leaving or a session restart.
func (m *AIAgentModel) aiAgentSessionLearner(ctx context.Context, roomId string, telemetry *insightsstore.AIAgentSessionTelemetry) *plugnmeet.RoomArtifactUserInfo {
	info := &plugnmeet.RoomArtifactUserInfo{}
	if telemetry != nil {
		info.UserId = telemetry.UserID
		info.Name = optionalString(telemetry.UserName)
		info.ExUserId = optionalString(telemetry.ExUserID)
		info.ExtraData = optionalString(telemetry.ExtraData)
	}
	if info.UserId == "" {
		info.UserId = m.aiAgentLearnerUserId(ctx, roomId)
	}
	if info.UserId == "" {
		return info
	}

	insightsservice.MergeAIAgentUserInfo(info, m.aiAgentParticipantInfo(roomId, info.UserId))
	return info
}

// aiAgentLearnerUserId finds the single participant of a 1-on-1 session: the
// fixed roster of a controlled session, the current delegate, the only online
// human, or the user encoded in a per-user breakout room.
func (m *AIAgentModel) aiAgentLearnerUserId(ctx context.Context, roomId string) string {
	if m.natsService != nil {
		if allowed := insightsservice.AIAgentAllowedParticipantIds(m.roomAgentFeatures(roomId)); len(allowed) == 1 {
			return allowed[0]
		}
	}
	// The delegate key works without NATS and is the identity the agent talks to.
	if delegate, err := m.rds.Get(ctx, aiAgentKey(roomId, aiAgentKeyDelegate)).Result(); err == nil && delegate != "" {
		return delegate
	}
	if m.natsService == nil {
		return ""
	}
	if humans := m.onlineHumans(roomId); len(humans) > 0 {
		return humans[0].GetUserId()
	}
	// The room's participant bucket also keeps identities the online listing
	// missed, e.g. a user who disconnected right before the session finalized.
	known := make([]string, 0, 4)
	for _, id := range m.natsService.GetRoomUserIds(roomId) {
		if id != "" && !config.IsUserIdInternal(id) {
			known = append(known, id)
		}
	}
	if len(known) > 0 {
		sort.Strings(known)
		return known[0]
	}
	if parentRoomId := m.aiAgentParentRoomId(roomId); parentRoomId != "" {
		if userId := aiAgentBreakoutUserId(parentRoomId, roomId); userId != "" {
			return userId
		}
		if info := m.aiAgentBreakoutUserInfo(parentRoomId, roomId, ""); info.GetUserId() != "" {
			return info.GetUserId()
		}
	}
	return ""
}

// aiAgentParticipantInfo resolves the artifact identity of one participant: NATS
// knows them while online, the parent room of a per-user session knows them
// after they moved into their breakout room, and the breakout room record keeps
// the name once they left entirely.
func (m *AIAgentModel) aiAgentParticipantInfo(roomId, userId string) *plugnmeet.RoomArtifactUserInfo {
	info := &plugnmeet.RoomArtifactUserInfo{UserId: userId}
	if userId == "" {
		return info
	}
	insightsservice.MergeAIAgentUserInfo(info, m.aiAgentNatsUserInfo(roomId, userId))
	if parentRoomId := m.aiAgentParentRoomId(roomId); parentRoomId != "" {
		insightsservice.MergeAIAgentUserInfo(info, m.aiAgentNatsUserInfo(parentRoomId, userId))
		insightsservice.MergeAIAgentUserInfo(info, m.aiAgentBreakoutUserInfo(parentRoomId, roomId, userId))
	}
	return info
}

// aiAgentParentRoomId reports the parent room of a breakout room, or "" when the
// room is no breakout room.
func (m *AIAgentModel) aiAgentParentRoomId(roomId string) string {
	meta, err := m.natsService.GetRoomMetadataStruct(roomId)
	if err != nil || !meta.GetIsBreakoutRoom() {
		return ""
	}
	parentRoomId, _, err := helpers.ParseBreakoutParentRoomRef(meta.GetParentRoomId())
	if err != nil {
		return ""
	}
	return parentRoomId
}

// aiAgentNatsUserInfo reads the participant's identity from the room's NATS KV.
func (m *AIAgentModel) aiAgentNatsUserInfo(roomId, userId string) *plugnmeet.RoomArtifactUserInfo {
	info, err := m.natsService.GetUserInfo(roomId, userId)
	if err != nil || info.GetUserId() == "" {
		return nil
	}

	userInfo := &plugnmeet.RoomArtifactUserInfo{UserId: userId, Name: optionalString(info.GetName())}
	metadata, err := m.natsService.UnmarshalUserMetadata(info.GetMetadata())
	if err != nil || metadata == nil {
		return userInfo
	}
	userInfo.ExUserId = optionalString(metadata.GetExUserId())
	if extra := metadata.GetExtraData(); len(extra) > 0 {
		if encoded, merr := json.Marshal(extra); merr == nil {
			userInfo.ExtraData = optionalString(string(encoded))
		}
	}
	return userInfo
}

// aiAgentBreakoutUserInfo reads a participant from the breakout room record,
// which outlives the NATS entry of a participant who already left.
func (m *AIAgentModel) aiAgentBreakoutUserInfo(parentRoomId, roomId, userId string) *plugnmeet.RoomArtifactUserInfo {
	if m.redisService == nil {
		return nil
	}
	raw, err := m.redisService.GetBreakoutRoom(parentRoomId, roomId)
	if err != nil || raw == "" {
		return nil
	}
	room := new(plugnmeet.BreakoutRoom)
	if err = protojson.Unmarshal([]byte(raw), room); err != nil {
		return nil
	}
	for _, user := range room.GetUsers() {
		if user.GetId() == "" || (userId != "" && user.GetId() != userId) {
			continue
		}
		return &plugnmeet.RoomArtifactUserInfo{UserId: user.GetId(), Name: optionalString(user.GetName())}
	}
	return nil
}

// aiAgentBreakoutUserId decodes the per-user breakout room naming convention
// "<parent roomId>-<userId>". A numeric suffix is a numbered breakout room and
// therefore no user.
func aiAgentBreakoutUserId(parentRoomId, roomId string) string {
	prefix := fmt.Sprintf(BreakoutRoomFormat, parentRoomId, "")
	if !strings.HasPrefix(roomId, prefix) {
		return ""
	}
	userId := strings.TrimPrefix(roomId, prefix)
	if userId == "" {
		return ""
	}
	if _, err := strconv.ParseUint(userId, 10, 64); err == nil {
		return ""
	}
	return userId
}

// synthesizeSessionSummary lets the configured model refine the deterministic
// summary; the returned model name is the one that produced the summary.
func (m *AIAgentModel) synthesizeSessionSummary(ctx context.Context, roomId string, summary *plugnmeet.AIAgentSessionSummary, telemetry *insightsstore.AIAgentSessionTelemetry, entries []insightsstore.AISessionTranscriptEntry, promptTokens, completionTokens *uint32, log *logrus.Entry) string {
	if summary == nil {
		return ""
	}

	account, serviceCfg, _, err := m.resolveAIAgentProvider(ctx, roomId)
	if err != nil || account == nil {
		log.WithError(err).Debug("no provider account for the ai agent summary")
		return ""
	}
	summarizeModel := m.aiAgentSummarizeModel(serviceCfg)
	if summarizeModel == "" {
		return ""
	}
	provider, err := insightsservice.NewProvider(&insightsservice.ProviderArgs{
		Ctx:             ctx,
		ProviderType:    serviceCfg.Provider,
		ProviderAccount: account,
		ServiceConfig:   serviceCfg,
		Logger:          m.logger,
		RDS:             m.rds,
	})
	if err != nil || provider == nil {
		log.WithError(err).Debug("could not create the provider for the ai agent summary")
		return ""
	}

	// The transcript lets the model read the tool actions of the workspace
	// surfaces, not only the speech.
	p, c, err := insightsservice.ApplyLLMSummarySynthesisWithTranscript(ctx, provider, summarizeModel, summary, telemetry, entries)
	*promptTokens, *completionTokens = p, c
	if err != nil {
		log.WithError(err).Debug("the llm summary synthesis failed, keeping the local summary")
	}
	return summarizeModel
}

// collectQuizEvaluation aggregates the room's quiz polls: how many answers were
// correct and whether the group passed each question.
func collectQuizEvaluation(ctx context.Context, rs *redisservice.RedisService, roomID string) *plugnmeet.AIAgentSummaryQuizEvaluation {
	evaluation := &plugnmeet.AIAgentSummaryQuizEvaluation{Questions: []*plugnmeet.AIAgentSummaryQuizQuestion{}}
	if rs == nil {
		return evaluation
	}

	polls, err := rs.GetRoomPolls(roomID)
	if err != nil {
		return evaluation
	}
	// The poll index is a Redis SET, so order it to keep the artifact stable.
	sort.SliceStable(polls, func(i, j int) bool {
		if polls[i].GetCreated() != polls[j].GetCreated() {
			return polls[i].GetCreated() < polls[j].GetCreated()
		}
		return polls[i].GetId() < polls[j].GetId()
	})

	for _, info := range polls {
		if info == nil {
			continue
		}

		correctIndex, found := -1, false
		if idx, _, ok, err := rs.GetAIQuizMetadata(ctx, roomID, info.GetId()); err == nil && ok {
			correctIndex, found = idx, true
		}
		if !found {
			if !info.GetIsQuiz() {
				continue
			}
			for i, option := range info.GetOptions() {
				if option.GetIsCorrect() {
					correctIndex = i
					break
				}
			}
		}
		if correctIndex < 0 || correctIndex >= len(info.GetOptions()) {
			continue
		}

		details, err := rs.GetPollResponsesDetails(roomID, info.GetId(), info)
		if err != nil {
			continue
		}

		correctOption := info.GetOptions()[correctIndex]
		question := &plugnmeet.AIAgentSummaryQuizQuestion{
			PollId:        info.GetId(),
			Question:      info.GetQuestion(),
			CorrectOption: correctOption.GetText(),
		}
		for _, option := range details.GetOptions() {
			question.TotalVotes += option.GetVoteCount()
			if option.GetId() == uint64(correctOption.GetId()) {
				question.CorrectVotes = option.GetVoteCount()
			}
		}
		question.Passed = question.CorrectVotes > 0 && question.CorrectVotes*2 >= question.TotalVotes

		evaluation.TotalQuizzes++
		evaluation.TotalResponses += int32(question.TotalVotes)
		evaluation.CorrectResponses += int32(question.CorrectVotes)
		evaluation.Questions = append(evaluation.Questions, question)
	}

	if evaluation.TotalResponses > 0 {
		evaluation.AccuracyPercent = int32(math.Round(float64(evaluation.CorrectResponses) * 100 / float64(evaluation.TotalResponses)))
	}
	return evaluation
}

// aiAgentSummarizeModel returns the text model that refines the session summary.
// The model comes strictly from the room's resolved ai_agent service, so a room
// with its own provider never borrows a model from another service.
func (m *AIAgentModel) aiAgentSummarizeModel(serviceCfg *insights.ServiceConfig) string {
	if serviceCfg != nil {
		return strings.TrimSpace(serviceCfg.GetOptionsString("summarize_model", ""))
	}
	if m.appConfig == nil {
		return ""
	}

	return insightsservice.ResolveAIAgentSummarizeModel(m.appConfig.Insights)
}
