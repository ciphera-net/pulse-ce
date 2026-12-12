package database_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// * Per-dimension bounce/duration rates (deck metric propagation, Tier 2).
// * The load-bearing property under test: every dimension's rates share the
// * HEADLINE's exact session definitions (F16 — one definition per metric),
// * and unmeasured is NULL, never 0 (F11).

func fptr(f float64) *float64 { return &f }

// insertRateEvent writes one event with the columns the rate queries read.
// Empty-string referrer/country/utmSource insert as NULL; nil duration = no
// beacon (unmeasured for a single-pageview session).
func insertRateEvent(t *testing.T, c *database.Client, siteID, sessionID, eventName, path, browser, referrer, country, utmSource string, duration *float64, ts time.Time) {
	t.Helper()
	nullable := func(s string) interface{} {
		if s == "" {
			return nil
		}
		return s
	}
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, referrer, country, utm_source, duration, timestamp, excluded)
		VALUES ($1, $2, $3, $4, $5, 'desktop', $6, $7, $8, $9, $10, $11, false)`,
		id, siteID, sessionID, eventName, path, browser, nullable(referrer), nullable(country), nullable(utmSource), duration, ts,
	)
	if err != nil {
		t.Fatalf("insert rate event: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id)
	})
}

func wantRate(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %v", name, want)
	}
	if math.Abs(*got-want) > 0.01 {
		t.Fatalf("%s: got %v, want %v", name, *got, want)
	}
}

// * TestDimensionRatesTieOutWithHeadline seeds three sessions with known
// * bounce/duration shapes and asserts the per-browser rates agree with
// * GetStatsForDateRange's definitions over the same population: gap-derived
// * duration, single-pageview NULL-beacon sessions excluded from the duration
// * average (F11) but counted as bounces.
func TestDimensionRatesTieOutWithHeadline(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	s1, s2, s3 := uuid.New().String(), uuid.New().String(), uuid.New().String()
	// s1: two pageviews 60s apart → not a bounce, duration 60 (gap-derived)
	insertRateEvent(t, c, site.ID, s1, "pageview", "/a", "Chrome", "", "", "", nil, base)
	insertRateEvent(t, c, site.ID, s1, "pageview", "/b", "Chrome", "", "", "", nil, base.Add(60*time.Second))
	// s2: single pageview, no beacon → bounce, duration UNMEASURED
	insertRateEvent(t, c, site.ID, s2, "pageview", "/a", "Chrome", "", "", "", nil, base.Add(5*time.Minute))
	// s3: single pageview WITH a 30s beacon → bounce, duration 30
	insertRateEvent(t, c, site.ID, s3, "pageview", "/a", "Firefox", "", "", "", fptr(30), base.Add(10*time.Minute))

	start, end := base.Add(-time.Minute), base.Add(time.Hour)

	headline, err := c.GetStatsForDateRange(context.Background(), site.ID, start, end, "UTC")
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}
	wantRate(t, "headline bounce", headline.BounceRate, 200.0/3.0)
	wantRate(t, "headline duration", headline.AvgDuration, 45) // (60+30)/2, s2 excluded

	browsers, err := c.GetBrowserStats(context.Background(), site.ID, start, end, 10, nil)
	if err != nil {
		t.Fatalf("GetBrowserStats: %v", err)
	}
	if len(browsers) != 2 {
		t.Fatalf("browsers: got %d rows, want 2", len(browsers))
	}
	chrome, firefox := browsers[0], browsers[1] // pageview-ranked: Chrome 3, Firefox 1
	if chrome.Browser != "Chrome" || chrome.Pageviews != 3 || chrome.Visitors != 2 {
		t.Fatalf("chrome counts wrong: %+v", chrome)
	}
	wantRate(t, "chrome bounce", chrome.BounceRate, 50)    // s2 bounced, s1 did not
	wantRate(t, "chrome duration", chrome.AvgDuration, 60) // only s1 has a signal
	if firefox.Browser != "Firefox" || firefox.Visitors != 1 {
		t.Fatalf("firefox counts wrong: %+v", firefox)
	}
	wantRate(t, "firefox bounce", firefox.BounceRate, 100)
	wantRate(t, "firefox duration", firefox.AvgDuration, 30)
}

// * TestDimensionRatesMembershipSpansSlices: a session whose pageviews carry
// * different referrers is a member of BOTH slices (matching the historical
// * visitor count), and each slice reports the WHOLE session's behaviour.
func TestDimensionRatesMembershipSpansSlices(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	s1 := uuid.New().String()
	insertRateEvent(t, c, site.ID, s1, "pageview", "/a", "Chrome", "https://google.com", "", "", nil, base)
	insertRateEvent(t, c, site.ID, s1, "pageview", "/b", "Chrome", "", "", "", nil, base.Add(30*time.Second))

	refs, err := c.GetTopReferrers(context.Background(), site.ID, base.Add(-time.Minute), base.Add(time.Hour), 10, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("referrers: got %d rows, want 2 (google + Direct)", len(refs))
	}
	for _, r := range refs {
		if r.Visitors != 1 || r.Pageviews != 1 {
			t.Fatalf("slice %q counts wrong: %+v", r.Referrer, r)
		}
		wantRate(t, r.Referrer+" bounce", r.BounceRate, 0)     // the WHOLE session had 2 pageviews
		wantRate(t, r.Referrer+" duration", r.AvgDuration, 30) // whole-session duration in both slices
	}
}

// * TestDimensionRatesUnmeasuredDurationIsNil: a slice whose only session has
// * one pageview and no beacon reports bounce 100 and a NIL duration — never a
// * fabricated zero.
func TestDimensionRatesUnmeasuredDurationIsNil(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	insertRateEvent(t, c, site.ID, uuid.New().String(), "pageview", "/a", "Chrome", "", "BE", "", nil, base)

	countries, err := c.GetCountryStats(context.Background(), site.ID, base.Add(-time.Minute), base.Add(time.Hour), 10, nil, false)
	if err != nil {
		t.Fatalf("GetCountryStats: %v", err)
	}
	if len(countries) != 1 || countries[0].Country != "BE" {
		t.Fatalf("countries wrong: %+v", countries)
	}
	wantRate(t, "bounce", countries[0].BounceRate, 100)
	if countries[0].AvgDuration != nil {
		t.Fatalf("unmeasured duration must be nil, got %v", *countries[0].AvgDuration)
	}
}

// * TestDimensionRatesCampaignsDivergencePreserved: campaigns still count ANY
// * event carrying a utm_source (not just pageviews) and rank by visitors,
// * while their rates come from the pageview-session definitions; a utm-only
// * session stays counted with no rate contribution.
func TestDimensionRatesCampaignsDivergencePreserved(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	// c1: utm pageview + a second plain pageview 40s later → member, not a bounce, duration 40
	c1 := uuid.New().String()
	insertRateEvent(t, c, site.ID, c1, "pageview", "/l", "Chrome", "", "", "nl", nil, base)
	insertRateEvent(t, c, site.ID, c1, "pageview", "/b", "Chrome", "", "", "", nil, base.Add(40*time.Second))
	// c2: a custom (non-pageview) utm event only → counted as a campaign visitor, no pageview session
	insertRateEvent(t, c, site.ID, uuid.New().String(), "signup", "/l", "Chrome", "", "", "nl", nil, base.Add(2*time.Minute))

	campaigns, err := c.GetCampaigns(context.Background(), site.ID, base.Add(-time.Minute), base.Add(time.Hour), 10, nil)
	if err != nil {
		t.Fatalf("GetCampaigns: %v", err)
	}
	if len(campaigns) != 1 {
		t.Fatalf("campaigns: got %d rows, want 1", len(campaigns))
	}
	row := campaigns[0]
	if row.Source != "nl" || row.Visitors != 2 || row.Pageviews != 2 {
		t.Fatalf("campaign counts wrong (want visitors 2 incl. the custom-event session, pageviews 2 utm events): %+v", row)
	}
	wantRate(t, "campaign bounce", row.BounceRate, 0)     // only c1 has pageview-session data; 2 pageviews → no bounce
	wantRate(t, "campaign duration", row.AvgDuration, 40) // c1's whole-session duration
}

// * TestDimensionRatesFollowActiveFilters: with a page filter active, rates
// * describe the FILTERED event set (consistent with the filtered headline):
// * a two-page session filtered to one path reads as a single-pageview session.
func TestDimensionRatesFollowActiveFilters(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	s1 := uuid.New().String()
	insertRateEvent(t, c, site.ID, s1, "pageview", "/a", "Chrome", "", "", "", nil, base)
	insertRateEvent(t, c, site.ID, s1, "pageview", "/b", "Chrome", "", "", "", nil, base.Add(60*time.Second))

	filters := []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/a"}}}
	pages, err := c.GetTopPages(context.Background(), site.ID, base.Add(-time.Minute), base.Add(time.Hour), 10, filters)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	if len(pages) != 1 || pages[0].Path != "/a" || pages[0].Visitors != 1 {
		t.Fatalf("filtered pages wrong: %+v", pages)
	}
	wantRate(t, "filtered bounce", pages[0].BounceRate, 100) // one pageview within the filtered set
	if pages[0].AvgDuration != nil {
		t.Fatalf("filtered duration must be nil (no signal in the filtered set), got %v", *pages[0].AvgDuration)
	}
}

// * TestTopPagesRankByViews: the Pages block ranks by VIEWS, not visitors
// * (ruling 01-09-2026 — the one dimension exempt from the 31-08
// * visitors-desc rule). One reader hammering a page outranks three readers
// * who each glanced at another; under visitors-desc the order flips, so
// * this fixture discriminates.
func TestTopPagesRankByViews(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	// /popular: ONE session, five pageviews.
	s1 := uuid.New().String()
	for i := 0; i < 5; i++ {
		insertRateEvent(t, c, site.ID, s1, "pageview", "/popular", "Chrome", "", "", "", nil, base.Add(time.Duration(i)*10*time.Second))
	}
	// /crowded: THREE sessions, one pageview each.
	for i := 0; i < 3; i++ {
		insertRateEvent(t, c, site.ID, uuid.New().String(), "pageview", "/crowded", "Chrome", "", "", "", nil, base.Add(time.Duration(i)*10*time.Second))
	}

	pages, err := c.GetTopPages(context.Background(), site.ID, base.Add(-time.Minute), base.Add(time.Hour), 10, nil)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(pages), pages)
	}
	if pages[0].Path != "/popular" || pages[0].Pageviews != 5 || pages[0].Visitors != 1 {
		t.Fatalf("views must rank first: got %+v", pages[0])
	}
	if pages[1].Path != "/crowded" || pages[1].Pageviews != 3 || pages[1].Visitors != 3 {
		t.Fatalf("crowded row wrong: %+v", pages[1])
	}
}
