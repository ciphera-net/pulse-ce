package api

import (
	"bytes"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── The demo site's answers, kept a short while per pod (PUL-97) ────────────────────────────────────────────────
//
// Every visitor of /demo is served the same synthetic site, so one request has one answer for everyone. Measured
// 23-11-2026: every one of a /demo load's 21 API answers reached a pod (the edge caches none of them: cdn-cache
// BYPASS, Cache-Control max-age=0), and the reads the shared build store does not hold (realtime, funnel stats,
// event properties, the data window) ran on ClickHouse once per visitor, on the dashboard user's cap shared with
// every customer. With this cache a pod computes each distinct demo request once per demoResponseCacheTTL, and the
// requests that arrive while it computes wait for that answer instead of computing it again. A customer's share
// link is never cached: PublicShareGate marks only the demo site (isPublicFullFidelity), and its answers are not
// the same for everyone in the same way (a password, its own pages).

const (
	// demoResponseCacheTTL is how long a demo answer is served: the demo's realtime figures are at most this old.
	demoResponseCacheTTL = 30 * time.Second
	// demoResponseCacheMaxBytes bounds one pod's cache: a visitor picks any range and filters, so the keys are open.
	demoResponseCacheMaxBytes = 32 << 20
	// demoResponseCacheMaxEntry is the largest answer kept; a larger one is served and not stored.
	demoResponseCacheMaxEntry = 2 << 20
	// demoResponseCacheHeader says whether an answer came from the cache (hit) or was computed (miss).
	demoResponseCacheHeader = "X-Pulse-Demo-Cache"
)

type demoCachedResponse struct {
	status  int
	header  http.Header
	body    []byte
	expires time.Time
}

// demoResponseCache is the per-pod store. entries holds the answers, inflight the requests being computed (closed
// when their computation ends, stored or not).
type demoResponseCache struct {
	mu       sync.Mutex
	entries  map[string]*demoCachedResponse
	inflight map[string]chan struct{}
	bytes    int
	ttl      time.Duration
	maxBytes int
	maxEntry int
	now      func() time.Time
}

func newDemoResponseCache(ttl time.Duration, maxBytes, maxEntry int) *demoResponseCache {
	return &demoResponseCache{
		entries:  map[string]*demoCachedResponse{},
		inflight: map[string]chan struct{}{},
		ttl:      ttl,
		maxBytes: maxBytes,
		maxEntry: maxEntry,
		now:      time.Now,
	}
}

// Middleware serves a demo GET from the cache, or computes it once and keeps a 200 answer. It sits right before the
// handler, after PublicShareGate (which admits the request and marks the demo site) and DaystateViewMiddleware (so a
// cached answer still records the site as viewed). Any other request passes through untouched.
func (dc *demoResponseCache) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodGet || !isPublicFullFidelity(c) {
			c.Next()
			return
		}
		key := c.Request.URL.RequestURI()
		hit, wait := dc.lookupOrLead(key)
		if hit != nil {
			metrics.DemoResponseCache.WithLabelValues("hit").Inc()
			dc.serve(c, hit)
			return
		}
		if wait != nil {
			// Another request is computing this answer: wait for it once, then serve what it stored, or compute
			// alone (an answer it did not keep, an error say, must not make every waiter compute in turn).
			select {
			case <-wait:
			case <-c.Request.Context().Done():
				return
			}
			if hit := dc.lookup(key); hit != nil {
				metrics.DemoResponseCache.WithLabelValues("waited").Inc()
				dc.serve(c, hit)
				return
			}
			metrics.DemoResponseCache.WithLabelValues("uncached").Inc()
			c.Next()
			return
		}
		metrics.DemoResponseCache.WithLabelValues("miss").Inc()
		before := c.Writer.Header().Clone()
		rec := &demoResponseRecorder{ResponseWriter: c.Writer, max: dc.maxEntry}
		c.Writer = rec
		c.Writer.Header().Set(demoResponseCacheHeader, "miss")
		defer func() {
			c.Writer = rec.ResponseWriter
			dc.finish(key, rec, before)
		}()
		c.Next()
	}
}

