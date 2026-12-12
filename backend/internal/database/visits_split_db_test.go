package database_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The 26-08-2026 visits split, pinned against real SQL.
//
// A VISIT is a maximal run of pageviews whose consecutive gaps are <= 1800s,
// bounded by the day-session. Before this change a "session" was the whole
// site-local DAY, which is why average visit duration read 47 minutes on
// production and bounce rate meant "bounced days".
//
// 🔴 WHY THE PRE-EXISTING SUITE CANNOT COVER THIS. Every stats fixture in this
// package spaces its events a few MINUTES apart, so each session already
// contained exactly one visit and every assertion holds identically under both
// definitions. The whole suite stayed green through the re-key. These tests
// exist because a passing suite proved nothing here — each one below places a
// gap either side of the 1800s boundary, which is the only shape that can tell
// the two definitions apart.
//
// MUTATION CHECK: drop `visit_no` from the GROUP BY in stats.go's visits CTE,
// or flip VisitBoundaryPredicate's `> 1800` to `>= 1800`, or restore the naive
// `BOOL_OR(duration IS NOT NULL OR prev_ts IS NOT NULL)` signal — each makes at
// least one case below fail.

// visitsFixture seeds ONE session (one site-local day, one person) containing
// two visits, and returns the range covering it.
//
//	visit 1: 10:00 and 10:05  — two pageviews, a measurable 5-minute in-visit gap
//	         ...90 minutes of silence: a visit boundary...
//	visit 2: 11:35            — one pageview, NO beacon
//
// Under the OLD day-session definition this is 1 session, 3 pageviews, NOT a
// bounce, with a duration of 300s (the 90-minute gap contributes 0).
// Under VISITS it is 2 visits, one of which bounced, and only visit 1 is
// measurable at all.
func visitsFixture(t *testing.T, db *database.Client, siteID string) (time.Time, time.Time) {
	t.Helper()
	base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
	seedStatsEvent(t, db, siteID, "vs-one-day", base, nil, nil)
	seedStatsEvent(t, db, siteID, "vs-one-day", base.Add(5*time.Minute), nil, nil)
	seedStatsEvent(t, db, siteID, "vs-one-day", base.Add(95*time.Minute), nil, nil)
	return base.Add(-time.Hour), base.Add(3 * time.Hour)
}

func TestVisitsSplitHeadlineCountsVisitsNotDays(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	start, end := visitsFixture(t, db, site.ID)

	stats, err := db.GetStatsForDateRange(ctx, site.ID, start, end, "UTC")
	if err != nil {
		t.Fatal(err)
	}

	if stats.Visits != 2 {
		t.Errorf("visits = %d, want 2 (one day-session split by a 90-minute gap)", stats.Visits)
	}
	if stats.Visitors != 1 {
		t.Errorf("visitors = %d, want 1 — splitting visits must NOT invent people", stats.Visitors)
	}
	if stats.Pageviews != 3 {
		t.Errorf("pageviews = %d, want 3 — splitting visits must NOT change the page count", stats.Pageviews)
	}

	// The second visit is a single pageview: one bounce out of two visits.
	// Under the old definition this whole day was one non-bounced session.
	if stats.BounceVisits != 1 {
		t.Errorf("bounce_visits = %d, want 1", stats.BounceVisits)
	}
	if stats.BounceRate == nil || math.Abs(*stats.BounceRate-50) > 0.001 {
		t.Errorf("bounce_rate = %v, want 50 (1 of 2 visits)", stats.BounceRate)
	}

	// 🔴 F11 under per-visit grouping. Visit 2's only row HAS a non-NULL prev_ts
	// (the 90-minute gap that ended visit 1) but no beacon and no in-visit gap,
	// so it is UNMEASURED. The naive signal predicate would call it measured and
	// average in a fabricated 0-second visit, dragging 300s down to 150s.
	if stats.DurationMeasuredVisits != 1 {
		t.Errorf("duration_measured_visits = %d, want 1 (only visit 1 is measurable)", stats.DurationMeasuredVisits)
	}
	if stats.AvgDuration == nil {
		t.Fatal("avg_duration is nil, want the measured visit's 300s")
	}
	if math.Abs(*stats.AvgDuration-300) > 0.001 {
		t.Errorf("avg_duration = %.1fs, want 300s — a fabricated zero-second second visit halves this to 150s",
			*stats.AvgDuration)
	}
}

