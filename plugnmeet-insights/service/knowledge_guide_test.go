package insightsservice

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	"github.com/mynaparrot/plugnmeet-insights/providers/fake"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
)

const (
	testKnowledgeGuideURL     = "https://docs.example.com/kb/fractions.pdf"
	testKnowledgeGuideSummary = "Fractions guide"
	testKnowledgeGuideValue   = `{"summary":"Fractions guide","topics":["fractions"],` +
		`"page_hints":[{"page":1,"hint":"Parts of a whole"}]}`

	testKnowledgeDecimalsURL     = "https://docs.example.com/kb/decimals.pdf"
	testKnowledgeDecimalsSummary = "Decimals guide"
)

// knowledgeGuideCache is an in-memory mcp.CacheStore for the guide tests.
type knowledgeGuideCache struct {
	mu    sync.Mutex
	docs  map[string]string
	meta  map[string]string
	jobs  map[string]string
	calls int
}

func newKnowledgeGuideCache() *knowledgeGuideCache {
	return &knowledgeGuideCache{docs: map[string]string{}, meta: map[string]string{}, jobs: map[string]string{}}
}

func (c *knowledgeGuideCache) SetAIKnowledgeDocument(_ context.Context, roomID, rawURL, value string, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.docs[insightsstore.AiAgentKnowledgeCacheKey(roomID, rawURL)] = value
	return nil
}

func (c *knowledgeGuideCache) GetAIKnowledgeDocument(_ context.Context, roomID, rawURL string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value, found := c.docs[insightsstore.AiAgentKnowledgeCacheKey(roomID, rawURL)]
	return value, found, nil
}

func (c *knowledgeGuideCache) SetAIKnowledgeMetadata(_ context.Context, roomID, rawURL, value string, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.meta[insightsstore.AiAgentKnowledgeMetadataCacheKey(roomID, rawURL)] = value
	return nil
}

func (c *knowledgeGuideCache) GetAIKnowledgeMetadata(_ context.Context, roomID, rawURL string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	value, found := c.meta[insightsstore.AiAgentKnowledgeMetadataCacheKey(roomID, rawURL)]
	return value, found, nil
}

func (c *knowledgeGuideCache) AcquireAIKnowledgeJobLock(_ context.Context, roomID, ownerToken string, _ time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, held := c.jobs[roomID]; held {
		return false, nil
	}
	c.jobs[roomID] = ownerToken
	return true, nil
}

func (c *knowledgeGuideCache) ReleaseAIKnowledgeJobLock(_ context.Context, roomID, ownerToken string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobs[roomID] == ownerToken {
		delete(c.jobs, roomID)
	}
	return nil
}

func (c *knowledgeGuideCache) IsAIKnowledgeJobRunning(_ context.Context, roomID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, running := c.jobs[roomID]
	return running, nil
}

func (c *knowledgeGuideCache) guideReads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *knowledgeGuideCache) setGuide(t *testing.T, roomID, value string) {
	t.Helper()
	if err := c.SetAIKnowledgeMetadata(context.Background(), roomID, testKnowledgeGuideURL, value, time.Hour); err != nil {
		t.Fatalf("caching the guide failed: %v", err)
	}
}

// setSourceGuide caches the guide of one source with the given summary.
func (c *knowledgeGuideCache) setSourceGuide(t *testing.T, roomID, rawURL, summary string) {
	t.Helper()
	value := `{"summary":"` + summary + `","topics":["fractions"]}`
	if err := c.SetAIKnowledgeMetadata(context.Background(), roomID, rawURL, value, time.Hour); err != nil {
		t.Fatalf("caching the guide of %s failed: %v", rawURL, err)
	}
}

// setDocument caches a ready document, which is what the observer looks for.
func (c *knowledgeGuideCache) setDocument(t *testing.T, roomID, rawURL string) {
	t.Helper()
	value := `{"url":"` + rawURL + `","text":"Fractions show parts of a whole.",` +
		`"fetched_at":"2026-01-01T00:00:00Z"}`
	if err := c.SetAIKnowledgeDocument(context.Background(), roomID, rawURL, value, time.Hour); err != nil {
		t.Fatalf("caching the document of %s failed: %v", rawURL, err)
	}
}

// guideInjections returns the knowledge guide contexts the session received.
func guideInjections(env *agentTestEnv) []fake.ContextText {
	var injected []fake.ContextText
	for _, context := range env.session.Contexts() {
		if strings.Contains(context.Text, knowledgeGuideContextSource) {
			injected = append(injected, context)
		}
	}
	return injected
}

func knowledgeGuideFeatures() *plugnmeet.InsightsAIAgentFeatures {
	return &plugnmeet.InsightsAIAgentFeatures{
		AllowWebFetch:        true,
		AllowedKnowledgeUrls: []string{testKnowledgeGuideURL},
	}
}

