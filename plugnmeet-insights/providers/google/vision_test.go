package google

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
	"google.golang.org/genai"
)

// visionRequest is the part of the generate request the image transcription sets.
type visionRequest struct {
	Contents []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text       string `json:"text"`
			InlineData struct {
				MimeType string `json:"mimeType"`
				Data     string `json:"data"`
			} `json:"inlineData"`
		} `json:"parts"`
	} `json:"contents"`
}

// newVisionTestProvider points a provider at a stub server answering with text.
func newVisionTestProvider(t *testing.T, serviceOptions map[string]interface{}, answer string, requests *[]visionRequest) *GoogleProvider {
	t.Helper()

	wantModel, err := resolveVisionModel(&insights.ServiceConfig{Options: serviceOptions})
	if err != nil {
		t.Fatalf("resolveVisionModel() error = %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/models/"+wantModel+":generateContent") {
			t.Errorf("request path = %q, want the model %q", r.URL.Path, wantModel)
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

		encoded, _ := json.Marshal(answer)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":` + string(encoded) +
			`}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2,"totalTokenCount":3}}`))
	}))
	t.Cleanup(server.Close)

	provider, err := NewProvider(context.Background(),
		&insights.ProviderAccount{
			Credentials: insights.CredentialsConfig{APIKey: "test-key"},
			Options:     map[string]interface{}{"endpoint": server.URL},
		},
		&insights.ServiceConfig{Options: serviceOptions},
		logrus.New().WithField("test", "google-vision"))
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}
	return provider.(*GoogleProvider)
}

func TestTranscribeImageSendsTheImageAndReadsTheAnswer(t *testing.T) {
	var requests []visionRequest
	provider := newVisionTestProvider(t, nil, "Fractions\n1/2 of a pie", &requests)

	image := []byte("\x89PNG\r\n\x1a\nimage-bytes")
	text, promptTokens, completionTokens, err := provider.TranscribeImage(context.Background(), image, "image/png")
	if err != nil {
		t.Fatalf("TranscribeImage() error = %v", err)
	}
	if text != "Fractions\n1/2 of a pie" {
		t.Errorf("text = %q, want the model answer", text)
	}
	if promptTokens != 1 || completionTokens != 2 {
		t.Errorf("tokens = (%d, %d), want the reported (1, 2)", promptTokens, completionTokens)
	}

	if len(requests) != 1 || len(requests[0].Contents) != 1 {
		t.Fatalf("requests = %+v, want one content", requests)
	}
	parts := requests[0].Contents[0].Parts
	if len(parts) != 2 {
		t.Fatalf("content parts = %d, want the instruction and the image", len(parts))
	}
	if parts[0].Text != insights.VisionTranscriptionInstruction {
		t.Errorf("first part = %q, want the shared vision instruction", parts[0].Text)
	}
	if parts[1].InlineData.MimeType != "image/png" {
		t.Errorf("mime type = %q, want image/png", parts[1].InlineData.MimeType)
	}
	decoded, err := base64.StdEncoding.DecodeString(parts[1].InlineData.Data)
	if err != nil {
		t.Fatalf("image data is not base64: %v", err)
	}
	if string(decoded) != string(image) {
		t.Error("the request did not carry the image bytes")
	}
}

