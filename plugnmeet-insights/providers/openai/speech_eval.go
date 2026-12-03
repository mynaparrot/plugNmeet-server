package openai

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/mynaparrot/plugnmeet-insights"
	sdk "github.com/openai/openai-go/v3"
)

const (
	// defaultSpeechEvalModel is the audio-input chat default of the examiner.
	defaultSpeechEvalModel = sdk.ChatModel("gpt-4o-mini-audio-preview")
	speechEvalAudioFormat  = "wav"
)

var _ insights.SpeechEvaluatorProvider = (*OpenAIProvider)(nil)

// EvaluateSpeech judges one participant utterance with the audio model.
func (p *OpenAIProvider) EvaluateSpeech(ctx context.Context, req insights.SpeechEvalRequest) (string, uint32, uint32, error) {
	return evaluateSpeech(ctx, p.openAiClient, p.service, req)
}

// evaluateSpeech sends the WAV inline and asks for the JSON verdict only.
func evaluateSpeech(ctx context.Context, client sdk.Client, service *insights.ServiceConfig, req insights.SpeechEvalRequest) (string, uint32, uint32, error) {
	if len(req.WAVAudio) == 0 {
		return "", 0, 0, fmt.Errorf("the audio is empty")
	}

	systemPrompt, userPrompt := insights.BuildSpeechEvalPrompt(req.Language, req.ExpectedText)
	resp, err := client.Chat.Completions.New(ctx, sdk.ChatCompletionNewParams{
		Model: resolveSpeechEvalModel(service),
		// The verdict is JSON text, so asking for audio back would only add
		// latency, and a low temperature keeps the judgement stable.
		Modalities:  []string{"text"},
		Temperature: sdk.Float(0.1),
		Messages: []sdk.ChatCompletionMessageParamUnion{
			sdk.SystemMessage(systemPrompt),
			sdk.UserMessage([]sdk.ChatCompletionContentPartUnionParam{
				sdk.TextContentPart(userPrompt),
				sdk.InputAudioContentPart(sdk.ChatCompletionContentPartInputAudioInputAudioParam{
					Data:   base64.StdEncoding.EncodeToString(req.WAVAudio),
					Format: speechEvalAudioFormat,
				}),
			}),
		},
	})
	if err != nil {
		return "", 0, 0, fmt.Errorf("failed to execute speech evaluation request: %w", err)
	}
	// The provider bills the request even when the answer is unusable, so the
	// usage is reported on the error paths too.
	promptTokens, completionTokens := uint32(resp.Usage.PromptTokens), uint32(resp.Usage.CompletionTokens)
	if len(resp.Choices) == 0 {
		return "", promptTokens, completionTokens, fmt.Errorf("no speech evaluation content found in response")
	}

	content := strings.TrimSpace(resp.Choices[0].Message.Content)
	if content == "" {
		return "", promptTokens, completionTokens, fmt.Errorf("the speech evaluation returned no verdict")
	}

	return content, promptTokens, completionTokens, nil
}

// resolveSpeechEvalModel prefers the configured examiner model.
func resolveSpeechEvalModel(service *insights.ServiceConfig) sdk.ChatModel {
	if service != nil {
		if model := strings.TrimSpace(service.GetOptionsString("speech_eval_model", "")); model != "" {
			return sdk.ChatModel(model)
		}
	}

	return defaultSpeechEvalModel
}
