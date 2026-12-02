package openai

import (
	"context"
	"fmt"
	"strings"

	"github.com/mynaparrot/plugnmeet-insights"
	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"
	"github.com/openai/openai-go/v3/shared/constant"
)

var _ insights.TextDigestProvider = (*OpenAIProvider)(nil)

// DigestText builds the navigation guide of one document in JSON mode.
func (p *OpenAIProvider) DigestText(ctx context.Context, text string) (string, error) {
	return digestText(ctx, p.openAiClient, p.service, text)
}

// digestText sends the shared guide instruction with the document text and
// returns the raw JSON answer, which the knowledge tools sanitize.
func digestText(ctx context.Context, client sdk.Client, service *insights.ServiceConfig, text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("the text is empty")
	}

	resp, err := client.Chat.Completions.New(ctx, sdk.ChatCompletionNewParams{
		Model: resolveVisionModel(service),
		Messages: []sdk.ChatCompletionMessageParamUnion{
			sdk.SystemMessage(insights.TextDigestInstruction),
			sdk.UserMessage(text),
		},
		ResponseFormat: sdk.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONObject: &shared.ResponseFormatJSONObjectParam{
				Type: constant.JSONObject("json_object"),
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to execute text digest request: %w", err)
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("no text digest content found in response")
	}

	content := strings.TrimSpace(resp.Choices[0].Message.Content)
	if content == "" {
		return "", fmt.Errorf("empty text digest content in response")
	}
	return content, nil
}
