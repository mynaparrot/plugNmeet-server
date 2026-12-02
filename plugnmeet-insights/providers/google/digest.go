package google

import (
	"context"
	"fmt"
	"strings"

	"github.com/mynaparrot/plugnmeet-insights"
	"google.golang.org/genai"
)

var _ insights.TextDigestProvider = (*GoogleProvider)(nil)

// DigestText builds the navigation guide of one document as JSON.
func (p *GoogleProvider) DigestText(ctx context.Context, text string) (string, error) {
	return digestText(ctx, p.client, p.service, text)
}

// digestText sends the shared guide instruction with the document text and
// returns the raw JSON answer, which the knowledge tools sanitize.
func digestText(ctx context.Context, client *genai.Client, service *insights.ServiceConfig, text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("the text is empty")
	}

	resp, err := client.Models.GenerateContent(ctx, resolveVisionModel(service),
		[]*genai.Content{genai.NewContentFromText(text, genai.RoleUser)},
		&genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{Parts: []*genai.Part{genai.NewPartFromText(insights.TextDigestInstruction)}},
			ResponseMIMEType:  "application/json",
		})
	if err != nil {
		return "", fmt.Errorf("failed to execute text digest request: %w", err)
	}

	content := responseText(resp)
	if content == "" {
		return "", fmt.Errorf("empty text digest content in response")
	}
	return content, nil
}
