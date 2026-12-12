package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
	"github.com/gin-gonic/gin"
)

// * Ingest after a change of address (an internal note, section 6;
// * an internal note, I1).
// *
// * A site's address can be changed while it has no first visit (database.ChangeSiteAddress). Ingest resolves a
// * visit's site through two in-process caches, and a copy kept for their 30 seconds would go on judging by the old
// * address after a change: admitting the old address's pages, hashing their visitors with it, and refusing the new
// * address's. The rule that prevents it is addressLocked: a site whose address can still change is never kept, so
// * it is read again for every event, and when the database does not answer there is no copy to fall back on.
// * These tests hold the rule in each cache by itself, and then through the handler with both real caches in front
// * of a store whose site changes address as the database's would.
// *
// * MUTATION CHECK: keep every site (make addressLocked answer true) and every test here that changes an address
// * goes red: the caches' own, "a change reaches ingest at once" (the tag with the key is refused, and the tag that
// * names the old address is still counted), and "the old address is another team's at once" (that team's
// * visit lands on the site that moved away). Leave the demo out of the rule and its row of the first test goes red.

// Which sites are answered from memory, in both caches: only those whose address is locked.
func TestOnlyASiteWithALockedAddressIsAnsweredFromMemory(t *testing.T) {
	const key = "0123456789abcdef"
	ctx := context.Background()
	for _, tc := range []struct {
		label      string
		site       database.Site
		fromMemory bool
	}{
		{"a site without a first visit", database.Site{ID: "s1", Domain: "example.com", SiteKey: key}, false},
		{"a site with its first visit", database.Site{ID: "s1", Domain: "example.com", SiteKey: key, FirstEventAt: visitedAt}, true},
		{"the demo, whose address is never changed", database.Site{ID: "s1", Domain: "example.com", SiteKey: key, IsDemo: true}, true},
	} {
		wantCalls := 3
		if tc.fromMemory {
			wantCalls = 1
		}
		now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)

		site := tc.site
		claims := &countingSiteStore{site: &site}
		byClaim := newTestSiteCache(claims, &now)
		keys := &countingKeyStore{sites: map[string]*database.Site{key: &site}}
		byKey := WithSiteKeyCache(keys, 30*time.Second, 5*time.Minute).(*siteKeyCachingStore)
		byKey.now = func() time.Time { return now }
		for i := 0; i < 3; i++ {
			if got, err := byClaim.GetSiteForIngestDomain(ctx, "example.com"); err != nil || got == nil || got.ID != "s1" {
				t.Fatalf("%s: look-up %d by the claim: %+v, %v", tc.label, i, got, err)
			}
			if got, err := byKey.GetSiteForIngestKey(ctx, key); err != nil || got == nil || got.ID != "s1" {
				t.Fatalf("%s: look-up %d by the key: %+v, %v", tc.label, i, got, err)
			}
			now = now.Add(5 * time.Second)
		}
		if claims.calls != wantCalls {
			t.Errorf("%s: 3 look-ups by the claim within the TTL reached the store %d time(s), want %d", tc.label, claims.calls, wantCalls)
		}
		if keys.asked != wantCalls {
			t.Errorf("%s: 3 look-ups by the key within the TTL reached the store %d time(s), want %d", tc.label, keys.asked, wantCalls)
		}

		// * Through a stall the last good copy is served for a site whose address is locked, and for no other:
		// * there is no copy of a site whose address can still change, so its look-up fails as the database's did
		// * (the event is answered 5xx, and the tracker sends it again). A copy served then could be of an address
		// * the site left a moment ago.
		claims.err, keys.err = errors.New("stall"), errors.New("stall")
		got, err := byClaim.GetSiteForIngestDomain(ctx, "example.com")
		if served := err == nil && got != nil; served != tc.fromMemory {
			t.Errorf("%s: by the claim through a stall: %+v, %v; want a copy served: %v", tc.label, got, err, tc.fromMemory)
		}
		got, err = byKey.GetSiteForIngestKey(ctx, key)
		if served := err == nil && got != nil; served != tc.fromMemory {
			t.Errorf("%s: by the key through a stall: %+v, %v; want a copy served: %v", tc.label, got, err, tc.fromMemory)
		}
	}
}

