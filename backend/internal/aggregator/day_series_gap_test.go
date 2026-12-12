package aggregator_test

import (
	"context"
	"database/sql"
	"math"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDaySeriesGapDaysEqualTheLegacyDailyStatsRow pins D2 (PULSE-236): the unfiltered day series
// (GetTimeSeriesStats, interval "day") no longer reads daily_stats (or, since PUL-17 Phase 2,
// dashboard_daily) for a past day. It computes every past day live, with the per-day statement the legacy daily_stats
// writer used — so the oracle here is that writer's statement, frozen below
// (legacyDailyStatsDayStatement) as it ran until D2 retired the writer: run over exactly one
// site-local day's [start, end), every live past day must equal its row, column for column. Covers an hour-spanning visit, the DST fall-back day, a two-visit session and a legacy
// session crossing site-local midnight (split per day by the writer, so by the live arm too).
//
// (Until migration 227 dropped daily_stats, and migration 242 dashboard_daily, a sentinel row in
// each proved the series never read it; a read of either table would now fail outright.)
// MUTATION CHECKS: key gap_events'
// sessions without the day (the crossing session's day-A page time takes day B's next pageview);
// drop gap_stats' GROUP BY day (the two days collapse into one row).
func TestDaySeriesGapDaysEqualTheLegacyDailyStatsRow(t *testing.T) {
	c, siteID := setupHourlyRollupFixture(t)
	ctx := context.Background()
	dA, _, _ := dayRange("2025-10-25", brussels)
	dB, _, _ := dayRange("2025-10-26", brussels)

	// A legacy session (no visitor_id) crossing local midnight: one pageview each side. The day-A
	// pageview carries no beacon, so its page time exists only if a NEXT pageview is visible to it:
	// the per-day writer sees none (day A ends first) and leaves it unmeasured; a window that let
	// day B's pageview through would measure a 1,200 s page.
	seedRollupEvent(t, c, siteID, rollupEvent{sessionID: "gap-cross-1", path: "/x", ts: dA.Add(23*time.Hour + 50*time.Minute)})
	seedRollupEvent(t, c, siteID, rollupEvent{sessionID: "gap-cross-1", path: "/y", ts: dB.Add(10 * time.Minute), engagedDuration: f64(4), scrollDepth: f64(30)})
	// Two visits in one session on day A (a > 30 min gap).
	seedRollupEvent(t, c, siteID, rollupEvent{sessionID: "gap-twovisit-1", visitorID: "gap-v9", path: "/p", ts: dA.Add(16 * time.Hour), engagedDuration: f64(12)})
	seedRollupEvent(t, c, siteID, rollupEvent{sessionID: "gap-twovisit-1", visitorID: "gap-v9", path: "/q", ts: dA.Add(17 * time.Hour), visibleDuration: f64(7)})

	type legacyRow struct {
		pageviews, visitors               int
		visits                            sql.NullInt64
		bounce, duration, scroll, visible sql.NullFloat64
	}
	legacy := map[string]legacyRow{}
	for _, date := range []string{"2025-10-25", "2025-10-26"} {
		start, end, _ := dayRange(date, brussels)
		var r legacyRow
		if err := c.DB().QueryRow(legacyDailyStatsDayStatement, siteID, start, end).
			Scan(&r.pageviews, &r.visitors, &r.visits, &r.bounce, &r.duration, &r.scroll, &r.visible); err != nil {
			t.Fatalf("legacy statement for %s: %v", date, err)
		}
		if r.pageviews == 0 {
			t.Fatalf("precondition: the legacy statement saw no pageviews on %s", date)
		}
		legacy[date] = r
	}
	series := func(label string) map[string]*database.DailyStat {
		t.Helper()
		_, _, endB := dayRange("2025-10-26", brussels)
		got, err := c.GetTimeSeriesStats(ctx, siteID, dA, endB, "day", nil, "Europe/Brussels")
		if err != nil {
			t.Fatalf("%s: GetTimeSeriesStats(day): %v", label, err)
		}
		out := map[string]*database.DailyStat{}
		for _, s := range got {
			out[s.Date.In(brussels).Format("2006-01-02")] = s
		}
		if len(out) != 2 {
			t.Fatalf("%s: %d buckets, want 2 (%v)", label, len(out), out)
		}
		return out
	}
	near := func(a *float64, b sql.NullFloat64) bool {
		if a == nil || !b.Valid {
			return a == nil && !b.Valid
		}
		return math.Abs(*a-b.Float64) <= 1e-9*math.Max(1, math.Abs(b.Float64))
	}
	assertLegacy := func(label, date string, s *database.DailyStat) {
		t.Helper()
		w := legacy[date]
		if s.Pageviews != w.pageviews || s.Visitors != w.visitors {
			t.Errorf("%s %s: pageviews/visitors = %d/%d, legacy row %d/%d", label, date, s.Pageviews, s.Visitors, w.pageviews, w.visitors)
		}
		if s.Visits == nil || !w.visits.Valid || int64(*s.Visits) != w.visits.Int64 {
			t.Errorf("%s %s: visits = %v, legacy row %v", label, date, s.Visits, w.visits)
		}
		for _, f := range []struct {
			name string
			got  *float64
			want sql.NullFloat64
		}{{"bounce_rate", s.BounceRate, w.bounce}, {"avg_duration", s.AvgDuration, w.duration},
			{"avg_scroll_depth", s.AvgScrollDepth, w.scroll}, {"avg_visible_duration", s.AvgVisibleDuration, w.visible}} {
			if !near(f.got, f.want) {
				t.Errorf("%s %s %s: series %v, legacy row %v", label, date, f.name, ptrOrNil(f.got), f.want)
			}
		}
	}

	// Both past days are computed live and equal the legacy rows.
	got := series("live")
	assertLegacy("live", "2025-10-25", got["2025-10-25"])
	assertLegacy("live", "2025-10-26", got["2025-10-26"])
}

func ptrOrNil(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// legacyDailyStatsDayStatement is the per-day SELECT the legacy aggregator's daily_stats upsert
// ran over [$2, $3) for site $1 until D2 (PULSE-236), kept here as this test's oracle: the window
// functions see ONE site-local day only, which is exactly what the day series' live arm must
// reproduce across many days at once.
var legacyDailyStatsDayStatement = `
		WITH ordered_events AS (
			SELECT id, session_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL AND event_name = 'pageview' AND timestamp >= $2 AND timestamp < $3
		),
		` + database.VisitMarksCTE + `,
		session_stats AS (
			SELECT session_id, visit_no,
				COUNT(*) as events,
				` + database.VisitDurationExpr + ` as duration,
				` + database.VisitSignalExpr + ` as has_duration_signal,
				AVG(scroll_depth) as avg_scroll_depth,
				AVG(visible_duration) as avg_visible_duration
			FROM visit_marks
			GROUP BY session_id, visit_no
		)
		SELECT
			COALESCE(SUM(events), 0) as pageviews,
			COUNT(DISTINCT session_id) as visitors,
			COUNT(*) as visits,
			(COUNT(CASE WHEN events = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
			AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
			AVG(avg_scroll_depth) as avg_scroll_depth,
			AVG(avg_visible_duration) as avg_visible_duration
		FROM session_stats`
