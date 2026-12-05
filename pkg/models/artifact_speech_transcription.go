package models

import (
	"fmt"
	"os"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"

	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
)

// createSpeechTranscriptionUsageArtifact creates an artifact record for a speech transcription session.
// sourceRoomId is the room where the usage occurred (usage hash is harvested
// from its Redis keys), while ownerRoomId/ownerRoomSid/ownerTableId identify
// the room that owns the resulting artifact (parent room for breakout activity).
func (m *ArtifactModel) createSpeechTranscriptionUsageArtifact(sourceRoomId, ownerRoomId, ownerRoomSid string, sourceTableId, ownerTableId uint64, isBreakout bool, fileArtifactId *string, log *logrus.Entry) error {
	// 1. Atomically get usage data from Redis and clean up the key.
	usageMap, err := m.rs.GetTranscriptionRoomUsage(m.ctx, sourceRoomId, true)
	if err != nil {
		return err
	}

	if len(usageMap) == 0 {
		// No usage was recorded, so there's nothing to do.
		return nil
	}

	metadata, total := insightsservice.BuildSpeechTranscriptionUsageMetadata(m.app.Insights, usageMap, fileArtifactId, log)
	m.setUsageArtifactProvenance(metadata, sourceTableId, isBreakout)

	// Create and save the artifact for the transcription.
	_, err = m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_SPEECH_TRANSCRIPTION_USAGE, metadata, false, log)
	if err != nil {
		log.WithError(err).Error("failed to create speech transcription usage artifact")
	}

	// Add to analytics
	m.HandleAnalyticsEvent(ownerRoomId, plugnmeet.AnalyticsEvents_ANALYTICS_EVENT_ROOM_INSIGHTS_TRANSCRIPTION_TOTAL_USAGE, nil, &total)

	log.Infof("successfully created speech transcription usage artifact for room %s", sourceRoomId)

	return nil
}

// createSpeechTranscriptionFileArtifact creates a downloadable VTT artifact file
func (m *ArtifactModel) createSpeechTranscriptionFileArtifact(roomId, roomSid string, roomTableId uint64, log *logrus.Entry) (artifactId *string, err error) {
	// 1. Get all transcription chunks.
	chunks, err := m.rs.GetTranscriptionHistory(roomId)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, nil // No chunks stored.
	}

	// 2. Clean up the history.
	m.rs.DeleteTranscriptionHistory(roomId)

	// 3. Format the chunks into a VTT file.
	fileContent := insightsservice.FormatTranscriptionVTT(roomId, chunks)
	if fileContent == "" {
		return nil, nil // Nothing could be rendered.
	}

	// 4. Build the file path and write the file.
	fileName := fmt.Sprintf("transcription_%s-%d.vtt", roomSid, time.Now().UnixMilli())
	relativePath, absolutePath, err := m.buildPath(fileName, roomId, plugnmeet.RoomArtifactType_SPEECH_TRANSCRIPTION)
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(absolutePath, []byte(fileContent), 0644); err != nil {
		return nil, fmt.Errorf("failed to write transcription file: %w", err)
	}

	// 5. Prepare the metadata for the file artifact.
	metadata := &plugnmeet.RoomArtifactMetadata{
		FileInfo: &plugnmeet.RoomArtifactFileInfo{
			FilePath: relativePath,
			FileSize: int64(len(fileContent)),
			MimeType: "text/vtt",
		},
	}

	// 6. Create the file artifact and get its ID.
	fileArtifact, err := m.createAndSaveArtifact(roomId, roomSid, roomTableId, plugnmeet.RoomArtifactType_SPEECH_TRANSCRIPTION, metadata, false, log)
	if err != nil {
		return nil, fmt.Errorf("failed to create speech transcription file artifact: %w", err)
	}

	return &fileArtifact.ArtifactId, nil
}
