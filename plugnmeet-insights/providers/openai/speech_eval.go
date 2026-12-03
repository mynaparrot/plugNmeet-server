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
	// defaultSpeechEvalModel is the audio-input chat default of the examiner, kept
	// apart from the realtime and summarize models of the service.
	defaultSpeechEvalModel = sdk.ChatModel("gpt-audio-1.5")
	speechEvalAudioFormat  = "wav"
)

var _ insights.SpeechEvaluatorProvider = (*OpenAIProvider)(nil)

// EvaluateSpeech judges one participant utterance with the audio model.
func (p *OpenAIProvider) EvaluateSpeech(ctx context.Context, req insights.SpeechEvalRequest) (string, insights.SpeechEvalUsage, error) {
	return evaluateSpeech(ctx, p.openAiClient, p.service, req)
}

// evaluateSpeech sends the WAV inline and asks for the JSON verdict only.
func evaluateSpeech(ctx context.Context, client sdk.Client, service *insights.ServiceConfig, req insights.SpeechEvalRequest) (string, insights.SpeechEvalUsage, error) {
	if len(req.WAVAudio) == 0 {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("the audio is empty")
	}

	model, err := resolveSpeechEvalModel(service)
	if err != nil {
		return "", insights.SpeechEvalUsage{}, err
	}

	systemPrompt, userPrompt := insights.BuildSpeechEvalPrompt(req.Language, req.ExpectedText)
	resp, err := client.Chat.Completions.New(ctx, sdk.ChatCompletionNewParams{
		Model: model,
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
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("failed to execute speech evaluation request: %w", err)
	}
	// The provider bills the request even when the answer is unusable, so the
	// usage is reported on the error paths too.
	usage := speechEvalUsage(resp)
	if len(resp.Choices) == 0 {
		return "", usage, fmt.Errorf("no speech evaluation content found in response")
	}

	content := strings.TrimSpace(resp.Choices[0].Message.Content)
	if content == "" {
		return "", usage, fmt.Errorf("the speech evaluation returned no verdict")
	}

	return content, usage, nil
}

// resolveSpeechEvalModel reads the examiner model of the service.
func resolveSpeechEvalModel(service *insights.ServiceConfig) (sdk.ChatModel, error) {
	if insights.SpeechEvalDisabled(service) {
		return "", fmt.Errorf("speech evaluation is disabled by the speech_eval_model option")
	}
	if service != nil {
		if model := strings.TrimSpace(service.GetOptionsString("speech_eval_model", "")); model != "" {
			return sdk.ChatModel(model), nil
		}
	}

	return defaultSpeechEvalModel, nil
}

// speechEvalUsage reads the reported usage, keeping the audio and cache split so
// the call is priced at its own rates.
func speechEvalUsage(resp *sdk.ChatCompletion) insights.SpeechEvalUsage {
	if resp == nil {
		return insights.SpeechEvalUsage{}
	}

	prompt := clampTokens(resp.Usage.PromptTokens)
	audio := clampTokens(resp.Usage.PromptTokensDetails.AudioTokens)
	cached := clampTokens(resp.Usage.PromptTokensDetails.CachedTokens)

	// The system and text prompts precede the audio part, so only the cached
	// tokens past that text prefix are cached audio.
	var textPrompt uint32
	if prompt > audio {
		textPrompt = prompt - audio
	}
	var cachedAudio uint32
	if cached > textPrompt {
		cachedAudio = min(audio, cached-textPrompt)
	}

	return insights.SpeechEvalUsage{
		PromptTokens:             prompt,
		AudioPromptTokens:        audio,
		CachedPromptTokens:       cached,
		CachedAudioPromptTokens:  cachedAudio,
		CacheWritePromptTokens:   clampTokens(resp.Usage.PromptTokensDetails.CacheWriteTokens),
		CompletionTokens:         clampTokens(resp.Usage.CompletionTokens),
		ThinkingCompletionTokens: clampTokens(resp.Usage.CompletionTokensDetails.ReasoningTokens),
	}
}

func clampTokens(v int64) uint32 {
	if v <= 0 {
		return 0
	}
	return uint32(v)
}
