package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// knowledgeResult is the model-facing result of the knowledge tool.
type knowledgeResult struct {
	URL       string `json:"url"`
	Status    string `json:"status"`
	Untrusted bool   `json:"untrusted"`
	Matched   *bool  `json:"matched"`
	Truncated bool   `json:"truncated"`
	Content   string `json:"content"`
}

func TestKnowledgePrefetchLogsStartedReadyAndFailed(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const (
		readyURL  = "https://docs.example.com/kb/ready"
		failedURL = "https://docs.example.com/kb/broken"
	)
	logger, hook := logtest.NewNullLogger()
	deps := testDeps()
	deps.Logger = logrus.NewEntry(logger)
	deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/kb/broken" {
			return nil, errors.New("the server is down")
		}
		return knowledgeTextResponse(req, "A part of a whole."), nil
	})}
	features := fullFeatures()
	features.AllowedKnowledgeUrls = []string{readyURL, failedURL}
	reg := BuildRoomToolRegistry(features, deps)

	reg.PrefetchKnowledge(context.Background(), "room-1")

	started := prefetchLogEntry(t, hook, logrus.InfoLevel, "ai agent knowledge prefetch started")
	if got := started.Data["room_id"]; got != "room-1" {
		t.Errorf("started room_id = %v, want room-1", got)
	}
	if got := started.Data["sources"]; got != 2 {
		t.Errorf("started sources = %v, want 2", got)
	}

	ready := prefetchLogEntry(t, hook, logrus.InfoLevel, "ai agent knowledge source ready")
	if got := ready.Data["url"]; got != readyURL {
		t.Errorf("ready url = %v, want %s", got, readyURL)
	}
	if got := ready.Data["room_id"]; got != "room-1" {
		t.Errorf("ready room_id = %v, want room-1", got)
	}
	if truncated, ok := ready.Data["truncated"].(bool); !ok || truncated {
		t.Errorf("ready truncated = %v, want a false bool", ready.Data["truncated"])
	}
	if ms, ok := ready.Data["durationMs"].(int64); !ok || ms < 0 {
		t.Errorf("ready durationMs = %v, want a measured duration", ready.Data["durationMs"])
	}
	if _, ok := ready.Data["pages_total"]; ok {
		t.Error("a text source must not report pages")
	}

	failed := prefetchLogEntry(t, hook, logrus.WarnLevel, "ai agent knowledge prefetch failed")
	if got := failed.Data["url"]; got != failedURL {
		t.Errorf("failure url = %v, want %s", got, failedURL)
	}
	if got := failed.Data["room_id"]; got != "room-1" {
		t.Errorf("failure room_id = %v, want room-1", got)
	}
	if failed.Data["error"] == nil {
		t.Error("the failure event must carry the error")
	}
	if got := countLogMessage(hook, "ai agent knowledge prefetch failed"); got != 1 {
		t.Errorf("the prefetch failure was logged %d times, want one", got)
	}
}

// prefetchLogEntry returns the only entry of that level carrying the message.
func prefetchLogEntry(t *testing.T, hook *logtest.Hook, level logrus.Level, message string) *logrus.Entry {
	t.Helper()
	var found *logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message != message || entry.Level != level {
			continue
		}
		if found != nil {
			t.Fatalf("%q was logged more than once at %s", message, level)
		}
		found = entry
	}
	if found == nil {
		t.Fatalf("%q was not logged at %s", message, level)
	}
	return found
}

func countLogMessage(hook *logtest.Hook, message string) int {
	count := 0
	for _, entry := range hook.AllEntries() {
		if entry.Message == message {
			count++
		}
	}
	return count
}

