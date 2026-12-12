package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// countingSiteStore answers GetSiteForIngestDomain from a settable value and counts calls.
type countingSiteStore struct {
	EventIngestionStore // nil: only GetSiteForIngestDomain is exercised
	site                *database.Site
	err                 error
	calls               int
}

func (c *countingSiteStore) GetSiteForIngestDomain(_ context.Context, _ string) (*database.Site, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	if c.site == nil {
		return nil, nil
	}
	cp := *c.site
	return &cp, nil
}

// visitedAt is a first visit for a test's site. A site is answered from memory only once it has one
// (addressLocked), so every test of the memory itself gives its site this.
var visitedAt = func() *time.Time { at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC); return &at }()

func newTestSiteCache(store *countingSiteStore, now *time.Time) *siteDomainCachingStore {
	s := WithSiteDomainCache(store, 30*time.Second, 5*time.Minute).(*siteDomainCachingStore)
	s.now = func() time.Time { return *now }
	return s
}

// TestSiteDomainCacheServesRepeatsFromMemory: the point of the cache (PULSE-193): within
// the TTL, a repeat lookup costs no database call.
//
// MUTATION CHECK: make GetSiteForIngestDomain always call through and calls becomes 3.
func TestSiteDomainCacheServesRepeatsFromMemory(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	store := &countingSiteStore{site: &database.Site{ID: "s1", Domain: "example.com", FirstEventAt: visitedAt}}
	c := newTestSiteCache(store, &now)

	for i := 0; i < 3; i++ {
		got, err := c.GetSiteForIngestDomain(context.Background(), "example.com")
		if err != nil || got == nil || got.ID != "s1" {
			t.Fatalf("lookup %d: got %v, %v", i, got, err)
		}
		now = now.Add(5 * time.Second)
	}
	if store.calls != 1 {
		t.Fatalf("database calls = %d within the TTL, want 1", store.calls)
	}

	now = now.Add(30 * time.Second) // past the TTL
	store.site.Name = "renamed"
	got, _ := c.GetSiteForIngestDomain(context.Background(), "example.com")
	if store.calls != 2 || got.Name != "renamed" {
		t.Fatalf("after the TTL: calls=%d name=%q, want a refresh (2, renamed)", store.calls, got.Name)
	}
}

// TestSiteDomainCacheServesTheLastGoodCopyThroughAStall: the reason for stale-if-error. A
// refresh that fails during a database stall serves the last good copy instead of
// failing the event; past maxStale the error surfaces again. (For a site that is kept at
// all: one whose address can still change has no copy to serve,
// TestOnlyASiteWithALockedAddressIsAnsweredFromMemory.)
func TestSiteDomainCacheServesTheLastGoodCopyThroughAStall(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	store := &countingSiteStore{site: &database.Site{ID: "s1", FirstEventAt: visitedAt}}
	c := newTestSiteCache(store, &now)
	if _, err := c.GetSiteForIngestDomain(context.Background(), "example.com"); err != nil {
		t.Fatal(err)
	}

	store.err = errors.New("get site by domain: context deadline exceeded")
	now = now.Add(time.Minute)
	got, err := c.GetSiteForIngestDomain(context.Background(), "example.com")
	if err != nil || got == nil || got.ID != "s1" {
		t.Fatalf("during a stall within maxStale: got %v, %v; want the last good copy", got, err)
	}

	now = now.Add(5 * time.Minute)
	if _, err := c.GetSiteForIngestDomain(context.Background(), "example.com"); err == nil {
		t.Fatal("past maxStale a failing lookup must return its error, not a copy older than maxStale")
	}
}

// TestSiteDomainCacheNeverRemembersNotFoundOrErrors: a site created a moment ago must
// count at once, and a deleted site must stop being served.
func TestSiteDomainCacheNeverRemembersNotFoundOrErrors(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	store := &countingSiteStore{}
	c := newTestSiteCache(store, &now)

	if got, err := c.GetSiteForIngestDomain(context.Background(), "new.example"); got != nil || err != nil {
		t.Fatalf("unknown domain: got %v, %v", got, err)
	}
	store.site = &database.Site{ID: "s2", FirstEventAt: visitedAt} // a site that is kept, so its copy can be forgotten
	if got, _ := c.GetSiteForIngestDomain(context.Background(), "new.example"); got == nil || got.ID != "s2" {
		t.Fatal("a site created after a not-found lookup was not seen at once: not-found was cached")
	}

	// Deleted: after the TTL the lookup says not found, and the entry must be gone.
	now = now.Add(31 * time.Second)
	store.site = nil
	if got, _ := c.GetSiteForIngestDomain(context.Background(), "new.example"); got != nil {
		t.Fatal("a deleted site is still served after the TTL")
	}
	store.err = errors.New("stall")
	if got, err := c.GetSiteForIngestDomain(context.Background(), "new.example"); got != nil || err == nil {
		t.Fatalf("a deleted site came back as a stale copy during a stall: %v, %v", got, err)
	}
}

