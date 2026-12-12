package database_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/pagedecay"
	"github.com/ciphera/pulse-backend/internal/pagedecaywatch"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PUL-17 Phase 2 — page_daily's two readers on ClickHouse (pulse.page_daily).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Design: an internal note Every fixture goes in as RAW
// EVENTS and through the legacy aggregator's own write (RecomputeRange → aggregatePageDaily), which
// writes pulse.page_daily — page_daily's only store since the Postgres table was retired — so each
// check covers the writer's day bucketing (DST days), its visibility filter (excluded,
// NULL-excluded, convicted, custom events) and its prune, not just the read statements. The oracle
// is hand-computed from the fixture (and, for the write, the day's rows computed from raw events on
// Postgres); every answer is proven to come from ClickHouse by pulse_analytics_read_total, and the
// router's Postgres leaf is proven to refuse (ErrPageDailyNotOnPostgres) rather than answer.
//
// The ClickHouse writer connects as CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME when set — CI
// creates that user with exactly the production grants (cdc-test.yml) — else as the fixture
// writer (CLICKHOUSE_TEST_WRITER_USERNAME).

func pdWriter(t *testing.T) *chwriter.Client {
	t.Helper()
	addr := chAddr(t)
	user, pass := os.Getenv("CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_PAGE_DAILY_WRITER_PASSWORD")
	if user == "" {
		user, pass = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	}
	w, err := chwriter.Open(chwriter.Config{Addr: []string{addr}, Database: "pulse", Username: user, Password: pass, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chwriter.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.ApplySchema(context.Background()); err != nil {
		t.Fatalf("chwriter.ApplySchema: %v", err)
	}
	return w
}

// pdWire installs the ClickHouse writer and both reader arms, with the page_daily reader surfaces
// on, exactly as cmd/server does; everything is uninstalled at cleanup.
func pdWire(t *testing.T, cc *chdash.Client, w *chwriter.Client) {
	t.Helper()
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetPageDailyCHWriter(w)
	database.SetPageTrendsCHArm(cc.PageTrendsCHArm(30 * time.Second))
	database.SetPageDecayCHArm(cc.PageDecayCHArm(30 * time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{
		database.CHPageTrendsSurface: config.CHReadOn,
		database.CHPageDecaySurface:  config.CHReadOn,
	}}))
	t.Cleanup(func() {
		database.SetPageDailyCHWriter(nil)
		database.SetPageTrendsCHArm(nil)
		database.SetPageDecayCHArm(nil)
		database.SetCHReadModeResolver(nil)
	})
}

// pdCleanupCH hides the site's pulse.page_daily rows when the test ends (the table is shared).
func pdCleanupCH(t *testing.T, w *chwriter.Client, siteID string) {
	t.Cleanup(func() { _, _ = w.DeleteSite(context.Background(), siteID) })
}

// pdPartitions creates the events partitions for every month in [from, to] (rrSetup only makes
// the current one and two back).
func pdPartitions(t *testing.T, c *database.Client, from, to time.Time) {
	t.Helper()
	now := time.Now().UTC()
	for m := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(to); m = m.AddDate(0, 1, 0) {
		off := (m.Year()-now.Year())*12 + int(m.Month()) - int(now.Month())
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, off); err != nil {
			t.Fatalf("create partition %s (offset %d): %v", m.Format("2006-01"), off, err)
		}
	}
}