func TestKnowledgeToolAnswersPreparingWhileASourceLoads(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const pageURL = "https://docs.example.com/kb/cold"
	gated := &gatedTransport{release: make(chan struct{})}
	cache := &fakeCache{}
	deps := testDeps()
	deps.Cache = cache
	deps.HTTPClient = &http.Client{Transport: gated}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)
	reg.knowledge.wait = 20 * time.Millisecond
	exec := NewExecutor(ExecutorOptions{Registry: reg})

	out := runKnowledgeCall(t, exec, "s1", fmt.Sprintf(`{"url":%q}`, pageURL))
	if out.Status != knowledgeStatusPreparing || out.URL != pageURL {
		t.Fatalf("result = %+v, want the url with status preparing", out)
	}

	close(gated.release)

	deadline := time.Now().Add(2 * time.Second)
	for {
		out = runKnowledgeCall(t, exec, "s1", fmt.Sprintf(`{"url":%q}`, pageURL))
		if out.Status == knowledgeStatusReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source never became ready: %+v", out)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(out.Content, "A part of a whole.") {
		t.Errorf("the loaded document is missing: %s", out.Content)
	}
	if gated.calls.Load() != 1 {
		t.Errorf("dialled %d times, want one ingestion", gated.calls.Load())
	}
}

func TestKnowledgeJobsShareOneFetchPerRoomURL(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const pageURL = "https://docs.example.com/kb/shared"
	gated := &gatedTransport{release: make(chan struct{})}
	deps := testDeps()
	deps.HTTPClient = &http.Client{Transport: gated}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)
	exec := NewExecutor(ExecutorOptions{Registry: reg})

	results := make([]ToolResult, 3)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = knowledgeToolCall(exec, fmt.Sprintf("s%d", i), fmt.Sprintf(`{"url":%q}`, pageURL))
		}(i)
	}

	waitForKnowledgeCalls(t, &gated.calls, 1)
	close(gated.release)
	wg.Wait()

	if gated.calls.Load() != 1 {
		t.Errorf("dialled %d times, want the callers to share one ingestion", gated.calls.Load())
	}
	for i, res := range results {
		if out := parseKnowledgeResult(t, res); out.Status != knowledgeStatusReady {
			t.Errorf("caller %d status = %q, want ready", i, out.Status)
		}
	}
}

func TestKnowledgeJobsAreBoundedByConcurrency(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	counting := &countingTransport{delay: 30 * time.Millisecond}
	deps := testDeps()
	deps.HTTPClient = &http.Client{Transport: counting}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)
	exec := NewExecutor(ExecutorOptions{Registry: reg})

	urls := []string{
		"https://docs.example.com/kb/a",
		"https://docs.example.com/kb/b",
		"https://docs.example.com/kb/c",
		"https://docs.example.com/kb/d",
	}

	results := make([]ToolResult, len(urls))
	var wg sync.WaitGroup
	for i, rawURL := range urls {
		wg.Add(1)
		go func(i int, rawURL string) {
			defer wg.Done()
			results[i] = knowledgeToolCall(exec, fmt.Sprintf("s%d", i), fmt.Sprintf(`{"url":%q}`, rawURL))
		}(i, rawURL)
	}
	wg.Wait()

	counting.mu.Lock()
	calls, peak := counting.calls, counting.peak
	counting.mu.Unlock()

	if calls != len(urls) {
		t.Errorf("dialled %d times, want %d", calls, len(urls))
	}
	if peak > knowledgeJobConcurrency {
		t.Errorf("%d ingestions ran at once, want at most %d", peak, knowledgeJobConcurrency)
	}
	for i, res := range results {
		if out := parseKnowledgeResult(t, res); out.Status != knowledgeStatusReady {
			t.Errorf("url %d status = %q, want ready", i, out.Status)
		}
	}
}

func TestKnowledgePrefetchWarmsCacheAndSharesJobs(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const roomURL = "https://docs.example.com/"
	gated := &gatedTransport{release: make(chan struct{})}
	cache := &fakeCache{}
	deps := testDeps()
	deps.Cache = cache
	deps.HTTPClient = &http.Client{Transport: gated}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)
	exec := NewExecutor(ExecutorOptions{Registry: reg})

	prefetched := make(chan struct{})
	go func() {
		defer close(prefetched)
		reg.PrefetchKnowledge(context.Background(), "room-1")
	}()
	waitForKnowledgeCalls(t, &gated.calls, 1)

	// The tool call joins the running job instead of reading the source again.
	called := make(chan ToolResult, 1)
	go func() {
		called <- knowledgeToolCall(exec, "s1", fmt.Sprintf(`{"url":%q}`, roomURL))
	}()
	close(gated.release)

	out := parseKnowledgeResult(t, <-called)
	<-prefetched
	if out.Status != knowledgeStatusReady {
		t.Fatalf("status = %q, want ready", out.Status)
	}

	if gated.calls.Load() != 1 {
		t.Errorf("dialled %d times, want the prefetch job to serve the call", gated.calls.Load())
	}
	if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "room-1", roomURL); !found {
		t.Error("the prefetched document must be cached")
	}

	// A later call is served from the cache without any request.
	runKnowledgeCall(t, exec, "s1", fmt.Sprintf(`{"url":%q}`, roomURL))
	if gated.calls.Load() != 1 {
		t.Errorf("dialled %d times, want the warmed cache to answer", gated.calls.Load())
	}
}

