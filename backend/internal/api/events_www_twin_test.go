package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// * The www fallback at the handler (an internal note). The store's half,
// * which site a claim resolves to (exact first, the twin, a deleted exact site refusing), is the real query's and is
// * proven against Postgres in database/site_ingest_domain_test.go. These pin what the handler does with the answer:
// * the event is recorded on the resolved site, and the Origin/Referer check admits a page inside the claimed domain's
// * tree or the resolved site's, and nothing else, in both directions.
// *
// * Assertions are on the stored row, never on the status alone: ingest answers 202 on paths that store nothing.

// wwwTwinSite is a site registered under `domain`, collecting what the ordinary handler tests collect.
func wwwTwinSite(id, domain string) *database.Site {
	return &database.Site{
		ID: id, Domain: domain, UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none",
	}
}

// postWWWTwinEvent sends one pageview claiming `claim` to a handler whose store resolves claims from `resolves` (a claim
// missing there is no site), and returns the response and the events stored.
func postWWWTwinEvent(t *testing.T, resolves map[string]*database.Site, claim string, headers map[string]string) (*httptest.ResponseRecorder, []*database.Event) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var stored []*database.Event
	db := &mockEventStore{
		getSiteByDomain: func(_ context.Context, domain string) (*database.Site, error) {
			site := resolves[domain]
			if site == nil {
				return nil, nil
			}
			cp := *site
			return &cp, nil
		},
		createEvent: func(_ context.Context, event *database.Event) error {
			stored = append(stored, event)
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"` + claim + `","url":"https://` + claim + `/pricing"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w, stored
}

func requireTwinStored(t *testing.T, label string, w *httptest.ResponseRecorder, stored []*database.Event, siteID string) {
	t.Helper()
	if len(stored) != 1 {
		t.Fatalf("%s: %d event(s) stored, want 1 (status %d, %s)", label, len(stored), w.Code, strings.TrimSpace(w.Body.String()))
	}
	if stored[0].SiteID != siteID {
		t.Fatalf("%s: event stored on site %q, want %q", label, stored[0].SiteID, siteID)
	}
}

func requireTwinRefused(t *testing.T, label string, w *httptest.ResponseRecorder, stored []*database.Event, wantStatus int) {
	t.Helper()
	if w.Code != wantStatus || len(stored) != 0 {
		t.Fatalf("%s: status %d with %d event(s) stored, want %d and none (%s)", label, w.Code, len(stored), wantStatus, strings.TrimSpace(w.Body.String()))
	}
}

// * The case the fallback exists for: the WordPress plugin's default domain kept WordPress's own "www." host, the
// * site was registered without it, and the page is on the www host. The event lands on the site, and the twin
// * resolution is counted under claimed="www".
// *
// * MUTATION CHECK: refuse an event whose site.Domain differs from its claim (exact-only behaviour, kept as a guard)
// * and both cases go red; drop the twin counter and the count goes red.
func TestWWWClaimIsRecordedOnTheSiteRegisteredWithoutIt(t *testing.T) {
	site := wwwTwinSite("site-apex", "example.com")
	resolves := map[string]*database.Site{"example.com": site, "www.example.com": site}
	before := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("www"))

	w, stored := postWWWTwinEvent(t, resolves, "www.example.com", map[string]string{"Origin": "https://www.example.com"})
	requireTwinStored(t, "www claim from the www page", w, stored, "site-apex")

	// * The Referer arm reads the same check.
	w, stored = postWWWTwinEvent(t, resolves, "www.example.com", map[string]string{"Referer": "https://www.example.com/pricing"})
	requireTwinStored(t, "www claim, Referer only", w, stored, "site-apex")

	if got := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("www")) - before; got != 2 {
		t.Errorf("pulse_ingest_www_twin_resolutions_total{claimed=\"www\"} rose by %v, want 2", got)
	}
}