// pdSeed inserts n pageviews of path at ts (one per second after it), each its own session.
func pdSeed(t *testing.T, c *database.Client, siteID, path string, ts time.Time, n int) {
	t.Helper()
	if n <= 0 {
		return
	}
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
		SELECT gen_random_uuid(), $1, md5($2 || $3::text || g::text), 'pageview', $2, 'desktop',
		       $3::timestamptz + make_interval(secs => g), false
		  FROM generate_series(1, $4) g`, siteID, path, ts, n); err != nil {
		t.Fatalf("pdSeed %s: %v", path, err)
	}
}

// pdRecompute is the legacy aggregator's own write for every site-local day in [from, to]: Postgres
// page_daily, then (with the writer installed) pulse.page_daily.
func pdRecompute(t *testing.T, c *database.Client, siteID string, from, to time.Time) {
	t.Helper()
	if _, err := aggregator.NewAggregator(c, 0).RecomputeRange(context.Background(), siteID, from, to); err != nil {
		t.Fatalf("RecomputeRange: %v", err)
	}
}

type pdDayRows map[string]map[string][2]int64 // day -> path -> {pageviews, visitors}

// pdRawRows is the day's rows computed from raw events on Postgres (ComputePageDailyDay's Postgres
// leaf, untagged ctx) — the independent side of the write check.
func pdRawRows(t *testing.T, c *database.Client, siteID string, day time.Time) pdDayRows {
	t.Helper()
	rows, err := c.ComputePageDailyDay(context.Background(), siteID, day, day.AddDate(0, 0, 1), time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := pdDayRows{}
	for _, r := range rows {
		d := day.Format("2006-01-02")
		if out[d] == nil {
			out[d] = map[string][2]int64{}
		}
		out[d][r.Path] = [2]int64{r.Pageviews, r.Visitors}
	}
	return out
}

// pdCHRows reads the site's live pulse.page_daily rows (FINAL, deleted = 0) — or, with final
// false, every physical row with its numbers, to prove an unmerged state exists.
func pdCHRows(t *testing.T, ch *sql.DB, siteID string, final bool) (pdDayRows, int) {
	t.Helper()
	q := `SELECT toString(date), path, toInt64(pageviews), toInt64(visitors) FROM pulse.page_daily FINAL WHERE site_id = {site_id:UUID} AND deleted = 0`
	if !final {
		q = `SELECT toString(date), path, toInt64(pageviews), toInt64(visitors) FROM pulse.page_daily WHERE site_id = {site_id:UUID}`
	}
	rows, err := ch.Query(q, chdriver.Named("site_id", siteID))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out, n := pdDayRows{}, 0
	for rows.Next() {
		var d, p string
		var pv, v int64
		if err := rows.Scan(&d, &p, &pv, &v); err != nil {
			t.Fatal(err)
		}
		n++
		if out[d] == nil {
			out[d] = map[string][2]int64{}
		}
		out[d][p] = [2]int64{pv, v}
	}
	return out, n
}

func pdReadsOK(surface string) float64 {
	return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "ok"))
}

// TestPageDailyCHWriteMatchesTheDay: the aggregator's page_daily write to ClickHouse holds exactly
// the day's rows — hand-computed, and equal to the same day computed from raw events on Postgres —
// through every visibility rule, a no-op rewrite (nothing written), a later conviction (the path
// is tombstoned), a changed count, and with merges stopped (FINAL is what makes the newest version
// win: without it the stale versions show).
//
// MUTATION CHECK: drop the tombstone loop in PageDailyCHDiff → /b survives in ClickHouse after
// its only session is convicted; drop FINAL from PageDailyCHCurrentDaySQL → the writer diffs
// against stale versions and the second no-op rewrite (after the conviction) re-writes a row
// (measured: "rewrote 1 rows" — the stale /a version reads as a second, different /a).
func TestPageDailyCHWriteMatchesTheDay(t *testing.T) {
	c, siteID := rrSetup(t)
	w := pdWriter(t)
	cc := chClient(t)
	raw := chRawConn(t)
	pdWire(t, cc, w)
	pdCleanupCH(t, w, siteID)

	// Merges stopped for this test only, so every version the writer inserts stays a separate
	// part and FINAL is the only thing between a reader and a stale row.
	if _, err := raw.Exec(`SYSTEM STOP MERGES pulse.page_daily`); err != nil {
		t.Fatalf("SYSTEM STOP MERGES pulse.page_daily: %v", err)
	}
	t.Cleanup(func() { _, _ = raw.Exec(`SYSTEM START MERGES pulse.page_daily`) })

	day := rrDayStart(2)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	ev := func(session, name, path string, ts time.Time) string {
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: session, eventName: name, path: path, ts: ts})
	}
	ev(hexKey("w1"), "pageview", "/a", at(1, 0))
	ev(hexKey("w1"), "pageview", "/a", at(1, 5))
	ev(hexKey("w2"), "pageview", "/a", at(2, 0))
	ev(hexKey("w2"), "signup", "/a", at(2, 1)) // custom event: not a pageview
	bEvent := ev(hexKey("w3"), "pageview", "/b", day)
	mustMarkExcluded(t, c, ev(hexKey("w4"), "pageview", "/d", at(3, 0)))
	mustMarkExcludedNull(t, c, ev(hexKey("w5"), "pageview", "/e", at(3, 0)))
	mustMarkConvicted(t, c, siteID, hexKey("w6"), ev(hexKey("w6"), "pageview", "/f", at(4, 0)))

	pdRecompute(t, c, siteID, day, day)
	want := pdDayRows{day.Format("2006-01-02"): {"/a": {3, 2}, "/b": {1, 1}}}
	if pg := pdRawRows(t, c, siteID, day); !reflect.DeepEqual(pg, want) {
		t.Fatalf("the day from raw events = %v, want %v (hand-computed)", pg, want)
	}
	if got, _ := pdCHRows(t, raw, siteID, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("ClickHouse page_daily = %v, want %v", got, want)
	}

	// An unchanged rewrite writes nothing at all.
	rowsBefore := testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("row"))
	tombBefore := testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("tombstone"))
	pdRecompute(t, c, siteID, day, day)
	if d := testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("row")) - rowsBefore; d != 0 {
		t.Fatalf("an unchanged day rewrote %v rows; only changed paths may be written", d)
	}

	// /b's only session is convicted, /a gains a pageview: /b is tombstoned and /a is rewritten
	// at a newer version.
	mustMarkConvicted(t, c, siteID, hexKey("w3"), bEvent)
	ev(hexKey("w7"), "pageview", "/a", at(5, 0))
	pdRecompute(t, c, siteID, day, day)
	want = pdDayRows{day.Format("2006-01-02"): {"/a": {4, 3}}}
	if pg := pdRawRows(t, c, siteID, day); !reflect.DeepEqual(pg, want) {
		t.Fatalf("the day from raw events after the conviction = %v, want %v", pg, want)
	}
	got, _ := pdCHRows(t, raw, siteID, true)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ClickHouse after conviction = %v, want %v — a path that left the day must be tombstoned", got, want)
	}
	if d := testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("tombstone")) - tombBefore; d != 1 {
		t.Fatalf("tombstones written = %v, want 1 (/b)", d)
	}

	// The unmerged state is real: without FINAL the stale /a and the tombstoned /b still show.
	if _, n := pdCHRows(t, raw, siteID, false); n < 4 {
		t.Fatalf("expected the un-merged versions (both /a, /b and its tombstone) without FINAL, got %d physical rows — merges were not held, the FINAL check proves nothing", n)
	}

	// A second unchanged rewrite, now that stale versions physically exist: the writer's own read
	// of the day must see only the live rows (FINAL), so it writes nothing. Read without FINAL it
	// finds the old /a next to the new one (and /b's old row next to its tombstone) and re-writes.
	rowsBefore = testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("row"))
	tombBefore = testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("tombstone"))
	pdRecompute(t, c, siteID, day, day)
	if d := testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("row")) - rowsBefore; d != 0 {
		t.Fatalf("an unchanged day with stale versions on disk rewrote %v rows", d)
	}
	if d := testutil.ToFloat64(metrics.PageDailyCHRowsWritten.WithLabelValues("tombstone")) - tombBefore; d != 0 {
		t.Fatalf("an unchanged day with stale versions on disk wrote %v tombstones (the writer read a hidden row as live)", d)
	}
}

// TestPageTrendsCHEquivalenceAcrossDSTAndGaps checks the Pages trend (AttachPageTrends) on
// ClickHouse against hand-computed series over a week containing Brussels' 2025 fall-back day (25 hours: both 02:30s land on
// 26-10), with: a page with no traffic on some days (a 0 in the series — the trend zero-fills
// inside the range), a page with no prior-window rows (nil delta, never 0), a page whose prior
// window holds rows (a real delta), excluded/convicted pageviews (never counted), day edges in the
// site's own clock, and a row with no rollup rows at all (empty trend).
//
// It also pins the site-local day fix (pageTrendDay): Brussels is east of UTC, so before it the
// trend started on 21-10 — the day BEFORE the range — and carried eight days for a seven-day range.
//
// The untagged read — the router's Postgres leaf — refuses with ErrPageDailyNotOnPostgres: there
// is no Postgres page_daily, and an empty answer would read as "no traffic".
//
// MUTATION CHECK: put `startDate.Truncate(24*time.Hour)` back → len(trend) = 8 and trend[0] is
// 21-10; drop FINAL and `deleted = 0` from PageDailyCHTrendSQL → the tombstoned /gone path shows.
func TestPageTrendsCHEquivalenceAcrossDSTAndGaps(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	w := pdWriter(t)
	cc := chClient(t)
	pdWire(t, cc, w)
	pdCleanupCH(t, w, siteID)

	prior, start, end := bruDate(2025, time.October, 15), bruDate(2025, time.October, 22), bruDate(2025, time.October, 28)
	pdPartitions(t, c, prior, end.AddDate(0, 0, 1))
	ts := func(d, h, m int) time.Time { return time.Date(2025, time.October, d, h, m, 0, 0, rrLoc) }

	// /a: prior window 4 pageviews, in range on 22, 24, 28 only (zeros between).
	pdSeed(t, c, siteID, "/a", ts(16, 10, 0), 4)
	pdSeed(t, c, siteID, "/a", ts(22, 9, 0), 3)
	pdSeed(t, c, siteID, "/a", ts(24, 9, 0), 2)
	pdSeed(t, c, siteID, "/a", ts(28, 9, 0), 5)
	// /new: in range only — its delta is nil, not 0%.
	pdSeed(t, c, siteID, "/new", ts(25, 12, 0), 2)
	// /dst: both 02:30s of the fall-back night (CEST, then CET) and 23:30 that day: all on 26-10.
	pdSeed(t, c, siteID, "/dst", time.Date(2025, time.October, 26, 0, 30, 0, 0, time.UTC), 1) // 02:30 CEST
	pdSeed(t, c, siteID, "/dst", time.Date(2025, time.October, 26, 1, 30, 0, 0, time.UTC), 1) // 02:30 CET
	pdSeed(t, c, siteID, "/dst", ts(26, 23, 30), 1)
	// /edge: day edges in the site's clock — 21-10 23:59 is prior, 22-10 00:00 is in range,
	// 28-10 23:59 is in range, 29-10 00:00 is after it.
	pdSeed(t, c, siteID, "/edge", ts(21, 23, 59), 1)
	pdSeed(t, c, siteID, "/edge", ts(22, 0, 0), 1)
	pdSeed(t, c, siteID, "/edge", ts(28, 23, 58), 1)
	pdSeed(t, c, siteID, "/edge", ts(29, 0, 0), 1)
	// Excluded and convicted pageviews on /a never count.
	mustMarkExcluded(t, c, rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ex", path: "/a", ts: ts(23, 10, 0)}))
	mustMarkConvicted(t, c, siteID, "cv", rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cv", path: "/a", ts: ts(23, 11, 0)}))
	// /gone: written, then its only pageview is convicted and the day rewritten — pruned in
	// Postgres, tombstoned in ClickHouse; a trend row asking for it must find nothing on both.
	goneID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gone", path: "/gone", ts: ts(27, 10, 0)})

	pdRecompute(t, c, siteID, prior, end.AddDate(0, 0, 1))
	mustMarkConvicted(t, c, siteID, "gone", goneID)
	pdRecompute(t, c, siteID, bruDate(2025, time.October, 27), bruDate(2025, time.October, 27))

	paths := []string{"/a", "/new", "/dst", "/edge", "/gone", "/never"}
	build := func(ctx context.Context) []*database.PageTableRow {
		rows := make([]*database.PageTableRow, len(paths))
		for i, p := range paths {
			rows[i] = &database.PageTableRow{Path: p, Trend: []int64{}}
		}
		// The handler's own range shape: site-local midnight to the last day's final microsecond.
		if err := c.AttachPageTrends(ctx, siteID, rows, start, end.AddDate(0, 0, 1).Add(-time.Microsecond)); err != nil {
			t.Fatalf("AttachPageTrends: %v", err)
		}
		return rows
	}
	untagged := []*database.PageTableRow{{Path: "/a", Trend: []int64{}}}
	if err := c.AttachPageTrends(context.Background(), siteID, untagged, start, end); !errors.Is(err, database.ErrPageDailyNotOnPostgres) {
		t.Fatalf("untagged AttachPageTrends = %v, want database.ErrPageDailyNotOnPostgres (no Postgres page_daily)", err)
	}
	before := pdReadsOK(database.CHPageTrendsSurface)
	ch := build(analytics.WithSurface(context.Background(), database.CHPageTrendsSurface))
	if after := pdReadsOK(database.CHPageTrendsSurface); after != before+1 {
		t.Fatalf("clickhouse ok %v → %v: the trend was not served by ClickHouse", before, after)
	}

	by := map[string]*database.PageTableRow{}
	for _, r := range ch {
		by[r.Path] = r
	}
	expect := map[string][]int64{
		"/a":    {3, 0, 2, 0, 0, 0, 5},
		"/new":  {0, 0, 0, 2, 0, 0, 0},
		"/dst":  {0, 0, 0, 0, 3, 0, 0},
		"/edge": {1, 0, 0, 0, 0, 0, 1},
	}
	for p, want := range expect {
		if !reflect.DeepEqual(by[p].Trend, want) {
			t.Errorf("%s trend = %v, want %v (22-10 .. 28-10, the site's own days)", p, by[p].Trend, want)
		}
	}
	if d := by["/a"].Delta; d == nil || *d != 150 {
		t.Errorf("/a delta = %v, want +150 (10 in range vs 4 before)", d)
	}
	if by["/new"].Delta != nil {
		t.Errorf("/new delta = %v, want nil (nothing in the prior window is not 0%%)", *by["/new"].Delta)
	}
	if d := by["/edge"].Delta; d == nil || *d != 100 {
		t.Errorf("/edge delta = %v, want +100 (2 in range vs 21-10 23:59 before it)", d)
	}
	for _, p := range []string{"/gone", "/never"} {
		if len(by[p].Trend) != 0 || by[p].Delta != nil {
			t.Errorf("%s: trend %v delta %v, want empty and nil", p, by[p].Trend, by[p].Delta)
		}
	}
}

// pdDecayFixture seeds a 104-day decay window ending subject (Brussels), through the writer:
//   - /steady: 6 a day, but absent every 7th day the site still measured (a real zero);
//   - /falling: 9 a day, 1 a day over the last 14 (it decays);
//   - /Tie, /tie, /tié: 40 pageviews each, tied on the candidate sum — byte order decides;
//   - /excluded, /nullex, /convicted: never countable, never candidates;
//   - every 11th day the site records nothing at all (a gap, not a zero), and one of them held a
//     single pageview until it was convicted (written, then pruned / tombstoned: a gap again);
//   - the window contains the 2026 spring-forward (29-03, a 23-hour day) with traffic either side
//     of the skipped hour.
func pdDecayFixture(t *testing.T, c *database.Client, siteID string, subject time.Time) (from time.Time) {
	t.Helper()
	from = subject.AddDate(0, 0, -103)
	pdPartitions(t, c, from, subject.AddDate(0, 0, 1))
	i := 0
	for d := from; !d.After(subject); d, i = d.AddDate(0, 0, 1), i+1 {
		if i%11 == 5 {
			continue // the site recorded nothing: a gap
		}
		if i%7 != 3 {
			pdSeed(t, c, siteID, "/steady", d.Add(10*time.Hour), 6)
		} else {
			pdSeed(t, c, siteID, "/other", d.Add(10*time.Hour), 1) // keeps the day measured
		}
		n := 9
		if d.After(subject.AddDate(0, 0, -14)) {
			n = 1
		}
		pdSeed(t, c, siteID, "/falling", d.Add(11*time.Hour), n)
	}
	for _, p := range []string{"/Tie", "/tie", "/tié"} {
		pdSeed(t, c, siteID, p, from.AddDate(0, 0, 30).Add(9*time.Hour), 40)
	}
	// Spring-forward night: 01:30 CET and 03:30 CEST are both 29-03; 00:30 on 30-03 is not.
	spring := time.Date(2026, time.March, 29, 0, 0, 0, 0, rrLoc)
	if !spring.Before(from) && !spring.After(subject) {
		pdSeed(t, c, siteID, "/dst", time.Date(2026, time.March, 29, 1, 30, 0, 0, rrLoc), 2)
		pdSeed(t, c, siteID, "/dst", time.Date(2026, time.March, 29, 3, 30, 0, 0, rrLoc), 3)
		pdSeed(t, c, siteID, "/dst", time.Date(2026, time.March, 30, 0, 30, 0, 0, rrLoc), 1)
	}
	mustMarkExcluded(t, c, rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dx", path: "/excluded", ts: from.Add(36 * time.Hour)}))
	mustMarkExcludedNull(t, c, rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dn", path: "/nullex", ts: from.Add(36 * time.Hour)}))
	mustMarkConvicted(t, c, siteID, "dc", rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dc", path: "/convicted", ts: from.Add(36 * time.Hour)}))

	// A day whose ONLY pageview is convicted after it was written: Postgres prunes the day's last
	// row and ClickHouse tombstones it, so on both engines it is a gap again, not a measured day.
	// Index 16 is one of the gap days above (16 % 11 == 5).
	lonelyDay := from.AddDate(0, 0, 16)
	lonelyID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "lonely", path: "/lonely", ts: lonelyDay.Add(9 * time.Hour)})

	pdRecompute(t, c, siteID, from, subject)
	mustMarkConvicted(t, c, siteID, "lonely", lonelyID)
	pdRecompute(t, c, siteID, lonelyDay, lonelyDay)
	return from
}

// TestPageDecaySiteCHEquivalence checks the decay watcher's per-site read (LoadPageDecaySite) on
// ClickHouse against the hand-computed fixture over a 104-day window with every hard case of
// pdDecayFixture, at a limit that cuts INSIDE the three-way tie and at the production limit, and
// then the verdicts the model reaches from the snapshot: exactly /falling fires. (The snapshot's
// History answering like per-call reads is unit-tested, TestPageDecaySiteHistory*.) The untagged
// read — the router's Postgres leaf — refuses with ErrPageDailyNotOnPostgres.
//
// MUTATION CHECK: order the tie `path DESC` in PageDailyCHDecayCandidatesSQL → the cut keeps the
// wrong two of the three tied paths; drop FINAL and `deleted = 0` from PageDailyCHDecaySiteDaysSQL
// → the convicted /lonely day still counts as measured (measured: 96 site days, want 95). Dropping `deleted = 0` ALONE changes nothing and is not a test gap: FINAL on a
// ReplacingMergeTree(version, deleted) already hides a key whose newest version is a tombstone
// (measured on 25.8.33.6), so the predicate is a second, explicit statement of the same rule.
func TestPageDecaySiteCHEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	w := pdWriter(t)
	cc := chClient(t)
	pdWire(t, cc, w)
	pdCleanupCH(t, w, siteID)

	subject := bruDate(2026, time.April, 10)
	from := pdDecayFixture(t, c, siteID, subject)
	fromDay, toDay := pagedecay.Day(from.Format("2006-01-02")), pagedecay.Day(subject.Format("2006-01-02"))

	if _, err := c.LoadPageDecaySite(context.Background(), siteID, fromDay, toDay, 4); !errors.Is(err, database.ErrPageDailyNotOnPostgres) {
		t.Fatalf("untagged LoadPageDecaySite = %v, want database.ErrPageDailyNotOnPostgres (no Postgres page_daily)", err)
	}
	for _, limit := range []int{4, 500} {
		before := pdReadsOK(database.CHPageDecaySurface)
		ch, err := c.LoadPageDecaySite(analytics.WithSurface(context.Background(), database.CHPageDecaySurface), siteID, fromDay, toDay, limit)
		if err != nil {
			t.Fatal(err)
		}
		if after := pdReadsOK(database.CHPageDecaySurface); after != before+1 {
			t.Fatalf("limit %d: clickhouse ok %v → %v: the window was not read from ClickHouse", limit, before, after)
		}
		if limit == 4 {
			// /falling (9×90+14) and /steady (6×~80) lead; then the 40-way tie: byte order puts
			// "/Tie" (0x54) before "/tie" (0x74) before "/tié" — the cut keeps exactly two.
			if want := []string{"/falling", "/steady", "/Tie", "/tie"}; !reflect.DeepEqual(ch.Candidates, want) {
				t.Fatalf("candidates at limit 4 = %v, want %v", ch.Candidates, want)
			}
		} else {
			for _, p := range ch.Candidates {
				if p == "/excluded" || p == "/nullex" || p == "/convicted" {
					t.Fatalf("%s is a candidate: its only pageview was not countable", p)
				}
			}
			// i%11 == 5 for i in 0..103 is 9 gap days, none of them a day the tie or DST fixture
			// lands on: 95 measured days.
			if len(ch.SiteDays) != 95 {
				t.Fatalf("site days = %d, want 95 (gaps are not measured days)", len(ch.SiteDays))
			}
		}

		// The verdicts from the snapshot: exactly /falling decays.
		site := pagedecay.Site{ID: siteID, Timezone: rrTZ}
		now := subject.AddDate(0, 0, 2)
		var fired []string
		for _, p := range ch.Candidates {
			got, err := pagedecay.Evaluate(ch.History(nil), site, p, toDay, now)
			if err != nil {
				t.Fatal(err)
			}
			if got.Fires() {
				fired = append(fired, p)
			}
		}
		if !reflect.DeepEqual(fired, []string{"/falling"}) {
			t.Fatalf("limit %d: pages fired %v, want exactly [/falling]", limit, fired)
		}
	}
}

// pdZoneAtLocalHour returns a fixed-offset zone whose local hour is about 12 right now, so the
// watcher's "judge only after 06:00 in the site's clock" gate always admits the test site,
// whatever hour CI runs at (Pulse tests that pin Europe/Brussels go dark from 22:00 to 04:00 UTC).
func pdZoneAtLocalHour(now time.Time) string {
	h := 12 - now.UTC().Hour() // the offset that makes it ~12:00 locally, in [-11, 12]
	switch {
	case h > 0:
		return fmt.Sprintf("Etc/GMT-%d", h) // IANA's Etc signs are inverted: GMT-5 is UTC+5
	case h < 0:
		return fmt.Sprintf("Etc/GMT+%d", -h)
	}
	return "UTC"
}

// TestPageDecayWatcherReadsClickHouse runs the watcher itself (shadow mode: episodes recorded,
// nothing sent) with CH_READ_PAGE_DECAY on, and proves its one read per site came from ClickHouse:
// the decaying page's episode opens, nothing else does, and no page_decay read went to Postgres.
//
// MUTATION CHECK: drop analytics.WithSurface from the watcher's LoadPageDecaySite call → the read
// is Postgres (clickhouse ok unchanged, postgres ok +1) and this test fails.
func TestPageDecayWatcherReadsClickHouse(t *testing.T) {
	c, siteID := rrSetup(t)
	w := pdWriter(t)
	cc := chClient(t)
	pdWire(t, cc, w)
	pdCleanupCH(t, w, siteID)

	now := time.Now()
	zone := pdZoneAtLocalHour(now)
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, zone, siteID); err != nil {
		t.Fatal(err)
	}
	local := now.In(loc)
	subject := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)
	from := subject.AddDate(0, 0, -103)
	pdPartitions(t, c, from, now)
	for d := from; !d.After(subject); d = d.AddDate(0, 0, 1) {
		n := 9
		if d.After(subject.AddDate(0, 0, -14)) {
			n = 1
		}
		pdSeed(t, c, siteID, "/falling", d.Add(11*time.Hour), n)
		pdSeed(t, c, siteID, "/steady", d.Add(12*time.Hour), 6)
	}
	pdRecompute(t, c, siteID, from, subject)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM site_page_decay_episodes WHERE site_id = $1`, siteID) })

	chBefore := pdReadsOK(database.CHPageDecaySurface)
	pgBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageDecaySurface, "postgres", "ok"))
	if err := pagedecaywatch.New(c, nil, pagedecaywatch.Config{Live: false}).RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := pdReadsOK(database.CHPageDecaySurface); got < chBefore+1 {
		t.Fatalf("clickhouse ok %v → %v: the watcher did not read its window from ClickHouse", chBefore, got)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageDecaySurface, "postgres", "ok")); got != pgBefore {
		t.Fatalf("postgres ok %v → %v: a page_decay read went to Postgres with the surface on", pgBefore, got)
	}
	var open []string
	rows, err := c.DB().Query(`SELECT path FROM site_page_decay_episodes WHERE site_id = $1 AND ended_at IS NULL ORDER BY path`, siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		open = append(open, p)
	}
	if !reflect.DeepEqual(open, []string{"/falling"}) {
		t.Fatalf("open episodes = %v, want [/falling]", open)
	}
}

