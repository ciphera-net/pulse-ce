package database_test

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-236, handover 35 §1.5: the week/month series grains on per-day state
// (chdash.Client.GetSeriesWeekMonthDaystate, built on daystate.MergeSeriesWeekSQL/
// MergeSeriesMonthSQL) must equal the Postgres leaf (database.Client.GetTimeSeriesStats,
// stats.go's raw week/month branch — the ONLY oracle: this grain has no raw ClickHouse arm at
// all, chread_series.go's own doc comment) over a non-UTC site timezone, a range spanning
// Brussels' 2026 spring-forward DST transition, a visitor returning across both weeks AND months
// of the range (the non-additive-visitors proof: a naive sum of each week's/day's own distinct
// count would double- or triple-count this one person), and a bucket with genuinely zero events
// (the zero-fill proof, at BOTH grains: an empty week and an empty month).
//
// The fixture is pinned to 2026-03 (the spring-forward transition, 29-03-2026, 02:00 CET ->
// 03:00 CEST — a 23-hour day), deliberately NOT the autumn transition used elsewhere in this
// package's OTHER DST fixtures: the raw ClickHouse engine those tests exercise (GetDashboardCH)
// scans whatever range it is given with no notion of "now", but the Postgres week/month branch's
// own bucket_series clips its END to LEAST(end, NOW()) (rollup_timeseries.go's identical rule),
// and this suite's day-state side does the same (mergeSeriesWeekMonth's own effectiveEnd) — a
// range dated entirely AFTER the real run date would have both sides silently agree on ZERO
// buckets (clamped end before the unclamped start), which looks like a passing test but proves
// nothing. 2026-03 is safely behind any real run date this package is exercised on.
//
// Unlike every other ClickHouse-vs-Postgres equivalence test in this file, this one also drives
// the REAL day-state BUILDER (internal/analytics/daystate) directly — there is no raw ClickHouse
// engine arm for week/month to borrow as an intermediate oracle (today_single_pass_ch_sql.go
// structurally lacks one), so the day-state build is the only ClickHouse-side input and must be
// produced for real, not assumed.
func TestCHSeriesWeekMonthDaystateEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()

	// rrSetup only creates partitions for the CURRENT real month and the two before it — March
	// and April 2026 need their own, computed relative to real now (funnels_dst_bucket_test.go's
	// identical reasoning, just behind "now" instead of ahead of it).
	now := time.Now().UTC()
	marchOffset := (2026-now.Year())*12 + int(time.March-now.Month())
	aprilOffset := marchOffset + 1
	for _, months := range []int{marchOffset, aprilOffset} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
			t.Fatalf("create partition (months=%d): %v", months, err)
		}
	}

	// Partial first bucket (week X, Mon 16-Sun 22 Mar): the range starts the 18th, so only the
	// 18th-22nd are pinned and NO event lands in it at all — the zero-fill proof. Week Y (Mon
	// 23-Sun 29, the spring-forward day itself) is fully pinned. Week Z (Mon 30 Mar-Sun 05 Apr) is
	// a partial LAST bucket (pinned only the 30th-31st and 01 Apr) that still carries real data on
	// the 30th. March's month bucket (partial: the 18th-31st) spans weeks X, Y and Z; April's
	// month bucket (partial: the 1st alone) has no events at all — the zero-fill proof at the
	// MONTH grain too, not just the week grain.
	start := bruDate(2026, time.March, 18)
	end := bruDate(2026, time.April, 2).Add(-time.Microsecond)

	// wm-v1 returns THREE times: once in week Y (the 23rd), once again in week Y on the
	// spring-forward day itself (the 29th), and once more in week Z (the 30th) — the SAME visitor
	// spans both a within-week return (proving a week bucket's own uniqExactMerge) and a
	// cross-week, same-month return (proving the month bucket's independent merge does not just
	// inherit the week answer). wm-v2 is a second, distinct visitor inside week Y only, so week
	// Y's own count (2) differs from what summing "wm-v1 once, wm-v2 once" per appearance would
	// wrongly give (3).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "wm-v1-a", visitorID: "wm-v1", path: "/x", country: "BE",
		ts: bruDate(2026, time.March, 23).Add(9 * time.Hour), engagedDuration: rrF64(10)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "wm-v2-a", visitorID: "wm-v2", path: "/w", country: "BE",
		ts: bruDate(2026, time.March, 24).Add(9 * time.Hour), engagedDuration: rrF64(4)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "wm-v1-b", visitorID: "wm-v1", path: "/y", country: "BE",
		ts: bruDate(2026, time.March, 29).Add(10 * time.Hour), engagedDuration: rrF64(6)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "wm-v1-c", visitorID: "wm-v1", path: "/z", country: "BE",
		ts: bruDate(2026, time.March, 30).Add(9 * time.Hour), engagedDuration: rrF64(8)})

	// Per-day state lives in pulse, as in production: built there by the writer and read there by
	// the restricted pulse_dashboard user, whose grant is SELECT ON pulse.* (cdc-test.yml).
	ch := chRawConnIn(t, "pulse")
	chLoadSiteFixture(t, c, ch, siteID) // also stamps the pre-cut watermark these daystate calls read.
	if err := daystate.ApplySchema(ctx, ch); err != nil {
		t.Fatalf("daystate.ApplySchema: %v", err)
	}
	lsn, commitTime, err := precut.Watermark(ctx, ch)
	if err != nil {
		t.Fatalf("precut.Watermark: %v", err)
	}
	if commitTime.IsZero() {
		t.Fatal("precut.Watermark: zero commit time — chLoadSiteFixture's own watermark stamp did not land")
	}

	var days []time.Time
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		days = append(days, time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, rrLoc))
	}
	b := daystate.NewBuilder(ch)
	if _, err := b.BuildChunk(ctx, daystate.BuildChunkInput{
		SiteID: siteID, TZ: rrTZ, Loc: rrLoc, Days: days,
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk: %v", err)
	}

	cc := chClientIn(t, "pulse")
	in := database.TodaySinglePassInput{SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc}

	for _, interval := range []string{"week", "month"} {
		pg, err := c.GetTimeSeriesStats(ctx, siteID, start, end, interval, nil, rrTZ)
		if err != nil {
			t.Fatalf("%s: GetTimeSeriesStats: %v", interval, err)
		}
		got, err := cc.GetSeriesWeekMonthDaystate(ctx, in, interval, "off")
		if err != nil {
			t.Fatalf("%s: GetSeriesWeekMonthDaystate: %v", interval, err)
		}
		assertDailyStatsEqual(t, interval, pg, got)
	}

	// Fixture sanity, week grain: the edges the comparison relies on are really present.
	weekRows, err := cc.GetSeriesWeekMonthDaystate(ctx, in, "week", "off")
	if err != nil {
		t.Fatalf("week: GetSeriesWeekMonthDaystate: %v", err)
	}
	if len(weekRows) != 3 {
		t.Fatalf("fixture: expected 3 week buckets (16-22, 23-29 Mar, 30 Mar-05 Apr), got %d: %s", len(weekRows), dailyStatsDump(weekRows))
	}
	weekX, weekY, weekZ := weekRows[0], weekRows[1], weekRows[2]
	if !weekX.Date.Equal(bruDate(2026, time.March, 16)) || weekX.Pageviews != 0 || weekX.Visitors != 0 {
		t.Errorf("fixture: week X (16-22 Mar, pinned only 18-22, no events) must be the zero-filled bucket dated 16 Mar, got date=%s pv=%d vis=%d", weekX.Date, weekX.Pageviews, weekX.Visitors)
	}
	if !weekY.Date.Equal(bruDate(2026, time.March, 23)) || weekY.Visitors != 2 || weekY.Pageviews != 3 {
		t.Errorf("fixture: week Y (23-29 Mar, the spring-forward week) must be 2 visitors (wm-v1 returning on the 23rd AND the spring-forward day, wm-v2 once) and 3 pageviews (wm-v1 twice, wm-v2 once), got date=%s pv=%d vis=%d", weekY.Date, weekY.Pageviews, weekY.Visitors)
	}
	if !weekZ.Date.Equal(bruDate(2026, time.March, 30)) || weekZ.Visitors != 1 || weekZ.Pageviews != 1 {
		t.Errorf("fixture: week Z (30 Mar-05 Apr, pinned only 30-31 Mar and 01 Apr) must be 1 visitor (wm-v1's third appearance) and 1 pageview, got date=%s pv=%d vis=%d", weekZ.Date, weekZ.Pageviews, weekZ.Visitors)
	}

	// Fixture sanity, month grain: wm-v1 spans weeks Y AND Z (both inside March) and must still
	// count ONCE for the whole month — the proof a per-week sum (which would see wm-v1 "twice",
	// once per week) cannot give. April's single pinned day (the 1st) carries no events at all —
	// the zero-fill proof at the MONTH grain, not just the week grain.
	monthRows, err := cc.GetSeriesWeekMonthDaystate(ctx, in, "month", "off")
	if err != nil {
		t.Fatalf("month: GetSeriesWeekMonthDaystate: %v", err)
	}
	if len(monthRows) != 2 {
		t.Fatalf("fixture: expected 2 month buckets (March partial, April partial), got %d: %s", len(monthRows), dailyStatsDump(monthRows))
	}
	march, april := monthRows[0], monthRows[1]
	if !march.Date.Equal(bruDate(2026, time.March, 1)) || march.Visitors != 2 || march.Pageviews != 4 {
		t.Errorf("fixture: March's month bucket must be 2 visitors (wm-v1 ONCE despite 3 appearances across 2 weeks, wm-v2 once) and 4 pageviews, got date=%s pv=%d vis=%d", march.Date, march.Pageviews, march.Visitors)
	}
	if !april.Date.Equal(bruDate(2026, time.April, 1)) || april.Pageviews != 0 || april.Visitors != 0 {
		t.Errorf("fixture: April's month bucket (pinned only the 1st, no events) must be the zero-filled bucket dated 01 Apr, got date=%s pv=%d vis=%d", april.Date, april.Pageviews, april.Visitors)
	}
}