// * The other direction: a site registered as www.example.com, a tag claiming example.com (the tracker's
// * auto-detected domain drops "www.", and plugin 1.4.1's default does too). Accepted from the www page and from
// * the apex page, both inside the claim's tree.
// *
// * MUTATION CHECK: drop the claim's tree from the Origin check (keep only site.Domain's) and the apex page goes red
// * (example.com is not inside www.example.com's tree).
func TestApexClaimIsRecordedOnTheSiteRegisteredWithWWW(t *testing.T) {
	site := wwwTwinSite("site-www", "www.example.com")
	resolves := map[string]*database.Site{"example.com": site, "www.example.com": site}
	before := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("apex"))

	for _, origin := range []string{"https://www.example.com", "https://example.com"} {
		w, stored := postWWWTwinEvent(t, resolves, "example.com", map[string]string{"Origin": origin})
		requireTwinStored(t, "apex claim from "+origin, w, stored, "site-www")
	}

	if got := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("apex")) - before; got != 2 {
		t.Errorf("pulse_ingest_www_twin_resolutions_total{claimed=\"apex\"} rose by %v, want 2", got)
	}
}

// * WordPress with its address at www.example.com and its pages at example.com: the plugin (up to 1.4.0) claimed the
// * www host from the apex page. The site registered as example.com takes the event, because the page is inside the
// * resolved site's own tree, even though it is outside the claim's. Every page there could claim example.com itself,
// * so admitting it widens nothing.
// *
// * MUTATION CHECK: drop site.Domain's tree from the Origin check (compare with the claim alone) and this goes red
// * (403).
func TestApexPageClaimingWWWIsRecordedOnTheSiteRegisteredWithoutIt(t *testing.T) {
	site := wwwTwinSite("site-apex", "example.com")
	resolves := map[string]*database.Site{"example.com": site, "www.example.com": site}

	w, stored := postWWWTwinEvent(t, resolves, "www.example.com", map[string]string{"Origin": "https://example.com"})
	requireTwinStored(t, "www claim from the apex page", w, stored, "site-apex")
	w, stored = postWWWTwinEvent(t, resolves, "www.example.com", map[string]string{"Origin": "https://shop.example.com"})
	requireTwinStored(t, "www claim from a subdomain of the site", w, stored, "site-apex")
}

// * The site's tree adds nothing when the claim matched exactly: with example.com and www.example.com registered as
// * two sites, a www.example.com claim from the apex page resolves to the www site, and the apex page is outside both
// * www.example.com's tree and the claim's, so it is refused as it always was.
func TestExactMatchGainsNoPagesFromTheSiteTree(t *testing.T) {
	apex, www := wwwTwinSite("site-apex", "example.com"), wwwTwinSite("site-www", "www.example.com")
	resolves := map[string]*database.Site{"example.com": apex, "www.example.com": www}

	w, stored := postWWWTwinEvent(t, resolves, "www.example.com", map[string]string{"Origin": "https://example.com"})
	requireTwinRefused(t, "www claim from the apex page, both registered", w, stored, http.StatusForbidden)
}

// * An exact match is not a twin resolution: nothing is counted, and the event lands on the exact site. Two sites
// * under the two spellings stay apart (the store answers each claim with its own; the order is the query's, proven
// * in database/site_ingest_domain_test.go).
func TestExactMatchIsNotCountedAsATwin(t *testing.T) {
	apex, www := wwwTwinSite("site-apex", "example.com"), wwwTwinSite("site-www", "www.example.com")
	resolves := map[string]*database.Site{"example.com": apex, "www.example.com": www}
	beforeWWW := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("www"))
	beforeApex := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("apex"))

	w, stored := postWWWTwinEvent(t, resolves, "www.example.com", map[string]string{"Origin": "https://www.example.com"})
	requireTwinStored(t, "www claim with both registered", w, stored, "site-www")
	w, stored = postWWWTwinEvent(t, resolves, "example.com", map[string]string{"Origin": "https://example.com"})
	requireTwinStored(t, "apex claim with both registered", w, stored, "site-apex")

	if d := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("www")) - beforeWWW; d != 0 {
		t.Errorf("an exact www match moved the twin counter by %v", d)
	}
	if d := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("apex")) - beforeApex; d != 0 {
		t.Errorf("an exact apex match moved the twin counter by %v", d)
	}
}