func TestTranscribeImageUsesTheSummarizeModel(t *testing.T) {
	var requests []visionRequest
	provider := newVisionTestProvider(t, map[string]interface{}{"summarize_model": "gemini-custom-vision"}, "text", &requests)

	if _, _, _, err := provider.TranscribeImage(context.Background(), []byte("png"), "image/png"); err != nil {
		t.Fatalf("TranscribeImage() error = %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
}

func TestTranscribeImageKeepsTokensWithoutText(t *testing.T) {
	var requests []visionRequest
	provider := newVisionTestProvider(t, nil, "", &requests)

	_, promptTokens, completionTokens, err := provider.TranscribeImage(context.Background(), []byte("png"), "image/png")
	if err == nil {
		t.Fatal("an empty answer must be an error")
	}
	if promptTokens != 1 || completionTokens != 2 {
		t.Errorf("tokens = (%d, %d), want the reported (1, 2) even on error", promptTokens, completionTokens)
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
		wantErr bool
	}{
		{"defaults without a service", nil, defaultVisionModel, false},
		{"defaults without options", &insights.ServiceConfig{}, defaultVisionModel, false},
		{"prefers the vision model", &insights.ServiceConfig{Options: map[string]interface{}{"vision_model": "custom-vision", "summarize_model": "custom-summarize"}}, "custom-vision", false},
		{"falls back to the summarize model", &insights.ServiceConfig{Options: map[string]interface{}{"summarize_model": "custom-vision"}}, "custom-vision", false},
		{"ignores a blank summarize model", &insights.ServiceConfig{Options: map[string]interface{}{"summarize_model": "  "}}, defaultVisionModel, false},
		{"none disables image reading", &insights.ServiceConfig{Options: map[string]interface{}{"vision_model": " NONE ", "summarize_model": "custom-vision"}}, "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveVisionModel(tc.service)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveVisionModel() error = nil, want a disabled service to fail")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveVisionModel() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveVisionModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveSpeechEvalModel(t *testing.T) {
	tests := []struct {
		name    string
		service *insights.ServiceConfig
		want    string
		wantErr bool
	}{
		{"defaults without a service", nil, defaultSpeechEvalModel, false},
		{"defaults without options", &insights.ServiceConfig{}, defaultSpeechEvalModel, false},
		{"uses the speech eval model", &insights.ServiceConfig{Options: map[string]interface{}{"speech_eval_model": "custom-audio", "summarize_model": "custom-summarize"}}, "custom-audio", false},
		{"ignores a blank speech eval model", &insights.ServiceConfig{Options: map[string]interface{}{"speech_eval_model": "  "}}, defaultSpeechEvalModel, false},
		{"none disables speech evaluation", &insights.ServiceConfig{Options: map[string]interface{}{"speech_eval_model": "None"}}, "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSpeechEvalModel(tc.service)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveSpeechEvalModel() error = nil, want a disabled service to fail")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveSpeechEvalModel() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveSpeechEvalModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSpeechEvalUsageSplitsTheAudioModality(t *testing.T) {
	usage := speechEvalUsage(&genai.GenerateContentResponse{UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:        100,
		CachedContentTokenCount: 40,
		CandidatesTokenCount:    20,
		ThoughtsTokenCount:      5,
		PromptTokensDetails: []*genai.ModalityTokenCount{
			{Modality: genai.MediaModalityAudio, TokenCount: 70},
			{Modality: genai.MediaModalityText, TokenCount: 30},
		},
		CacheTokensDetails: []*genai.ModalityTokenCount{
			{Modality: genai.MediaModalityAudio, TokenCount: 40},
		},
	}})

	want := insights.SpeechEvalUsage{
		PromptTokens:             100,
		AudioPromptTokens:        70,
		CachedPromptTokens:       40,
		CachedAudioPromptTokens:  40,
		CompletionTokens:         25,
		ThinkingCompletionTokens: 5,
	}
	if usage != want {
		t.Errorf("speechEvalUsage() = %+v, want %+v", usage, want)
	}
	if usage.Total() != 125 {
		t.Errorf("Total() = %d, want 125", usage.Total())
	}
	if got := speechEvalUsage(nil); got.Total() != 0 {
		t.Errorf("speechEvalUsage(nil) = %+v, want no usage", got)
	}
}

func TestKnowledgeImageMimeType(t *testing.T) {
	if got := knowledgeImageMimeType(" image/webp "); got != "image/webp" {
		t.Errorf("knowledgeImageMimeType() = %q, want the declared type", got)
	}
	if got := knowledgeImageMimeType(""); got != "image/png" {
		t.Errorf("knowledgeImageMimeType(\"\") = %q, want image/png", got)
	}
}
