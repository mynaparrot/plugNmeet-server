package insightsservice

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"
)

// BuildAITextChatUsageMetadata prices the usage of one ai_text_chat task type
// ("chat" or "summarize"). The metadata is nil when that task recorded no usage.
func BuildAITextChatUsageMetadata(insightsCfg *insights.InsightsConfig, usageMap map[string]int64, taskType insights.AITaskType, log *logrus.Entry) (metadata *plugnmeet.RoomArtifactMetadata, totalTokens int64) {
	totalTokens = usageMap[fmt.Sprintf(insightsstore.AiTextChatTotalTokenFields, taskType)]
	if totalTokens <= 0 {
		return nil, 0
	}

	promptTokens := uint32(usageMap[fmt.Sprintf(insightsstore.AiTextChatTotalPromptTokenFields, taskType)])
	completionTokens := uint32(usageMap[fmt.Sprintf(insightsstore.AiTextChatTotalCompletionTokenFields, taskType)])

	// The service option of the task names the model its pricing key is written
	// for; without one the "default" price applies.
	modelName := "default"
	if _, service, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeAITextChat); err != nil {
		log.WithError(err).Debug("could not get service config for ai_text_chat")
	} else if model := strings.TrimSpace(service.GetOptionsString(fmt.Sprintf("%s_model", taskType), "")); model != "" {
		modelName = model
	}

	var promptCost, completionCost, totalCost float64
	pricing, err := insightsCfg.GetServiceModelPricing(insights.ServiceTypeAITextChat, modelName)
	if err == nil {
		promptCost = (float64(promptTokens) / 1000000) * pricing.InputPricePerMillionTokens
		completionCost = (float64(completionTokens) / 1000000) * pricing.OutputPricePerMillionTokens
		totalCost = promptCost + completionCost
	} else {
		log.WithError(err).Warnf("could not calculate cost for ai_text_chat model %s", modelName)
	}

	breakdown := make(map[string]int64)
	for k, v := range usageMap {
		if strings.Contains(k, string(taskType)) {
			breakdown[k] = v
		}
	}

	return &plugnmeet.RoomArtifactMetadata{
		UsageDetails: &plugnmeet.RoomArtifactMetadata_TokenUsage{
			TokenUsage: &plugnmeet.RoomArtifactTokenUsage{
				PromptTokens:                  promptTokens,
				CompletionTokens:              completionTokens,
				TotalTokens:                   uint32(totalTokens),
				Breakdown:                     breakdown,
				PromptTokensEstimatedCost:     roundAndPointer(promptCost, 6),
				CompletionTokensEstimatedCost: roundAndPointer(completionCost, 6),
				TotalTokensEstimatedCost:      roundAndPointer(totalCost, 6),
			},
		},
	}, totalTokens
}

// BuildChatTranslationUsageMetadata prices the translated characters of a room.
func BuildChatTranslationUsageMetadata(insightsCfg *insights.InsightsConfig, usageMap map[string]int64, log *logrus.Entry) (metadata *plugnmeet.RoomArtifactMetadata, totalChars int64) {
	totalChars, _ = usageMap[insightsstore.TotalUsageField]

	var cost float64
	pricing, err := insightsCfg.GetServiceModelPricing(insights.ServiceTypeTranslation, "default")
	if err == nil {
		// price is per million characters
		cost = (float64(totalChars) / 1000000) * pricing.PricePerMillionCharacters
	} else {
		log.WithError(err).Warn("could not calculate cost for translation")
	}

	return &plugnmeet.RoomArtifactMetadata{
		UsageDetails: &plugnmeet.RoomArtifactMetadata_CharacterCountUsage{
			CharacterCountUsage: &plugnmeet.RoomArtifactCharacterCountUsage{
				TotalCharacters:              uint32(totalChars),
				Breakdown:                    usageMap,
				TotalCharactersEstimatedCost: roundAndPointer(cost, 6),
			},
		},
	}, totalChars
}

// BuildSynthesizedSpeechUsageMetadata prices the synthesized characters of a room.
func BuildSynthesizedSpeechUsageMetadata(insightsCfg *insights.InsightsConfig, usageMap map[string]int64, log *logrus.Entry) (metadata *plugnmeet.RoomArtifactMetadata, totalChars int64) {
	totalChars, _ = usageMap[insightsstore.TotalUsageField]

	var cost float64
	pricing, err := insightsCfg.GetServiceModelPricing(insights.ServiceTypeSpeechSynthesis, "default")
	if err == nil {
		// price is per million characters
		cost = (float64(totalChars) / 1000000) * pricing.PricePerMillionCharacters
	} else {
		log.WithError(err).Warn("could not calculate cost for speech-synthesis")
	}

	return &plugnmeet.RoomArtifactMetadata{
		UsageDetails: &plugnmeet.RoomArtifactMetadata_CharacterCountUsage{
			CharacterCountUsage: &plugnmeet.RoomArtifactCharacterCountUsage{
				TotalCharacters:              uint32(totalChars),
				Breakdown:                    usageMap,
				TotalCharactersEstimatedCost: roundAndPointer(cost, 6),
			},
		},
	}, totalChars
}

