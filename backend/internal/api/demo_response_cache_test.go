package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// PUL-97: the demo site's public answers are kept a short while per pod (demo_response_cache.go). These tests drive
// the middleware behind a stand-in for PublicShareGate (which marks the demo site) and before a handler that counts
// how often it really runs.

type demoCacheRig struct {
	cache   *demoResponseCache
	router  *gin.Engine
	calls   atomic.Int64
	now     time.Time
	mu      sync.Mutex
	status  int
	body    string
	release chan struct{} // when set, the handler waits on it
}

func newDemoCacheRig(t *testing.T, isDemo bool, maxBytes int) *demoCacheRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rig := &demoCacheRig{now: time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC), status: http.StatusOK, body: `{"visitors":12}`}
	rig.cache = newDemoResponseCache(30*time.Second, maxBytes, 1<<20)
	rig.cache.now = func() time.Time {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		return rig.now
	}
	r := gin.New()
	r.GET("/sites/:id/stats",
		func(c *gin.Context) { // the public group's mark, the gate's stand-in, and a per-request header (CORS-like)
			c.Set(publicSurfaceKey, true)
			c.Set(publicFullFidelityKey, isDemo)
			c.Header("X-Echo", c.GetHeader("X-Req"))
			c.Next()
		},
		rig.cache.Middleware(),
		func(c *gin.Context) {
			rig.calls.Add(1)
			if rig.release != nil {
				<-rig.release
			}
			rig.mu.Lock()
			status, body := rig.status, rig.body
			rig.mu.Unlock()
			if body == "" {
				c.Status(status)
				return
			}
			c.Data(status, "application/json; charset=utf-8", []byte(body))
		},
	)
	rig.router = r
	return rig
}

func (rig *demoCacheRig) get(path string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	rig.router.ServeHTTP(rec, req)
	return rec
}

func (rig *demoCacheRig) advance(d time.Duration) {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	rig.now = rig.now.Add(d)
}

func (rig *demoCacheRig) answer(status int, body string) {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	rig.status, rig.body = status, body
}

// TestDemoCacheServesAnAnswerOnceComputedUntilItExpires: the second identical demo request is served the first one's
// answer (status, body, content type) without running the handler; past the TTL it is computed again.
//
// Mutation: never expire an answer (freshLocked ignores expires) and the last request is a hit.
func TestDemoCacheServesAnAnswerOnceComputedUntilItExpires(t *testing.T) {
	rig := newDemoCacheRig(t, true, 1<<20)
	first := rig.get("/sites/s1/stats?period=7d")
	if first.Code != http.StatusOK || first.Header().Get(demoResponseCacheHeader) != "miss" {
		t.Fatalf("first: %d %q, want 200 miss", first.Code, first.Header().Get(demoResponseCacheHeader))
	}
	rig.answer(http.StatusOK, `{"visitors":99}`) // what a recomputation would now say
	rig.advance(29 * time.Second)
	second := rig.get("/sites/s1/stats?period=7d")
	if got := rig.calls.Load(); got != 1 {
		t.Fatalf("the handler ran %d times for two identical requests within the TTL, want 1", got)
	}
	if second.Header().Get(demoResponseCacheHeader) != "hit" || second.Body.String() != `{"visitors":12}` ||
		second.Header().Get("Content-Type") != "application/json; charset=utf-8" || second.Code != http.StatusOK {
		t.Fatalf("second: %d %q %q %s, want the first answer served as a hit", second.Code, second.Header().Get(demoResponseCacheHeader), second.Header().Get("Content-Type"), second.Body.String())
	}
	rig.advance(2 * time.Second) // 31 s after the first: expired
	third := rig.get("/sites/s1/stats?period=7d")
	if got := rig.calls.Load(); got != 2 || third.Body.String() != `{"visitors":99}` {
		t.Fatalf("after the TTL: %d handler runs, body %s; want it computed again (2, the new answer)", got, third.Body.String())
	}
}

// TestDemoCacheLeavesShareLinksAlone: a request the gate did not mark as the demo site (a customer's share link) is
// never cached and carries no cache header.
//
// Mutation: drop the isPublicFullFidelity check and the second request is a hit.
func TestDemoCacheLeavesShareLinksAlone(t *testing.T) {
	rig := newDemoCacheRig(t, false, 1<<20)
	a := rig.get("/sites/s1/stats?period=7d")
	b := rig.get("/sites/s1/stats?period=7d")
	if got := rig.calls.Load(); got != 2 {
		t.Fatalf("a share link's identical requests ran the handler %d times, want 2 (never cached)", got)
	}
	for _, rec := range []*httptest.ResponseRecorder{a, b} {
		if h := rec.Header().Get(demoResponseCacheHeader); h != "" {
			t.Fatalf("a share link's answer carries %s: %q", demoResponseCacheHeader, h)
		}
	}
}

