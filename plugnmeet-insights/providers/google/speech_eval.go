package google

import (
	"context"
	"fmt"

	"github.com/mynaparrot/plugnmeet-insights"
	"google.golang.org/genai"
)

const speechEvalMIMEType = "audio/wav"

var _ insights.SpeechEvaluatorProvider = (*GoogleProvider)(nil)

// EvaluateSpeech judges one participant utterance with the multimodal model.
func (p *GoogleProvider) EvaluateSpeech(ctx context.Context, req insights.SpeechEvalRequest) (string, uint32, uint32, error) {
	return evaluateSpeech(ctx, p.client, p.service, req)
}

// evaluateSpeech sends the WAV inline and asks for the JSON verdict only.
func evaluateSpeech(ctx context.Context, client *genai.Client, service *insights.ServiceConfig, req insights.SpeechEvalRequest) (string, uint32, uint32, error) {
	if len(req.WAVAudio) == 0 {
		return "", 0, 0, fmt.Errorf("the audio is empty")
	}

	systemPrompt, userPrompt := insights.BuildSpeechEvalPrompt(req.Language, req.ExpectedText)
	resp, err := client.Models.GenerateContent(ctx, resolveVisionModel(service),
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
	promptTokens, completionTokens := tokenUsage(resp)
	if err != nil {
		return "", promptTokens, completionTokens, fmt.Errorf("failed to execute speech evaluation request: %w", err)
	}

	answer := responseText(resp)
	if answer == "" {
		return "", promptTokens, completionTokens, fmt.Errorf("no speech evaluation content found in response")
	}

	return answer, promptTokens, completionTokens, nil
}