func TestKnowledgePrefetchStopsWithAgentContext(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	gated := &gatedTransport{release: make(chan struct{})}
	cache := &fakeCache{}
	deps := testDeps()
	deps.Cache = cache
	deps.HTTPClient = &http.Client{Transport: gated}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)

	ctx, cancel := context.WithCancel(context.Background())
	prefetched := make(chan struct{})
	go func() {
		defer close(prefetched)
		reg.PrefetchKnowledge(ctx, "room-1")
	}()
	waitForKnowledgeCalls(t, &gated.calls, 1)

	cancel()
	select {
	case <-prefetched:
	case <-time.After(2 * time.Second):
		t.Fatal("the prefetch must stop with the agent context")
	}

	if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "room-1", "https://docs.example.com/"); found {
		t.Error("a cancelled prefetch must not cache a document")
	}
	deadline := time.Now().Add(2 * time.Second)
	for knowledgeJobCount(reg.knowledge) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d jobs left behind after the cancellation", knowledgeJobCount(reg.knowledge))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestKnowledgeToolLeavesIngestionRunningAfterTheCallEnds(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const pageURL = "https://docs.example.com/kb/detached"
	gated := &gatedTransport{release: make(chan struct{})}
	cache := &fakeCache{}
	deps := testDeps()
	deps.Cache = cache
	deps.HTTPClient = &http.Client{Transport: gated}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)
	reg.knowledge.wait = 20 * time.Millisecond
	exec := NewExecutor(ExecutorOptions{Registry: reg})

	ctx, cancel := context.WithCancel(context.Background())
	res := exec.Execute(ctx, ToolCall{
		CallID:    "call-1",
		RoomID:    "room-1",
		SessionID: "s1",
		ToolName:  ToolFetchExternalKnowledge,
		ArgsJSON:  fmt.Sprintf(`{"url":%q}`, pageURL),
	})
	if out := parseKnowledgeResult(t, res); out.Status != knowledgeStatusPreparing {
		t.Fatalf("status = %q, want preparing", out.Status)
	}

	// The turn is over, but the ingestion it started must still finish.
	cancel()
	close(gated.release)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "room-1", pageURL); found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the detached ingestion did not finish and cache the document")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestKnowledgeToolReportsReadyStatus(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const pageURL = "https://docs.example.com/kb/ready"
	deps := testDeps()
	deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return knowledgeTextResponse(req, "Fractions show parts of a whole."), nil
	})}
	reg := BuildRoomToolRegistry(fullFeatures(), deps)
	exec := NewExecutor(ExecutorOptions{Registry: reg})

	out := runKnowledgeCall(t, exec, "s1", fmt.Sprintf(`{"url":%q,"query":"parts"}`, pageURL))
	if out.Status != knowledgeStatusReady {
		t.Errorf("status = %q, want ready", out.Status)
	}
	if out.URL != pageURL || !out.Untrusted {
		t.Errorf("the usual fields changed: %+v", out)
	}
	if out.Matched == nil || !*out.Matched {
		t.Errorf("matched = %v, want true", out.Matched)
	}
	if !strings.Contains(out.Content, "parts of a whole") || !strings.Contains(out.Content, untrustedDocumentHeader) {
		t.Errorf("the excerpt is missing from the framed content: %s", out.Content)
	}
}

