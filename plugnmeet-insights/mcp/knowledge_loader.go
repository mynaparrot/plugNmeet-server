package mcp

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
)

const (
	// knowledgePreparingWait is how long a tool call waits for a cold document
	// before it answers "preparing" instead of holding the voice turn.
	knowledgePreparingWait = 2 * time.Second
	// knowledgeJobTimeout bounds one ingestion and outlives the preparing wait,
	// so a timed-out tool call never cancels the work it started.
	knowledgeJobTimeout = 2 * time.Minute
	// knowledgeJobConcurrency bounds the parallel ingestions of one registry.
	knowledgeJobConcurrency = 2

	knowledgeStatusReady     = "ready"
	knowledgeStatusPreparing = "preparing"
)

// errKnowledgePreparing is internal: the tool turns it into a preparing result
// rather than an error, so a cold source never blocks the model's turn.
var errKnowledgePreparing = errors.New("the document is still being prepared")

// knowledgeLoader owns the knowledge sources of one registry. It captures the
// ingestion settings once and shares a single ingestion job per room and URL
// between the background prefetch and the tool calls of the same session.
type knowledgeLoader struct {
	guard      urlGuard
	client     *http.Client
	allowed    []string
	cache      CacheStore
	cacheRoom  string
	hook       ExternalURLHookRunner
	ttl        time.Duration
	transcribe ImageTranscriber
	digest     TextDigester
	log        *logrus.Entry

	// wait is how long a tool call waits for a job before answering "preparing".
	wait       time.Duration
	jobTimeout time.Duration
	sem        chan struct{}

	// ready closes once the first source produced a usable document.
	ready     chan struct{}
	readyOnce sync.Once

	mu   sync.Mutex
	jobs map[string]*knowledgeJob
}

// knowledgeJob is one in-flight ingestion; done closes once doc and err are set.
type knowledgeJob struct {
	done      chan struct{}
	doc       *cachedDocument
	err       error
	startedAt time.Time
}

func newKnowledgeLoader(features *plugnmeet.InsightsAIAgentFeatures, deps ToolDependencies) *knowledgeLoader {
	guard := urlGuard{allowHTTP: deps.AllowInsecureHTTP}
	client := deps.HTTPClient
	if client == nil {
		client = newGuardedHTTPClient(guard)
	}
	return &knowledgeLoader{
		guard:      guard,
		client:     client,
		allowed:    CleanAllowedKnowledgeURLs(features.GetAllowedKnowledgeUrls()),
		cache:      deps.Cache,
		cacheRoom:  deps.KnowledgeCacheRoomID,
		hook:       deps.ExternalURLHook,
		ttl:        knowledgeCacheTTL(features.GetKnowledgeCacheTtlSeconds()),
		transcribe: deps.ImageTranscriber,
		digest:     deps.TextDigester,
		log:        deps.logger(),
		wait:       knowledgePreparingWait,
		jobTimeout: knowledgeJobTimeout,
		sem:        make(chan struct{}, knowledgeJobConcurrency),
		ready:      make(chan struct{}),
		jobs:       map[string]*knowledgeJob{},
	}
}

// markReady closes the ready channel once, after the first document became usable.
func (l *knowledgeLoader) markReady() {
	l.readyOnce.Do(func() { close(l.ready) })
}

// cacheRoomID returns the Redis namespace holding the documents and guides: the
// parent room of a child session, or roomID when none is configured.
func (l *knowledgeLoader) cacheRoomID(roomID string) string {
	if l.cacheRoom != "" {
		return l.cacheRoom
	}
	return roomID
}

