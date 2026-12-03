package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/sirupsen/logrus"
)

// digestRequest is the part of the generate request the text digest sets.
type digestRequest struct {
	SystemInstruction struct {
		Parts []struct {
			Text string `json:"text"`
		} `json:"parts"`
	} `json:"systemInstruction"`
	Contents []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text string `json:"text"`
		} `json:"parts"`
	} `json:"contents"`
	GenerationConfig struct {
		ResponseMIMEType string `json:"responseMimeType"`
	} `json:"generationConfig"`
}

// newDigestTestProvider points a provider at a stub server answering with text.
func newDigestTestProvider(t *testing.T, serviceOptions map[string]interface{}, answer string, requests *[]digestRequest) *GoogleProvider {
	t.Helper()

	wantModel := resolveDigestModel(&insights.ServiceConfig{Options: serviceOptions})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/models/"+wantModel+":generateContent") {
			t.Errorf("request path = %q, want the model %q", r.URL.Path, wantModel)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		var parsed digestRequest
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
		logrus.New().WithField("test", "google-digest"))
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}
	return provider.(*GoogleProvider)
}

func TestDigestTextSendsTheDocumentAsJSON(t *testing.T) {
	var requests []digestRequest
	provider := newDigestTestProvider(t, nil, "  {\"summary\":\"Fractions.\"}  ", &requests)

	answer, promptTokens, completionTokens, err := provider.DigestText(context.Background(), "--- page 1 ---\nA part of a whole.")
	if err != nil {
		t.Fatalf("DigestText() error = %v", err)
	}
	if answer != `{"summary":"Fractions."}` {
		t.Errorf("answer = %q, want the trimmed model content", answer)
	}
	if promptTokens != 1 || completionTokens != 2 {
		t.Errorf("tokens = (%d, %d), want the reported (1, 2)", promptTokens, completionTokens)
	}

	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if requests[0].GenerationConfig.ResponseMIMEType != "application/json" {
		t.Errorf("response mime type = %q, want application/json", requests[0].GenerationConfig.ResponseMIMEType)
	}
	if len(requests[0].SystemInstruction.Parts) != 1 ||
		requests[0].SystemInstruction.Parts[0].Text != insights.TextDigestInstruction {
		t.Error("the request must carry the shared digest instruction")
	}
	if len(requests[0].Contents) != 1 || len(requests[0].Contents[0].Parts) != 1 {
		t.Fatalf("contents = %+v, want the document only", requests[0].Contents)
	}
	if got := requests[0].Contents[0].Parts[0].Text; got != "--- page 1 ---\nA part of a whole." {
		t.Errorf("document = %q, want the supplied text verbatim", got)
	}
}

func TestDigestTextUsesTheSummarizeModel(t *testing.T) {
	var requests []digestRequest
	provider := newDigestTestProvider(t, map[string]interface{}{"summarize_model": "gemini-custom-summary"}, "{}", &requests)

	if _, _, _, err := provider.DigestText(context.Background(), "A document."); err != nil {
		t.Fatalf("DigestText() error = %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
}

func TestDigestTextRejectsAnEmptyTextAndEmptyAnswer(t *testing.T) {
	var requests []digestRequest
	provider := newDigestTestProvider(t, nil, "   ", &requests)

	if _, _, _, err := provider.DigestText(context.Background(), "\n  "); err == nil {
		t.Fatal("an empty text must not reach the provider")
	}
	if len(requests) != 0 {
		t.Errorf("requests = %d, want none", len(requests))
	}

	// An empty answer is an error, but the tokens the call spent are still returned.
	_, promptTokens, completionTokens, err := provider.DigestText(context.Background(), "A document.")
	if err == nil {
		t.Fatal("an empty answer must be an error")
	}
	if promptTokens != 1 || completionTokens != 2 {
		t.Errorf("tokens = (%d, %d), want the reported (1, 2) even on error", promptTokens, completionTokens)
	}
}
