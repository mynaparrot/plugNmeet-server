package insightsservice

import (
	"context"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
)

// textOnlyProvider is a provider without a vision model.
type textOnlyProvider struct{ insights.Provider }

// visionProvider adds the optional image transcription to a provider.
type visionProvider struct{ insights.Provider }

func (visionProvider) TranscribeImage(_ context.Context, image []byte, mimeType string) (string, error) {
	return "transcribed " + mimeType + " " + string(image), nil
}

func TestKnowledgeImageTranscriber(t *testing.T) {
	if transcriber := KnowledgeImageTranscriber(textOnlyProvider{}); transcriber != nil {
		t.Fatal("a provider without a vision model must not supply a transcriber")
	}

	transcriber := KnowledgeImageTranscriber(visionProvider{})
	if transcriber == nil {
		t.Fatal("a vision provider must supply a transcriber")
	}

	text, err := transcriber(context.Background(), []byte("png"), "image/png")
	if err != nil {
		t.Fatalf("transcriber returned %v", err)
	}
	if text != "transcribed image/png png" {
		t.Errorf("text = %q, want the provider answer", text)
	}
}
