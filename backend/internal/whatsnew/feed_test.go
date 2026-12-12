//go:build !community

// Cloud's docs feed (edition_cloud.go's hosts). The Community Edition's notes are tested in edition_community_test.go.

package whatsnew

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/safehttp"
)

// What these pin, in order of how badly each would hurt if it broke:
//
//  1. Only docs URLs and docs screenshots reach the panel. The feed is ours, but the dashboard renders these as a
//     link and an image for signed-in people, so anything off-host is dropped here.
//  2. A docs outage never empties the panel: the last good copy stays in service, and docs is asked again once a
//     minute, not on every dashboard load. With no good copy at all it is an error, never an empty list.
//  3. The cache holds for ten minutes.

// testClient reaches an httptest server on loopback; production passes safehttp.NewClient with no options.
func testClient() *http.Client {
	return safehttp.NewClient(5*time.Second,
		ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.0/8")),
		ssrf.WithAllowedV6Prefixes(netip.MustParsePrefix("::1/128")),
		ssrf.WithAnyPort())
}

const goodFeed = `{
  "version": 1,
  "product": "pulse",
  "posts": [
    {"slug": "2026-10-27-pulse-visitors-one-day", "url": "https://docs.ciphera.net/changelog/2026-10-27-pulse-visitors-one-day",
     "title": "Pulse: a visitor is recognised for one day at most", "date": "2026-10-27",
     "lead": {"type": null, "text": "Pulse no longer recognises a reader from one day to the next.", "more": "Visitors over a range add up each day's unique visitors."},
     "changes": []},
    {"slug": "2026-11-02-pulse-week", "url": "https://docs.ciphera.net/changelog/2026-11-02-pulse-week",
     "title": "Pulse: week of 2 November 2026", "date": "2026-11-02",
     "lead": {"type": "changed", "text": "Pulse plans now count events.", "more": "Personal is free up to 10,000 events a month.",
              "image": "https://cdn.ciphera.net/docs/screenshots/settings-billing-0c0b5f665edf.png"},
     "changes": [
       {"type": "everyone", "text": "Team names are out of beta and on for every team."},
       {"type": "a-type-docs-adds-later", "text": "Kept, without its kind."},
       {"type": "fixed", "text": "   "},
       {"type": "security", "text": "Signing out a device now ends its session at once.", "image": "https://cdn.ciphera.net/docs/x.png"}
     ]},
    {"slug": "evil", "url": "https://example.com/changelog/evil", "title": "Off host", "date": "2026-11-03",
     "lead": {"type": "new", "text": "Should not appear."}},
    {"slug": "Bad Slug", "url": "https://docs.ciphera.net/changelog/x", "title": "Bad slug", "date": "2026-11-03",
     "lead": {"type": "new", "text": "Should not appear."}},
    {"slug": "no-date", "url": "https://docs.ciphera.net/changelog/no-date", "title": "No date", "date": "3 Nov",
     "lead": {"type": "new", "text": "Should not appear."}},
    {"slug": "off-host-image", "url": "https://docs.ciphera.net/changelog/off-host-image", "title": "Image elsewhere", "date": "2026-10-01",
     "lead": {"type": "new", "text": "Kept, without its picture.", "image": "https://evil.example/x.png"}}
  ]
}`

func serve(t *testing.T, status *atomic.Int32, body *atomic.Value, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newServed(t *testing.T, code int, payload string) (*Feed, *atomic.Int32, *atomic.Value, *atomic.Int32, *time.Time) {
	t.Helper()
	status, body, hits := &atomic.Int32{}, &atomic.Value{}, &atomic.Int32{}
	status.Store(int32(code))
	body.Store(payload)
	srv := serve(t, status, body, hits)
	f := NewFeed(srv.URL, testClient())
	clock := time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return clock }
	return f, status, body, hits, &clock
}

func TestFeedKeepsOnlyWhatThePanelCanShowSafely(t *testing.T) {
	f, _, _, _, _ := newServed(t, http.StatusOK, goodFeed)
	posts, err := f.Posts(context.Background())
	if err != nil {
		t.Fatalf("Posts: %v", err)
	}
	var slugs []string
	for _, p := range posts {
		slugs = append(slugs, p.Slug)
	}
	if got, want := strings.Join(slugs, ","), "2026-11-02-pulse-week,2026-10-27-pulse-visitors-one-day,off-host-image"; got != want {
		t.Fatalf("posts = %s, want %s (newest first; off-host, bad-slug and undated posts dropped)", got, want)
	}
	week := posts[0]
	if week.Lead == nil || week.Lead.Image != "https://cdn.ciphera.net/docs/screenshots/settings-billing-0c0b5f665edf.png" {
		t.Errorf("the lead's docs screenshot was not kept: %+v", week.Lead)
	}
	if len(week.Changes) != 3 {
		t.Fatalf("changes = %+v, want 3 (the empty one dropped)", week.Changes)
	}
	if week.Changes[1].Type != "" || week.Changes[1].Text != "Kept, without its kind." {
		t.Errorf("an unknown type must become \"\" and keep the change, got %+v", week.Changes[1])
	}
	if week.Changes[2].Image != "" {
		t.Errorf("a change carried a picture (%q): only the lead shows one", week.Changes[2].Image)
	}
	if posts[1].Lead == nil || posts[1].Lead.Type != "" {
		t.Errorf("a hand-written post's lead has no kind: %+v", posts[1].Lead)
	}
	if posts[2].Lead == nil || posts[2].Lead.Image != "" {
		t.Errorf("an off-host screenshot must be dropped from its lead, got %+v", posts[2].Lead)
	}
}

