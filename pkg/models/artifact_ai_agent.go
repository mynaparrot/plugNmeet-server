package models

import (
	"fmt"
	"os"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	"github.com/sirupsen/logrus"

	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
)

// CreateAIAgentTranscriptArtifact writes the session transcript as a downloadable
// file artifact of the parent room. It runs before the model synthesizes the
// summary, so a summarization timeout can never lose the record of the session.
func (m *ArtifactModel) CreateAIAgentTranscriptArtifact(roomTableId uint64, roomId, roomSid string, summary *plugnmeet.AIAgentSessionSummary, telemetry *insightsstore.AIAgentSessionTelemetry, entries []insightsstore.AISessionTranscriptEntry, log *logrus.Entry) (*dbmodels.RoomArtifact, error) {
	log = log.WithField("method", "CreateAIAgentTranscriptArtifact")

	transcript := insightsservice.BuildAIAgentTranscript(roomId, roomSid, summary, telemetry, entries)
	// the transcript always names the learner, also when no summary was written yet
	transcript.UserInfo = insightsservice.AIAgentSummaryUserInfo(summary)
	if len(transcript.GetEntries()) == 0 {
		// nothing was recorded, so no empty transcript is written
		return nil, nil
	}

	roomInfo, err := m.ds.GetRoomInfoByTableId(roomTableId)
	if err != nil {
		return nil, fmt.Errorf("failed to get room info for room %d: %w", roomTableId, err)
	}
	if roomInfo == nil {
		return nil, fmt.Errorf("room not found for room %d", roomTableId)
	}

	ownerRoomId, ownerRoomSid, ownerTableId, isBreakout, oerr := m.resolveAIAgentArtifactOwner(roomInfo, roomId, roomSid, roomTableId)
	if oerr != nil {
		log.WithError(oerr).Error("failed to resolve the parent room, keeping the ai agent transcript in the breakout room")
		ownerRoomId, ownerRoomSid, ownerTableId, isBreakout = roomId, roomSid, roomTableId, false
	}

	content, err := insightsservice.MarshalAIAgentTranscript(transcript)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal the ai agent transcript: %w", err)
	}

	fileName := fmt.Sprintf("ai_agent_transcript_%s-%d.json", roomSid, time.Now().UnixMilli())
	relativePath, absolutePath, err := m.buildPath(fileName, ownerRoomId, plugnmeet.RoomArtifactType_AI_AGENT_TRANSCRIPT)
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(absolutePath, content, 0644); err != nil {
		return nil, fmt.Errorf("failed to write the ai agent transcript file: %w", err)
	}

	fileMetadata := &plugnmeet.RoomArtifactMetadata{
		FileInfo: &plugnmeet.RoomArtifactFileInfo{
			FilePath: relativePath,
			FileSize: int64(len(content)),
			MimeType: "application/json",
		},
	}
	m.setUsageArtifactProvenance(fileMetadata, roomInfo.ID, isBreakout)
	fileMetadata.UserInfo = insightsservice.AIAgentSummaryUserInfo(summary)
	artifact, err := m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_AGENT_TRANSCRIPT, fileMetadata, true, log)
	if err != nil {
		return nil, fmt.Errorf("failed to create the ai agent transcript artifact: %w", err)
	}

	return artifact, nil
}