// document returns the document of rawURL, waiting at most wait for a cold one.
// It answers errKnowledgePreparing when the ingestion is still running; the job
// itself keeps going in the background.
func (l *knowledgeLoader) document(ctx context.Context, roomID, rawURL string) (*cachedDocument, error) {
	if doc := cachedKnowledgeDocument(ctx, l.cache, l.cacheRoomID(roomID), rawURL); doc != nil {
		return doc, nil
	}

	// The ingestion outlives this call, so a finished turn does not cancel it.
	job := l.start(context.WithoutCancel(ctx), roomID, rawURL)

	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case <-job.done:
		return job.doc, job.err
	case <-timer.C:
		return nil, errKnowledgePreparing
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// prefetch ingests every configured source, so the first tool call of the
// session usually finds it in the cache. Failures are logged only: the tool
// path retries them on demand and reports them to the model then.
func (l *knowledgeLoader) prefetch(ctx context.Context, roomID string) {
	l.log.WithFields(logrus.Fields{"room_id": roomID, "sources": len(l.allowed)}).
		Info("ai agent knowledge prefetch started")

	jobs := make([]*knowledgeJob, 0, len(l.allowed))
	for _, rawURL := range l.allowed {
		jobs = append(jobs, l.start(ctx, roomID, rawURL))
	}

	for i, job := range jobs {
		select {
		case <-job.done:
			l.logPrefetchedSource(roomID, l.allowed[i], job)
		case <-ctx.Done():
			return
		}
	}
}

// logPrefetchedSource reports one finished prefetch job: a failure at Warn,
// otherwise a ready event with the ingestion time and the document shape.
func (l *knowledgeLoader) logPrefetchedSource(roomID, rawURL string, job *knowledgeJob) {
	fields := logrus.Fields{
		"room_id":    roomID,
		"url":        rawURL,
		"durationMs": time.Since(job.startedAt).Milliseconds(),
	}
	if job.err != nil {
		l.log.WithFields(fields).WithError(job.err).Warn("ai agent knowledge prefetch failed")
		return
	}
	doc := job.doc
	fields["truncated"] = doc != nil && doc.Truncated
	if doc != nil {
		if doc.PagesIngested > 0 {
			fields["pages_total"] = doc.PagesTotal
			fields["pages_ingested"] = doc.PagesIngested
		}
		if doc.OCRPages > 0 {
			fields["ocr_pages"] = doc.OCRPages
		}
	}
	l.log.WithFields(fields).Info("ai agent knowledge source ready")
}

// start returns the running job of roomID and rawURL, or starts it. ctx decides
// the lifetime of the job, so the caller owns its cancellation.
func (l *knowledgeLoader) start(ctx context.Context, roomID, rawURL string) *knowledgeJob {
	key := roomID + "\x00" + rawURL

	l.mu.Lock()
	if job, ok := l.jobs[key]; ok {
		l.mu.Unlock()
		return job
	}
	job := &knowledgeJob{done: make(chan struct{}), startedAt: time.Now()}
	l.jobs[key] = job
	l.mu.Unlock()

	go func() {
		jobCtx, cancel := context.WithTimeout(ctx, l.jobTimeout)
		defer cancel()
		job.doc, job.err = l.ingest(jobCtx, roomID, rawURL)

		// The delete and the close share the lock, so a duplicate job cannot be
		// started while the waiters of this one are still waking up.
		l.mu.Lock()
		delete(l.jobs, key)
		close(job.done)
		l.mu.Unlock()
	}()
	return job
}

// cachedGuides renders the cached guide of every allowed source. It never
// fetches a document or decodes its text.
func (l *knowledgeLoader) cachedGuides(ctx context.Context, roomID string) string {
	sources := make([]knowledgeSourceGuide, 0, len(l.allowed))
	for _, rawURL := range l.allowed {
		if guide := cachedKnowledgeGuide(ctx, l.cache, l.cacheRoomID(roomID), rawURL); guide != nil {
			sources = append(sources, knowledgeSourceGuide{URL: rawURL, Guide: guide})
		}
	}
	return renderKnowledgeSourceGuides(sources)
}

// ingest runs inside a job: it takes a semaphore slot, then fetches the document
// and builds its navigation guide.
func (l *knowledgeLoader) ingest(ctx context.Context, roomID, rawURL string) (*cachedDocument, error) {
	select {
	case l.sem <- struct{}{}:
		defer func() { <-l.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	doc, err := fetchKnowledgeDocument(ctx, l.guard, l.client, l.allowed, l.cache, l.hook, l.cacheRoomID(roomID), roomID, rawURL, l.ttl, l.transcribe)
	if err != nil {
		return nil, err
	}
	l.markReady()
	l.ensureGuide(ctx, roomID, rawURL, doc)
	return doc, nil
}

// ensureGuide generates the navigation guide of an ingested source once per
// cache TTL. A failing or unusable answer is logged only: the document stays
// available either way.
func (l *knowledgeLoader) ensureGuide(ctx context.Context, roomID, rawURL string, doc *cachedDocument) {
	if l.digest == nil || l.cache == nil || doc == nil {
		return
	}
	if cachedKnowledgeGuide(ctx, l.cache, l.cacheRoomID(roomID), rawURL) != nil {
		return
	}

	input := knowledgeDigestInput(doc.Text)
	if input == "" {
		return
	}

	log := l.log.WithFields(logrus.Fields{"room_id": roomID, "url": rawURL})
	answer, err := l.digest(ctx, input)
	if err != nil {
		log.WithError(err).Debug("ai agent knowledge guide generation failed")
		return
	}
	guide := knowledgeGuideFromAnswer(answer, doc.PagesIngested)
	if guide == nil {
		log.Debug("ai agent knowledge guide was unusable")
		return
	}

	cacheKnowledgeGuide(ctx, l.cache, l.cacheRoomID(roomID), rawURL, guide, l.ttl)
	log.WithFields(logrus.Fields{"topics": len(guide.Topics), "page_hints": len(guide.PageHints)}).
		Debug("ai agent knowledge guide cached")
}
