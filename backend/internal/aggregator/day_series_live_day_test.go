package aggregator_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The day series computes every past day LIVE, with the per-day
// statement the legacy daily_stats writer used (D2, PULSE-236). These tests pin that statement's
// semantics on the product path that now runs it; they pinned the daily_stats write until that
// writer was retired (they were TestAggregatorWritesVisitScopedRatesAndPeopleVisitors,
// TestAggregatorWritesTheDayVisitCount and TestAggregatorStoresNullForUnmeasuredAverages).

// liveDay returns the day series' one bucket for a past UTC day no rollup has confirmed.
func liveDay(t *testing.T, c *database.Client, siteID string, day time.Time) *database.DailyStat {
	t.Helper()
	got, err := c.GetTimeSeriesStats(context.Background(), siteID, day, day.AddDate(0, 0, 1).Add(-time.Microsecond), "day", nil, "UTC")
	if err != nil {
		t.Fatalf("GetTimeSeriesStats(day): %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d buckets for one day, want 1", len(got))
	}
	return got[0]
}

func seedSessionPageview(t *testing.T, c *database.Client, siteID, sessionID string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
		id, siteID, sessionID, ts); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// TestDaySeriesLiveDayCountsVisitScopedRatesAndPeople pins the 26-08-2026 visits split on a live
// past day. Two things must hold at once, and they pull in opposite directions:
//   - bounce_rate / avg_duration / visits are per VISIT (the day below holds two);
//   - visitors is still PEOPLE (that same day holds one).
//
// MUTATION CHECKS (gap_stats, internal/database/stats.go): COUNT(*) for visitors freezes the visit
// count into the people column (visitors=2); dropping visit_no from gap_sessions' GROUP BY makes
// the day one visit (bounce 0, visits 1); COUNT(DISTINCT session_id) for visits gives 1.
func TestDaySeriesLiveDayCountsVisitScopedRatesAndPeople(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)
	// One person, one day, ONE session id — two visits separated by 90 minutes. Visit 1 has two
	// pageviews (measurable); visit 2 has one (a bounce).
	sess := uuid.New().String()
	seedSessionPageview(t, c, site.ID, sess, day.Add(9*time.Hour))
	seedSessionPageview(t, c, site.ID, sess, day.Add(9*time.Hour+5*time.Minute))
	seedSessionPageview(t, c, site.ID, sess, day.Add(11*time.Hour))

	s := liveDay(t, c, site.ID, day)
	if s.Pageviews != 3 {
		t.Errorf("pageviews = %d, want 3", s.Pageviews)
	}
	if s.Visitors != 1 {
		t.Errorf("visitors = %d, want 1 — this column counts PEOPLE, not visits", s.Visitors)
	}
	if s.Visits == nil || *s.Visits != 2 {
		t.Errorf("visits = %v, want 2 — what \"Pages / visit\" divides by (3/2, not 3/1)", s.Visits)
	}
	if s.BounceRate == nil || math.Abs(*s.BounceRate-50) > 0.001 {
		t.Errorf("bounce_rate = %v, want 50 (1 bounced visit of 2)", s.BounceRate)
	}
	if s.AvgDuration == nil || math.Abs(*s.AvgDuration-300) > 0.001 {
		t.Errorf("avg_duration = %v, want 300s (only visit 1 is measurable; visit 2 is unmeasured and "+
			"must be excluded, not averaged in as a zero)", s.AvgDuration)
	}
}

// TestDaySeriesLiveDayLeavesUnmeasuredAveragesNull pins F11 on a live past day: a day whose only
// visit carried no duration, scroll or visible-time signal reports NULL for each — never a
// fabricated zero — while bounce, computable for any population, is 100.
//
// MUTATION CHECK: COALESCE(AVG(duration), 0) in gap_stats fails the duration assertion.
func TestDaySeriesLiveDayLeavesUnmeasuredAveragesNull(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)
	seedSessionPageview(t, c, site.ID, uuid.New().String(), day.Add(12*time.Hour))

	s := liveDay(t, c, site.ID, day)
	if s.Pageviews != 1 || s.Visitors != 1 {
		t.Fatalf("%d pv / %d vis, want 1/1", s.Pageviews, s.Visitors)
	}
	if s.BounceRate == nil || *s.BounceRate != 100 {
		t.Errorf("bounce_rate = %v, want 100", s.BounceRate)
	}
	if s.AvgDuration != nil {
		t.Errorf("avg_duration = %v, want NULL — the day's only visit carried no duration signal", *s.AvgDuration)
	}
	if s.AvgScrollDepth != nil {
		t.Errorf("avg_scroll_depth = %v, want NULL", *s.AvgScrollDepth)
	}
	if s.AvgVisibleDuration != nil {
		t.Errorf("avg_visible_duration = %v, want NULL", *s.AvgVisibleDuration)
	}
}