func assertDailyStatsEqual(t *testing.T, label string, pg, got []*database.DailyStat) {
	t.Helper()
	if len(pg) != len(got) {
		t.Fatalf("%s: %d Postgres buckets, %d day-state buckets (pg=%s got=%s)", label, len(pg), len(got), dailyStatsDump(pg), dailyStatsDump(got))
	}
	for i := range pg {
		p, g := pg[i], got[i]
		if !p.Date.Equal(g.Date) {
			t.Errorf("%s bucket %d: date pg=%s got=%s", label, i, p.Date, g.Date)
		}
		if p.Pageviews != g.Pageviews || p.Visitors != g.Visitors {
			t.Errorf("%s bucket %d (%s): pg pv=%d vis=%d, got pv=%d vis=%d", label, i, p.Date, p.Pageviews, p.Visitors, g.Pageviews, g.Visitors)
		}
		if (p.Visits == nil) != (g.Visits == nil) {
			t.Errorf("%s bucket %d (%s): visits pg=%v got=%v (NULL must match NULL)", label, i, p.Date, intPtrStr(p.Visits), intPtrStr(g.Visits))
		} else if p.Visits != nil && *p.Visits != *g.Visits {
			t.Errorf("%s bucket %d (%s): visits pg=%d got=%d", label, i, p.Date, *p.Visits, *g.Visits)
		}
		for _, f := range []struct {
			name string
			a, b *float64
		}{{"bounce_rate", p.BounceRate, g.BounceRate}, {"avg_duration", p.AvgDuration, g.AvgDuration}} {
			if (f.a == nil) != (f.b == nil) {
				t.Errorf("%s bucket %d (%s) %s: pg=%v got=%v (NULL must match NULL)", label, i, p.Date, f.name, floatPtrStr(f.a), floatPtrStr(f.b))
				continue
			}
			if f.a != nil && math.Abs(*f.a-*f.b) > 1e-9*math.Max(1, math.Abs(*f.a)) {
				t.Errorf("%s bucket %d (%s) %s: pg=%v got=%v", label, i, p.Date, f.name, *f.a, *f.b)
			}
		}
	}
}

func intPtrStr(p *int) string {
	if p == nil {
		return "NULL"
	}
	return strconv.Itoa(*p)
}

func dailyStatsDump(rows []*database.DailyStat) string {
	out := ""
	for _, r := range rows {
		out += r.Date.Format("2006-01-02") + " "
	}
	return out
}
