// Package whatsnew reads the changelog's Pulse posts for the dashboard's What's new panel and decides which of them
// a person has not seen yet (the workspace's an internal note, "Phase 2").
//
// In Cloud the posts come from the docs site's JSON feed (docs.ciphera.net/changelog/feed/pulse.json), fetched server
// to server through internal/safehttp and cached per replica. The browser never reads docs itself: docs answers no
// CORS for the dashboard, and the dashboard's service worker would keep a cross-origin read for an hour. The
// Community Edition reads its release notes from its own image instead (Notes, edition_community.go).
package whatsnew

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// feedVersion is the only shape of the docs feed this package reads. Docs bumps it for a breaking change, and an
	// unknown version is an error rather than a guess.
	feedVersion = 1
	// maxPosts bounds what is kept, and so the seen set stored per person (migration 265).
	maxPosts = 20
	// maxBody bounds the read: the feed is a few kilobytes, and nothing it could legitimately carry needs a megabyte.
	maxBody = 1 << 20
	// cacheTTL is how long a good copy is served before the next fetch. A post is published once a week, so ten
	// minutes costs nothing in freshness and keeps docs out of every dashboard load.
	cacheTTL = 10 * time.Minute
	// retryAfterFailure is how long a failed fetch keeps the last good copy in service before trying again, so a docs
	// outage costs one request a minute per replica, not one per dashboard load.
	retryAfterFailure = time.Minute
	// fetchTimeout bounds one fetch, body included.
	fetchTimeout = 10 * time.Second
)

// Source is where the panel's posts come from: Cloud's docs feed (Feed) or the Community Edition's release notes
// shipped in its image (Notes). ForEdition (edition_cloud.go, edition_community.go) picks the build's own.
type Source interface {
	Posts(ctx context.Context) ([]Post, error)
}

// Entry is one change: its kind (a .changes type; empty on a hand-written post, which has none), its first sentence,
// the rest of the note, and, on a post's lead only, the absolute URL of its docs screenshot.
type Entry struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	More  string `json:"more,omitempty"`
	Image string `json:"image,omitempty"`
}

// Post is one changelog post: the week's post (a lead from the highlight note, then its other changes) or a
// hand-written one (a lead from its description, no changes). Unread is not in the feed; the handler sets it.
type Post struct {
	Slug    string  `json:"slug"`
	URL     string  `json:"url"`
	Title   string  `json:"title"`
	Date    string  `json:"date"`
	Lead    *Entry  `json:"lead"`
	Changes []Entry `json:"changes"`
	Unread  bool    `json:"unread"`
}