// A changed address is what the very next look-up answers, by the old claim, the new claim and the key, with the
// clock not moved. And once the site has its first visit, its copy is kept like any other.
func TestAChangedAddressIsWhatTheNextLookUpAnswers(t *testing.T) {
	const key = "0123456789abcdef"
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	site := &database.Site{ID: "s1", Domain: "old.example", SiteKey: key}
	claims := &claimSiteStore{sites: map[string]*database.Site{"old.example": site}, calls: map[string]int{}}
	byClaim := WithSiteDomainCache(claims, 30*time.Second, 5*time.Minute).(*siteDomainCachingStore)
	byClaim.now = func() time.Time { return now }
	keys := &countingKeyStore{sites: map[string]*database.Site{key: site}}
	byKey := WithSiteKeyCache(keys, 30*time.Second, 5*time.Minute).(*siteKeyCachingStore)
	byKey.now = func() time.Time { return now }

	if got, _ := byClaim.GetSiteForIngestDomain(ctx, "old.example"); got == nil || got.Domain != "old.example" {
		t.Fatalf("before the change, by the claim: %+v", got)
	}
	if got, _ := byKey.GetSiteForIngestKey(ctx, key); got == nil || got.Domain != "old.example" {
		t.Fatalf("before the change, by the key: %+v", got)
	}

	// * The change, as the database makes it: the row carries the new address, and the old one names no site.
	site.Domain = "new.example"
	delete(claims.sites, "old.example")
	claims.sites["new.example"] = site

	if got, err := byClaim.GetSiteForIngestDomain(ctx, "old.example"); got != nil || err != nil {
		t.Errorf("the old claim right after the change: %+v, %v; want no site", got, err)
	}
	if got, _ := byClaim.GetSiteForIngestDomain(ctx, "new.example"); got == nil || got.ID != "s1" || got.Domain != "new.example" {
		t.Errorf("the new claim right after the change: %+v; want the site at its new address", got)
	}
	if got, _ := byKey.GetSiteForIngestKey(ctx, key); got == nil || got.Domain != "new.example" {
		t.Errorf("the key right after the change: %+v; want the site at its new address", got)
	}
	// * A stall right after: the old claim has no copy left to serve, so the old address is not admitted stale.
	claims.err = errors.New("stall")
	if got, err := byClaim.GetSiteForIngestDomain(ctx, "old.example"); got != nil || err == nil {
		t.Errorf("the old claim through a stall after the change: %+v, %v; want the error and no copy", got, err)
	}
	claims.err = nil

	// * The first visit: from the look-up that reads it, the copy is kept.
	site.FirstEventAt = visitedAt
	before := claims.calls["new.example"]
	for i := 0; i < 3; i++ {
		if got, _ := byClaim.GetSiteForIngestDomain(ctx, "new.example"); got == nil || got.FirstEventAt == nil {
			t.Fatalf("look-up %d after the first visit: %+v", i, got)
		}
	}
	if got := claims.calls["new.example"] - before; got != 1 {
		t.Errorf("3 look-ups after the first visit reached the store %d time(s), want 1 (the one that read the first visit)", got)
	}
}

// addressChangeRig is ONE handler with both real ingest caches, over a store the test changes between requests as
// the database would change: a site's Domain in place, a site added.
type addressChangeRig struct {
	t      *testing.T
	sites  []*database.Site
	claims map[string]int // store look-ups per claim
	keys   int            // store look-ups by key
	stored []*database.Event
	router *gin.Engine
}

func newAddressChangeRig(t *testing.T, sites ...*database.Site) *addressChangeRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := &addressChangeRig{t: t, sites: sites, claims: map[string]int{}}
	db := &mockEventStore{
		getSiteByDomain: func(_ context.Context, claim string) (*database.Site, error) {
			r.claims[claim]++
			for _, s := range r.sites {
				if s.Domain == claim {
					cp := *s
					return &cp, nil
				}
			}
			return nil, nil
		},
		createEvent: func(_ context.Context, event *database.Event) error {
			r.stored = append(r.stored, event)
			return nil
		},
	}
	r.router = gin.New()
	r.router.POST("/events", CreateEventHandler(WithSiteDomainCache(db, 30*time.Second, 5*time.Minute), nil, nil, nil, nil, nil, nil, nil,
		WithSiteKeys(WithSiteKeyCache(r, 30*time.Second, 5*time.Minute), featurestest.New(), sitesightings.New(&sightingSink{}, time.Hour))))
	return r
}