// TestSiteDomainCacheHandsOutCopies: a handler that changes the value it was given must
// not change what the next request sees.
func TestSiteDomainCacheHandsOutCopies(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	store := &countingSiteStore{site: &database.Site{ID: "s1", Name: "original", FirstEventAt: visitedAt}}
	c := newTestSiteCache(store, &now)

	first, _ := c.GetSiteForIngestDomain(context.Background(), "example.com")
	first.Name = "mutated by a handler"
	second, _ := c.GetSiteForIngestDomain(context.Background(), "example.com")
	if second.Name != "original" {
		t.Fatalf("cached value was changed through a returned pointer: %q", second.Name)
	}
	if store.calls != 1 {
		t.Fatalf("%d database calls: the second answer did not come from memory, so it proves nothing about the copy", store.calls)
	}
}

// claimSiteStore answers GetSiteForIngestDomain per claimed domain, the way the real lookup resolves a www twin, and
// counts calls per claim.
type claimSiteStore struct {
	EventIngestionStore // nil: only GetSiteForIngestDomain is exercised
	sites               map[string]*database.Site
	err                 error
	calls               map[string]int
}

func (c *claimSiteStore) GetSiteForIngestDomain(_ context.Context, domain string) (*database.Site, error) {
	c.calls[domain]++
	if c.err != nil {
		return nil, c.err
	}
	site := c.sites[domain]
	if site == nil {
		return nil, nil
	}
	cp := *site
	return &cp, nil
}

// TestSiteDomainCacheKeysOnTheClaimedDomain: a claim resolved through its www twin (www.x.com -> site x.com) is one
// cache entry under the CLAIM, so a site whose tag claims the other spelling costs no database call per event and
// keeps the stale-if-error copy through a stall, like an exact match (06-11-2026 www fallback). A site registered
// later under the exact spelling takes over once the TTL has passed, the delay the cache states for any change.
//
// MUTATION CHECK: store the entry under site.Domain instead of the claim and the www.x.com lookups call through
// every time (calls 3, not 1), and the stall serves an error instead of the copy.
func TestSiteDomainCacheKeysOnTheClaimedDomain(t *testing.T) {
	now := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	apex := &database.Site{ID: "s1", Domain: "x.com", FirstEventAt: visitedAt}
	store := &claimSiteStore{
		sites: map[string]*database.Site{"www.x.com": apex, "x.com": apex},
		calls: map[string]int{},
	}
	c := WithSiteDomainCache(store, 30*time.Second, 5*time.Minute).(*siteDomainCachingStore)
	c.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		got, err := c.GetSiteForIngestDomain(context.Background(), "www.x.com")
		if err != nil || got == nil || got.ID != "s1" || got.Domain != "x.com" {
			t.Fatalf("lookup %d of the www claim: got %+v, %v; want site s1 (x.com)", i, got, err)
		}
		now = now.Add(5 * time.Second)
	}
	if store.calls["www.x.com"] != 1 {
		t.Fatalf("database calls for the www claim within the TTL = %d, want 1", store.calls["www.x.com"])
	}
	if got, _ := c.GetSiteForIngestDomain(context.Background(), "x.com"); got == nil || got.ID != "s1" || store.calls["x.com"] != 1 {
		t.Fatalf("the exact claim: got %+v after %d calls; want site s1 from its own single lookup", got, store.calls["x.com"])
	}

	// * A stall within maxStale: the twin-resolved entry serves its last good copy.
	store.err = errors.New("get site for ingest domain: context deadline exceeded")
	now = now.Add(time.Minute)
	if got, err := c.GetSiteForIngestDomain(context.Background(), "www.x.com"); err != nil || got == nil || got.ID != "s1" {
		t.Fatalf("the www claim during a stall: got %+v, %v; want the last good copy", got, err)
	}
	store.err = nil

	// * A site registered under the exact spelling is seen once the TTL has passed since the last good lookup.
	store.sites["www.x.com"] = &database.Site{ID: "s2", Domain: "www.x.com"}
	now = now.Add(31 * time.Second)
	if got, _ := c.GetSiteForIngestDomain(context.Background(), "www.x.com"); got == nil || got.ID != "s2" {
		t.Fatalf("after the TTL the www claim answered %+v; want the newly registered exact site s2", got)
	}
}
