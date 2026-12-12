package database_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PUL-17 Phase 2 — funnel_daily on ClickHouse (pulse.funnel_daily) and its readers.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Design: an internal note pulse.funnel_daily is
// funnel_daily's only store (the Postgres table is retired). Every fixture goes in as RAW EVENTS and
// through the funnels rollup writer's own write (aggregator.WriteKindRollupForDay /
// WriteKindRollupRange, kind "funnels"), which writes pulse.funnel_daily inside its transaction,
// before it commits. So each comparison covers the writer's day bucketing (both 2025/2026 DST days
// in Europe/Brussels), its conversion window (a completion after midnight, one 1 minute inside and
// one 1 minute outside the 26-hour lookahead from entry), its unchanged-row guard and its prune, not
// just the read statements. The oracles are the raw-event day (database.QueryFunnelDayStatsTx, the
// live primitive) for what is stored, and the same reader with no confirmed day (every day computed
// live from raw events) for what is read; hand-computed fixture numbers pin both. The ClickHouse
// answer is proven to come from ClickHouse by pulse_analytics_read_total, and the reader with
// CH_READ_FUNNEL_ROLLUP off is proven to fail (ErrFunnelDailyNotOnPostgres), never to answer.
//
// The ClickHouse writer connects as CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_USERNAME when set — CI
// creates that user (pulse_backend_writer) with exactly the production grants and the production
// profile (cdc-test.yml) — else as the fixture writer.

func fdWriter(t *testing.T) *chwriter.Client {
	t.Helper()
	addr := chAddr(t)
	user, pass := os.Getenv("CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_PASSWORD")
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

// fdWire installs the ClickHouse writer and the readers' arm exactly as cmd/server does; mode sets
// CH_READ_FUNNEL_ROLLUP. Everything is uninstalled at cleanup.
func fdWire(t *testing.T, cc *chdash.Client, w *chwriter.Client) func(mode config.CHReadMode) {
	t.Helper()
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetFunnelDailyCHWriter(w)
	database.SetFunnelRollupCHArm(cc.FunnelRollupCHArm(30 * time.Second))
	t.Cleanup(func() {
		database.SetFunnelDailyCHWriter(nil)
		database.SetFunnelRollupCHArm(nil)
		database.SetCHReadModeResolver(nil)
	})
	return func(mode config.CHReadMode) {
		database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{
			database.CHFunnelRollupSurface: mode,
		}}))
	}
}

// fdStopMerges pauses pulse.funnel_daily's background merges for the rest of the test, so a
// superseded version stays a separate physical row (chreadStopMerges' reasoning, this table).
func fdStopMerges(t *testing.T, ch *sql.DB) {
	t.Helper()
	if _, err := ch.Exec(`SYSTEM STOP MERGES pulse.funnel_daily`); err != nil {
		t.Fatalf("SYSTEM STOP MERGES pulse.funnel_daily: %v", err)
	}
	t.Cleanup(func() { _, _ = ch.Exec(`SYSTEM START MERGES pulse.funnel_daily`) })
}

type fdFixture struct {
	c         *database.Client
	siteID    string
	a, b      *database.Funnel
	fallBack  time.Time // 2025-10-26, a 25-hour day in Europe/Brussels
	springFwd time.Time // 2026-03-29, a 23-hour day
}

