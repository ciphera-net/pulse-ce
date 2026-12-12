package database_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The 04-09-2026 visit-duration rebuild, pinned against real SQL.
//
// Audit: an internal note Design:
// an internal note
//
// PageTimeExpr is the one definition of "seconds a person spent on a page":
//
//   - next pageview inside the visit (gap <= 1800): min(engaged | bounded legacy | gap, gap)
//   - the visit's last page:                        engaged | bounded legacy | NULL
//   - bounded legacy = LEAST(duration, visible_duration, 1800), NULL when no beacon
//
// Every fixture below places a beacon on a row the 26-08 expression either threw
// away, counted twice, or trusted without bound — the shapes a passing suite could
// not tell apart from the old definition. Each case names the number the OLD
// expression produced so a regression reads as the specific defect it revives.
//
// MUTATION CHECK: restore `WHEN prev_ts IS NULL THEN COALESCE(duration, 0)`,
// drop the LEAST(..., gap) ceiling, drop the 1800 cap or the visible bound in
// LegacyPageTimeExpr, or COALESCE engaged_duration after the legacy estimate
// instead of before it — each makes at least one case below fail.

// seedBeaconedPageview writes a pageview carrying the three beacon columns
// explicitly (nil = the column stays NULL, exactly as an older script leaves it).
func seedBeaconedPageview(t *testing.T, db *database.Client, siteID, sessionID string, at time.Time, duration, visible, engaged *float64) string {
	t.Helper()
	id := uuid.New().String()
	_, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, duration, visible_duration, engaged_duration)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, $5, $6, $7)`,
		id, siteID, sessionID, at, duration, visible, engaged)
	if err != nil {
		t.Fatalf("insert beaconed pageview: %v", err)
	}
	return id
}

func assertAvgDuration(t *testing.T, stats *database.Stats, wantMeasured int, want float64, why string) {
	t.Helper()
	if stats.DurationMeasuredVisits != wantMeasured {
		t.Errorf("duration_measured_visits = %d, want %d — %s", stats.DurationMeasuredVisits, wantMeasured, why)
	}
	if stats.AvgDuration == nil {
		t.Fatalf("avg_duration = nil, want %.1fs — %s", want, why)
	}
	if math.Abs(*stats.AvgDuration-want) > 0.01 {
		t.Errorf("avg_duration = %.2fs, want %.2fs — %s", *stats.AvgDuration, want, why)
	}
}

// F5. The first pageview of a SECOND visit in a session has a non-NULL prev_ts and a
// gap > 1800, so the 26-08 expression reached `> 1800 THEN 0` before it ever read the
// row's own beacon — while the signal predicate still called the visit measured. The
// reported 5m46s screenshot is exactly this: (3 + 0 + 1035) / 3.
func TestVisitDurationSecondVisitKeepsItsBeacon(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
	sess := "vd-second-visit"
	seedBeaconedPageview(t, db, site.ID, sess, base, fptr(30), fptr(30), nil)
	// 2000 s of silence: a visit boundary. The beacon on this row is what the old
	// expression dropped.
	seedBeaconedPageview(t, db, site.ID, sess, base.Add(2000*time.Second), fptr(111), fptr(111), nil)

	stats, err := db.GetStatsForDateRange(context.Background(), site.ID, base.Add(-time.Hour), base.Add(3*time.Hour), "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Visits != 2 {
		t.Fatalf("visits = %d, want 2", stats.Visits)
	}
	assertAvgDuration(t, stats, 2, (30+111)/2.0, "the second visit's 111 s beacon must count; the 26-08 expression published it as a measured 0 s visit and averaged 15 s")
}

// F6. A multi-page visit used to count its first page TWICE (its beacon AND the gap
// to the next page) and never read the last page's beacon: [600 s, 5 s] reported 1200.
// Time belongs to the page it was spent on, with the gap as the ceiling.
func TestVisitDurationMultiPageCountsEachPageOnce(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)

	for _, tc := range []struct {
		name        string
		firstBeacon float64
		gap         time.Duration
		lastBeacon  float64
		want        float64
		old         float64
	}{
		{"beacon equals the gap, as a healthy tracker reports", 600, 600 * time.Second, 5, 605, 1200},
		{"old-script beacon larger than the gap (the tab slept before the next click)", 5000, 300 * time.Second, 5, 305, 5300},
		{"beacon smaller than the gap (the tracker beaconed early)", 200, 300 * time.Second, 40, 240, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := dbtesting.SeedSite(t, db, org)
			t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

			base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
			sess := "vd-multi-page"
			seedBeaconedPageview(t, db, site.ID, sess, base, fptr(tc.firstBeacon), fptr(tc.firstBeacon), nil)
			seedBeaconedPageview(t, db, site.ID, sess, base.Add(tc.gap), fptr(tc.lastBeacon), fptr(tc.lastBeacon), nil)

			stats, err := db.GetStatsForDateRange(context.Background(), site.ID, base.Add(-time.Hour), base.Add(3*time.Hour), "UTC")
			if err != nil {
				t.Fatal(err)
			}
			if stats.Visits != 1 {
				t.Fatalf("visits = %d, want 1", stats.Visits)
			}
			assertAvgDuration(t, stats, 1, tc.want, "one visit, each page counted once, first page bounded by its gap (the 26-08 expression gave "+ftoa(tc.old)+" s)")
		})
	}
}

// F1/F2/F7 at read time. A beacon from a script older than v1.2.0 is wall-clock and can
// carry a night's sleep; the read path bounds it by visible time and by the 1800 s
// inactivity limit, and prefers a measured engaged time whenever the row has one.
func TestVisitDurationLegacyBeaconIsBoundedAndEngagedWins(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)

	for _, tc := range []struct {
		name     string
		duration *float64
		visible  *float64
		engaged  *float64
		want     float64
		why      string
	}{
		{"the 04:26 row: 4h47m wall-clock, 6 s visible", fptr(17220), fptr(6), nil, 6, "visible time bounds a wall-clock beacon"},
		{"asleep with the tab in front: visible == duration == 8h29m", fptr(30570), fptr(30570), nil, 1800, "the 1800 s inactivity limit caps a legacy page"},
		{"a new-script row carries engaged time and it wins over both", fptr(40), fptr(40), fptr(12), 12, "engaged_duration is the measurement; the others are bounds"},
		{"engaged time is not capped: a page actively used for 40 minutes", fptr(2500), fptr(2500), fptr(2400), 2400, "the cap is for estimates, not measurements"},
		{"no visible beacon at all: duration alone, still capped", fptr(40), nil, nil, 40, "LEAST skips NULL, so a missing visible bound falls back to the wall-clock"},
		{"a beacon-less row beside the cap must be NULL, never 1800", nil, nil, nil, -1, "LEAST(NULL, NULL, 1800) would read 1800 without the explicit NULL guard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := dbtesting.SeedSite(t, db, org)
			t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

			base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
			seedBeaconedPageview(t, db, site.ID, "vd-single-"+tc.name[:8], base, tc.duration, tc.visible, tc.engaged)

			stats, err := db.GetStatsForDateRange(context.Background(), site.ID, base.Add(-time.Hour), base.Add(3*time.Hour), "UTC")
			if err != nil {
				t.Fatal(err)
			}
			if stats.Visits != 1 {
				t.Fatalf("visits = %d, want 1", stats.Visits)
			}
			if tc.want < 0 {
				if stats.DurationMeasuredVisits != 0 || stats.AvgDuration != nil {
					t.Errorf("measured = %d, avg = %v; want 0 and nil — %s", stats.DurationMeasuredVisits, stats.AvgDuration, tc.why)
				}
				return
			}
			assertAvgDuration(t, stats, 1, tc.want, tc.why)
		})
	}
}

// 🔴 THE INTERIOR ROW. A visit's LAST page is the easy case — nothing follows it, so its
// own measurement is all there is. The case that decides whether the definition is honest
// is a page in the MIDDLE of a visit: the reader opens page A, shuts the lid for 25
// minutes, wakes and clicks through to page B. The gap A→B is 1500 s, which is inside the
// 1800 s visit window, so a definition that reads the gap whenever there is a next page
// books 25 minutes of sleep against page A — on a row whose tracker measured three
// seconds of engagement.
//
// PageTimeExpr consults engaged_duration on EVERY row and uses the gap only as a CEILING,
// so the measurement wins and the gap merely bounds it. This is the property two
// independent reviews called the deciding one between candidate definitions, and nothing
// else in this file pins it: every other multi-page fixture has a beacon larger than its
// gap, where taking the gap looks correct.
//
// MUTATION CHECK: move engaged_duration out of the interior arm's COALESCE (so the gap is
// taken whenever a next page exists) and only this case goes red.
func TestVisitDurationInteriorRowKeepsItsOwnMeasurement(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)

	for _, tc := range []struct {
		name string
		// The interior page's three columns. wall/vis are what an old tracker reports for a
		// lid closed mid-visit: the whole 25 minutes, visible included, because no
		// visibilitychange fires across a sleep. Only engaged knows better.
		wall, vis, engaged *float64
		want               float64
		why                string
	}{
		{"lid closed mid-visit: 3 s engaged against a 1500 s gap", fptr(1500), fptr(1500), fptr(3), 3 + 9, "the gap is a ceiling, not a measurement"},
		{"engaged time above the gap is bounded by it", fptr(1500), fptr(1500), fptr(1700), 1500 + 9, "the next page had already begun"},
		{"an old-script row: the legacy bound, not the raw wall-clock", fptr(1500), fptr(40), nil, 40 + 9, "visible time bounds a legacy beacon on an interior row too"},
		{"no beacon at all: the gap is the only evidence there is", nil, nil, nil, 1500 + 9, "an unbeaconed interior page falls back to the gap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := dbtesting.SeedSite(t, db, org)
			t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

			base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
			sess := "vd-interior"
			seedBeaconedPageview(t, db, site.ID, sess, base, tc.wall, tc.vis, tc.engaged)
			seedBeaconedPageview(t, db, site.ID, sess, base.Add(1500*time.Second), fptr(9), fptr(9), fptr(9))

			stats, err := db.GetStatsForDateRange(context.Background(), site.ID, base.Add(-time.Hour), base.Add(3*time.Hour), "UTC")
			if err != nil {
				t.Fatal(err)
			}
			if stats.Visits != 1 {
				t.Fatalf("visits = %d, want 1 (a 1500 s gap is inside the 1800 s window)", stats.Visits)
			}
			assertAvgDuration(t, stats, 1, tc.want, tc.why)
		})
	}
}

// Every composer of the three constants must produce the same number for the same
// visit. The dimension breakdowns select their own columns into ordered_events, so a
// composer that forgot engaged_duration or next_ts would silently fall back to a
// different definition than the headline beside it (F16). The fixture is the F5 shape
// plus an engaged row, so both the boundary and the precedence are exercised.
func TestVisitDurationDimensionRatesTieOutWithHeadline(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })
	ctx := context.Background()

	base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
	sess := "vd-tieout"
	// visit 1: two pages, first beacon larger than its 120 s gap, last page engaged 9 s
	seedBeaconedPageview(t, db, site.ID, sess, base, fptr(900), fptr(900), nil)
	seedBeaconedPageview(t, db, site.ID, sess, base.Add(120*time.Second), fptr(50), fptr(50), fptr(9))
	// visit 2 after a boundary: a legacy beacon above the cap
	seedBeaconedPageview(t, db, site.ID, sess, base.Add(5000*time.Second), fptr(4000), fptr(4000), nil)
	want := ((120 + 9) + 1800) / 2.0

	start, end := base.Add(-time.Hour), base.Add(3*time.Hour)
	headline, err := db.GetStatsForDateRange(ctx, site.ID, start, end, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	assertAvgDuration(t, headline, 2, want, "headline")

	filtered, err := db.GetFilteredStatsForDateRange(ctx, site.ID, start, end, []database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"desktop"}}})
	if err != nil {
		t.Fatal(err)
	}
	assertAvgDuration(t, filtered, 2, want, "filtered headline")

	devices, err := db.GetDeviceStats(ctx, site.ID, start, end, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 {
		t.Fatalf("devices = %d rows, want 1", len(devices))
	}
	if devices[0].AvgDuration == nil || math.Abs(*devices[0].AvgDuration-want) > 0.01 {
		t.Errorf("devices[desktop].avg_duration = %v, want %.2f — the dimension query composes a different definition than the headline", devices[0].AvgDuration, want)
	}

	// The hour series: the unfiltered day series reads frozen daily_stats for past
	// days, so it cannot see a fixture; hourly buckets always read events. Visit 1's
	// two pages share an hour and visit 2 sits alone in a later one, so the
	// visit-weighted mean over buckets is the headline.
	series, err := db.GetTimeSeriesStats(ctx, site.ID, start, end, "hour", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	var daySum float64
	var dayMeasured int
	for _, s := range series {
		if s.AvgDuration != nil && s.Visits != nil {
			daySum += *s.AvgDuration * float64(*s.Visits)
			dayMeasured += *s.Visits
		}
	}
	if dayMeasured == 0 || math.Abs(daySum/float64(dayMeasured)-want) > 0.01 {
		t.Errorf("hour series visit-weighted avg = %.2f over %d visits, want %.2f", daySum/float64(max(dayMeasured, 1)), dayMeasured, want)
	}
}

// F7 at write time. Beacons race (sendBeacon vs keepalive fetch, a frozen tab flushing a
// stale timer late), so every measure is written with GREATEST: a late, smaller beacon
// never rolls a row backwards, and an absent measure never turns NULL into zero.
func TestVisitDurationBeaconsAreMonotonicAndCarryEngaged(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })
	ctx := context.Background()

	base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
	id := seedBeaconedPageview(t, db, site.ID, "vd-beacons", base, nil, nil, nil)

	read := func() (dur, vis, eng *float64, scroll *int) {
		t.Helper()
		if err := db.DB().QueryRow(`SELECT duration, visible_duration, engaged_duration, scroll_depth FROM events WHERE id = $1`, id).Scan(&dur, &vis, &eng, &scroll); err != nil {
			t.Fatalf("read row: %v", err)
		}
		return
	}
	eq := func(name string, got *float64, want *float64) {
		t.Helper()
		switch {
		case want == nil && got != nil:
			t.Errorf("%s = %v, want NULL", name, *got)
		case want != nil && got == nil:
			t.Errorf("%s = NULL, want %v", name, *want)
		case want != nil && got != nil && math.Abs(*got-*want) > 0.001:
			t.Errorf("%s = %v, want %v", name, *got, *want)
		}
	}

	// 1. An old-script early beacon fired late on a frozen tab: wall-clock only.
	if err := db.UpdateEventMetrics(ctx, id, 1035, fptr(0), nil, nil); err != nil {
		t.Fatal(err)
	}
	dur, vis, eng, _ := read()
	eq("duration", dur, fptr(1035))
	eq("visible_duration", vis, fptr(0))
	eq("engaged_duration", eng, nil)

	// 2. A beacon that arrives late with a SMALLER wall-clock must not roll the row back,
	//    and a first engaged measure must land.
	if err := db.UpdateEventMetrics(ctx, id, 900, fptr(5), iptr(40), fptr(3)); err != nil {
		t.Fatal(err)
	}
	dur, vis, eng, scroll := read()
	eq("duration", dur, fptr(1035))
	eq("visible_duration", vis, fptr(5))
	eq("engaged_duration", eng, fptr(3))
	if scroll == nil || *scroll != 40 {
		t.Errorf("scroll_depth = %v, want 40", scroll)
	}

	// 3. A beacon that omits measures leaves them alone; the ones it carries only grow.
	if err := db.UpdateEventMetrics(ctx, id, 1200, nil, iptr(10), fptr(2)); err != nil {
		t.Fatal(err)
	}
	dur, vis, eng, scroll = read()
	eq("duration", dur, fptr(1200))
	eq("visible_duration", vis, fptr(5))
	eq("engaged_duration", eng, fptr(3))
	if scroll == nil || *scroll != 40 {
		t.Errorf("scroll_depth = %v, want 40 (max scroll only grows)", scroll)
	}
}

func ftoa(v float64) string {
	return time.Duration(v * float64(time.Second)).String()
}