func TestKnowledgeReadyClosesBeforeTheGuideFinishes(t *testing.T) {
	blocked := make(chan struct{})
	digester := TextDigester(func(context.Context, string) (string, error) {
		<-blocked
		return digestTestAnswer, nil
	})
	cache := &fakeCache{}
	reg := BuildRoomToolRegistry(fullFeatures(), digestTextDeps(t, cache, digester))

	prefetched := make(chan struct{})
	go func() {
		defer close(prefetched)
		reg.PrefetchKnowledge(context.Background(), "room-1")
	}()

	select {
	case <-reg.KnowledgeReady():
	case <-time.After(2 * time.Second):
		t.Fatal("the ready signal must close once the first document is usable")
	}
	if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "room-1", "https://docs.example.com/"); !found {
		t.Error("the ready signal must only close after the document is cached")
	}

	close(blocked)
	<-prefetched
}

func TestKnowledgeReadyIsNilWithoutSources(t *testing.T) {
	features := fullFeatures()
	features.AllowedKnowledgeUrls = nil

	if ready := BuildRoomToolRegistry(features, testDeps()).KnowledgeReady(); ready != nil {
		t.Error("a room without knowledge sources must not publish a ready signal")
	}
}

// TestKnowledgeCacheIsSharedThroughTheParentNamespace locks in that a child
// session stores its documents in its parent room's namespace, so a sibling
// session reads them without fetching again, while the URL hook stays scoped to
// the actual session room.
func TestKnowledgeCacheIsSharedThroughTheParentNamespace(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const pageURL = "https://docs.example.com/kb/shared"
	argsJSON := fmt.Sprintf(`{"url":%q}`, pageURL)
	cache := &fakeCache{}
	var dialed atomic.Int32
	hookRooms := make([]string, 0, 1)
	childDeps := func(roomID string) ToolDependencies {
		deps := testDeps()
		deps.Cache = cache
		deps.RoomID = roomID
		deps.KnowledgeCacheRoomID = "parent-1"
		deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			dialed.Add(1)
			return knowledgeTextResponse(req, "Fractions show parts of a whole."), nil
		})}
		return deps
	}

	first := childDeps("child-a")
	first.ExternalURLHook = func(_ context.Context, req *hooks.ExternalUrlHookData) (*hooks.ExternalUrlHookData, error) {
		hookRooms = append(hookRooms, req.RoomId)
		return nil, nil
	}
	call := func(exec *Executor, roomID string) knowledgeResult {
		t.Helper()
		return parseKnowledgeResult(t, exec.Execute(context.Background(), ToolCall{
			CallID:    "call-1",
			RoomID:    roomID,
			SessionID: "s1",
			ToolName:  ToolFetchExternalKnowledge,
			ArgsJSON:  argsJSON,
		}))
	}

	if out := call(NewExecutor(ExecutorOptions{Registry: BuildRoomToolRegistry(fullFeatures(), first)}), "child-a"); out.Status != knowledgeStatusReady {
		t.Fatalf("status = %q, want ready", out.Status)
	}

	if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "parent-1", pageURL); !found {
		t.Error("the document must be cached in the parent room's namespace")
	}
	if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "child-a", pageURL); found {
		t.Error("the document must not be copied into the child room's namespace")
	}
	if len(hookRooms) != 1 || hookRooms[0] != "child-a" {
		t.Errorf("hook rooms = %v, want the session room child-a", hookRooms)
	}

	// The sibling session reads the parent's document without dialling.
	sibling := NewExecutor(ExecutorOptions{Registry: BuildRoomToolRegistry(fullFeatures(), childDeps("child-b"))})
	if out := call(sibling, "child-b"); out.Status != knowledgeStatusReady {
		t.Fatalf("the sibling status = %q, want ready", out.Status)
	}
	if got := dialed.Load(); got != 1 {
		t.Errorf("dialled %d times, want the shared cache to answer the sibling session", got)
	}
}