func TestFeedRefusesAnotherVersionAndABadAnswer(t *testing.T) {
	cases := map[string]struct {
		code int
		body string
	}{
		"version 2":  {http.StatusOK, `{"version": 2, "posts": []}`},
		"not json":   {http.StatusOK, `<html>`},
		"status 404": {http.StatusNotFound, `{}`},
		"too large":  {http.StatusOK, `{"version": 1, "posts": [], "pad": "` + strings.Repeat("x", maxBody) + `"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, _, _, _, _ := newServed(t, tc.code, tc.body)
			posts, err := f.Posts(context.Background())
			if err == nil || !errors.Is(err, ErrFeed) {
				t.Fatalf("got posts=%v err=%v, want an ErrFeed error: with no good copy, a bad answer is an error, never an empty list", posts, err)
			}
		})
	}
}

func TestFeedCachesForTenMinutes(t *testing.T) {
	f, _, _, hits, clock := newServed(t, http.StatusOK, goodFeed)
	for i := 0; i < 3; i++ {
		if _, err := f.Posts(context.Background()); err != nil {
			t.Fatalf("Posts: %v", err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("docs was asked %d times inside the cache window, want 1", hits.Load())
	}
	*clock = clock.Add(cacheTTL + time.Second)
	if _, err := f.Posts(context.Background()); err != nil {
		t.Fatalf("Posts after the window: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("docs was asked %d times after the window, want 2", hits.Load())
	}
}

func TestFeedOutageKeepsTheLastGoodCopyAndBacksOff(t *testing.T) {
	f, status, _, hits, clock := newServed(t, http.StatusOK, goodFeed)
	first, err := f.Posts(context.Background())
	if err != nil {
		t.Fatalf("first Posts: %v", err)
	}

	status.Store(http.StatusServiceUnavailable)
	*clock = clock.Add(cacheTTL + time.Second)
	posts, err := f.Posts(context.Background())
	if err != nil || len(posts) != len(first) {
		t.Fatalf("during an outage: posts=%d err=%v, want the last good copy (%d posts) and no error", len(posts), err, len(first))
	}
	asked := hits.Load()
	for i := 0; i < 5; i++ {
		if _, err := f.Posts(context.Background()); err != nil {
			t.Fatalf("Posts during the back-off: %v", err)
		}
	}
	if hits.Load() != asked {
		t.Fatalf("docs was asked %d more times inside the back-off, want 0: an outage must not cost one request per dashboard load", hits.Load()-asked)
	}

	status.Store(http.StatusOK)
	*clock = clock.Add(retryAfterFailure + time.Second)
	if _, err := f.Posts(context.Background()); err != nil {
		t.Fatalf("Posts after recovery: %v", err)
	}
	if hits.Load() != asked+1 {
		t.Fatalf("docs was asked %d more times after the back-off, want 1", hits.Load()-asked)
	}
}

func TestFeedWithNoGoodCopyIsAnErrorUntilDocsAnswers(t *testing.T) {
	f, status, body, hits, clock := newServed(t, http.StatusBadGateway, `{}`)
	if posts, err := f.Posts(context.Background()); err == nil {
		t.Fatalf("got %d posts and no error from a failing docs with nothing cached", len(posts))
	}
	// Inside the back-off the same error is answered without asking docs again.
	if _, err := f.Posts(context.Background()); err == nil {
		t.Fatal("the back-off answered no error with nothing cached")
	}
	if hits.Load() != 1 {
		t.Fatalf("docs was asked %d times, want 1: the back-off holds with nothing cached too", hits.Load())
	}
	status.Store(http.StatusOK)
	body.Store(goodFeed)
	*clock = clock.Add(retryAfterFailure + time.Second)
	posts, err := f.Posts(context.Background())
	if err != nil || len(posts) == 0 {
		t.Fatalf("after docs recovered: posts=%d err=%v, want the feed", len(posts), err)
	}
}