func knowledgeGuideRegistry(t *testing.T, cache mcp.CacheStore) *mcp.Registry {
	t.Helper()
	return mcp.BuildRoomToolRegistry(knowledgeGuideFeatures(), mcp.ToolDependencies{Cache: cache})
}

func TestStartupInstructionIncludesTheCachedGuide(t *testing.T) {
	cache := newKnowledgeGuideCache()
	cache.setGuide(t, "room-1", testKnowledgeGuideValue)
	reg := knowledgeGuideRegistry(t, cache)

	boundary := BoundaryConfig{
		AgentDisplayName: "Ms. Ava",
		Topic:            "Grade 4 Fractions",
		KnowledgeSources: knowledgeGuideFeatures().AllowedKnowledgeUrls,
	}
	boundary.KnowledgeGuide = reg.KnowledgeSourceGuide(context.Background(), "room-1")
	instruction := BuildLockedSystemInstruction(boundary)

	for _, want := range []string{
		"AI-GENERATED NAVIGATION HINTS",
		"NOT SOURCE TEXT",
		testKnowledgeGuideURL,
		"summary: " + testKnowledgeGuideSummary,
		"page 1: Parts of a whole",
	} {
		if !strings.Contains(instruction, want) {
			t.Errorf("the startup instruction is missing %q", want)
		}
	}
	if strings.Index(instruction, "AI-GENERATED NAVIGATION HINTS") < strings.Index(instruction, knowledgeSourcesHeader) {
		t.Error("the guide must follow the approved-source advertisement")
	}
}

func TestAIAgentDeliversANewGuideOnceWithoutAForcedReply(t *testing.T) {
	roomID := "room-" + t.Name()
	cache := newKnowledgeGuideCache()
	cache.setGuide(t, roomID, testKnowledgeGuideValue)

	// The guide appeared after the instruction was built.
	env := newAgentTestEnv(t, knowledgeGuideRegistry(t, cache), nil)
	env.agent.deliverKnowledgeGuide(env.agent.ctx)

	guides := 0
	for _, injected := range env.session.Contexts() {
		if !strings.Contains(injected.Text, knowledgeGuideContextSource) {
			continue
		}
		guides++
		if injected.TriggerResponse {
			t.Error("the guide must not force a spoken response")
		}
		for _, want := range []string{"AI-GENERATED NAVIGATION HINTS", testKnowledgeGuideURL, testKnowledgeGuideSummary} {
			if !strings.Contains(injected.Text, want) {
				t.Errorf("the injected guide is missing %q: %s", want, injected.Text)
			}
		}
	}
	if guides != 1 {
		t.Errorf("the guide was injected %d times, want once", guides)
	}
}

func TestAIAgentDoesNotRepeatTheStartupGuide(t *testing.T) {
	roomID := "room-" + t.Name()
	cache := newKnowledgeGuideCache()
	cache.setGuide(t, roomID, testKnowledgeGuideValue)

	reg := knowledgeGuideRegistry(t, cache)
	startupGuide := reg.KnowledgeSourceGuide(context.Background(), roomID)
	env := newAgentTestEnv(t, reg, func(args *aiAgentCoreArgs) {
		args.KnowledgeGuide = startupGuide
	})
	env.agent.deliverKnowledgeGuide(env.agent.ctx)

	for _, injected := range env.session.Contexts() {
		if strings.Contains(injected.Text, knowledgeGuideContextSource) {
			t.Errorf("an unchanged guide must not be re-sent: %s", injected.Text)
		}
	}
}

func TestAIAgentReconnectHandoffCarriesTheCachedGuide(t *testing.T) {
	roomID := "room-" + t.Name()
	cache := newKnowledgeGuideCache()
	cache.setGuide(t, roomID, testKnowledgeGuideValue)

	next := fake.NewSession()
	env := newAgentTestEnv(t, knowledgeGuideRegistry(t, cache), func(args *aiAgentCoreArgs) {
		args.NewSession = func(context.Context) (insights.RealtimeSession, error) { return next, nil }
	})

	env.session.Push(insights.RealtimeEvent{Type: insights.RealtimeEventGoAway})
	waitFor(t, func() bool { return env.agent.currentSession() == next }, "session replaced")

	waitFor(t, func() bool {
		for _, injected := range next.Contexts() {
			if strings.Contains(injected.Text, reconnectHandoffHeader) &&
				strings.Contains(injected.Text, "AI-GENERATED NAVIGATION HINTS") &&
				strings.Contains(injected.Text, testKnowledgeGuideSummary) {
				return true
			}
		}
		return false
	}, "the reconnect handoff carries the cached guide")

	handoffs := 0
	for _, injected := range next.Contexts() {
		if strings.Contains(injected.Text, reconnectHandoffHeader) {
			handoffs++
			if injected.TriggerResponse {
				t.Error("the reconnect handoff must not force a spoken response")
			}
		}
	}
	if handoffs != 1 {
		t.Errorf("the new session received %d handoffs, want one", handoffs)
	}
}