// TestDemoCacheKeysOnTheWholeQuery: requests that differ only in their query are different answers.
//
// Mutation: key on the path alone and the 30d request is served the 7d answer.
func TestDemoCacheKeysOnTheWholeQuery(t *testing.T) {
	rig := newDemoCacheRig(t, true, 1<<20)
	rig.get("/sites/s1/stats?period=7d")
	rig.answer(http.StatusOK, `{"visitors":30}`)
	b := rig.get("/sites/s1/stats?period=30d")
	if got := rig.calls.Load(); got != 2 || b.Body.String() != `{"visitors":30}` {
		t.Fatalf("a request with another query: %d runs, body %s; want its own answer", got, b.Body.String())
	}
	if c := rig.get("/sites/s1/stats?period=7d"); c.Header().Get(demoResponseCacheHeader) != "hit" || c.Body.String() != `{"visitors":12}` {
		t.Fatalf("the 7d request again: %q %s, want the 7d answer as a hit", c.Header().Get(demoResponseCacheHeader), c.Body.String())
	}
}

// TestDemoCacheKeepsOnlyAWrittenOK: an error answer, or a 200 nothing wrote (a handler that gave up on a request gone
// away), is never served to the next visitor.
//
// Mutations: keep any status and the 422 is replayed; drop the written/empty check and the empty 200 is replayed.
func TestDemoCacheKeepsOnlyAWrittenOK(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"an error", http.StatusUnprocessableEntity, `{"error":"range too long"}`},
		{"an empty 200", http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newDemoCacheRig(t, true, 1<<20)
			rig.answer(tc.status, tc.body)
			rig.get("/sites/s1/stats?period=7d")
			rig.answer(http.StatusOK, `{"visitors":5}`)
			second := rig.get("/sites/s1/stats?period=7d")
			if got := rig.calls.Load(); got != 2 || second.Body.String() != `{"visitors":5}` {
				t.Fatalf("after %s: %d runs, body %q; want it computed again", tc.name, got, second.Body.String())
			}
		})
	}
}

// TestDemoCacheComputesConcurrentRequestsOnce: identical requests that arrive while the first is computing wait for
// its answer instead of computing it again.
//
// Mutation: let a waiting request compute on its own (no inflight entry) and the handler runs for each.
func TestDemoCacheComputesConcurrentRequestsOnce(t *testing.T) {
	rig := newDemoCacheRig(t, true, 1<<20)
	rig.release = make(chan struct{})
	const n = 8
	var wg sync.WaitGroup
	bodies := make([]string, n)
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := rig.get("/sites/s1/stats?period=7d")
			bodies[i], codes[i] = rec.Body.String(), rec.Code
		}(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for rig.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // the other requests reach the cache and wait
	close(rig.release)
	wg.Wait()
	if got := rig.calls.Load(); got != 1 {
		t.Fatalf("%d concurrent identical requests ran the handler %d times, want 1", n, got)
	}
	for i := range bodies {
		if codes[i] != http.StatusOK || bodies[i] != `{"visitors":12}` {
			t.Fatalf("request %d: %d %q, want the one answer", i, codes[i], bodies[i])
		}
	}
}

// TestDemoCacheStaysWithinItsBudget: past the byte budget the answer nearest its expiry goes first, and the total
// never exceeds the budget.
//
// Mutation: make room for nothing (makeRoomLocked a no-op) and the budget is exceeded with the first key still held.
func TestDemoCacheStaysWithinItsBudget(t *testing.T) {
	body := `{"v":"` + strings.Repeat("x", 34) + `"}` // 41 bytes
	rig := newDemoCacheRig(t, true, 100)
	rig.answer(http.StatusOK, body)
	for i, q := range []string{"a", "b", "c"} {
		rig.get("/sites/s1/stats?q=" + q)
		rig.advance(time.Second) // a is the oldest, nearest its expiry
		if rig.cache.bytes > 100 {
			t.Fatalf("after %d answers the cache holds %d bytes, over its 100-byte budget", i+1, rig.cache.bytes)
		}
	}
	if got := rig.get("/sites/s1/stats?q=a"); got.Header().Get(demoResponseCacheHeader) != "miss" {
		t.Fatalf("the oldest answer is still served (%q) although the budget fits two", got.Header().Get(demoResponseCacheHeader))
	}
	if got := rig.get("/sites/s1/stats?q=c"); got.Header().Get(demoResponseCacheHeader) != "hit" {
		t.Fatalf("the newest answer is not served (%q)", got.Header().Get(demoResponseCacheHeader))
	}
}

// TestDemoCacheReplaysOnlyTheHandlersHeaders: a header an earlier middleware sets per request (CORS echoes the
// request's origin) is that request's own on a hit, never the first request's.
//
// Mutation: keep every header the response carried and the hit echoes the first request's value.
func TestDemoCacheReplaysOnlyTheHandlersHeaders(t *testing.T) {
	rig := newDemoCacheRig(t, true, 1<<20)
	rig.get("/sites/s1/stats?period=7d", "X-Req", "first")
	hit := rig.get("/sites/s1/stats?period=7d", "X-Req", "second")
	if hit.Header().Get(demoResponseCacheHeader) != "hit" {
		t.Fatalf("not a hit: %q", hit.Header().Get(demoResponseCacheHeader))
	}
	if got := hit.Header().Get("X-Echo"); got != "second" {
		t.Fatalf("the hit carries X-Echo %q, want this request's own (second)", got)
	}
}
