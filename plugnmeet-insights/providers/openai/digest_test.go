package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/sirupsen/logrus"
)

// digestRequest is the part of the chat request the text digest sets.
type digestRequest struct {
	Model          string `json:"model"`
	ResponseFormat struct {
		Type string `json:"type"`
	} `json:"response_format"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// newDigestTestProvider points a provider at a stub server answering with text.
func newDigestTestProvider(t *testing.T, serviceOptions map[string]interface{}, answer string, requests *[]digestRequest) *OpenAIProvider {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("request path = %q, want /chat/completions", r.URL.Path)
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

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
			`"finish_reason":"stop","message":{"role":"assistant","content":` + quoteJSON(answer) +
			`}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`))
	}))
	t.Cleanup(server.Close)

	provider, err := NewProvider(context.Background(),
		testProviderAccount("sk-test", map[string]interface{}{"endpoint": server.URL}),
		&insights.ServiceConfig{Options: serviceOptions},
		logrus.New().WithField("test", "openai-digest"), nil)
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}

	return provider.(*OpenAIProvider)
}

func TestDigestTextSendsTheDocumentInJSONMode(t *testing.T) {
	var requests []digestRequest
	provider := newDigestTestProvider(t, nil, "  {\"summary\":\"Fractions.\"}  ", &requests)

	answer, promptTokens, completionTokens, err := provider.DigestText(context.Background(), "--- page 1 ---\nA part of a whole.")
	if err != nil {
		t.Fatalf("DigestText() error = %v", err)
	}
	if answer != `{"summary":"Fractions."}` {
		t.Errorf("answer = %q, want the trimmed model content", answer)
	}
	if promptTokens != 7 || completionTokens != 3 {
		t.Errorf("tokens = (%d, %d), want the reported (7, 3)", promptTokens, completionTokens)
	}

	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if requests[0].ResponseFormat.Type != "json_object" {
		t.Errorf("response_format = %q, want json_object", requests[0].ResponseFormat.Type)
	}
	if requests[0].Model != defaultVisionModel {
		t.Errorf("model = %q, want the provider default %q", requests[0].Model, defaultVisionModel)
	}
	if len(requests[0].Messages) != 2 {
		t.Fatalf("messages = %d, want the instruction and the document", len(requests[0].Messages))
	}

	var instruction string
	if err := json.Unmarshal(requests[0].Messages[0].Content, &instruction); err != nil {
		t.Fatalf("instruction is not a string: %v", err)
	}
	if instruction != insights.TextDigestInstruction {
		t.Error("the first message must be the shared digest instruction")
	}
	var document string
	if err := json.Unmarshal(requests[0].Messages[1].Content, &document); err != nil {
		t.Fatalf("document is not a string: %v", err)
	}
	if document != "--- page 1 ---\nA part of a whole." {
		t.Errorf("document = %q, want the supplied text verbatim", document)
	}
}

func TestDigestTextUsesTheSummarizeModel(t *testing.T) {
	var requests []digestRequest
	provider := newDigestTestProvider(t, map[string]interface{}{"summarize_model": "gpt-5.4-mini"}, "{}", &requests)

	if _, _, _, err := provider.DigestText(context.Background(), "A document."); err != nil {
		t.Fatalf("DigestText() error = %v", err)
	}
	if len(requests) != 1 || requests[0].Model != "gpt-5.4-mini" {
		t.Fatalf("requests = %+v, want the configured summarize model", requests)
	}
}

func TestDigestTextRejectsAnEmptyTextAndEmptyAnswer(t *testing.T) {
	var requests []digestRequest
	provider := newDigestTestProvider(t, nil, "   ", &requests)

	if _, _, _, err := provider.DigestText(context.Background(), "   "); err == nil {
		t.Fatal("an empty text must not reach the provider")
	}
	if len(requests) != 0 {
		t.Errorf("requests = %d, want none", len(requests))
	}
	if _, _, _, err := provider.DigestText(context.Background(), "A document."); err == nil {
		t.Fatal("an empty answer must be an error")
	}
}