// TestResetPageDailyCHHidesTheSite: an analytics reset (ResetSiteData, then ResetPageDailyCH)
// deletes the site's pulse.page_daily rows — physically, tombstones included, so no path string
// survives — and the trend finds none of the history the reset erased.
//
// MUTATION CHECK: make DeleteSite's mutation a no-op → the ClickHouse trend still shows the
// pre-reset pageviews.
func TestResetPageDailyCHHidesTheSite(t *testing.T) {
	c, siteID := rrSetup(t)
	w := pdWriter(t)
	cc := chClient(t)
	raw := chRawConn(t)
	pdWire(t, cc, w)
	pdCleanupCH(t, w, siteID)

	day := rrDayStart(3)
	pdSeed(t, c, siteID, "/r", day.Add(9*time.Hour), 3)
	pdRecompute(t, c, siteID, day, day)
	if got, _ := pdCHRows(t, raw, siteID, true); len(got) != 1 {
		t.Fatalf("setup: ClickHouse rows %v, want one day", got)
	}

	if _, err := c.ResetSiteData(context.Background(), siteID, []database.ResetModule{database.ResetModuleAnalytics}); err != nil {
		t.Fatal(err)
	}
	n, err := c.ResetPageDailyCH(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("tombstoned %d rows, want 1", n)
	}
	if got, _ := pdCHRows(t, raw, siteID, true); len(got) != 0 {
		t.Fatalf("ClickHouse still holds %v after the reset", got)
	}
	if _, physical := pdCHRows(t, raw, siteID, false); physical != 0 {
		t.Fatalf("%d physical rows (paths) remain on disk after the reset; a reset erases, it does not hide", physical)
	}
	rows := []*database.PageTableRow{{Path: "/r", Trend: []int64{}}}
	if err := c.AttachPageTrends(analytics.WithSurface(context.Background(), database.CHPageTrendsSurface), siteID, rows, day, day.AddDate(0, 0, 1).Add(-time.Microsecond)); err != nil {
		t.Fatal(err)
	}
	if len(rows[0].Trend) != 0 {
		t.Fatalf("the ClickHouse trend shows %v after the reset", rows[0].Trend)
	}
}