// TestAIAgentPrepareKnowledgeDeliversWarmupThenCompletedGuide locks in the two
// stages: the start unblocks on the first ready document and injects its guide,
// then the observer injects the completed guide once the parent job ended.
func TestAIAgentPrepareKnowledgeDeliversWarmupThenCompletedGuide(t *testing.T) {
	roomID := "room-" + t.Name()
	cache := newKnowledgeGuideCache()
	// The parent room job owns the ingestion; the session only observes it.
	if held, err := cache.AcquireAIKnowledgeJobLock(context.Background(), roomID, "parent", time.Hour); err != nil || !held {
		t.Fatalf("acquiring the parent knowledge job lock failed: held=%t err=%v", held, err)
	}
	cache.setDocument(t, roomID, testKnowledgeGuideURL)
	cache.setSourceGuide(t, roomID, testKnowledgeGuideURL, testKnowledgeGuideSummary)

	features := &plugnmeet.InsightsAIAgentFeatures{
		AllowWebFetch:        true,
		AllowedKnowledgeUrls: []string{testKnowledgeGuideURL, testKnowledgeDecimalsURL},
	}
	env := newAgentTestEnv(t, mcp.BuildRoomToolRegistry(features, mcp.ToolDependencies{Cache: cache}), nil)

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		env.agent.prepareKnowledge()
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("prepareKnowledge must unblock on the first ready document, not on the start timeout")
	}

	env.agent.stateMu.Lock()
	tool := env.agent.state.tool
	env.agent.stateMu.Unlock()
	if tool != "" {
		t.Errorf("tool status = %q after the start, want the prepare_knowledge status cleared", tool)
	}

	// Stage 1: the guide of the source that was ready when the agent started.
	warmup := guideInjections(env)
	if len(warmup) != 1 {
		t.Fatalf("warmup guide injections = %d, want the first document guide once", len(warmup))
	}
	if !strings.Contains(warmup[0].Text, testKnowledgeGuideSummary) {
		t.Errorf("the warmup guide is missing %q: %s", testKnowledgeGuideSummary, warmup[0].Text)
	}
	if strings.Contains(warmup[0].Text, testKnowledgeDecimalsSummary) {
		t.Error("the warmup guide must not carry a source that was not ready yet")
	}

	// Stage 2: the parent finishes the remaining source and releases the job.
	cache.setDocument(t, roomID, testKnowledgeDecimalsURL)
	cache.setSourceGuide(t, roomID, testKnowledgeDecimalsURL, testKnowledgeDecimalsSummary)
	if err := cache.ReleaseAIKnowledgeJobLock(context.Background(), roomID, "parent"); err != nil {
		t.Fatalf("releasing the parent knowledge job lock failed: %v", err)
	}

	waitFor(t, func() bool { return len(guideInjections(env)) == 2 }, "the completed guide")
	completed := guideInjections(env)
	for _, want := range []string{testKnowledgeGuideSummary, testKnowledgeDecimalsSummary} {
		if !strings.Contains(completed[1].Text, want) {
			t.Errorf("the completed guide is missing %q: %s", want, completed[1].Text)
		}
	}
	for _, injected := range completed {
		if injected.TriggerResponse {
			t.Error("a knowledge guide must not force a spoken response")
		}
	}
	if got := len(guideInjections(env)); got != 2 {
		t.Errorf("guide injections = %d, want the warmup and the completed guide", got)
	}
}

func TestAIAgentDeliversTheSameGuideOnlyOnce(t *testing.T) {
	roomID := "room-" + t.Name()
	cache := newKnowledgeGuideCache()
	cache.setGuide(t, roomID, testKnowledgeGuideValue)

	env := newAgentTestEnv(t, knowledgeGuideRegistry(t, cache), nil)
	env.agent.deliverKnowledgeGuide(env.agent.ctx)
	env.agent.deliverKnowledgeGuide(env.agent.ctx)

	if got := len(guideInjections(env)); got != 1 {
		t.Errorf("guide injections = %d, want the unchanged guide once", got)
	}
}

func TestKnowledgeSourceGuideReadsOnlyTheGuideCacheEntries(t *testing.T) {
	cache := newKnowledgeGuideCache()
	cache.setGuide(t, "room-1", testKnowledgeGuideValue)

	got := knowledgeGuideRegistry(t, cache).KnowledgeSourceGuide(context.Background(), "room-1")
	if !strings.Contains(got, testKnowledgeGuideSummary) {
		t.Fatalf("guide = %q, want the cached summary", got)
	}
	cache.mu.Lock()
	docs := len(cache.docs)
	cache.mu.Unlock()
	if docs != 0 {
		t.Error("reading the guide must not load a document")
	}
}