func (r *addressChangeRig) GetSiteForIngestKey(_ context.Context, key string) (*database.Site, error) {
	r.keys++
	for _, s := range r.sites {
		if s.SiteKey == key {
			cp := *s
			return &cp, nil
		}
	}
	return nil, nil
}

// post sends one pageview of https://<pageHost>/<path> whose tag names claim and carries key ("" for a tag without
// one). Every request has its own path, so no two are the same pageview.
func (r *addressChangeRig) post(pageHost, path, claim, key string) *httptest.ResponseRecorder {
	r.t.Helper()
	body := map[string]any{"url": "https://" + pageHost + "/" + path, "domain": claim}
	if key != "" {
		body["site"] = key
	}
	raw, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Origin", "https://"+pageHost)
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	return w
}

// storedOn requires that the request was accepted and stored exactly one event, on siteID, and forgets it.
func (r *addressChangeRig) storedOn(label string, w *httptest.ResponseRecorder, siteID string) {
	r.t.Helper()
	if w.Code != http.StatusAccepted || len(r.stored) != 1 || r.stored[0].SiteID != siteID {
		on := "none"
		if len(r.stored) > 0 {
			on = r.stored[0].SiteID
		}
		r.t.Errorf("%s: status %d with %d event(s) stored (on %s); want 202 and one on %s (%s)", label, w.Code, len(r.stored), on, siteID, strings.TrimSpace(w.Body.String()))
	}
	r.stored = nil
}

// refused requires the status and that nothing was stored.
func (r *addressChangeRig) refused(label string, w *httptest.ResponseRecorder, status int) {
	r.t.Helper()
	if w.Code != status || len(r.stored) != 0 {
		r.t.Errorf("%s: status %d with %d event(s) stored; want %d and none (%s)", label, w.Code, len(r.stored), status, strings.TrimSpace(w.Body.String()))
	}
	r.stored = nil
}

// A change of address reaches ingest at once: with the caches holding the site's copy from a moment before, the
// next visit is judged by the new address. The design's two cases (section 3.4) and their opposites.
func TestAChangeOfAddressReachesIngestAtOnce(t *testing.T) {
	site := keyedSite("site-moved", "old-address.net", keyOfExample) // no first visit
	rig := newAddressChangeRig(t, site)

	// * Two refused visits put the site's copy into both caches: a page outside the site's tree, by a claim that
	// * names the site (the claim's cache) and by a claim that names none (the key's).
	rig.refused("before, the claim names the site", rig.post("elsewhere.org", "a", "old-address.net", keyOfExample), http.StatusForbidden)
	rig.refused("before, the claim names no site", rig.post("elsewhere.org", "b", "nosuch.org", keyOfExample), http.StatusForbidden)
	if rig.claims["old-address.net"] != 1 || rig.keys != 1 {
		t.Fatalf("the caches were not filled (the claim asked %d time(s), the key %d): what follows proves nothing", rig.claims["old-address.net"], rig.keys)
	}

	// * The change, as the database makes it.
	site.Domain = "example.com"

	rig.storedOn("a tag with the key that still names the old address, from a page on the new one",
		rig.post("example.com", "c", "old-address.net", keyOfExample), "site-moved")
	rig.refused("a tag without a key that names the old address, from a page on the old one",
		rig.post("old-address.net", "d", "old-address.net", ""), http.StatusForbidden)
	rig.refused("the same tag from a page on the new address",
		rig.post("example.com", "e", "old-address.net", ""), http.StatusForbidden)
	rig.refused("a tag with the key from a page on the old address",
		rig.post("old-address.net", "f", "old-address.net", keyOfExample), http.StatusForbidden)
	rig.storedOn("a tag that names the new address",
		rig.post("example.com", "g", "example.com", ""), "site-moved")
}