// The boundary itself: exactly 1800s continues a visit, 1801s starts a new one.
// An off-by-one here silently re-cuts every visit in the product.
func TestVisitsSplitBoundaryIsStrictlyGreaterThan1800(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)

	for _, tc := range []struct {
		name string
		gap  time.Duration
		want int
		sess string
	}{
		{"exactly 30 minutes stays one visit", 1800 * time.Second, 1, "vs-edge-exact"},
		{"one second more splits", 1801 * time.Second, 2, "vs-edge-over"},
		{"one second less stays one visit", 1799 * time.Second, 1, "vs-edge-under"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := dbtesting.SeedSite(t, db, orgID)
			t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })
			base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
			seedStatsEvent(t, db, site.ID, tc.sess, base, nil, nil)
			seedStatsEvent(t, db, site.ID, tc.sess, base.Add(tc.gap), nil, nil)

			stats, err := db.GetStatsForDateRange(ctx, site.ID, base.Add(-time.Hour), base.Add(5*time.Hour), "UTC")
			if err != nil {
				t.Fatal(err)
			}
			if stats.Visits != tc.want {
				t.Errorf("gap %s: visits = %d, want %d", tc.gap, stats.Visits, tc.want)
			}
		})
	}
}

// Every rate in the product must carry ONE definition (the F16 rule). The
// dimension breakdowns join their own slice against the visits CTE, so a
// mis-keyed join would multiply the denominator — this ties them back to the
// headline over the identical population.
func TestVisitsSplitDimensionRatesTieOutWithHeadline(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	start, end := visitsFixture(t, db, site.ID)

	stats, err := db.GetStatsForDateRange(ctx, site.ID, start, end, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	devices, err := db.GetDeviceStats(ctx, site.ID, start, end, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 {
		t.Fatalf("expected one device row, got %d", len(devices))
	}
	d := devices[0]

	if d.Pageviews != stats.Pageviews {
		t.Errorf("device pageviews = %d, headline = %d — a slice keyed on the session while the "+
			"rates are keyed on the visit multiplies this", d.Pageviews, stats.Pageviews)
	}
	if d.Visitors != stats.Visitors {
		t.Errorf("device visitors = %d, headline = %d", d.Visitors, stats.Visitors)
	}
	if d.BounceRate == nil || stats.BounceRate == nil || math.Abs(*d.BounceRate-*stats.BounceRate) > 0.001 {
		t.Errorf("device bounce_rate = %v, headline = %v — one metric, one definition", d.BounceRate, stats.BounceRate)
	}
	if d.AvgDuration == nil || stats.AvgDuration == nil || math.Abs(*d.AvgDuration-*stats.AvgDuration) > 0.001 {
		t.Errorf("device avg_duration = %v, headline = %v", d.AvgDuration, stats.AvgDuration)
	}
}

// Entry and exit pages become per-VISIT. Their visitors column must stay a count of
// PEOPLE even though a row is now one visit — mirroring the row count would report one
// person as two on two visits.
func TestVisitsSplitEntryExitPagesArePerVisitButCountPeople(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// One person, one day, two visits — both landing on '/'.
	start, end := visitsFixture(t, db, site.ID)

	entries, err := db.GetEntryPages(ctx, site.ID, start, end, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Path != "/" {
		t.Fatalf("expected one entry row for /, got %+v", entries)
	}
	if entries[0].Pageviews != 2 {
		t.Errorf("entry visits = %d, want 2 (one per visit, not one per day)", entries[0].Pageviews)
	}
	if entries[0].Visitors != 1 {
		t.Errorf("entry visitors = %d, want 1 — visitors count PEOPLE, and two "+
			"visits by one person must not read as two people", entries[0].Visitors)
	}

	exits, err := db.GetExitPages(ctx, site.ID, start, end, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(exits) != 1 || exits[0].Pageviews != 2 || exits[0].Visitors != 1 {
		t.Fatalf("exit pages: got %+v, want one row with 2 visits and 1 visitor", exits[0])
	}
}