// CreateAIAgentSessionSummaryArtifact writes the summary JSON as a downloadable
// file artifact, then records the session's token usage next to it.
func (m *ArtifactModel) CreateAIAgentSessionSummaryArtifact(roomTableId uint64, roomId, roomSid string, summary *plugnmeet.AIAgentSessionSummary, telemetry *insightsstore.AIAgentSessionTelemetry, summaryPromptTokens, summaryCompletionTokens uint32, summarizeModel string, log *logrus.Entry) (*dbmodels.RoomArtifact, error) {
	log = log.WithField("method", "CreateAIAgentSessionSummaryArtifact")
	if summary == nil {
		return nil, fmt.Errorf("ai agent session summary is required")
	}

	roomInfo, err := m.ds.GetRoomInfoByTableId(roomTableId)
	if err != nil {
		return nil, fmt.Errorf("failed to get room info for room %d: %w", roomTableId, err)
	}
	if roomInfo == nil {
		return nil, fmt.Errorf("room not found for room %d", roomTableId)
	}

	// Breakout session artifacts are owned by the parent room, exactly like the
	// meeting summary usage artifact. Resolve the owner before building the file
	// path so both the summary and its usage live under the parent room.
	ownerRoomId, ownerRoomSid, ownerTableId, isBreakout, oerr := m.resolveAIAgentArtifactOwner(roomInfo, roomId, roomSid, roomTableId)
	if oerr != nil {
		log.WithError(oerr).Error("failed to resolve the parent room, keeping the ai agent artifacts in the breakout room")
		ownerRoomId, ownerRoomSid, ownerTableId, isBreakout = roomId, roomSid, roomTableId, false
	}

	// the written JSON and the returned summary both carry the separated usage
	// of this learner's session
	summary.Usage = insightsservice.BuildAIAgentSessionUsages(m.app.Insights, telemetry, summaryPromptTokens, summaryCompletionTokens, summarizeModel, log)
	// The realtime avatar is a duration, not a token role, so it is kept apart
	// from the token usage of the summary.
	summary.AvatarUsage = insightsservice.BuildAIAgentAvatarDurationUsage(m.app.Insights, telemetry, log)

	content, err := insightsservice.MarshalAIAgentSessionSummary(summary)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal the ai agent session summary: %w", err)
	}

	fileName := fmt.Sprintf("ai_agent_summary_%s-%d.json", roomSid, time.Now().UnixMilli())
	relativePath, absolutePath, err := m.buildPath(fileName, ownerRoomId, plugnmeet.RoomArtifactType_AI_AGENT_SESSION_SUMMARY)
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(absolutePath, content, 0644); err != nil {
		return nil, fmt.Errorf("failed to write the ai agent session summary file: %w", err)
	}

	fileMetadata := &plugnmeet.RoomArtifactMetadata{
		FileInfo: &plugnmeet.RoomArtifactFileInfo{
			FilePath: relativePath,
			FileSize: int64(len(content)),
			MimeType: "application/json",
		},
	}
	m.setUsageArtifactProvenance(fileMetadata, roomInfo.ID, isBreakout)
	fileMetadata.UserInfo = insightsservice.AIAgentSummaryUserInfo(summary)
	// link the summary to the transcript that was written before the synthesis
	fileMetadata.ReferenceArtifactId = optionalString(summary.GetTranscriptArtifactId())
	fileArtifact, err := m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_AGENT_SESSION_SUMMARY, fileMetadata, true, log)
	if err != nil {
		return nil, fmt.Errorf("failed to create the ai agent session summary artifact: %w", err)
	}

	usageMetadata := insightsservice.BuildAIAgentUsageMetadata(m.app.Insights, telemetry, summaryPromptTokens, summaryCompletionTokens, summarizeModel, &fileArtifact.ArtifactId, log)
	usageMetadata.UserInfo = fileMetadata.UserInfo
	m.setUsageArtifactProvenance(usageMetadata, roomInfo.ID, isBreakout)

	if _, err = m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_AGENT_USAGE, usageMetadata, true, log); err != nil {
		log.WithError(err).Error("failed to create the ai agent usage artifact")
	}

	// The avatar of the session is billed per minute of generated video, so it
	// gets its own duration usage artifact instead of a token role.
	if avatarMetadata := insightsservice.BuildAIAgentAvatarUsageMetadata(m.app.Insights, telemetry, &fileArtifact.ArtifactId, log); avatarMetadata != nil {
		avatarMetadata.UserInfo = fileMetadata.UserInfo
		m.setUsageArtifactProvenance(avatarMetadata, roomInfo.ID, isBreakout)
		if _, err = m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_AGENT_AVATAR_USAGE, avatarMetadata, true, log); err != nil {
			log.WithError(err).Error("failed to create the ai agent avatar usage artifact")
		}
	}

	return fileArtifact, nil
}

// CreateAIAgentTokenUsageArtifact records the tokens a room spent before any
// learner session existed, without an empty session summary artifact.
func (m *ArtifactModel) CreateAIAgentTokenUsageArtifact(roomTableId uint64, roomId, roomSid string, telemetry *insightsstore.AIAgentSessionTelemetry, log *logrus.Entry) error {
	log = log.WithField("method", "CreateAIAgentTokenUsageArtifact")
	roomInfo, err := m.ds.GetRoomInfoByTableId(roomTableId)
	if err != nil {
		return fmt.Errorf("failed to get room info for room %d: %w", roomTableId, err)
	}
	if roomInfo == nil {
		return fmt.Errorf("room not found for room %d", roomTableId)
	}

	ownerRoomId, ownerRoomSid, ownerTableId, isBreakout, oerr := m.resolveAIAgentArtifactOwner(roomInfo, roomId, roomSid, roomTableId)
	if oerr != nil {
		log.WithError(oerr).Error("failed to resolve the parent room, keeping the ai agent artifacts in the breakout room")
		ownerRoomId, ownerRoomSid, ownerTableId, isBreakout = roomId, roomSid, roomTableId, false
	}

	usageMetadata := insightsservice.BuildAIAgentUsageMetadata(m.app.Insights, telemetry, 0, 0, "", nil, log)
	m.setUsageArtifactProvenance(usageMetadata, roomInfo.ID, isBreakout)
	if _, err := m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_AGENT_USAGE, usageMetadata, true, log); err != nil {
		return err
	}

	return nil
}

// resolveAIAgentArtifactOwner moves the artifacts of a breakout session to its
// parent room. Without a breakout session the room owns them itself.
func (m *ArtifactModel) resolveAIAgentArtifactOwner(roomInfo *dbmodels.RoomInfo, roomId, roomSid string, roomTableId uint64) (string, string, uint64, bool, error) {
	if roomInfo.IsBreakoutRoom == 0 {
		return roomId, roomSid, roomTableId, false, nil
	}

	parentRoomId, parentTableId, err := helpers.ParseBreakoutParentRoomRef(roomInfo.ParentRoomID)
	if err != nil {
		return roomId, roomSid, roomTableId, false, err
	}
	parentInfo, err := m.ds.GetRoomInfoByTableId(parentTableId)
	if err != nil {
		return roomId, roomSid, roomTableId, false, err
	}
	if parentInfo == nil || parentInfo.RoomId != parentRoomId {
		return roomId, roomSid, roomTableId, false, fmt.Errorf("parent room %q of %q not found", parentRoomId, roomId)
	}

	return parentInfo.RoomId, parentInfo.Sid, parentInfo.ID, true, nil
}

// EstimateAIAgentLiveCost prices a running session exactly like its summary
// artifact will, so the live cost matches the billed cost.
func (m *ArtifactModel) EstimateAIAgentLiveCost(telemetry *insightsstore.AIAgentSessionTelemetry) (float64, float64) {
	return insightsservice.EstimateAIAgentLiveCost(m.app.Insights, telemetry, m.log)
}