// * Whatever the direction of the twin, a page outside both the claimed domain's tree and the resolved site's is
// * refused, including the look-alikes a suffix test without the dot would admit.
func TestTwinResolutionKeepsTheOriginCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		site  *database.Site
		claim string
	}{
		{"www claim, site without www", wwwTwinSite("site-apex", "example.com"), "www.example.com"},
		{"apex claim, site with www", wwwTwinSite("site-www", "www.example.com"), "example.com"},
	} {
		resolves := map[string]*database.Site{"example.com": tc.site, "www.example.com": tc.site}
		for _, origin := range []string{"https://evil.com", "https://example.com.evil.com", "https://www.example.com.evil.com", "https://notexample.com", "https://wwwexample.com"} {
			w, stored := postWWWTwinEvent(t, resolves, tc.claim, map[string]string{"Origin": origin})
			requireTwinRefused(t, tc.name+" from "+origin, w, stored, http.StatusForbidden)
		}
		w, stored := postWWWTwinEvent(t, resolves, tc.claim, map[string]string{"Referer": "https://evil.com/" + tc.claim})
		requireTwinRefused(t, tc.name+", foreign Referer", w, stored, http.StatusForbidden)
	}
}

// * Neither spelling registered: refused (with the one refusal, refuseIngest, since 12-12-2026; a 404 before),
// * nothing stored, and the refusal is counted (it used to leave no trace but an access-log status).
// *
// * MUTATION CHECK: drop the counter from the branch that refuses an unknown claim and this goes red.
func TestUnknownDomainIsRefusedAndCounted(t *testing.T) {
	before := testutil.ToFloat64(metrics.IngestUnknownDomainEvents)

	for _, claim := range []string{"unregistered.example", "www.unregistered.example"} {
		w, stored := postWWWTwinEvent(t, map[string]*database.Site{}, claim, map[string]string{"Origin": "https://" + claim})
		requireTwinRefused(t, claim, w, stored, http.StatusForbidden)
	}

	if got := testutil.ToFloat64(metrics.IngestUnknownDomainEvents) - before; got != 2 {
		t.Errorf("pulse_ingest_unknown_domain_events_total rose by %v over two refused events, want 2", got)
	}
}

// * Test traffic is decided by the site the event is recorded on as well as by the claim: an allowlisted site found
// * through its twin is still test traffic, and is not stored. The control, a site not on the allowlist reached the
// * same way, is stored.
// *
// * MUTATION CHECK: ask isTestTrafficDomain about the claim alone and the first case stores the event.
func TestTestTrafficFollowsTheResolvedSite(t *testing.T) {
	SetTestTrafficDomains([]string{"testtraffic.example"})
	t.Cleanup(func() { SetTestTrafficDomains(nil) })

	allowlisted := wwwTwinSite("site-test", "testtraffic.example")
	w, stored := postWWWTwinEvent(t, map[string]*database.Site{"www.testtraffic.example": allowlisted}, "www.testtraffic.example",
		map[string]string{"Origin": "https://www.testtraffic.example"})
	if w.Code != http.StatusAccepted || len(stored) != 0 {
		t.Fatalf("allowlisted site through its twin: status %d with %d event(s) stored, want 202 and none (test traffic)", w.Code, len(stored))
	}

	ordinary := wwwTwinSite("site-apex", "example.com")
	w, stored = postWWWTwinEvent(t, map[string]*database.Site{"www.example.com": ordinary}, "www.example.com",
		map[string]string{"Origin": "https://www.example.com"})
	requireTwinStored(t, "control: an ordinary site through its twin", w, stored, "site-apex")
}

// * The tree test refuses an empty domain outright. The lookup only ever returns a site whose domain is the claim or
// * its twin, so this is a guard, not a case: without it, `"." + ""` turns the suffix test into "ends with a dot", and
// * a site row with no domain would admit any fully qualified host such as "evil.com.".
// *
// * MUTATION CHECK: drop the `d != ""` guard from inTree and this goes red.
func TestAnEmptySiteDomainAdmitsNoPage(t *testing.T) {
	broken := wwwTwinSite("site-broken", "")
	resolves := map[string]*database.Site{"example.com": broken}

	w, stored := postWWWTwinEvent(t, resolves, "example.com", map[string]string{"Origin": "https://evil.com."})
	requireTwinRefused(t, "fully qualified foreign host", w, stored, http.StatusForbidden)
}