// BuildSpeechTranscriptionUsageMetadata prices the transcribed seconds of a room
// and links the usage to the VTT file artifact.
func BuildSpeechTranscriptionUsageMetadata(insightsCfg *insights.InsightsConfig, usageMap map[string]int64, fileArtifactId *string, log *logrus.Entry) (metadata *plugnmeet.RoomArtifactMetadata, totalSec int64) {
	totalSec, _ = usageMap[insightsstore.TotalUsageField]

	var cost float64
	pricing, err := insightsCfg.GetServiceModelPricing(insights.ServiceTypeTranscription, "default")
	if err == nil {
		// Convert the hourly price to a per-second price first for a clean calculation.
		pricePerSecond := pricing.PricePerHour / 3600
		cost = float64(totalSec) * pricePerSecond
	} else {
		log.WithError(err).Warn("could not calculate cost for transcription")
	}

	return &plugnmeet.RoomArtifactMetadata{
		UsageDetails: &plugnmeet.RoomArtifactMetadata_DurationUsage{
			DurationUsage: &plugnmeet.RoomArtifactDurationUsage{
				DurationSec:              uint32(totalSec),
				Breakdown:                usageMap,
				DurationSecEstimatedCost: roundAndPointer(cost, 6),
			},
		},
		// Link this usage artifact back to the file artifact.
		ReferenceArtifactId: fileArtifactId,
	}, totalSec
}

// BuildMeetingSummaryUsageMetadata prices the tokens the summarization spent and
// links the usage to the summary file artifact.
func BuildMeetingSummaryUsageMetadata(insightsCfg *insights.InsightsConfig, promptTokens, completionTokens, totalTokens uint32, providerJobId, providerFileName string, fileArtifactId *string, log *logrus.Entry) *plugnmeet.RoomArtifactMetadata {
	var promptCost, completionCost, totalCost float64
	_, service, err := insightsCfg.GetProviderAccountForService(insights.ServiceTypeMeetingSummarizing)
	if err != nil {
		log.WithError(err).Error("could not get service config for meeting_summarizing")
	} else if service.Options != nil {
		modelName := "default"
		if model, ok := service.Options["summarize_model"].(string); ok {
			modelName = model
		}
		pricing, err := insightsCfg.GetServiceModelPricing(insights.ServiceTypeMeetingSummarizing, modelName)
		if err == nil {
			promptCost = (float64(promptTokens) / 1000000) * pricing.InputPricePerMillionTokens
			completionCost = (float64(completionTokens) / 1000000) * pricing.OutputPricePerMillionTokens
			totalCost = promptCost + completionCost
		} else {
			log.WithError(err).Warnf("could not calculate cost for meeting_summarizing model %s", modelName)
		}
	}

	return &plugnmeet.RoomArtifactMetadata{
		ProviderJobInfo: &plugnmeet.RoomArtifactProviderJobInfo{
			JobId:    providerJobId,
			FileName: providerFileName,
		},
		UsageDetails: &plugnmeet.RoomArtifactMetadata_TokenUsage{
			TokenUsage: &plugnmeet.RoomArtifactTokenUsage{
				PromptTokens:                  promptTokens,
				CompletionTokens:              completionTokens,
				TotalTokens:                   totalTokens,
				PromptTokensEstimatedCost:     roundAndPointer(promptCost, 6),
				CompletionTokensEstimatedCost: roundAndPointer(completionCost, 6),
				TotalTokensEstimatedCost:      roundAndPointer(totalCost, 6),
			},
		},
		// Link this usage artifact back to the file artifact.
		ReferenceArtifactId: fileArtifactId,
	}
}

// FormatTranscriptionVTT renders the stored transcription chunks of a room as a
// WebVTT document, "" when no chunk could be rendered.
func FormatTranscriptionVTT(roomId string, chunks map[string]string) string {
	// Sort keys chronologically.
	keys := make([]string, 0, len(chunks))
	for k := range chunks {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		// Convert string keys to int64 for proper numerical comparison.
		ts1, err1 := strconv.ParseInt(keys[i], 10, 64)
		ts2, err2 := strconv.ParseInt(keys[j], 10, 64)
		// If there's a parsing error, treat the key as "less" to avoid panics,
		// though in practice, these keys should always be valid timestamps.
		if err1 != nil || err2 != nil {
			return keys[i] < keys[j]
		}
		return ts1 < ts2
	})

	var fileContent strings.Builder
	fileContent.WriteString("WEBVTT\n\n")
	fileContent.WriteString(fmt.Sprintf("NOTE Transcription for meeting: %s\n\n", roomId))

	var firstTimestamp int64 = -1
	var previousEndTime time.Duration
	var cue int

	for _, key := range keys {
		var chunk insightsstore.TranscriptionChunk
		if err := json.Unmarshal([]byte(chunks[key]), &chunk); err != nil {
			continue // Skip corrupted data
		}

		ts, _ := strconv.ParseInt(key, 10, 64)
		if firstTimestamp == -1 {
			firstTimestamp = ts
		}

		elapsedTime := time.Duration(ts - firstTimestamp)
		var startTime time.Duration
		if cue > 0 {
			startTime = previousEndTime
		}

		fileContent.WriteString(fmt.Sprintf("%d\n", cue+1))
		fileContent.WriteString(fmt.Sprintf("%s --> %s\n", formatVTTTimestamp(startTime), formatVTTTimestamp(elapsedTime)))
		fileContent.WriteString(fmt.Sprintf("<v %s>%s\n\n", chunk.Name, chunk.Text))

		previousEndTime = elapsedTime
		cue++
	}

	if cue == 0 {
		return ""
	}
	return fileContent.String()
}

// formatVTTTimestamp converts a duration into the required HH:MM:SS.mmm format.
func formatVTTTimestamp(d time.Duration) string {
	totalSeconds := int(d.Seconds())
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	milliseconds := int(d.Milliseconds() % 1000)
	return fmt.Sprintf("%02d:%02d:%02d.%03d", hours, minutes, seconds, milliseconds)
}
