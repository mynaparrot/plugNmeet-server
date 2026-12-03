package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/sirupsen/logrus"
)

// visionRequest is the part of the chat request the image transcription sets.
type visionRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		} `json:"content"`
	} `json:"messages"`
}

// newVisionTestProvider points a provider at a stub server answering with text.
func newVisionTestProvider(t *testing.T, serviceOptions map[string]interface{}, answer string, requests *[]visionRequest) *OpenAIProvider {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("request path = %q, want /chat/completions", r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		var parsed visionRequest
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Errorf("request body is not json: %v", err)
		}
		*requests = append(*requests, parsed)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
			`"finish_reason":"stop","message":{"role":"assistant","content":` + quoteJSON(answer) +
			`}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`))
	}))
	t.Cleanup(server.Close)

	provider, err := NewProvider(context.Background(),
		testProviderAccount("sk-test", map[string]interface{}{"endpoint": server.URL}),
		&insights.ServiceConfig{Options: serviceOptions},
		logrus.New().WithField("test", "openai-vision"), nil)
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}

	return provider.(*OpenAIProvider)
}

func quoteJSON(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestTranscribeImageSendsTheImageAndReadsTheAnswer(t *testing.T) {
	var requests []visionRequest
	provider := newVisionTestProvider(t, nil, "  Fractions\n1/2 of a pie  ", &requests)

	image := []byte("\x89PNG\r\n\x1a\nimage-bytes")
	text, promptTokens, completionTokens, err := provider.TranscribeImage(context.Background(), image, "image/png")
	if err != nil {
		t.Fatalf("TranscribeImage() error = %v", err)
	}
	if text != "Fractions\n1/2 of a pie" {
		t.Errorf("text = %q, want the trimmed answer", text)
	}
	if promptTokens != 7 || completionTokens != 3 {
		t.Errorf("tokens = (%d, %d), want the reported (7, 3)", promptTokens, completionTokens)
	}

	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if requests[0].Model != defaultVisionModel {
		t.Errorf("model = %q, want the vision default %q", requests[0].Model, defaultVisionModel)
	}

	parts := requests[0].Messages[0].Content
	if len(parts) != 2 {
		t.Fatalf("content parts = %d, want the instruction and the image", len(parts))
	}
	if parts[0].Type != "text" || parts[0].Text != insights.VisionTranscriptionInstruction {
		t.Errorf("first part = %+v, want the shared vision instruction", parts[0])
	}
	if parts[1].Type != "image_url" {
		t.Fatalf("second part = %+v, want the image", parts[1])
	}

	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(parts[1].ImageURL.URL, prefix) {
		t.Fatalf("image url = %q, want a png data uri", parts[1].ImageURL.URL)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(parts[1].ImageURL.URL, prefix))
	if err != nil {
		t.Fatalf("image data is not base64: %v", err)
	}
	if string(decoded) != string(image) {
		t.Error("the request did not carry the image bytes")
	}
}

func TestTranscribeImageUsesTheSummarizeModel(t *testing.T) {
	var requests []visionRequest
	provider := newVisionTestProvider(t, map[string]interface{}{"summarize_model": "gpt-5.4-mini"}, "text", &requests)

	if _, _, _, err := provider.TranscribeImage(context.Background(), []byte("png"), "image/png"); err != nil {
		t.Fatalf("TranscribeImage() error = %v", err)
	}
	if len(requests) != 1 || requests[0].Model != "gpt-5.4-mini" {
		t.Fatalf("requests = %+v, want the configured summarize model", requests)
	}
}

func TestTranscribeImageRejectsAnEmptyImage(t *testing.T) {
	var requests []visionRequest
	provider := newVisionTestProvider(t, nil, "text", &requests)

	if _, _, _, err := provider.TranscribeImage(context.Background(), nil, "image/png"); err == nil {
		t.Fatal("an empty image must not reach the provider")
	}
	if len(requests) != 0 {
		t.Errorf("requests = %d, want none", len(requests))
	}
}

func TestResolveVisionModel(t *testing.T) {
	tests := []struct {
		name    string
		service *insights.ServiceConfig
		want    string
	}{
		{"defaults without a service", nil, defaultVisionModel},
		{"defaults without options", &insights.ServiceConfig{}, defaultVisionModel},
		{"uses the summarize model", &insights.ServiceConfig{Options: map[string]interface{}{"summarize_model": "custom-vision"}}, "custom-vision"},
		{"ignores a blank summarize model", &insights.ServiceConfig{Options: map[string]interface{}{"summarize_model": "  "}}, defaultVisionModel},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveVisionModel(tc.service); got != tc.want {
				t.Errorf("resolveVisionModel() = %q, want %q", got, tc.want)
			}
		})
	}
}
