package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Every dimension query learned to count DISTINCT SESSIONS alongside pageviews (first
// for the share surface's floor on PEOPLE, removed 21-10-2026, D8; the count stayed as
// each row's visitors). This file is the detector for that change, and it exists
// because of how the change nearly shipped broken.
//
// 🔴 `go build` PROVED NOTHING. rows.Scan checks its argument count at RUNTIME. Five
// queries were left selecting three columns into two-argument scans and the whole
// module compiled cleanly; only a query that actually executes says otherwise. So
// every patched query is called here against a real database with real rows, and the
// visitor count is asserted against a fixture where visitors and pageviews DIFFER —
// a fixture where they were equal would pass with the two columns swapped.

// seedPageview writes one pageview with full dimension coverage.
func seedPageview(t *testing.T, c *database.Client, siteID, sessionID, path string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser,
		                    os, country, city, region, language, timezone, screen_resolution,
		                    referrer, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Edge',
		        'Windows', 'DE', 'Ravensburg', 'Baden-Wurttemberg', 'de-DE', 'Europe/Berlin', '2445x1389',
		        'https://ciphera.net/', $5, false)`,
		id, siteID, sessionID, path, ts)
	if err != nil {
		t.Fatalf("insert pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

func seedGoalEvent(t *testing.T, c *database.Client, siteID, sessionID string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'signup', '/', 'desktop', 'Edge', $4, false)`,
		id, siteID, sessionID, ts)
	if err != nil {
		t.Fatalf("insert goal event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// TestDimensionQueriesReturnDistinctSessionCounts runs every patched query and
// asserts pageviews and visitors independently.
//
// The fixture is deliberately LOPSIDED: two sessions producing five pageviews (4 + 1).
// Every dimension therefore has pageviews=5 and visitors=2, so a query that returned
// the same column twice, scanned them in the wrong order, or silently kept counting
// COUNT(*) fails rather than coincidentally agreeing.
func TestDimensionQueriesReturnDistinctSessionCounts(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	sessionA, sessionB := uuid.New().String(), uuid.New().String()
	// Session A reloads four times; session B lands once. 5 pageviews, 2 people.
	for i := 0; i < 4; i++ {
		seedPageview(t, c, site.ID, sessionA, "/pricing", base.Add(time.Duration(i)*time.Minute))
	}
	seedPageview(t, c, site.ID, sessionB, "/pricing", base.Add(10*time.Minute))
	seedGoalEvent(t, c, site.ID, sessionA, base.Add(11*time.Minute))
	seedGoalEvent(t, c, site.ID, sessionA, base.Add(12*time.Minute))
	seedGoalEvent(t, c, site.ID, sessionB, base.Add(13*time.Minute))

	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	const wantPV, wantVis = 5, 2

	check := func(t *testing.T, name string, pv, vis int) {
		t.Helper()
		if pv != wantPV {
			t.Errorf("%s: pageviews = %d, want %d", name, pv, wantPV)
		}
		if vis != wantVis {
			t.Errorf("%s: visitors = %d, want %d — visitors are people, so reloads must not inflate them",
				name, vis, wantVis)
		}
	}

	t.Run("countries", func(t *testing.T) {
		rows, err := c.GetCountryStats(ctx, site.ID, start, end, 50, nil, false)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Country == "DE" {
				check(t, "countries", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded country DE not returned")
	})

	t.Run("cities", func(t *testing.T) {
		rows, err := c.GetCityStats(ctx, site.ID, start, end, 50, nil, false)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.City == "Ravensburg" {
				check(t, "cities", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded city not returned")
	})

	t.Run("regions", func(t *testing.T) {
		rows, err := c.GetRegionStats(ctx, site.ID, start, end, 50, nil, false)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Region == "Baden-Wurttemberg" {
				check(t, "regions", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded region not returned")
	})

	t.Run("languages", func(t *testing.T) {
		rows, err := c.GetLanguageStats(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Language == "de-DE" {
				check(t, "languages", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded language not returned")
	})

	t.Run("timezones", func(t *testing.T) {
		rows, err := c.GetTimezoneStats(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Timezone == "Europe/Berlin" {
				check(t, "timezones", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded timezone not returned")
	})

	t.Run("browsers", func(t *testing.T) {
		rows, err := c.GetBrowserStats(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Browser == "Edge" {
				check(t, "browsers", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded browser not returned")
	})

	t.Run("os", func(t *testing.T) {
		rows, err := c.GetOSStats(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.OS == "Windows" {
				check(t, "os", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded os not returned")
	})

	t.Run("devices", func(t *testing.T) {
		rows, err := c.GetDeviceStats(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Device == "desktop" {
				check(t, "devices", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded device not returned")
	})

	t.Run("screen resolutions", func(t *testing.T) {
		rows, err := c.GetScreenResolutionStats(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.ScreenResolution == "2445x1389" {
				check(t, "screen resolutions", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded screen resolution not returned")
	})

	t.Run("top pages", func(t *testing.T) {
		rows, err := c.GetTopPages(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Path == "/pricing" {
				check(t, "top pages", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded path not returned")
	})

	t.Run("referrers", func(t *testing.T) {
		rows, err := c.GetTopReferrers(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Referrer == "https://ciphera.net/" {
				check(t, "referrers", r.Pageviews, r.Visitors)
				return
			}
		}
		t.Fatal("seeded referrer not returned")
	})

	t.Run("channels", func(t *testing.T) {
		rows, err := c.GetChannelStats(ctx, site.ID, start, end, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		var total, visitors int
		for _, r := range rows {
			total += r.Pageviews
			if r.Visitors > visitors {
				visitors = r.Visitors
			}
		}
		if total < wantPV {
			t.Errorf("channels: pageviews summed to %d, want at least %d", total, wantPV)
		}
		if visitors != wantVis {
			t.Errorf("channels: visitors = %d, want %d", visitors, wantVis)
		}
	})

	// Entry and exit pages already counted SESSIONS — the CTE yields one row per
	// session — so their visitor count must equal their "pageview" count. Asserting
	// the identity is what stops a later "optimisation" from making one of them a
	// pageview count while the visitors column still reads as people.
	t.Run("entry pages count sessions", func(t *testing.T) {
		rows, err := c.GetEntryPages(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Path != "/pricing" {
				continue
			}
			if r.Pageviews != wantVis || r.Visitors != wantVis {
				t.Errorf("entry pages: pageviews=%d visitors=%d, want both %d (one row per session)",
					r.Pageviews, r.Visitors, wantVis)
			}
			return
		}
		t.Fatal("seeded entry page not returned")
	})

	t.Run("exit pages count sessions", func(t *testing.T) {
		rows, err := c.GetExitPages(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.Path != "/pricing" {
				continue
			}
			if r.Pageviews != wantVis || r.Visitors != wantVis {
				t.Errorf("exit pages: pageviews=%d visitors=%d, want both %d", r.Pageviews, r.Visitors, wantVis)
			}
			return
		}
		t.Fatal("seeded exit page not returned")
	})

	// Goal counts are EVENTS: three signups from two sessions. Count is 3 events and
	// Visitors is 2 people; reading Count as people would describe two people as three.
	t.Run("goal counts separate events from people", func(t *testing.T) {
		rows, err := c.GetGoalCounts(ctx, site.ID, start, end, 50, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, r := range rows {
			if r.EventName != "signup" {
				continue
			}
			if r.Count != 3 {
				t.Errorf("goal counts: count = %d, want 3 events", r.Count)
			}
			if r.Visitors != 2 {
				t.Errorf("goal counts: visitors = %d, want 2 people", r.Visitors)
			}
			return
		}
		t.Fatal("seeded goal event not returned")
	})
}
