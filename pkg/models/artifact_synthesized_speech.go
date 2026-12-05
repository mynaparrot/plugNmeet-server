package models

import (
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"

	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
)

// createSynthesizedSpeechUsageArtifact creates an artifact record for synthesized speech usage.
// It's designed to be called when a room ends.
// sourceRoomId is the room where the usage occurred (usage hash is harvested
// from its Redis keys), while ownerRoomId/ownerRoomSid/ownerTableId identify
// the room that owns the resulting artifact (parent room for breakout activity).
func (m *ArtifactModel) createSynthesizedSpeechUsageArtifact(sourceRoomId, ownerRoomId, ownerRoomSid string, sourceTableId, ownerTableId uint64, isBreakout bool, log *logrus.Entry) error {
	// 1. Atomically get usage data from Redis and clean up the key.
	usageMap, err := m.rs.GetTTSServiceRoomUsage(m.ctx, sourceRoomId, true)
	if err != nil {
		return err
	}

	if len(usageMap) == 0 {
		// No usage was recorded, so there's nothing to do.
		return nil
	}

	// 2. Build the metadata and record the analytics event.
	metadata, total := insightsservice.BuildSynthesizedSpeechUsageMetadata(m.app.Insights, usageMap, log)
	m.setUsageArtifactProvenance(metadata, sourceTableId, isBreakout)
	m.HandleAnalyticsEvent(ownerRoomId, plugnmeet.AnalyticsEvents_ANALYTICS_EVENT_ROOM_INSIGHTS_SYNTHESIZED_SPEECH_TOTAL_USAGE, nil, &total)

	// 3. Save to database and send notification.
	_, err = m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_SYNTHESIZED_SPEECH_USAGE, metadata, false, log)
	return err
}
