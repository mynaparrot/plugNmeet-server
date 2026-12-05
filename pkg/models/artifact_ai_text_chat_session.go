package models

import (
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
)

// createAITextChatUsageArtifacts creates artifact records for AI text chat usage.
// It creates separate artifacts for the 'chat' and the 'summarize' tasks.
// sourceRoomId is the room where the usage occurred (usage hash is harvested
// from its Redis keys), while ownerRoomId/ownerRoomSid/ownerTableId identify
// the room that owns the resulting artifacts (parent room for breakout activity).
func (m *ArtifactModel) createAITextChatUsageArtifacts(sourceRoomId, ownerRoomId, ownerRoomSid string, sourceTableId, ownerTableId uint64, isBreakout bool, log *logrus.Entry) error {
	// 1. Atomically get all usage data from Redis and clean up the key.
	usageMap, err := m.rs.GetAITextChatRoomUsage(m.ctx, sourceRoomId, true)
	if err != nil {
		return err
	}
	if len(usageMap) == 0 {
		return nil // No usage was recorded.
	}

	// 2. Handle the 'chat' interaction artifact.
	if metadata, totalTokens := insightsservice.BuildAITextChatUsageMetadata(m.app.Insights, usageMap, insights.AITaskTypeChat, log); metadata != nil {
		m.setUsageArtifactProvenance(metadata, sourceTableId, isBreakout)
		if _, err = m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_TEXT_CHAT_INTERACTION_USAGE, metadata, false, log); err != nil {
			log.WithError(err).Error("failed to create AI text chat interaction artifact")
		}
		m.HandleAnalyticsEvent(ownerRoomId, plugnmeet.AnalyticsEvents_ANALYTICS_EVENT_ROOM_INSIGHTS_AI_TEXT_CHAT_INTERACTION_TOTAL_USAGE, nil, &totalTokens)
	}

	// 3. Handle the 'summarize' interaction artifact.
	if metadata, totalTokens := insightsservice.BuildAITextChatUsageMetadata(m.app.Insights, usageMap, insights.AITaskTypeSummarize, log); metadata != nil {
		m.setUsageArtifactProvenance(metadata, sourceTableId, isBreakout)
		if _, err = m.createAndSaveArtifact(ownerRoomId, ownerRoomSid, ownerTableId, plugnmeet.RoomArtifactType_AI_TEXT_CHAT_SUMMARIZATION_USAGE, metadata, false, log); err != nil {
			log.WithError(err).Error("failed to create AI text chat summarization artifact")
		}
		m.HandleAnalyticsEvent(ownerRoomId, plugnmeet.AnalyticsEvents_ANALYTICS_EVENT_ROOM_INSIGHTS_AI_TEXT_CHAT_SUMMARIZATION_TOTAL_USAGE, nil, &totalTokens)
	}

	return nil
}