// The old address is another team's at once: a site registered there after the change gets its own visits, and the
// site that moved away gets none of them.
func TestTheOldAddressIsAnotherTeamsAtOnce(t *testing.T) {
	moved := keyedSite("site-moved", "old-address.net", keyOfExample)
	rig := newAddressChangeRig(t, moved)
	rig.refused("before", rig.post("elsewhere.org", "a", "old-address.net", ""), http.StatusForbidden)
	if rig.claims["old-address.net"] != 1 {
		t.Fatalf("the claim's cache was not filled (asked %d time(s)): what follows proves nothing", rig.claims["old-address.net"])
	}

	moved.Domain = "example.com"
	rig.sites = append(rig.sites, keyedSite("site-theirs", "old-address.net", keyOfOther))

	rig.storedOn("a visit of the old address's own page", rig.post("old-address.net", "b", "old-address.net", ""), "site-theirs")
	rig.storedOn("the same page, its tag carrying the other team's key", rig.post("old-address.net", "c", "old-address.net", keyOfOther), "site-theirs")
	// * The key of the site that moved away admits nothing from the address it left.
	rig.storedOn("the same page, its tag carrying the key of the site that moved away",
		rig.post("old-address.net", "d", "old-address.net", keyOfExample), "site-theirs")
}

// A site with its first visit still costs one look-up, through the handler: the rule above takes nothing from the
// cache's point (PULSE-193) for every site that counts visits.
func TestASiteWithItsFirstVisitIsStillAnsweredFromMemoryThroughTheHandler(t *testing.T) {
	site := keyedSite("site-live", "example.com", keyOfExample)
	site.FirstEventAt = visitedAt
	rig := newAddressChangeRig(t, site)
	for _, path := range []string{"a", "b", "c"} {
		rig.storedOn("a visit", rig.post("example.com", path, "example.com", keyOfExample), "site-live")
	}
	if rig.claims["example.com"] != 1 {
		t.Errorf("3 visits reached the store %d time(s), want 1", rig.claims["example.com"])
	}
}

// * A visit that ingest turns away is counted for its site (site_ingest_drops), and the count carries the address
// * the site had when the request was read: the store writes it only while the site still has that address, so a
// * count made before a change of address and flushed after it cannot put back what the change deleted
// * (database.Client.FlushIngestDrops). The address is the one the site is REGISTERED under, never the claim.
// *
// * MUTATION CHECK: count a turned-away visit without its site's address (pass "" to Record) and its bucket names
// * none, which the store never writes.
func TestADroppedVisitIsCountedUnderTheAddressTheRequestRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetTestTrafficDomains([]string{"testtraffic.example"})
	t.Cleanup(func() { SetTestTrafficDomains(nil) })

	for _, tc := range []struct {
		label, registered, claim, pageHost, path string
		rules                                    string
		want                                     string
	}{
		{"a page the site excludes", "example.com", "example.com", "example.com", "/admin/users",
			`[{"type":"exclude","pattern":"/admin/**"}]`, "site-1 example.com page_rule_exclude 1"},
		{"the same, by a tag that names the site's www twin", "example.com", "www.example.com", "www.example.com", "/admin/users",
			`[{"type":"exclude","pattern":"/admin/**"}]`, "site-1 example.com page_rule_exclude 1"},
		{"test traffic", "testtraffic.example", "testtraffic.example", "testtraffic.example", "/pricing",
			"", "site-1 testtraffic.example test_traffic 1"},
	} {
		site := &database.Site{ID: "site-1", Domain: tc.registered, UserID: "u1", CollectPagePaths: true, CollectGeoData: "none"}
		if tc.rules != "" {
			site.PageRules = json.RawMessage(tc.rules)
		}
		stored := 0
		db := &mockEventStore{
			getSiteByDomain: func(context.Context, string) (*database.Site, error) { cp := *site; return &cp, nil },
			createEvent:     func(context.Context, *database.Event) error { stored++; return nil },
		}
		spy := &ingestFenceDropSpy{}
		recorder := ingestdrops.New(spy, time.Hour)
		router := gin.New()
		router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, recorder, nil, nil))

		raw, err := json.Marshal(map[string]any{"url": "https://" + tc.pageHost + tc.path, "domain": tc.claim})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "Mozilla/5.0")
		req.Header.Set("Origin", "https://"+tc.pageHost)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted || stored != 0 {
			t.Fatalf("%s: status %d with %d event(s) stored; want 202 and none (%s)", tc.label, w.Code, stored, strings.TrimSpace(w.Body.String()))
		}

		recorder.Flush(context.Background())
		var got []string
		for _, b := range spy.buckets {
			got = append(got, strings.Join([]string{b.SiteID, b.Host, b.Reason, strconv.FormatInt(b.Drops, 10)}, " "))
		}
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: counted as %q, want [%s]", tc.label, got, tc.want)
		}
	}
}