// pdPhysicalRows counts a site's rows on disk in pulse.page_daily, whatever their state.
func pdPhysicalRows(t *testing.T, ch *sql.DB, siteID string) int {
	t.Helper()
	_, n := pdCHRows(t, ch, siteID, false)
	return n
}

// TestSweepPageDailyCHOrphansRemovesOnlyDeletedSites: the ClickHouse half of every site deletion
// (database.SweepPageDailyCHOrphans) against a real Postgres and ClickHouse, as the restricted
// writer when CI provides it. A hard-deleted site's rows — its live rows AND its tombstones, which
// carry paths too — are physically gone after one sweep; a soft-deleted site (restorable until the
// purge) and a live site are untouched. With ClickHouse unreachable the pass fails and is counted,
// deletes nothing, and the next pass with ClickHouse back deletes the rows.
//
// MUTATION CHECKS: filter existingSiteIDs on `deleted_at IS NULL` → the soft-deleted site's rows
// are deleted; return nil on a failed listing → the down pass is not counted (the failure is
// swallowed); list only live rows (FINAL, deleted = 0) → a site whose rows are all tombstones is
// never found.
func TestSweepPageDailyCHOrphansRemovesOnlyDeletedSites(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	live := dbtesting.SeedSite(t, c, org)
	soft := dbtesting.SeedSite(t, c, org)
	hard := dbtesting.SeedSite(t, c, org)
	tombOnly := dbtesting.SeedSite(t, c, org)
	w := pdWriter(t)
	raw := chRawConn(t)
	for _, id := range []string{live.ID, soft.ID, hard.ID, tombOnly.ID} {
		pdCleanupCH(t, w, id)
	}
	ctx := context.Background()
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	ins := func(siteID string, rows ...chwriter.PageDailyInsert) {
		t.Helper()
		if err := w.Insert(ctx, siteID, day, rows); err != nil {
			t.Fatal(err)
		}
	}
	ins(live.ID, chwriter.PageDailyInsert{Path: "/live", Pageviews: 2, Visitors: 1, Version: 1})
	ins(soft.ID, chwriter.PageDailyInsert{Path: "/soft", Pageviews: 3, Visitors: 1, Version: 1})
	ins(hard.ID, chwriter.PageDailyInsert{Path: "/hard", Pageviews: 4, Visitors: 2, Version: 1},
		chwriter.PageDailyInsert{Path: "/gone-before", Pageviews: 1, Visitors: 1, Version: 1})
	ins(hard.ID, chwriter.PageDailyInsert{Path: "/gone-before", Version: 2, Deleted: true})
	ins(tombOnly.ID, chwriter.PageDailyInsert{Path: "/only-a-tombstone", Pageviews: 1, Visitors: 1, Version: 1})
	ins(tombOnly.ID, chwriter.PageDailyInsert{Path: "/only-a-tombstone", Version: 2, Deleted: true})

	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, soft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`DELETE FROM sites WHERE id = ANY($1::uuid[])`, pq.Array([]string{hard.ID, tombOnly.ID})); err != nil {
		t.Fatal(err)
	}

	// ClickHouse unreachable: counted, returned, nothing deleted.
	down, err := chwriter.Open(chwriter.Config{Addr: []string{"127.0.0.1:1"}, Database: "pulse", Username: "nobody", Password: "x", DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = down.Close() })
	database.SetPageDailyCHWriter(down)
	t.Cleanup(func() { database.SetPageDailyCHWriter(nil) })
	failBefore := testutil.ToFloat64(metrics.PageDailyCHWriteFailures)
	if _, err := c.SweepPageDailyCHOrphans(ctx); err == nil {
		t.Fatal("a sweep against an unreachable ClickHouse returned no error")
	}
	if d := testutil.ToFloat64(metrics.PageDailyCHWriteFailures) - failBefore; d != 1 {
		t.Fatalf("pulse_page_daily_ch_write_failures_total moved by %v for one failed pass, want 1", d)
	}
	// Both of the deleted site's paths are still on disk — /hard live, /gone-before as a tombstone
	// (a background merge may already have collapsed /gone-before's two versions into one row).
	var paths uint64
	if err := raw.QueryRow(`SELECT uniqExact(path) FROM pulse.page_daily WHERE site_id = {site_id:UUID}`,
		chdriver.Named("site_id", hard.ID)).Scan(&paths); err != nil {
		t.Fatal(err)
	}
	if paths != 2 {
		t.Fatalf("after the failed pass the deleted site holds %d distinct paths on disk, want both (2)", paths)
	}

	// ClickHouse back: the next pass deletes the two deleted sites and nothing else.
	database.SetPageDailyCHWriter(w)
	delBefore := testutil.ToFloat64(metrics.PageDailyCHOrphansDeleted)
	res, err := c.SweepPageDailyCHOrphans(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.Deleted < 2 || testutil.ToFloat64(metrics.PageDailyCHOrphansDeleted)-delBefore < 2 {
		t.Fatalf("sweep %+v deleted fewer than the two deleted sites", res)
	}
	for _, tc := range []struct {
		name, id string
		want     int
	}{
		{"hard-deleted (live rows and a tombstone)", hard.ID, 0},
		{"hard-deleted (tombstones only)", tombOnly.ID, 0},
		{"soft-deleted", soft.ID, 1},
		{"live", live.ID, 1},
	} {
		if n := pdPhysicalRows(t, raw, tc.id); n != tc.want {
			t.Errorf("%s site: %d physical rows after the sweep, want %d", tc.name, n, tc.want)
		}
	}

	// A second pass finds nothing more to do for these sites.
	again, err := c.SweepPageDailyCHOrphans(ctx)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if again.Orphans != 0 {
		t.Fatalf("second sweep still finds %d orphans", again.Orphans)
	}
}