// fdBuild seeds a Brussels site with the longest retention, 24 months (so neither DST day is frozen
// until 26-10-2027), two saved funnels and raw events on both DST days, three recent closed days (one
// of them with no traffic) and today.
func fdBuild(t *testing.T) fdFixture {
	t.Helper()
	c, siteID := rrSetupIn(t, rrDefaultTZ) // about Brussels' DST days: pinned (rrZoneFor)
	ctx := context.Background()
	dbtesting.SetSiteRetention(t, c, siteID, 24)
	fx := fdFixture{
		c: c, siteID: siteID,
		fallBack:  time.Date(2025, 10, 26, 0, 0, 0, 0, rrLoc),
		springFwd: time.Date(2026, 3, 29, 0, 0, 0, 0, rrLoc),
	}
	if got := fx.fallBack.AddDate(0, 0, 1).Sub(fx.fallBack); got != 25*time.Hour {
		t.Fatalf("fixture: 2025-10-26 must be 25h in Brussels, got %s", got)
	}
	if got := fx.springFwd.AddDate(0, 0, 1).Sub(fx.springFwd); got != 23*time.Hour {
		t.Fatalf("fixture: 2026-03-29 must be 23h in Brussels, got %s", got)
	}
	pdPartitions(t, c, fx.fallBack.UTC(), fx.springFwd.AddDate(0, 0, 2).UTC())

	var err error
	fx.a, err = c.CreateFunnel(dbtesting.FixtureCtx(ctx), siteID, "fd-a", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
		{Order: 2, Name: "Signup", Value: "/signup", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fx.b, err = c.CreateFunnel(dbtesting.FixtureCtx(ctx), siteID, "fd-b", "", []database.FunnelStep{
		{Order: 0, Name: "Blog", Value: "/blog", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id = $1`, siteID) })

	pv := func(session, path string, ts time.Time) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(session), path: path, ts: ts})
	}
	utc := func(s string) time.Time {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	// The fall-back day: 02:30 happens twice (00:30Z CEST, 01:30Z CET); the local day runs
	// 2025-10-25T22:00Z → 2025-10-26T23:00Z. A later step counts up to 26 h after the session's
	// entry (funnelScanLookahead, `<= s1.step_time + 26 hours`), whichever day that lands on.
	pv("fa1", "/", utc("2025-10-26T00:30:00Z"))
	pv("fa1", "/pricing", utc("2025-10-26T01:30:00Z"))
	pv("fa1", "/signup", utc("2025-10-26T01:45:00Z"))
	pv("fa2", "/", utc("2025-10-26T22:30:00Z"))        // 23:30 local
	pv("fa2", "/pricing", utc("2025-10-27T00:10:00Z")) // after local midnight: still the entry day's
	pv("fa3", "/", utc("2025-10-26T09:00:00Z"))
	pv("fa3", "/pricing", utc("2025-10-27T11:01:00Z")) // entry + 26 h 1 min: not reached
	pv("fa4", "/", utc("2025-10-26T10:00:00Z"))
	pv("fa4", "/pricing", utc("2025-10-27T11:59:00Z")) // entry + 25 h 59 min: reached, on the next day
	pv("fb1", "/blog", utc("2025-10-26T11:00:00Z"))
	pv("fb1", "/pricing", utc("2025-10-26T11:05:00Z"))
	// The spring-forward day: 2026-03-28T23:00Z → 2026-03-29T22:00Z, 02:00–03:00 local skipped.
	pv("sa1", "/", utc("2026-03-29T00:30:00Z"))        // 01:30 CET
	pv("sa1", "/pricing", utc("2026-03-29T01:30:00Z")) // 03:30 CEST
	pv("sa1", "/signup", utc("2026-03-29T02:00:00Z"))
	pv("sa2", "/", utc("2026-03-29T21:50:00Z"))        // 23:50 local
	pv("sa2", "/pricing", utc("2026-03-29T22:20:00Z")) // 00:20 the next local day
	pv("sa3", "/", utc("2026-03-29T12:00:00Z"))
	pv("sb1", "/blog", utc("2026-03-29T10:00:00Z"))
	// Recent closed days (rrDayStart(5) has no traffic at all) and today.
	r3, r2, today := rrDayStart(3), rrDayStart(2), rrDayStart(0)
	pv("ra1", "/", r3.Add(9*time.Hour))
	pv("ra1", "/pricing", r3.Add(9*time.Hour+3*time.Minute))
	pv("ra1", "/signup", r3.Add(9*time.Hour+7*time.Minute))
	pv("ra2", "/", r3.Add(10*time.Hour))
	pv("rb1", "/blog", r3.Add(11*time.Hour))
	pv("rb1", "/pricing", r3.Add(11*time.Hour+30*time.Second))
	pv("ra3", "/", r2.Add(8*time.Hour))
	pv("ra3", "/pricing", r2.Add(8*time.Hour+90*time.Second))
	pv("rb2", "/blog", r2.Add(14*time.Hour))
	pv("rb2", "/pricing", r2.Add(14*time.Hour+40*time.Second))
	pv("ta1", "/", today.Add(30*time.Minute))
	pv("ta1", "/pricing", today.Add(31*time.Minute))
	return fx
}

// fdWrite runs the funnels rollup writer for every local day in [from, to].
func fdWrite(t *testing.T, fx fdFixture, from, to time.Time) {
	t.Helper()
	d := func(x time.Time) time.Time { return time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, time.UTC) }
	if _, err := aggregator.WriteKindRollupRange(context.Background(), fx.c, aggregator.RollupKindFunnels, fx.siteID, d(from), d(to)); err != nil {
		t.Fatalf("WriteKindRollupRange(funnels, %s..%s): %v", from.Format("2006-01-02"), to.Format("2006-01-02"), err)
	}
}

type fdRow struct {
	Reached     int64
	Prev, Entry []float64
}

func fdNorm(v []float64) []float64 {
	if v == nil {
		return []float64{}
	}
	return v
}

// fdExpectDays sets want's rows for every local day in [from, to] and each funnel to what the
// writer stores for it — the raw-event day computed by the live primitive the writer itself calls
// (database.QueryFunnelDayStatsTx), with the funnel's steps as given — keyed like fdCHRows. A day
// with no traffic is still one zero row per step.
func fdExpectDays(t *testing.T, fx fdFixture, want map[string]fdRow, from, to time.Time, funnels ...*database.Funnel) {
	t.Helper()
	ctx := context.Background()
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, rrLoc)
		date := day.Format("2006-01-02")
		for _, f := range funnels {
			for k := range want {
				if strings.HasPrefix(k, date+"|"+f.ID+"|") {
					delete(want, k)
				}
			}
			tx, err := fx.c.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			got, err := database.QueryFunnelDayStatsTx(ctx, tx, fx.siteID, f.Steps, nil, day, day.AddDate(0, 0, 1), time.Now())
			_ = tx.Rollback()
			if err != nil {
				t.Fatalf("live day %s funnel %s: %v", date, f.Name, err)
			}
			for i := range f.Steps {
				want[fmt.Sprintf("%s|%s|%d", date, f.ID, i+1)] = fdRow{Reached: int64(got.Reached[i]), Prev: fdNorm(got.FromPrevTimes[i]), Entry: fdNorm(got.FromEntryTimes[i])}
			}
		}
	}
}

// fdCHRows reads the site's live pulse.funnel_daily rows (FINAL, deleted = 0) keyed
// "date|funnel|step", and how many PHYSICAL rows the site has (every version, every tombstone).
func fdCHRows(t *testing.T, ch *sql.DB, siteID string) (map[string]fdRow, int) {
	t.Helper()
	rows, err := ch.Query(`SELECT toString(date), toString(funnel_id), toInt64(step_no), toInt64(reached), from_prev_times, from_entry_times
		FROM pulse.funnel_daily FINAL WHERE site_id = {site_id:UUID} AND deleted = 0`, chdriver.Named("site_id", siteID))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]fdRow{}
	for rows.Next() {
		var d, f string
		var step int64
		var r fdRow
		if err := rows.Scan(&d, &f, &step, &r.Reached, &r.Prev, &r.Entry); err != nil {
			t.Fatal(err)
		}
		r.Prev, r.Entry = fdNorm(r.Prev), fdNorm(r.Entry)
		out[fmt.Sprintf("%s|%s|%d", d, f, step)] = r
	}
	var physical uint64
	if err := ch.QueryRow(`SELECT count() FROM pulse.funnel_daily WHERE site_id = {site_id:UUID}`, chdriver.Named("site_id", siteID)).Scan(&physical); err != nil {
		t.Fatal(err)
	}
	return out, int(physical)
}

// fdAssertStored fails unless pulse.funnel_daily's live rows for the site are exactly want; it
// returns them and the site's physical row count.
func fdAssertStored(t *testing.T, label string, fx fdFixture, ch *sql.DB, want map[string]fdRow) (map[string]fdRow, int) {
	t.Helper()
	pg := want
	got, physical := fdCHRows(t, ch, fx.siteID)
	if !reflect.DeepEqual(pg, got) {
		keys := map[string]bool{}
		for k := range pg {
			keys[k] = true
		}
		for k := range got {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		show := func(m map[string]fdRow, k string) string {
			if r, ok := m[k]; ok {
				return fmt.Sprintf("%+v", r)
			}
			return "absent"
		}
		for _, k := range sorted {
			if !reflect.DeepEqual(pg[k], got[k]) {
				t.Errorf("%s: %s: the raw-event day %s, ClickHouse %s", label, k, show(pg, k), show(got, k))
			}
		}
		t.Fatalf("%s: pulse.funnel_daily differs from the raw-event days", label)
	}
	return got, physical
}

func fdRowsWritten() float64 {
	return testutil.ToFloat64(metrics.FunnelDailyCHRowsWritten.WithLabelValues("row")) +
		testutil.ToFloat64(metrics.FunnelDailyCHRowsWritten.WithLabelValues("tombstone"))
}

func fdReads(engine string) float64 {
	return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelRollupSurface, engine, "ok"))
}

func fdDayRange(from, to time.Time) (time.Time, time.Time) {
	return from, to.AddDate(0, 0, 1).Add(-time.Microsecond)
}

// TestFunnelDailyCHWriteMatchesTheDay: the funnels rollup writer's write to pulse.funnel_daily (its
// only store) holds exactly the raw-event day — reach and both sample arrays, element for element
// — across both DST days and the conversion-window edges, with hand-computed fixture numbers; an
// unchanged rewrite writes nothing; a changed day is written at a newer version that FINAL prefers
// over the stale one still on disk (merges stopped); a funnel edited down to fewer steps is
// tombstoned on the rewritten day only.
//
// MUTATION CHECKS: drop FunnelDailyCHDiff's equality guard → the no-op rewrite writes rows; drop its
// tombstone loop → step 3 survives; drop FINAL from FunnelDailyCHCurrentDaySQL → the second no-op
// rewrite after the stale version exists writes again; never call WriteFunnelDailyDayCH from
// writeFunnelsDay → nothing is stored.
func TestFunnelDailyCHWriteMatchesTheDay(t *testing.T) {
	fx := fdBuild(t)
	cc, w, ch := chClient(t), fdWriter(t), chRawConn(t)
	fdWire(t, cc, w)
	t.Cleanup(func() { _, _ = w.DeleteFunnelDailySite(context.Background(), fx.siteID) })

	want := map[string]fdRow{}
	fdWrite(t, fx, fx.fallBack, fx.fallBack.AddDate(0, 0, 1))
	fdWrite(t, fx, fx.springFwd, fx.springFwd.AddDate(0, 0, 1))
	fdWrite(t, fx, rrDayStart(5), rrDayStart(1))
	fdExpectDays(t, fx, want, fx.fallBack, fx.fallBack.AddDate(0, 0, 1), fx.a, fx.b)
	fdExpectDays(t, fx, want, fx.springFwd, fx.springFwd.AddDate(0, 0, 1), fx.a, fx.b)
	fdExpectDays(t, fx, want, rrDayStart(5), rrDayStart(1), fx.a, fx.b)
	pg, _ := fdAssertStored(t, "after the first write", fx, ch, want)

	// The fixture is what it claims: the fall-back day counts fa1, fa2 (completion after midnight) and
	// fa4 (inside the lookahead) at step 2, never fa3; the 23-hour day carries the samples.
	fb := fx.fallBack.Format("2006-01-02")
	if got := pg[fb+"|"+fx.a.ID+"|1"].Reached; got != 4 {
		t.Fatalf("fixture: fall-back day step 1 reached %d, want 4", got)
	}
	if got := pg[fb+"|"+fx.a.ID+"|2"]; got.Reached != 3 || len(got.Prev) != 3 {
		t.Fatalf("fixture: fall-back day step 2 %+v, want 3 reached with 3 samples (fa3 is outside the lookahead)", got)
	}
	if got := pg[fb+"|"+fx.a.ID+"|2"].Prev; !containsFloat(got, 3600) {
		t.Fatalf("fixture: the 02:30 → 02:30 transition across the fall-back must be 3600 s, samples %v", got)
	}
	if got := pg[fx.springFwd.Format("2006-01-02")+"|"+fx.a.ID+"|3"]; got.Reached != 1 || len(got.Entry) != 1 || got.Entry[0] != 5400 {
		t.Fatalf("fixture: spring-forward step 3 %+v, want 1 reached, entry sample 5400 s", got)
	}
	if got, ok := pg[rrDayStart(5).Format("2006-01-02")+"|"+fx.b.ID+"|1"]; !ok || got.Reached != 0 {
		t.Fatalf("fixture: the day with no traffic must still hold zero rows, got %+v (present %v)", got, ok)
	}

	// An unchanged rewrite writes nothing.
	before := fdRowsWritten()
	fdWrite(t, fx, rrDayStart(5), rrDayStart(1))
	if d := fdRowsWritten() - before; d != 0 {
		t.Fatalf("an unchanged rewrite wrote %v ClickHouse rows, want 0", d)
	}

	// A changed day, with merges stopped: the newer version wins through FINAL while the stale one
	// is still physically there.
	fdStopMerges(t, ch)
	if _, err := fx.c.DB().Exec(`UPDATE events SET excluded = true WHERE site_id = $1 AND session_id = $2`, fx.siteID, hexKey("ra1")); err != nil {
		t.Fatal(err)
	}
	fdWrite(t, fx, rrDayStart(3), rrDayStart(3))
	fdExpectDays(t, fx, want, rrDayStart(3), rrDayStart(3), fx.a, fx.b)
	pg, physical := fdAssertStored(t, "after a session left a closed day", fx, ch, want)
	if live := len(pg); physical <= live {
		t.Fatalf("expected superseded versions on disk (merges stopped): %d physical rows for %d live", physical, live)
	}
	before = fdRowsWritten()
	fdWrite(t, fx, rrDayStart(3), rrDayStart(3))
	if d := fdRowsWritten() - before; d != 0 {
		t.Fatalf("a no-op rewrite with superseded versions on disk wrote %v rows, want 0", d)
	}

	// The funnel loses its third step: it is tombstoned on the rewritten day; the other days keep it.
	shrunk := *fx.a
	shrunk.Steps = fx.a.Steps[:2]
	if _, err := fx.c.UpdateFunnel(context.Background(), fx.a.ID, fx.siteID, fx.a.Name, "", shrunk.Steps); err != nil {
		t.Fatal(err)
	}
	fdWrite(t, fx, rrDayStart(2), rrDayStart(2))
	fdExpectDays(t, fx, want, rrDayStart(2), rrDayStart(2), &shrunk)
	pg, _ = fdAssertStored(t, "after the funnel lost a step", fx, ch, want)
	if _, ok := pg[rrDayStart(2).Format("2006-01-02")+"|"+fx.a.ID+"|3"]; ok {
		t.Fatal("step 3 is still stored on the rewritten day")
	}
	if _, ok := pg[fb+"|"+fx.a.ID+"|3"]; !ok {
		t.Fatal("a day not rewritten lost its step 3")
	}
}

func containsFloat(v []float64, x float64) bool {
	for _, y := range v {
		if y == x {
			return true
		}
	}
	return false
}

// TestFunnelRollupCHEquivalenceAcrossDSTWindowsAndVersions: the saved-funnel stats, the list and
// the trends (day and week buckets) served from pulse.funnel_daily (CH_READ_FUNNEL_ROLLUP on) equal
// the same reads with no day confirmed — every day computed live from raw events — over: each DST
// day, a range around the spring-forward day, a range ending today (today live, the closed days
// stored, one of them with no traffic), a range of one stored zero day, a range no stored day covers
// (nothing is read from the store), and a closed day rewritten after a session left it while the
// superseded version is still on disk. On is counted engine="clickhouse"; off (the Postgres
// funnel_daily is retired) fails every read that covers a stored day with ErrFunnelDailyNotOnPostgres,
// counted engine="postgres" result="error", and never answers.
//
// MUTATION CHECKS: drop FINAL (and `deleted = 0`) from FunnelDailyCHRowsSQL → the superseded day's
// numbers double; read dates from a timestamptz instead of text → the DST days move a day; remove
// funnelDailyRowsRouted's own surface tag → nothing is counted under funnel_rollup; make its
// Postgres leaf answer an empty slice → off answers instead of failing.
func TestFunnelRollupCHEquivalenceAcrossDSTWindowsAndVersions(t *testing.T) {
	fx := fdBuild(t)
	cc, w, ch := chClient(t), fdWriter(t), chRawConn(t)
	setMode := fdWire(t, cc, w)
	t.Cleanup(func() { _, _ = w.DeleteFunnelDailySite(context.Background(), fx.siteID) })
	ctx := context.Background()

	fdWrite(t, fx, fx.fallBack, fx.fallBack)
	fdWrite(t, fx, fx.springFwd.AddDate(0, 0, -1), fx.springFwd.AddDate(0, 0, 1))
	fdWrite(t, fx, rrDayStart(8), rrDayStart(1))

	type read struct {
		label  string
		stored bool // whether the range covers at least one stored (confirmed, closed) day
		run    func() (any, error)
	}
	stats := func(f *database.Funnel, from, to time.Time) func() (any, error) {
		return func() (any, error) {
			a, b := fdDayRange(from, to)
			return fx.c.GetFunnelStats(ctx, f.ID, fx.siteID, a, b, database.PageFilters{})
		}
	}
	trends := func(f *database.Funnel, from, to time.Time, interval string) func() (any, error) {
		return func() (any, error) {
			a, b := fdDayRange(from, to)
			return fx.c.GetFunnelTrends(ctx, f.ID, fx.siteID, a, b, interval, database.PageFilters{})
		}
	}
	list := func(from, to time.Time) func() (any, error) {
		return func() (any, error) {
			a, b := fdDayRange(from, to)
			return fx.c.GetAllFunnelStats(ctx, fx.siteID, a, b, database.PageFilters{})
		}
	}
	reads := []read{
		{"stats, the fall-back day", true, stats(fx.a, fx.fallBack, fx.fallBack)},
		{"stats B, the fall-back day", true, stats(fx.b, fx.fallBack, fx.fallBack)},
		{"stats, around the spring-forward day", true, stats(fx.a, fx.springFwd.AddDate(0, 0, -1), fx.springFwd.AddDate(0, 0, 1))},
		{"stats, eight closed days and today", true, stats(fx.a, rrDayStart(8), rrDayStart(0))},
		{"stats, one stored day with no traffic", true, stats(fx.a, rrDayStart(5), rrDayStart(5))},
		{"stats, no stored day in range", false, stats(fx.a, time.Date(2026, 1, 10, 0, 0, 0, 0, rrLoc), time.Date(2026, 1, 12, 0, 0, 0, 0, rrLoc))},
		{"trends by day, around the spring-forward day", true, trends(fx.a, fx.springFwd.AddDate(0, 0, -1), fx.springFwd.AddDate(0, 0, 1), "day")},
		{"trends by day, eight closed days and today", true, trends(fx.a, rrDayStart(8), rrDayStart(0), "day")},
		{"trends by week, the fall-back day to today", true, trends(fx.a, fx.fallBack, rrDayStart(0), "week")},
		{"list, eight closed days and today", true, list(rrDayStart(8), rrDayStart(0))},
		{"list, the spring-forward day", true, list(fx.springFwd, fx.springFwd)},
	}
	// live answers every read with the site's funnels rollup_state rows hidden: no day is confirmed,
	// so every day is computed live from raw events and nothing is read from either store.
	live := func(stage string) map[string]any {
		t.Helper()
		if _, err := fx.c.DB().Exec(`UPDATE rollup_state SET kind = 'funnels-hidden' WHERE site_id = $1 AND kind = 'funnels'`, fx.siteID); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := fx.c.DB().Exec(`UPDATE rollup_state SET kind = 'funnels' WHERE site_id = $1 AND kind = 'funnels-hidden'`, fx.siteID); err != nil {
				t.Fatal(err)
			}
		}()
		setMode(config.CHReadOn)
		chBefore := fdReads("clickhouse")
		out := map[string]any{}
		for _, r := range reads {
			got, err := r.run()
			if err != nil {
				t.Fatalf("%s %s: live: %v", stage, r.label, err)
			}
			out[r.label] = got
		}
		if fdReads("clickhouse") != chBefore {
			t.Fatalf("%s: the live oracle read pulse.funnel_daily", stage)
		}
		return out
	}
	pgErrors := func() float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelRollupSurface, "postgres", "error"))
	}
	compare := func(stage string) map[string]any {
		oracle := live(stage)
		answers := map[string]any{}
		for _, r := range reads {
			setMode(config.CHReadOff)
			errBefore, chBefore := pgErrors(), fdReads("clickhouse")
			offAnswer, err := r.run()
			switch {
			case r.stored && !errors.Is(err, database.ErrFunnelDailyNotOnPostgres):
				t.Fatalf("%s %s: off: answer %+v, error %v; want ErrFunnelDailyNotOnPostgres (there is no Postgres funnel_daily)", stage, r.label, offAnswer, err)
			case r.stored && pgErrors() <= errBefore:
				// * At least one: the list reads each funnel concurrently, so it may fail on one or both.
				t.Fatalf("%s %s: off: postgres errors %v → %v, want the failed read counted", stage, r.label, errBefore, pgErrors())
			case !r.stored && err != nil:
				t.Fatalf("%s %s: off, no stored day in range: %v", stage, r.label, err)
			}
			if fdReads("clickhouse") != chBefore {
				t.Fatalf("%s %s: off: ClickHouse was read", stage, r.label)
			}
			want := oracle[r.label]

			setMode(config.CHReadOn)
			pgBefore, pgErrBefore := fdReads("postgres"), pgErrors()
			chBefore = fdReads("clickhouse")
			got, err := r.run()
			if err != nil {
				t.Fatalf("%s %s: on: %v", stage, r.label, err)
			}
			if r.stored && fdReads("clickhouse") <= chBefore {
				t.Fatalf("%s %s: on: not served by ClickHouse (counter did not rise)", stage, r.label)
			}
			if !r.stored && fdReads("clickhouse") != chBefore {
				t.Fatalf("%s %s: on: ClickHouse was read for a range no stored day covers", stage, r.label)
			}
			if fdReads("postgres") != pgBefore || pgErrors() != pgErrBefore {
				t.Fatalf("%s %s: on: the Postgres leaf was reached", stage, r.label)
			}
			assertJSONClose(t, stage+" "+r.label, want, got)
			answers[r.label] = got
		}
		return answers
	}
	first := compare("stored")
	if s := first["stats, the fall-back day"].(*database.FunnelStats); s.Steps[0].Visitors != 4 || s.Steps[1].Visitors != 3 || s.Steps[2].Visitors != 1 {
		t.Fatalf("fixture: fall-back day stats %v %v %v, want 4/3/1", s.Steps[0].Visitors, s.Steps[1].Visitors, s.Steps[2].Visitors)
	}

	// A closed day rewritten after a session left it, the superseded version still on disk.
	fdStopMerges(t, ch)
	if _, err := fx.c.DB().Exec(`UPDATE events SET excluded = true WHERE site_id = $1 AND session_id = $2`, fx.siteID, hexKey("ra1")); err != nil {
		t.Fatal(err)
	}
	fdWrite(t, fx, rrDayStart(3), rrDayStart(3))
	if live, physical := fdCHRows(t, ch, fx.siteID); physical <= len(live) {
		t.Fatal("fixture: no superseded version on disk; the FINAL case proves nothing")
	}
	second := compare("rewritten")
	before := first["stats, eight closed days and today"].(*database.FunnelStats)
	after := second["stats, eight closed days and today"].(*database.FunnelStats)
	if after.Steps[2].Visitors != before.Steps[2].Visitors-1 {
		t.Fatalf("the rewritten day is not what the readers see: step 3 %d before, %d after (want one fewer)", before.Steps[2].Visitors, after.Steps[2].Visitors)
	}
}

// TestResetFunnelDailyCHRemovesTheSite: the reset's ClickHouse half leaves no row of the site on
// disk, and reports the live rows it removed.
//
// MUTATION CHECK: make DeleteFunnelDailySite a no-op → rows remain.
func TestResetFunnelDailyCHRemovesTheSite(t *testing.T) {
	fx := fdBuild(t)
	cc, w, ch := chClient(t), fdWriter(t), chRawConn(t)
	fdWire(t, cc, w)
	fdWrite(t, fx, rrDayStart(3), rrDayStart(2))
	live, physical := fdCHRows(t, ch, fx.siteID)
	if len(live) == 0 || physical == 0 {
		t.Fatal("fixture: nothing written")
	}
	n, err := fx.c.ResetFunnelDailyCH(context.Background(), fx.siteID)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(live)) {
		t.Fatalf("reset reported %d live rows, want %d", n, len(live))
	}
	if _, physical := fdCHRows(t, ch, fx.siteID); physical != 0 {
		t.Fatalf("%d physical rows of the site remain after the reset", physical)
	}
}

// TestSweepFunnelDailyCHOrphansRemovesOnlyDeletedFunnels: real Postgres and ClickHouse, as the
// restricted writer. A deleted funnel's rows (live and tombstones), a funnel whose rows are all
// tombstones, and a hard-deleted site's funnel are physically gone after one sweep; a live funnel
// and a soft-deleted site's funnel keep theirs. With ClickHouse unreachable the pass fails, is
// counted once and deletes nothing; a second pass finds no orphan.
//
// MUTATION CHECKS: list only live rows (FINAL, deleted = 0) → the all-tombstones funnel is never
// found; read `funnels` excluding soft-deleted sites' funnels → the soft-deleted site's rows go;
// return nil on a failed listing → "returned no error".
func TestSweepFunnelDailyCHOrphansRemovesOnlyDeletedFunnels(t *testing.T) {
	c := dbtesting.OpenDB(t)
	w, ch := fdWriter(t), chRawConn(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	live, soft, hard := dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org)
	mk := func(site string) string {
		f, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site, "sweep-"+uuid.NewString()[:8], "", []database.FunnelStep{{Value: "/", Type: "exact"}})
		if err != nil {
			t.Fatal(err)
		}
		return f.ID
	}
	kept, deleted, allTombstones := mk(live.ID), mk(live.ID), mk(live.ID)
	softKept, hardGone := mk(soft.ID), mk(hard.ID)
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	put := func(site, funnel string, del bool) {
		if err := w.FunnelDailyInsertRows(ctx, site, day, []chwriter.FunnelDailyInsert{{
			FunnelDailyCHStep: database.FunnelDailyCHStep{FunnelID: funnel, StepNo: 1, Reached: 3},
			Version:           1,
		}}); err != nil {
			t.Fatal(err)
		}
		if del {
			if err := w.FunnelDailyInsertRows(ctx, site, day, []chwriter.FunnelDailyInsert{{
				FunnelDailyCHStep: database.FunnelDailyCHStep{FunnelID: funnel, StepNo: 1}, Version: 2, Deleted: true,
			}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(live.ID, kept, false)
	put(live.ID, deleted, false)
	put(live.ID, allTombstones, true)
	put(soft.ID, softKept, false)
	put(hard.ID, hardGone, false)
	for _, s := range []string{live.ID, soft.ID, hard.ID} {
		s := s
		t.Cleanup(func() { _, _ = w.DeleteFunnelDailySite(context.Background(), s) })
	}
	if err := c.DeleteFunnel(ctx, deleted, live.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteFunnel(ctx, allTombstones, live.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, soft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`DELETE FROM sites WHERE id = $1`, hard.ID); err != nil {
		t.Fatal(err)
	}

	physical := func(funnel string) int {
		var n uint64
		if err := ch.QueryRow(`SELECT count() FROM pulse.funnel_daily WHERE funnel_id = {f:UUID}`, chdriver.Named("f", funnel)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return int(n)
	}

	// ClickHouse unreachable: the pass fails, is counted once, deletes nothing.
	dead, err := chwriter.Open(chwriter.Config{Addr: []string{"127.0.0.1:1"}, Database: "pulse", Username: "x", DialTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	database.SetFunnelDailyCHWriter(dead)
	t.Cleanup(func() { database.SetFunnelDailyCHWriter(nil) })
	failures := testutil.ToFloat64(metrics.FunnelDailyCHWriteFailures)
	if _, err := c.SweepFunnelDailyCHOrphans(ctx); err == nil {
		t.Fatal("a sweep against an unreachable ClickHouse returned no error")
	}
	if d := testutil.ToFloat64(metrics.FunnelDailyCHWriteFailures) - failures; d != 1 {
		t.Fatalf("a failed pass counted %v failures, want 1", d)
	}
	if physical(deleted) == 0 {
		t.Fatal("a failed pass deleted rows")
	}

	database.SetFunnelDailyCHWriter(w)
	res, err := c.SweepFunnelDailyCHOrphans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted < 3 {
		t.Fatalf("sweep %+v, want at least the 3 orphans deleted", res)
	}
	for name, f := range map[string]string{"deleted funnel": deleted, "all-tombstones funnel": allTombstones, "hard-deleted site's funnel": hardGone} {
		if n := physical(f); n != 0 {
			t.Fatalf("%s: %d physical rows remain", name, n)
		}
	}
	for name, f := range map[string]string{"live funnel": kept, "soft-deleted site's funnel": softKept} {
		if n := physical(f); n == 0 {
			t.Fatalf("%s: rows were deleted", name)
		}
	}
	again, err := c.SweepFunnelDailyCHOrphans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{deleted, allTombstones, hardGone} {
		if physical(f) != 0 {
			t.Fatalf("second pass %+v: an orphan came back", again)
		}
	}
}

// TestSweepFunnelDailyCHOrphansKeepsGoingAndReportsAFailedDeletion: one failing deletion does not
// stop the others, and the pass still fails, counted once. Postgres only (a fake writer).
//
// MUTATION CHECK: skip a failed deletion silently → the pass returns nil.
func TestSweepFunnelDailyCHOrphansKeepsGoingAndReportsAFailedDeletion(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	f, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), site.ID, "known", "", []database.FunnelStep{{Value: "/", Type: "exact"}})
	if err != nil {
		t.Fatal(err)
	}
	gone1, gone2 := uuid.NewString(), uuid.NewString()
	fw := &fakeFunnelDailyWriter{
		refs:    []database.FunnelDailyCHRef{{SiteID: site.ID, FunnelID: f.ID}, {SiteID: site.ID, FunnelID: gone1}, {SiteID: site.ID, FunnelID: gone2}},
		failFor: gone1,
	}
	database.SetFunnelDailyCHWriter(fw)
	t.Cleanup(func() { database.SetFunnelDailyCHWriter(nil) })
	failures := testutil.ToFloat64(metrics.FunnelDailyCHWriteFailures)
	res, err := c.SweepFunnelDailyCHOrphans(context.Background())
	if err == nil {
		t.Fatal("a pass with a failed deletion returned no error")
	}
	if res.Orphans != 2 || res.Deleted != 1 || !reflect.DeepEqual(fw.deleted, []string{gone2}) {
		t.Fatalf("sweep %+v deleted %v, want the 2 orphans found and %s deleted", res, fw.deleted, gone2)
	}
	if d := testutil.ToFloat64(metrics.FunnelDailyCHWriteFailures) - failures; d != 1 {
		t.Fatalf("counted %v failures, want 1", d)
	}
}

type fakeFunnelDailyWriter struct {
	refs    []database.FunnelDailyCHRef
	failFor string
	deleted []string
}

func (f *fakeFunnelDailyWriter) WriteFunnelDailyDay(context.Context, string, time.Time, time.Time, []database.FunnelDailyCHFunnelDay) (database.FunnelDailyCHWrite, error) {
	return database.FunnelDailyCHWrite{}, nil
}
func (f *fakeFunnelDailyWriter) DeleteFunnelDailySite(context.Context, string) (int64, error) {
	return 0, nil
}
func (f *fakeFunnelDailyWriter) DeleteFunnelDailyFunnel(_ context.Context, _, funnelID string) error {
	if funnelID == f.failFor {
		return errors.New("injected")
	}
	f.deleted = append(f.deleted, funnelID)
	return nil
}
func (f *fakeFunnelDailyWriter) FunnelDailyFunnels(context.Context) ([]database.FunnelDailyCHRef, error) {
	return f.refs, nil
}
