package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const pagedKnowledgeURL = "https://docs.example.com/kb/pages.pdf"

type knowledgePageResult struct {
	Matched       *bool  `json:"matched"`
	Page          int    `json:"page"`
	Error         string `json:"error"`
	Content       string `json:"content"`
	PagesTotal    int    `json:"pages_total"`
	PagesIngested int    `json:"pages_ingested"`
}

func cachedKnowledgeRegistry(t *testing.T, doc *cachedDocument) (*Executor, *fakeCache) {
	t.Helper()
	cache := &fakeCache{}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("document is not json: %v", err)
	}
	if err := cache.SetAIKnowledgeDocument(context.Background(), "room-1", doc.URL, string(encoded), time.Hour); err != nil {
		t.Fatalf("caching the document failed: %v", err)
	}
	return NewExecutor(ExecutorOptions{Registry: guideTestRegistry(t, cache, doc.URL)}), cache
}

func executeKnowledgePage(t *testing.T, exec *Executor, argsJSON string) knowledgePageResult {
	t.Helper()
	res := exec.Execute(context.Background(), ToolCall{
		CallID:    "call-1",
		RoomID:    "room-1",
		SessionID: "s1",
		ToolName:  ToolFetchExternalKnowledge,
		ArgsJSON:  argsJSON,
	})
	if res.IsError {
		t.Fatalf("the page request failed: %s", res.OutputJSON)
	}
	out := knowledgePageResult{}
	if err := json.Unmarshal([]byte(res.OutputJSON), &out); err != nil {
		t.Fatalf("result is not json: %v", err)
	}
	return out
}

func pagedTestDocument() *cachedDocument {
	return &cachedDocument{
		URL:           pagedKnowledgeURL,
		Text:          "--- page 1 ---\nFractions are parts of a whole.\n--- page 2 ---\nDenominators count the equal parts.",
		PagesTotal:    3,
		PagesIngested: 2,
	}
}

func TestFetchExternalKnowledgeReturnsOnePage(t *testing.T) {
	doc := pagedTestDocument()
	exec, _ := cachedKnowledgeRegistry(t, doc)

	out := executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":2}`, pagedKnowledgeURL))
	if out.Page != 2 {
		t.Errorf("page = %d, want 2", out.Page)
	}
	if !strings.HasPrefix(out.Content, untrustedDocumentHeader+"\n") ||
		!strings.Contains(out.Content, "--- page 2 ---\nDenominators count the equal parts.") {
		t.Errorf("page 2 (with its marker) is missing: %s", out.Content)
	}
	if strings.Contains(out.Content, "Fractions are parts of a whole.") {
		t.Error("page 1 must not leak into page 2")
	}
	if out.PagesTotal != 3 || out.PagesIngested != 2 {
		t.Errorf("pages = %d/%d, want 3/2", out.PagesIngested, out.PagesTotal)
	}
}

func TestFetchExternalKnowledgeSearchesInsideOnePage(t *testing.T) {
	exec, _ := cachedKnowledgeRegistry(t, pagedTestDocument())

	out := executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":2,"query":"denominators"}`, pagedKnowledgeURL))
	if out.Matched == nil || !*out.Matched {
		t.Fatalf("matched = %v, want true", out.Matched)
	}
	if !strings.Contains(out.Content, "Denominators count the equal parts.") || !strings.Contains(out.Content, "--- page 2 ---") {
		t.Errorf("the page excerpt is missing: %s", out.Content)
	}
	if strings.Contains(out.Content, "Fractions are parts of a whole.") {
		t.Error("a page query must not reach another page")
	}

	// A term of another page does not match here, so the page opening comes back.
	out = executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":2,"query":"fractions"}`, pagedKnowledgeURL))
	if out.Matched == nil || *out.Matched {
		t.Fatalf("matched = %v, want false", out.Matched)
	}
	if !strings.Contains(out.Content, "--- page 2 ---") || !strings.Contains(out.Content, "Denominators count the equal parts.") {
		t.Errorf("a missed page query must return the page opening: %s", out.Content)
	}
	if strings.Contains(out.Content, "Fractions are parts of a whole.") {
		t.Error("a missed page query must stay inside the page")
	}
}

func TestFetchExternalKnowledgePageNotIngested(t *testing.T) {
	exec, cache := cachedKnowledgeRegistry(t, pagedTestDocument())

	out := executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":3}`, pagedKnowledgeURL))
	if !strings.Contains(out.Error, "page 3 is not available") {
		t.Errorf("error = %q, want a clear page message", out.Error)
	}
	if out.PagesTotal != 3 || out.PagesIngested != 2 {
		t.Errorf("pages = %d/%d, want the metadata of 3/2", out.PagesIngested, out.PagesTotal)
	}
	if out.Content != "" {
		t.Errorf("an unavailable page must not return content: %s", out.Content)
	}

	// Reading a page never mutates the cached document.
	encoded, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "room-1", pagedKnowledgeURL)
	if !found {
		t.Fatal("the document must stay cached")
	}
	cached := cachedDocument{}
	if err := json.Unmarshal([]byte(encoded), &cached); err != nil {
		t.Fatalf("cached document is not json: %v", err)
	}
	if cached.Text != pagedTestDocument().Text {
		t.Error("the cached document text changed")
	}
}

func TestFetchExternalKnowledgePageOfAnImage(t *testing.T) {
	doc := &cachedDocument{
		URL:           "https://docs.example.com/kb/fractions.png",
		Text:          "1/2 of a pie",
		PagesTotal:    1,
		PagesIngested: 1,
		OCRPages:      1,
	}
	exec, _ := cachedKnowledgeRegistry(t, doc)

	out := executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":1}`, doc.URL))
	if !strings.Contains(out.Content, "1/2 of a pie") {
		t.Errorf("the image transcription is missing: %s", out.Content)
	}
	if out.PagesTotal != 1 || out.PagesIngested != 1 {
		t.Errorf("pages = %d/%d, want 1/1", out.PagesIngested, out.PagesTotal)
	}
	if strings.Contains(out.Content, "--- page") {
		t.Error("an image has no page marker")
	}

	out = executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":2}`, doc.URL))
	if !strings.Contains(out.Error, "page 2 is not available") {
		t.Errorf("error = %q, want a clear page message", out.Error)
	}
}

func TestFetchExternalKnowledgePageWithoutPages(t *testing.T) {
	doc := &cachedDocument{URL: "https://docs.example.com/kb/plain.txt", Text: "Plain text without pages."}
	exec, _ := cachedKnowledgeRegistry(t, doc)

	out := executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q,"page":1}`, doc.URL))
	if !strings.Contains(out.Error, "no pages") {
		t.Errorf("error = %q, want a no-pages message", out.Error)
	}
	if out.Content != "" {
		t.Errorf("a source without pages must not return page content: %s", out.Content)
	}
}

func TestFetchExternalKnowledgeWithoutPageKeepsTheDefault(t *testing.T) {
	exec, _ := cachedKnowledgeRegistry(t, pagedTestDocument())

	out := executeKnowledgePage(t, exec, fmt.Sprintf(`{"url":%q}`, pagedKnowledgeURL))
	if out.Page != 0 || out.Error != "" || out.Matched != nil {
		t.Errorf("unexpected page result %+v", out)
	}
	if !strings.Contains(out.Content, "Fractions are parts of a whole.") ||
		!strings.Contains(out.Content, "Denominators count the equal parts.") {
		t.Errorf("the default response must return the whole text: %s", out.Content)
	}
}
