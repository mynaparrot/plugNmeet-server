package mcp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const digestPageURL = "https://docs.example.com/kb/guide"

// digestCounter is a text digester that counts its calls.
type digestCounter struct {
	mu     sync.Mutex
	calls  int
	inputs []string
	answer string
	err    error
}

func (d *digestCounter) digest(_ context.Context, text string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.inputs = append(d.inputs, text)
	return d.answer, d.err
}

func (d *digestCounter) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

const digestTestAnswer = `{"summary":"A short guide to fractions.","topics":["fractions"],` +
	`"page_hints":[{"page":1,"hint":"What a fraction is"}]}`

// pagedKnowledgeResponse serves a one-page PDF-like text document.
func digestTextDeps(t *testing.T, cache CacheStore, digester TextDigester) ToolDependencies {
	t.Helper()
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	deps := testDeps()
	deps.Cache = cache
	deps.TextDigester = digester
	deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return knowledgeTextResponse(req, "Fractions show parts of a whole."), nil
	})}
	return deps
}

func TestKnowledgeIngestGeneratesAndCachesTheGuideOnce(t *testing.T) {
	cache := &fakeCache{}
	digester := &digestCounter{answer: digestTestAnswer}

	doc, err := BuildRoomToolRegistry(fullFeatures(), digestTextDeps(t, cache, digester.digest)).
		knowledge.ingest(context.Background(), "room-1", digestPageURL)
	if err != nil || doc == nil {
		t.Fatalf("ingest = (%v, %v)", doc, err)
	}
	if digester.callCount() != 1 {
		t.Fatalf("digest calls = %d, want one", digester.callCount())
	}
	if !strings.Contains(digester.inputs[0], "Fractions show parts of a whole.") {
		t.Errorf("the guide was not built from the document text: %q", digester.inputs[0])
	}

	guide := cachedKnowledgeGuide(context.Background(), cache, "room-1", digestPageURL)
	if guide == nil || guide.Summary != "A short guide to fractions." || len(guide.PageHints) != 0 {
		t.Fatalf("cached guide = %+v, want the sanitized answer", guide)
	}

	// A later job over the same cache reuses the document and its guide.
	if _, err := BuildRoomToolRegistry(fullFeatures(), digestTextDeps(t, cache, digester.digest)).
		knowledge.ingest(context.Background(), "room-1", digestPageURL); err != nil {
		t.Fatalf("second ingest failed: %v", err)
	}
	if digester.callCount() != 1 {
		t.Errorf("digest calls = %d, want the cached guide to skip the model", digester.callCount())
	}
}

func TestKnowledgeIngestGeneratesTheGuideOfACachedDocument(t *testing.T) {
	cache := &fakeCache{}
	ctx := context.Background()
	// An entry cached before guides existed: the text is there, the guide is not.
	doc := &cachedDocument{
		URL:           digestPageURL,
		Text:          "--- page 1 ---\nFractions show parts of a whole.",
		PagesTotal:    1,
		PagesIngested: 1,
		FetchedAt:     time.Now().UTC(),
	}
	encoded, _ := json.Marshal(doc)
	if err := cache.SetAIKnowledgeDocument(ctx, "room-1", digestPageURL, string(encoded), time.Hour); err != nil {
		t.Fatal(err)
	}

	digester := &digestCounter{answer: digestTestAnswer}
	ingested, err := BuildRoomToolRegistry(fullFeatures(), digestTextDeps(t, cache, digester.digest)).
		knowledge.ingest(ctx, "room-1", digestPageURL)
	if err != nil || ingested == nil || ingested.Text != doc.Text {
		t.Fatalf("ingest = (%+v, %v), want the cached document", ingested, err)
	}
	if digester.callCount() != 1 {
		t.Fatalf("digest calls = %d, want one", digester.callCount())
	}
	if !strings.Contains(digester.inputs[0], "--- page 1 ---") {
		t.Errorf("the real page marker must reach the model: %q", digester.inputs[0])
	}
	guide := cachedKnowledgeGuide(ctx, cache, "room-1", digestPageURL)
	if guide == nil || len(guide.PageHints) != 1 || guide.PageHints[0].Page != 1 {
		t.Fatalf("cached guide = %+v, want the page hint", guide)
	}
}

func TestKnowledgeIngestSkipsTheGuideWithoutADigester(t *testing.T) {
	cache := &fakeCache{}
	doc, err := BuildRoomToolRegistry(fullFeatures(), digestTextDeps(t, cache, nil)).
		knowledge.ingest(context.Background(), "room-1", digestPageURL)
	if err != nil || doc == nil {
		t.Fatalf("ingest = (%v, %v), want the document", doc, err)
	}
	if guide := cachedKnowledgeGuide(context.Background(), cache, "room-1", digestPageURL); guide != nil {
		t.Errorf("guide = %+v, want nothing without a digester", guide)
	}
}

func TestKnowledgeIngestKeepsTheDocumentWhenTheGuideFails(t *testing.T) {
	tests := []struct {
		name   string
		answer string
		err    error
	}{
		{"model error", "", context.DeadlineExceeded},
		{"unusable answer", "I cannot summarize this.", nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			cache := &fakeCache{}
			digester := &digestCounter{answer: tc.answer, err: tc.err}

			deps := digestTextDeps(t, cache, digester.digest)
			deps.Logger = logrus.NewEntry(logger)
			doc, err := BuildRoomToolRegistry(fullFeatures(), deps).
				knowledge.ingest(context.Background(), "room-1", digestPageURL)
			if err != nil || doc == nil || doc.Text == "" {
				t.Fatalf("ingest = (%+v, %v), want the document anyway", doc, err)
			}
			if doc.Text != "Fractions show parts of a whole." {
				t.Errorf("the document text changed: %q", doc.Text)
			}
			if guide := cachedKnowledgeGuide(context.Background(), cache, "room-1", digestPageURL); guide != nil {
				t.Errorf("guide = %+v, want nothing stored", guide)
			}

			var debugged bool
			for _, entry := range hook.AllEntries() {
				if entry.Level == logrus.DebugLevel && strings.HasPrefix(entry.Message, "ai agent knowledge guide") {
					debugged = true
				}
				if entry.Level <= logrus.WarnLevel {
					t.Errorf("a failed guide must not warn: %s", entry.Message)
				}
			}
			if !debugged {
				t.Error("the failed guide was not logged at Debug")
			}
		})
	}
}

func TestKnowledgeIngestCachesTheGuideOutsideTheDocument(t *testing.T) {
	cache := &fakeCache{}
	digester := &digestCounter{answer: digestTestAnswer}

	doc, err := BuildRoomToolRegistry(fullFeatures(), digestTextDeps(t, cache, digester.digest)).
		knowledge.ingest(context.Background(), "room-1", digestPageURL)
	if err != nil || doc == nil {
		t.Fatalf("ingest = (%v, %v)", doc, err)
	}
	raw, found, _ := cache.GetAIKnowledgeMetadata(context.Background(), "room-1", digestPageURL)
	if !found {
		t.Fatal("the guide must live in its own cache entry")
	}
	guide := &knowledgeGuide{}
	if err := json.Unmarshal([]byte(raw), guide); err != nil {
		t.Fatalf("the metadata entry is not compact json: %v", err)
	}
	if strings.Contains(raw, "Fractions show parts of a whole.") {
		t.Error("the metadata entry must not copy the document text")
	}
}