// knownTypes is the docs vocabulary (lib/changelog.ts CHANGE_TYPES). A type outside it is kept as "" rather than
// dropping the change: the panel then shows the change without its kind word, and a type docs adds later never
// hides an entry.
var knownTypes = map[string]bool{
	"new": true, "beta": true, "everyone": true, "improved": true, "changed": true,
	"fixed": true, "removed": true, "deprecated": true, "security": true,
}

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,119}$`)

// Feed is the docs feed behind a per-replica cache. The zero value is not usable; call NewFeed.
type Feed struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	posts    []Post        // the last good copy, nil until the first fetch succeeds
	at       time.Time     // when posts was fetched
	failedAt time.Time     // when the last fetch failed, zero after a success
	lastErr  error         // that failure
	inflight chan struct{} // closed when the fetch in progress ends; nil when none is
}

// NewFeed returns the feed at url, fetched with client (production passes safehttp.NewClient).
func NewFeed(url string, client *http.Client) *Feed {
	return &Feed{url: url, client: client, now: time.Now}
}

// Posts returns the feed's posts, newest first.
//
// A copy younger than cacheTTL is served as is. An older one starts a fetch: callers that arrive while it runs get
// the old copy rather than waiting. A failed fetch keeps the last good copy in service for retryAfterFailure and
// logs the failure; with no good copy at all it is an error, so the panel says it could not load, never that
// nothing is new.
func (f *Feed) Posts(ctx context.Context) ([]Post, error) {
	f.mu.Lock()
	now := f.now()
	fresh := f.posts != nil && now.Sub(f.at) < cacheTTL
	resting := !f.failedAt.IsZero() && now.Sub(f.failedAt) < retryAfterFailure
	if fresh || (resting && f.posts != nil) {
		p := clonePosts(f.posts)
		f.mu.Unlock()
		return p, nil
	}
	if resting {
		err := f.lastErr
		f.mu.Unlock()
		return nil, err
	}
	if ch := f.inflight; ch != nil {
		stale := clonePosts(f.posts)
		f.mu.Unlock()
		if stale != nil {
			return stale, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.posts != nil {
			return clonePosts(f.posts), nil
		}
		return nil, f.lastErr
	}
	ch := make(chan struct{})
	f.inflight = ch
	f.mu.Unlock()

	// The fetch outlives the request that started it: a caller that gives up must not throw away a result the next
	// caller wants, so it runs on its own deadline.
	posts, err := f.fetch(context.WithoutCancel(ctx))

	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		f.posts, f.at, f.failedAt, f.lastErr = posts, f.now(), time.Time{}, nil
	} else {
		f.failedAt, f.lastErr = f.now(), err
		slog.Warn("whats new: could not read the docs feed", "url", f.url, "error", err, "serving_last_good_copy", f.posts != nil)
	}
	f.inflight = nil
	close(ch)
	if f.posts != nil {
		return clonePosts(f.posts), nil
	}
	return nil, err
}

// ErrFeed wraps every reason a fetch did not produce posts.
var ErrFeed = errors.New("whats new: docs feed")

func (f *Feed) fetch(ctx context.Context) ([]Post, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: request: %v", ErrFeed, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pulse-backend whats-new")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: get: %v", ErrFeed, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrFeed, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read: %v", ErrFeed, err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrFeed, maxBody)
	}
	posts, err := decode(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFeed, err)
	}
	return posts, nil
}

// decode reads a document in the feed's shape (version feedVersion) and keeps the posts clean allows.
func decode(body []byte) ([]Post, error) {
	var doc struct {
		Version int    `json:"version"`
		Posts   []Post `json:"posts"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode: %v", err)
	}
	if doc.Version != feedVersion {
		return nil, fmt.Errorf("version %d, want %d", doc.Version, feedVersion)
	}
	return clean(doc.Posts), nil
}

// clean keeps the posts the panel can show safely, newest first, at most maxPosts. A post without a usable slug,
// URL under postURLPrefix, date or title is dropped; a screenshot not under imageURLPrefix (any screenshot, where the
// edition has none) is dropped from its lead; an unknown type becomes "".
func clean(in []Post) []Post {
	out := make([]Post, 0, len(in))
	for _, p := range in {
		p.Slug, p.URL, p.Title, p.Date = strings.TrimSpace(p.Slug), strings.TrimSpace(p.URL), strings.TrimSpace(p.Title), strings.TrimSpace(p.Date)
		if !slugPattern.MatchString(p.Slug) || !strings.HasPrefix(p.URL, postURLPrefix) || p.Title == "" {
			continue
		}
		if _, err := time.Parse(time.DateOnly, p.Date); err != nil {
			continue
		}
		p.Unread = false
		if p.Lead != nil {
			lead := cleanEntry(*p.Lead)
			if lead.Text == "" {
				p.Lead = nil
			} else {
				if imageURLPrefix == "" || !strings.HasPrefix(lead.Image, imageURLPrefix) {
					lead.Image = ""
				}
				p.Lead = &lead
			}
		}
		changes := make([]Entry, 0, len(p.Changes))
		for _, c := range p.Changes {
			c = cleanEntry(c)
			c.Image = "" // a screenshot belongs to the lead only
			if c.Text != "" {
				changes = append(changes, c)
			}
		}
		p.Changes = changes
		if p.Lead == nil && len(p.Changes) == 0 {
			continue
		}
		out = append(out, p)
	}
	// Newest first by date, then by slug so two posts of one day keep a stable order.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date
		}
		return out[i].Slug > out[j].Slug
	})
	if len(out) > maxPosts {
		out = out[:maxPosts]
	}
	return out
}

func cleanEntry(e Entry) Entry {
	e.Type, e.Text, e.More, e.Image = strings.TrimSpace(e.Type), strings.TrimSpace(e.Text), strings.TrimSpace(e.More), strings.TrimSpace(e.Image)
	if !knownTypes[e.Type] {
		e.Type = ""
	}
	return e
}

func clonePosts(in []Post) []Post {
	if in == nil {
		return nil
	}
	return append([]Post(nil), in...)
}
