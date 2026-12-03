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
	// defaultVisionModel is the cheap multimodal chat default the summarizer uses.
	defaultVisionModel = sdk.ChatModelGPT5_4Mini
)

var _ insights.ImageTextProvider = (*OpenAIProvider)(nil)

// TranscribeImage reads one image with the vision model.
func (p *OpenAIProvider) TranscribeImage(ctx context.Context, image []byte, mimeType string) (string, uint32, uint32, error) {
	return transcribeImage(ctx, p.openAiClient, p.service, image, mimeType)
}

// transcribeImage sends the image inline and returns the model's plain text.
func transcribeImage(ctx context.Context, client sdk.Client, service *insights.ServiceConfig, image []byte, mimeType string) (string, uint32, uint32, error) {
	if len(image) == 0 {
		return "", 0, 0, fmt.Errorf("the image is empty")
	}

	resp, err := client.Chat.Completions.New(ctx, sdk.ChatCompletionNewParams{
		Model: resolveVisionModel(service),
		Messages: []sdk.ChatCompletionMessageParamUnion{
			sdk.UserMessage([]sdk.ChatCompletionContentPartUnionParam{
				sdk.TextContentPart(insights.VisionTranscriptionInstruction),
				sdk.ImageContentPart(sdk.ChatCompletionContentPartImageImageURLParam{
					URL: knowledgeImageDataURI(mimeType, image),
				}),
			}),
		},
	})
	if err != nil {
		return "", 0, 0, fmt.Errorf("failed to execute image transcription request: %w", err)
	}
	if len(resp.Choices) == 0 {
		return "", 0, 0, fmt.Errorf("no image transcription content found in response")
	}

	return strings.TrimSpace(resp.Choices[0].Message.Content), uint32(resp.Usage.PromptTokens), uint32(resp.Usage.CompletionTokens), nil
}

// resolveVisionModel prefers the configured summarize model, which already names
// a multimodal chat model for every deployment.
func resolveVisionModel(service *insights.ServiceConfig) string {
	if service != nil {
		if model := strings.TrimSpace(service.GetOptionsString("summarize_model", "")); model != "" {
			return model
		}
	}

	return defaultVisionModel
}

// knowledgeImageDataURI inlines the image so no upload is needed.
func knowledgeImageDataURI(mimeType string, image []byte) string {
	if mimeType = strings.TrimSpace(mimeType); mimeType == "" {
		mimeType = "image/png"
	}

	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(image)
}
