package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The 163 visitor-identity semantics, pinned end to end against a real schema.
//
// The population below is built so every dedup rule has to fire to produce the
// expected total, and the OLD (session-count) semantics produce a DIFFERENT
// number — so a regression to COUNT(DISTINCT session_id) cannot pass:
//
//	visitor vA — three sessions on three days ............ 1 visitor (was 3)
//	two pre-rollout sessions, visitor_id NULL ............ 2 visitors (fallback:
//	    a row that predates the column keeps per-day semantics, per row)
//	visitor vC — one session MIXED (NULL row ingested just before the deploy,
//	    valued row just after) plus a later same-visitor session ... 1 visitor
//	    (MIN() must skip the NULL and adopt the value; was 2)
//
//	vkey total = 4. Session count = 7. Pageviews = 8.
func TestVisitorIdentityRangeDedup(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID)
	})

	base := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Hour)
	day := func(d int, minutes int) time.Time {
		return base.Add(time.Duration(d)*24*time.Hour + time.Duration(minutes)*time.Minute)
	}

	vA, vC := "visitor-A", "visitor-C"
	rows := []struct {
		session string
		visitor *string
		ts      time.Time
	}{
		{"sess-A1", &vA, day(0, 0)},
		{"sess-A2", &vA, day(1, 0)},
		{"sess-A3", &vA, day(2, 0)},
		{"sess-B1", nil, day(0, 30)},
		{"sess-B2", nil, day(1, 30)},
		{"sess-C1", nil, day(1, 45)}, // pre-deploy row of the mixed session
		{"sess-C1", &vC, day(1, 50)}, // post-deploy row, same session
		{"sess-C2", &vC, day(2, 45)},
	}
	for _, r := range rows {
		ev := &database.Event{
			SiteID:     site.ID,
			SessionID:  r.session,
			VisitorID:  r.visitor,
			EventName:  "pageview",
			Path:       "/",
			DeviceType: "desktop",
			Timestamp:  r.ts,
			CreatedAt:  r.ts,
		}
		if err := c.CreateEvent(ctx, ev); err != nil {
			t.Fatalf("seed event %s@%s: %v", r.session, r.ts, err)
		}
	}

	start, end := base.Add(-time.Hour), base.Add(4*24*time.Hour)

	t.Run("range total (unfiltered)", func(t *testing.T) {
		stats, err := c.GetStatsForDateRange(ctx, site.ID, start, end, "UTC")
		if err != nil {
			t.Fatal(err)
		}
		if stats.Visitors != 4 {
			t.Errorf("visitors = %d, want 4 (deduplicated people, not 6 sessions)", stats.Visitors)
		}
		if stats.Pageviews != 8 {
			t.Errorf("pageviews = %d, want 8", stats.Pageviews)
		}
	})

	t.Run("range total (filtered)", func(t *testing.T) {
		stats, err := c.GetFilteredStatsForDateRange(ctx, site.ID, start, end,
			[]database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"desktop"}}})
		if err != nil {
			t.Fatal(err)
		}
		if stats.Visitors != 4 {
			t.Errorf("filtered visitors = %d, want 4", stats.Visitors)
		}
	})

	t.Run("dimension breakdown (shared builder)", func(t *testing.T) {
		pages, err := c.GetTopPages(ctx, site.ID, start, end, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(pages) != 1 || pages[0].Path != "/" {
			t.Fatalf("expected one page row for /, got %+v", pages)
		}
		if pages[0].Visitors != 4 {
			t.Errorf("page visitors = %d, want 4", pages[0].Visitors)
		}
	})

	t.Run("pages with visitors query", func(t *testing.T) {
		pages, err := c.GetTopPagesWithVisitors(ctx, site.ID, start, end, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(pages) != 1 || pages[0].Visitors != 4 {
			t.Fatalf("pages-with-visitors: got %+v, want one row with 4 — visitors are deduplicated people", pages)
		}
	})
}
