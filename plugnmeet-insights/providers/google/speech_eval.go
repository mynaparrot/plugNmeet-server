package google

import (
	"context"
	"fmt"
	"strings"

	"github.com/mynaparrot/plugnmeet-insights"
	"google.golang.org/genai"
)

const (
	speechEvalMIMEType = "audio/wav"
	// defaultSpeechEvalModel is the audio-input model of the examiner, kept apart
	// from the vision and summarize models of the service.
	defaultSpeechEvalModel = "gemini-3.8-flash"
)

var _ insights.SpeechEvaluatorProvider = (*GoogleProvider)(nil)

// EvaluateSpeech judges one participant utterance with the multimodal model.
func (p *GoogleProvider) EvaluateSpeech(ctx context.Context, req insights.SpeechEvalRequest) (string, insights.SpeechEvalUsage, error) {
	return evaluateSpeech(ctx, p.client, p.service, req)
}

// evaluateSpeech sends the WAV inline and asks for the JSON verdict only.
func evaluateSpeech(ctx context.Context, client *genai.Client, service *insights.ServiceConfig, req insights.SpeechEvalRequest) (string, insights.SpeechEvalUsage, error) {
	if len(req.WAVAudio) == 0 {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("the audio is empty")
	}

	model, err := resolveSpeechEvalModel(service)
	if err != nil {
		return "", insights.SpeechEvalUsage{}, err
	}

	systemPrompt, userPrompt := insights.BuildSpeechEvalPrompt(req.Language, req.ExpectedText)
	resp, err := client.Models.GenerateContent(ctx, model,
		[]*genai.Content{genai.NewContentFromParts([]*genai.Part{
			genai.NewPartFromText(userPrompt),
			genai.NewPartFromBytes(req.WAVAudio, speechEvalMIMEType),
		}, genai.RoleUser)},
		&genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{Parts: []*genai.Part{genai.NewPartFromText(systemPrompt)}},
			ResponseMIMEType:  "application/json",
			// An examiner must report what it heard, not the most charitable reading.
			Temperature: genai.Ptr[float32](0.1),
		})
	usage := speechEvalUsage(resp)
	if err != nil {
		return "", usage, fmt.Errorf("failed to execute speech evaluation request: %w", err)
	}

	answer := responseText(resp)
	if answer == "" {
		return "", usage, fmt.Errorf("no speech evaluation content found in response")
	}

	return answer, usage, nil
}

// resolveSpeechEvalModel reads the examiner model of the service.
func resolveSpeechEvalModel(service *insights.ServiceConfig) (string, error) {
	if insights.SpeechEvalDisabled(service) {
		return "", fmt.Errorf("speech evaluation is disabled by the speech_eval_model option")
	}
	if model := strings.TrimSpace(serviceOptionString(service, "speech_eval_model", "")); model != "" {
		return model, nil
	}

	return defaultSpeechEvalModel, nil
}

// speechEvalUsage reads the reported usage, keeping the audio modality split so
// the call is priced at its own rate.
func speechEvalUsage(resp *genai.GenerateContentResponse) insights.SpeechEvalUsage {
	if resp == nil || resp.UsageMetadata == nil {
		return insights.SpeechEvalUsage{}
	}
	um := resp.UsageMetadata

	thinking := tokenCount(um.ThoughtsTokenCount)
	usage := insights.SpeechEvalUsage{
		PromptTokens:             tokenCount(um.PromptTokenCount),
		CachedPromptTokens:       tokenCount(um.CachedContentTokenCount),
		CompletionTokens:         tokenCount(um.CandidatesTokenCount) + thinking,
		ThinkingCompletionTokens: thinking,
	}
	for _, details := range um.PromptTokensDetails {
		if details != nil && details.Modality == genai.MediaModalityAudio {
			usage.AudioPromptTokens += tokenCount(details.TokenCount)
		}
	}
	for _, details := range um.CacheTokensDetails {
		if details != nil && details.Modality == genai.MediaModalityAudio {
			usage.CachedAudioPromptTokens += tokenCount(details.TokenCount)
		}
	}

	return usage
}
