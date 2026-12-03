package google

import (
	"context"
	"fmt"
	"strings"

	"github.com/mynaparrot/plugnmeet-insights"
	"google.golang.org/genai"
)

const (
	// defaultVisionModel is the cheap multimodal model the translation default already uses.
	defaultVisionModel = "gemini-3.1-flash-lite"
)

var _ insights.ImageTextProvider = (*GoogleProvider)(nil)

// TranscribeImage reads one image with the vision model.
func (p *GoogleProvider) TranscribeImage(ctx context.Context, image []byte, mimeType string) (string, uint32, uint32, error) {
	return transcribeImage(ctx, p.client, p.service, image, mimeType)
}

// transcribeImage sends the image inline and returns the model's plain text.
func transcribeImage(ctx context.Context, client *genai.Client, service *insights.ServiceConfig, image []byte, mimeType string) (string, uint32, uint32, error) {
	if len(image) == 0 {
		return "", 0, 0, fmt.Errorf("the image is empty")
	}

	model, err := resolveVisionModel(service)
	if err != nil {
		return "", 0, 0, err
	}

	resp, err := client.Models.GenerateContent(ctx, model,
		[]*genai.Content{genai.NewContentFromParts([]*genai.Part{
			genai.NewPartFromText(insights.VisionTranscriptionInstruction),
			genai.NewPartFromBytes(image, knowledgeImageMimeType(mimeType)),
		}, genai.RoleUser)}, nil)
	promptTokens, completionTokens := tokenUsage(resp)
	if err != nil {
		return "", promptTokens, completionTokens, fmt.Errorf("failed to execute image transcription request: %w", err)
	}

	text := responseText(resp)
	if text == "" {
		return "", promptTokens, completionTokens, fmt.Errorf("no image transcription content found in response")
	}

	return text, promptTokens, completionTokens, nil
}

// tokenUsage reads the reported tokens, zero when the response carries none.
func tokenUsage(resp *genai.GenerateContentResponse) (promptTokens, completionTokens uint32) {
	if resp == nil || resp.UsageMetadata == nil {
		return 0, 0
	}
	return tokenCount(resp.UsageMetadata.PromptTokenCount), tokenCount(resp.UsageMetadata.CandidatesTokenCount)
}

// resolveVisionModel reads the image model of the service: the dedicated vision
// model first, then the summarize model, which already names a multimodal chat
// model for every deployment.
func resolveVisionModel(service *insights.ServiceConfig) (string, error) {
	if insights.VisionDisabled(service) {
		return "", fmt.Errorf("image reading is disabled by the vision_model option")
	}
	if model := strings.TrimSpace(serviceOptionString(service, "vision_model", "")); model != "" {
		return model, nil
	}
	if model := strings.TrimSpace(serviceOptionString(service, "summarize_model", "")); model != "" {
		return model, nil
	}

	return defaultVisionModel, nil
}

// resolveDigestModel reads the text model of the knowledge guide. It never looks
// at the vision model: the guide is built from text, so disabling image reading
// must not disable it.
func resolveDigestModel(service *insights.ServiceConfig) string {
	if model := strings.TrimSpace(serviceOptionString(service, "summarize_model", "")); model != "" {
		return model
	}

	return defaultVisionModel
}

// knowledgeImageMimeType keeps a declared image mime type, which Gemini checks
// against the bytes.
func knowledgeImageMimeType(mimeType string) string {
	if mimeType = strings.TrimSpace(mimeType); mimeType != "" {
		return mimeType
	}

	return "image/png"
}