// flakyDeleteWriter is a page_daily writer whose table holds a fixed list of sites and whose
// DeleteSite fails for one of them, recording every deletion that succeeded.
type flakyDeleteWriter struct {
	sites   []string
	failFor string
	deleted []string
}

func (w *flakyDeleteWriter) WriteDay(context.Context, string, time.Time, uint64, []database.PageDailyRow) (database.PageDailyCHWrite, error) {
	return database.PageDailyCHWrite{}, nil
}

func (w *flakyDeleteWriter) DeleteSite(_ context.Context, siteID string) (int64, error) {
	if siteID == w.failFor {
		return 0, fmt.Errorf("code: 241, MEMORY_LIMIT_EXCEEDED")
	}
	w.deleted = append(w.deleted, siteID)
	return 1, nil
}

func (w *flakyDeleteWriter) Sites(context.Context) ([]string, error) { return w.sites, nil }

// TestSweepPageDailyCHOrphansKeepsGoingAndReportsAFailedDeletion (Postgres only): one orphan whose
// deletion fails does not stop the others, and the pass still fails — returned and counted once —
// so the aggregator sweeps again on its next cycle.
//
// MUTATION CHECK: `continue` past a failed deletion without recording it → the pass returns nil and
// the failure counter does not move.
func TestSweepPageDailyCHOrphansKeepsGoingAndReportsAFailedDeletion(t *testing.T) {
	c := dbtesting.OpenDB(t)
	live := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	stuck, gone := uuid.New().String(), uuid.New().String()
	w := &flakyDeleteWriter{sites: []string{stuck, live.ID, gone}, failFor: stuck}
	database.SetPageDailyCHWriter(w)
	t.Cleanup(func() { database.SetPageDailyCHWriter(nil) })

	failBefore := testutil.ToFloat64(metrics.PageDailyCHWriteFailures)
	res, err := c.SweepPageDailyCHOrphans(context.Background())
	if err == nil {
		t.Fatal("a pass with a failed deletion returned no error")
	}
	if d := testutil.ToFloat64(metrics.PageDailyCHWriteFailures) - failBefore; d != 1 {
		t.Fatalf("pulse_page_daily_ch_write_failures_total moved by %v, want 1", d)
	}
	if !reflect.DeepEqual(w.deleted, []string{gone}) || res.Orphans != 2 || res.Deleted != 1 {
		t.Fatalf("deleted %v (res %+v), want the other orphan %s deleted and the live site untouched", w.deleted, res, gone)
	}
}