// lookupOrLead returns a fresh answer, or the channel of the computation in flight, or neither: then the caller
// computes, and its finish closes the channel the requests that arrive meanwhile wait on.
func (dc *demoResponseCache) lookupOrLead(key string) (*demoCachedResponse, chan struct{}) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if e := dc.freshLocked(key); e != nil {
		return e, nil
	}
	if ch, ok := dc.inflight[key]; ok {
		return nil, ch
	}
	dc.inflight[key] = make(chan struct{})
	return nil, nil
}

func (dc *demoResponseCache) lookup(key string) *demoCachedResponse {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return dc.freshLocked(key)
}

// freshLocked returns key's answer while it is fresh and drops it once it is not.
func (dc *demoResponseCache) freshLocked(key string) *demoCachedResponse {
	e, ok := dc.entries[key]
	if !ok {
		return nil
	}
	if !dc.now().Before(e.expires) {
		dc.dropLocked(key)
		return nil
	}
	return e
}

func (dc *demoResponseCache) dropLocked(key string) {
	if e, ok := dc.entries[key]; ok {
		dc.bytes -= len(e.body)
		delete(dc.entries, key)
	}
}

// finish keeps a 200 answer within the size bounds, with the headers the handler set (the ones the earlier
// middleware set, CORS among them, are set again on every request), and releases the waiters either way.
func (dc *demoResponseCache) finish(key string, rec *demoResponseRecorder, before http.Header) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if ch, ok := dc.inflight[key]; ok {
		close(ch)
		delete(dc.inflight, key)
	}
	// An answer nothing wrote (a handler that gave up on a request gone away) reads as 200: never keep it.
	if !rec.Written() || rec.Status() != http.StatusOK || rec.over || rec.body.Len() == 0 || rec.body.Len() > dc.maxBytes {
		return
	}
	header := http.Header{}
	for k, vs := range rec.Header() {
		if k == demoResponseCacheHeader {
			continue
		}
		if prev, ok := before[k]; ok && equalHeaderValues(prev, vs) {
			continue
		}
		header[k] = append([]string(nil), vs...)
	}
	body := append([]byte(nil), rec.body.Bytes()...)
	dc.dropLocked(key)
	dc.makeRoomLocked(len(body))
	dc.entries[key] = &demoCachedResponse{status: rec.Status(), header: header, body: body, expires: dc.now().Add(dc.ttl)}
	dc.bytes += len(body)
}

// makeRoomLocked drops expired answers, then the ones nearest their expiry, until size more bytes fit.
func (dc *demoResponseCache) makeRoomLocked(size int) {
	now := dc.now()
	for k, e := range dc.entries {
		if !now.Before(e.expires) {
			dc.dropLocked(k)
		}
	}
	for dc.bytes+size > dc.maxBytes && len(dc.entries) > 0 {
		var oldest string
		var at time.Time
		for k, e := range dc.entries {
			if oldest == "" || e.expires.Before(at) {
				oldest, at = k, e.expires
			}
		}
		dc.dropLocked(oldest)
	}
}

func (dc *demoResponseCache) serve(c *gin.Context, e *demoCachedResponse) {
	h := c.Writer.Header()
	for k, vs := range e.header {
		h[k] = append([]string(nil), vs...)
	}
	h.Set(demoResponseCacheHeader, "hit")
	c.Writer.WriteHeader(e.status)
	_, _ = c.Writer.Write(e.body)
	c.Abort()
}

func equalHeaderValues(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// demoResponseRecorder passes every write through and keeps a copy of the body, up to max bytes.
type demoResponseRecorder struct {
	gin.ResponseWriter
	body bytes.Buffer
	max  int
	over bool
}

func (r *demoResponseRecorder) Write(b []byte) (int, error) {
	r.keep(b)
	return r.ResponseWriter.Write(b)
}

func (r *demoResponseRecorder) WriteString(s string) (int, error) {
	r.keep([]byte(s))
	return r.ResponseWriter.WriteString(s)
}

func (r *demoResponseRecorder) keep(b []byte) {
	if r.over {
		return
	}
	if r.body.Len()+len(b) > r.max {
		r.over = true
		r.body.Reset()
		return
	}
	r.body.Write(b)
}
