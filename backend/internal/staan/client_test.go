package staan

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// docExample is the "Full response example" of docs.staan.ai/docs/web-for-ai (14-11-2026), plus an altered query.
const docExample = `{
  "search_id": "01906c9e-7e3f-7000-8000-abc123def456",
  "query": {"q": "vector database comparison", "altered_query": "vector databases compared", "market": "en-us", "count": 10, "offset": 0},
  "web": {"results": [{
    "title": "Comparing vector databases in 2024",
    "url": "https://www.example.com/vector-dbs",
    "snippet": "A deep dive into Pinecone, Weaviate, Qdrant...",
    "display_url": "www.example.com > ai > vector-dbs",
    "hostname": "www.example.com",
    "published_date": "2024-09-10T00:00:00.000Z",
    "extra_snippets": [
      {"chunk": "Pinecone is a fully managed vector database...", "score": 0.91},
      {"chunk": "Qdrant offers a self-hosted alternative with...", "score": 0.78}
    ]
  }]}
}`

const testKey = "sk-test-0123456789"

func TestSearchSendsTheDocumentedRequestAndReadsTheAnswer(t *testing.T) {
	var got struct {
		method, path, auth, ctype string
		body                      map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.auth, got.ctype = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, docExample)
	}))
	defer srv.Close()

	res, err := New(testKey, srv.URL+"/v2").Search(context.Background(), "vector database comparison", "en-us")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got.method != http.MethodPost || got.path != "/v2/search/web" || got.auth != "Bearer "+testKey || got.ctype != "application/json" {
		t.Errorf("request: %+v", got)
	}
	// * The enrichment that makes it the "for AI" tier: two passages a result, scored 0.2 or more.
	want := map[string]any{"q": "vector database comparison", "market": "en-us", "extra_snippets": true, "max_snippets": float64(2), "min_score": 0.2}
	for k, v := range want {
		if got.body[k] != v {
			t.Errorf("body[%s] = %v, want %v (body %v)", k, got.body[k], v, got.body)
		}
	}
	if len(got.body) != len(want) {
		t.Errorf("body sends more than asked: %v", got.body)
	}
	if res.Query.AlteredQuery != "vector databases compared" || res.Query.Market != "en-us" || len(res.Web.Results) != 1 {
		t.Fatalf("answer: %+v", res)
	}
	r0 := res.Web.Results[0]
	if r0.Title != "Comparing vector databases in 2024" || r0.URL != "https://www.example.com/vector-dbs" || r0.Hostname != "www.example.com" ||
		r0.PublishedDate != "2024-09-10T00:00:00.000Z" || len(r0.ExtraSnippets) != 2 || r0.ExtraSnippets[0].Score != 0.91 {
		t.Errorf("result: %+v", r0)
	}
}

func TestSearchDefaultsToStaansAPI(t *testing.T) {
	if c := New(testKey, ""); c.base != DefaultBaseURL || DefaultBaseURL != "https://api.staan.ai/v2" {
		t.Errorf("base %q", c.base)
	}
	if c := New(testKey, "https://example.test/v2/"); c.base != "https://example.test/v2" {
		t.Errorf("a trailing slash is kept: %q", c.base)
	}
}

func TestSearchTellsARefusedKeyApartAndNeverPrintsIt(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"Unauthorized","statusCode":401}`)
		}))
		_, err := New(testKey, srv.URL).Search(context.Background(), "q", "en-us")
		srv.Close()
		if !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%d: error %v, want ErrUnauthorized", status, err)
		}
		if err != nil && strings.Contains(err.Error(), testKey) {
			t.Errorf("%d: the error holds the key: %v", status, err)
		}
		// * A refused key is a configuration fault: asking again changes nothing.
		if calls.Load() != 1 {
			t.Errorf("%d: %d requests, want 1", status, calls.Load())
		}
	}
}

func TestSearchRetriesARateLimitOnce(t *testing.T) {
	retryPause = time.Millisecond
	t.Cleanup(func() { retryPause = time.Second })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, docExample)
	}))
	defer srv.Close()
	if _, err := New(testKey, srv.URL).Search(context.Background(), "q", "en-us"); err != nil || calls.Load() != 2 {
		t.Fatalf("after one 429: error %v, %d requests", err, calls.Load())
	}

	calls.Store(0)
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer busy.Close()
	if _, err := New(testKey, busy.URL).Search(context.Background(), "q", "en-us"); !errors.Is(err, ErrRateLimited) || calls.Load() != 2 {
		t.Fatalf("still limited: error %v, %d requests (want ErrRateLimited after exactly 2)", err, calls.Load())
	}
}

func TestSearchReturnsOtherFailuresWithStaansMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"include_domains takes at most 20 entries","statusCode":400}`)
	}))
	defer srv.Close()
	_, err := New(testKey, srv.URL).Search(context.Background(), "q", "en-us")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadRequest || se.Message != "include_domains takes at most 20 entries" {
		t.Fatalf("error %v", err)
	}

	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer bare.Close()
	if _, err := New(testKey, bare.URL).Search(context.Background(), "q", "en-us"); !errors.As(err, &se) || se.Message != "Bad Gateway" {
		t.Fatalf("no body: error %v", err)
	}
}

func TestSearchRefusesAnAnswerItCannotTrust(t *testing.T) {
	notJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }))
	defer notJSON.Close()
	if _, err := New(testKey, notJSON.URL).Search(context.Background(), "q", "en-us"); err == nil {
		t.Error("an HTML answer was read as results")
	}

	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"web":{"results":[{"title":"`))
		_, _ = w.Write([]byte(strings.Repeat("a", maxResponseBytes)))
		_, _ = w.Write([]byte(`"}]}}`))
	}))
	defer huge.Close()
	if _, err := New(testKey, huge.URL).Search(context.Background(), "q", "en-us"); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("an answer over the limit: %v", err)
	}
}

func TestSearchStopsWithItsContext(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := New(testKey, srv.URL).Search(ctx, "q", "en-us")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("error %v after %s", err, time.Since(start))
	}
}

func TestRetryWaitHonoursAShortRetryAfterOnly(t *testing.T) {
	for h, want := range map[string]time.Duration{"": retryPause, "soon": retryPause, "-3": retryPause, "0": 0, "1": time.Second, "30": maxRetryWait} {
		if got := retryWait(h); got != want {
			t.Errorf("Retry-After %q: %s, want %s", h, got, want)
		}
	}
}