// TestPageDailyDriftCheckReadsClickHouse: the nightly drift check (aggregator.PreviewRange) reads
// its stored side from pulse.page_daily — page_daily's only store — through the read-only
// dashboard identity's arm (chdash.PageDailyStoredCH, as cmd/recompute-daily-stats installs it),
// and compares it with the live Postgres count: equal after the write, a reported difference
// (with the ClickHouse sum as Stored) after a new event the write has not seen, no difference
// for a day whose only path was tombstoned and whose events are gone, and "no row" (-1) for a day
// ClickHouse holds nothing for.
//
// MUTATION CHECKS: drop `deleted = 0` and FINAL from PageDailyCHDaySumSQL → the tombstoned day
// still sums its stale row and is reported; report `paths > 0` as true always → the empty day reads
// Stored 0 instead of -1.
func TestPageDailyDriftCheckReadsClickHouse(t *testing.T) {
	c, siteID := rrSetup(t)
	w := pdWriter(t)
	cc := chClient(t)
	pdWire(t, cc, w)
	pdCleanupCH(t, w, siteID)
	database.SetPageDailyStoredCHArm(cc.PageDailyStoredCHArm(30 * time.Second))
	t.Cleanup(func() { database.SetPageDailyStoredCHArm(nil) })

	day := rrDayStart(4)
	agg := aggregator.NewAggregator(c, 0)
	preview := func(d time.Time) []aggregator.DayDiff {
		t.Helper()
		diffs, err := agg.PreviewRange(context.Background(), siteID, d, d)
		if err != nil {
			t.Fatalf("PreviewRange: %v", err)
		}
		return diffs
	}

	pdSeed(t, c, siteID, "/a", day.Add(9*time.Hour), 3)
	pdSeed(t, c, siteID, "/b", day.Add(10*time.Hour), 4)
	if d := preview(day); len(d) != 1 || d[0].Stored != -1 || d[0].Live != 7 {
		t.Fatalf("before the write: %+v, want one diff stored=-1 live=7 (ClickHouse holds no row)", d)
	}
	pdRecompute(t, c, siteID, day, day)
	if d := preview(day); len(d) != 0 {
		t.Fatalf("after the write: %+v, want none (pulse.page_daily sums to the live count)", d)
	}
	pdSeed(t, c, siteID, "/a", day.Add(11*time.Hour), 2)
	if d := preview(day); len(d) != 1 || d[0].Stored != 7 || d[0].Live != 9 {
		t.Fatalf("after an unseen event: %+v, want one diff stored=7 (ClickHouse) live=9", d)
	}

	// A day whose only path was written, then its events removed and the day rewritten: the path
	// is tombstoned, the day holds no live row, and with no events left there is nothing to report.
	gone := rrDayStart(5)
	pdSeed(t, c, siteID, "/gone", gone.Add(9*time.Hour), 1)
	pdRecompute(t, c, siteID, gone, gone)
	if _, err := c.DB().Exec(`DELETE FROM events WHERE site_id = $1 AND path = '/gone'`, siteID); err != nil {
		t.Fatal(err)
	}
	pdRecompute(t, c, siteID, gone, gone)
	if pv, ok, err := c.PageDailyStoredPageviews(context.Background(), siteID, gone); err != nil || ok || pv != 0 {
		t.Fatalf("tombstoned day: stored %d ok %v err %v, want no row", pv, ok, err)
	}
	if d := preview(gone); len(d) != 0 {
		t.Fatalf("tombstoned day with no events: %+v, want none", d)
	}
}