// TestKnowledgeCacheDoesNotBypassTheChildAllowedURLs locks in that sharing the
// parent's cache never widens what a child session may read.
func TestKnowledgeCacheDoesNotBypassTheChildAllowedURLs(t *testing.T) {
	const pageURL = "https://docs.example.com/kb/parent-only"
	cache := &fakeCache{}
	cacheKnowledgeDocument(context.Background(), cache, "parent-1", pageURL, &cachedDocument{URL: pageURL, Text: "A part of a whole."}, time.Hour)

	deps := testDeps()
	deps.Cache = cache
	deps.RoomID = "child-a"
	deps.KnowledgeCacheRoomID = "parent-1"
	deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a shared document must not be fetched outside the child's allowed urls")
		return nil, errors.New("no dial expected")
	})}
	childFeatures := fullFeatures()
	childFeatures.AllowedKnowledgeUrls = []string{"https://other.example.com/"}
	exec := NewExecutor(ExecutorOptions{Registry: BuildRoomToolRegistry(childFeatures, deps)})

	res := exec.Execute(context.Background(), ToolCall{
		CallID:    "call-1",
		RoomID:    "child-a",
		SessionID: "s1",
		ToolName:  ToolFetchExternalKnowledge,
		ArgsJSON:  fmt.Sprintf(`{"url":%q}`, pageURL),
	})
	if !res.IsError {
		t.Fatalf("a url outside the child's allowed list must fail: %s", res.OutputJSON)
	}
	if !strings.Contains(res.OutputJSON, errKnowledgeURLBlocked.Error()) {
		t.Errorf("result = %s, want the blocked url error", res.OutputJSON)
	}
}

// TestPrefetchKnowledgeSourcesWarmsWithoutARegistry locks in the room-ready
// prewarm: the approved sources are read with no registry, provider session or
// browser delegate behind them.
func TestPrefetchKnowledgeSourcesWarmsWithoutARegistry(t *testing.T) {
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const roomURL = "https://docs.example.com/"
	var dialed atomic.Int32
	cache := &fakeCache{}
	deps := testDeps()
	deps.Cache = cache
	deps.RoomID = "parent-1"
	deps.KnowledgeCacheRoomID = "parent-1"
	deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		dialed.Add(1)
		return knowledgeTextResponse(req, "Fractions show parts of a whole."), nil
	})}

	PrefetchKnowledgeSources(context.Background(), fullFeatures(), deps)

	if _, found, _ := cache.GetAIKnowledgeDocument(context.Background(), "parent-1", roomURL); !found {
		t.Error("the room-ready prefetch must cache the approved source")
	}

	// A room without approved sources reads nothing.
	bare := fullFeatures()
	bare.AllowedKnowledgeUrls = nil
	PrefetchKnowledgeSources(context.Background(), bare, deps)
	if got := dialed.Load(); got != 1 {
		t.Errorf("dialled %d times, want a room without sources to read nothing", got)
	}
}

// gatedTransport holds one knowledge request until the test releases it.
type gatedTransport struct {
	release chan struct{}
	calls   atomic.Int32
}

func (g *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	g.calls.Add(1)
	select {
	case <-g.release:
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return knowledgeTextResponse(req, "A part of a whole."), nil
}

// countingTransport records how many knowledge requests run at the same time.
type countingTransport struct {
	delay time.Duration

	mu       sync.Mutex
	calls    int
	inflight int
	peak     int
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.calls++
	c.inflight++
	c.peak = max(c.peak, c.inflight)
	c.mu.Unlock()

	time.Sleep(c.delay)

	c.mu.Lock()
	c.inflight--
	c.mu.Unlock()
	return knowledgeTextResponse(req, "A part of a whole."), nil
}

func knowledgeTextResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/plain"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func knowledgeToolCall(exec *Executor, sessionID, argsJSON string) ToolResult {
	return exec.Execute(context.Background(), ToolCall{
		CallID:    "call-1",
		RoomID:    "room-1",
		SessionID: sessionID,
		ToolName:  ToolFetchExternalKnowledge,
		ArgsJSON:  argsJSON,
	})
}

func runKnowledgeCall(t *testing.T, exec *Executor, sessionID, argsJSON string) knowledgeResult {
	t.Helper()
	return parseKnowledgeResult(t, knowledgeToolCall(exec, sessionID, argsJSON))
}

func parseKnowledgeResult(t *testing.T, res ToolResult) knowledgeResult {
	t.Helper()
	if res.IsError {
		t.Fatalf("the knowledge call failed: %s", res.OutputJSON)
	}
	out := knowledgeResult{}
	if err := json.Unmarshal([]byte(res.OutputJSON), &out); err != nil {
		t.Fatalf("result is not json: %v", err)
	}
	return out
}

func waitForKnowledgeCalls(t *testing.T, calls *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("dialled %d times, want %d", calls.Load(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func knowledgeJobCount(l *knowledgeLoader) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.jobs)
}
