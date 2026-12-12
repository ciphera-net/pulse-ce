package daystatebench

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
)

// TestPhase0Gate is the design's own Phase 0 gate (§4.9, §4.9a): "if the 30-day merge exceeds
// 1 s at 4 threads, choose a lever (§8.2) before Phase 3." It is SKIPPED BY DEFAULT -- set
// PULSE_DAYSTATE_BENCH=1 to run it. It is not a pass/fail correctness test: it builds a fixture
// and prints a measurement report; the gate verdict is a human judgment over the printed
// numbers, stated at the end of the report.
//
//	Run: PULSE_DAYSTATE_BENCH=1 DAYSTATE_BENCH_CH_ADDR=127.0.0.1:19966 \
//	     go test ./internal/analytics/daystatebench/ -run TestPhase0Gate -v -timeout 30m
func TestPhase0Gate(t *testing.T) {
	if os.Getenv("PULSE_DAYSTATE_BENCH") != "1" {
		t.Skip("set PULSE_DAYSTATE_BENCH=1 to run the Phase 0 merge-cost gate (skipped in CI)")
	}

	addr := envOr("DAYSTATE_BENCH_CH_ADDR", "127.0.0.1:19966")
	user := envOr("DAYSTATE_BENCH_CH_USER", "default")
	pass := os.Getenv("DAYSTATE_BENCH_CH_PASSWORD")
	stateDB := envOr("DAYSTATE_BENCH_STATE_DB", "ds_proto")
	days := envOrInt("DAYSTATE_BENCH_DAYS", 30)
	limitN := envOrInt("DAYSTATE_BENCH_LIMIT_N", 250)
	skipRaw := os.Getenv("DAYSTATE_BENCH_SKIP_RAW_BUILD") == "1"
	cleanupState := os.Getenv("DAYSTATE_BENCH_CLEANUP_STATE") == "1"

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	db := clickhouse.OpenDB(&clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{Database: "default", Username: user, Password: pass},
	})
	db.SetMaxOpenConns(4)
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping clickhouse at %s: %v", addr, err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire connection: %v", err)
	}
	defer conn.Close()

	if err := EnsureStateDatabase(ctx, conn, stateDB); err != nil {
		t.Fatalf("ensure state database: %v", err)
	}

	siteID := uuid.NewString()
	// Last fixture day is "yesterday" (UTC) so a 30-day window never reaches into "today" --
	// this fixture only ever models CLOSED, settled days (see schema.go's doc comment).
	lastDay := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	startDay := lastDay.AddDate(0, 0, -(days - 1))

	params := DefaultFixtureParams(siteID, startDay, days)

	t.Logf("=== Phase 0 gate: building %d-day state fixture, site=%s, visits/day=%d ===", days, siteID, params.VisitsPerDay)
	buildStart := time.Now()
	fixtureReport, err := BuildStateFixture(ctx, conn, stateDB, params)
	if err != nil {
		t.Fatalf("build state fixture: %v", err)
	}
	buildElapsed := time.Since(buildStart)
	t.Logf("fixture build: %d days in %s (%.1fs/day avg)", len(fixtureReport.Days), buildElapsed, buildElapsed.Seconds()/float64(days))

	reportFixtureDays(t, fixtureReport)
	reportOverlapCrossCheck(t, ctx, conn, stateDB, siteID, lastDay)

	t.Logf("=== OPTIMIZE TABLE ... FINAL (merging per-day-insert parts to their steady-state size before measuring storage -- a fresh fixture's one-part-per-day-per-table shape otherwise inflates low-cardinality tables with fixed per-part overhead, not a real per-day cost) ===")
	optimizeStart := time.Now()
	for _, table := range []string{"ds_meta", "ds_total", "ds_bucket", "ds_dim", "ds_path", "ds_campaign", "ds_goal"} {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("OPTIMIZE TABLE %s.%s FINAL", stateDB, table)); err != nil {
			t.Logf("optimize %s failed (non-fatal, storage numbers below are then pre-merge): %v", table, err)
		}
	}
	t.Logf("optimize took %s", time.Since(optimizeStart))

	reportStorage(t, ctx, conn, stateDB, days)

	windows := []struct {
		name string
		n    int
	}{
		{"7-day", 7},
		{"30-day", 30},
	}
	threadSettings := []int{2, 4}

	var results []cardResult

	for _, w := range windows {
		if w.n > days {
			t.Logf("skipping %s window: fixture only has %d days", w.name, days)
			continue
		}
		start := lastDay.AddDate(0, 0, -(w.n - 1))
		end := lastDay
		for _, q := range AllCardGroupQueries(stateDB, limitN) {
			for _, th := range threadSettings {
				p := map[string]any{"site_id": siteID, "start": start.Format("2006-01-02"), "end": end.Format("2006-01-02")}
				m, err := RunMeasurement(ctx, conn, q.SQL, p, th)
				if err != nil {
					t.Fatalf("measure %s/%s/%dthreads: %v", w.name, q.Name, th, err)
				}
				results = append(results, cardResult{w.name, q.Name, th, m, q.NaiveUpperBound})
				t.Logf("[%s] %-62s threads=%d wall=%8.1fms server=%8.1fms mem=%10d read_rows=%10d%s",
					w.name, q.Name, th, m.WallMS, m.ServerMS, m.MemoryUsage, m.ReadRows, naiveTag(q.NaiveUpperBound))
				if m.Exception != "" {
					t.Logf("    EXCEPTION: %s", m.Exception)
				}
			}
		}
	}

	// Planning-time proxy: same queries, a site_id/range matching nothing.
	t.Logf("=== planning-time proxy (empty-match site_id/range, see runner.go's PlanningProxyParams doc comment) ===")
	for _, q := range AllCardGroupQueries(stateDB, limitN) {
		for _, th := range threadSettings {
			p := PlanningProxyParams(lastDay.AddDate(0, 0, -29), lastDay)
			m, err := RunMeasurement(ctx, conn, q.SQL, p, th)
			if err != nil {
				t.Fatalf("planning proxy %s/%dthreads: %v", q.Name, th, err)
			}
			t.Logf("[planning-proxy] %-62s threads=%d wall=%8.1fms server=%8.1fms read_rows=%d",
				q.Name, th, m.WallMS, m.ServerMS, m.ReadRows)
		}
	}

	// Gate verdict: the 30-day merge across every card group, worst case at 4 threads.
	reportGateVerdict(t, results)

	// Raw single-day build-time cross-check (§4.9/§4.9a's "per-day build time from raw rows at
	// ~440k rows/day"), using the REAL production derivation.
	if !skipRaw {
		runRawDayCrossCheck(t, ctx, conn, siteID, lastDay, params.TZ)
	} else {
		t.Logf("DAYSTATE_BENCH_SKIP_RAW_BUILD=1: skipping the raw single-day build-time cross-check")
	}

	if cleanupState {
		t.Logf("DAYSTATE_BENCH_CLEANUP_STATE=1: dropping %s", stateDB)
		if err := DropStateDatabase(ctx, conn, stateDB); err != nil {
			t.Logf("drop state database: %v (non-fatal)", err)
		}
	} else {
		t.Logf("leaving %s in place for inspection (set DAYSTATE_BENCH_CLEANUP_STATE=1 to drop it)", stateDB)
	}
}

func naiveTag(naive bool) string {
	if naive {
		return "  [NAIVE upper bound -- real read path uses the two-phase candidate query]"
	}
	return ""
}

func reportFixtureDays(t *testing.T, r *FixtureReport) {
	t.Logf("=== fixture realized shape (first, middle, last day) ===")
	n := len(r.Days)
	if n == 0 {
		return
	}
	idxs := map[int]bool{0: true, n / 2: true, n - 1: true}
	for i, d := range r.Days {
		if idxs[i] {
			t.Logf("day %s: visits=%d pageviews=%d distinct_vkeys=%d (pv/visit=%.2f)",
				d.Day, d.Visits, d.Pageviews, d.DistinctVkeys, float64(d.Pageviews)/float64(d.Visits))
		}
	}
}

// reportOverlapCrossCheck measures the fixture's OWN sum/union vkey ratio over the last 2 and 3
// days, the same way §4.9a item 2 measured it on production, as a sanity check against the
// FixtureParams.PoolSize/RepeatPercent model's analytic estimate (fixture.go's doc comment).
func reportOverlapCrossCheck(t *testing.T, ctx context.Context, conn *sql.Conn, db, siteID string, lastDay time.Time) {
	for _, n := range []int{2, 3} {
		start := lastDay.AddDate(0, 0, -(n - 1))
		startArg, endArg := start.Format("2006-01-02"), lastDay.Format("2006-01-02")

		var sumPerDay uint64
		rowSum := conn.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT sum(cnt) FROM (
				SELECT day, uniqExactMerge(visitors) AS cnt FROM %s.ds_total
				WHERE site_id = {site_id:UUID} AND day BETWEEN {start:Date} AND {end:Date}
				GROUP BY day
			)`, db),
			clickhouse.Named("site_id", siteID), clickhouse.Named("start", startArg), clickhouse.Named("end", endArg))
		if err := rowSum.Scan(&sumPerDay); err != nil {
			t.Logf("overlap cross-check (%d days): sum query error: %v", n, err)
			continue
		}

		var union uint64
		rowUnion := conn.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT uniqExactMerge(visitors) FROM %s.ds_total
			WHERE site_id = {site_id:UUID} AND day BETWEEN {start:Date} AND {end:Date}`, db),
			clickhouse.Named("site_id", siteID), clickhouse.Named("start", startArg), clickhouse.Named("end", endArg))
		if err := rowUnion.Scan(&union); err != nil {
			t.Logf("overlap cross-check (%d days): union query error: %v", n, err)
			continue
		}

		ratio := float64(sumPerDay) / float64(union)
		t.Logf("overlap cross-check, %d days: sum_per_day=%d union=%d ratio=%.4f (measured production, §4.9a: 1.06 at 2d, 1.09 at 3d)", n, sumPerDay, union, ratio)
	}
}

func reportStorage(t *testing.T, ctx context.Context, conn *sql.Conn, db string, days int) {
	storage, err := StateStorageByTable(ctx, conn, db)
	if err != nil {
		t.Logf("storage measurement failed: %v", err)
		return
	}
	var total uint64
	t.Logf("=== storage per table, %d-day fixture (active parts, system.parts) ===", days)
	for _, table := range []string{"ds_meta", "ds_total", "ds_bucket", "ds_dim", "ds_path", "ds_campaign", "ds_goal", "ds_dirty"} {
		s := storage[table]
		total += s.Bytes
		t.Logf("  %-12s bytes=%12d rows=%10d parts=%3d  (%.2f MiB/day)", table, s.Bytes, s.Rows, s.Parts, float64(s.Bytes)/1048576.0/float64(days))
	}
	t.Logf("  TOTAL        bytes=%12d  (%.2f MiB/day, projected %.2f GiB/year)", total, float64(total)/1048576.0/float64(days), float64(total)/1048576.0/float64(days)*365/1024)
}

// cardResult is one (window, card-group query, thread count) measurement -- package-scoped (not
// a function-local anonymous type) so TestPhase0Gate and reportGateVerdict agree on the exact
// same type.
type cardResult struct {
	window, query string
	threads       int
	m             *QueryMeasurement
	naive         bool
}

func reportGateVerdict(t *testing.T, results []cardResult) {
	t.Logf("=== GATE: design §4.9 Phase 0, 'if the 30-day merge exceeds 1 s at 4 threads, choose a lever (§8.2) before Phase 3' ===")
	var worst30At4 float64
	var worstQuery string
	for _, r := range results {
		if r.window == "30-day" && r.threads == 4 {
			if r.m.ServerMS > worst30At4 {
				worst30At4 = r.m.ServerMS
				worstQuery = r.query
			}
		}
	}
	t.Logf("worst single card-group merge, 30 days, 4 threads: %.1fms (%s)", worst30At4, worstQuery)
	if worst30At4 > 1000 {
		t.Logf("GATE: MISSED (%.1fms > 1000ms) for %s -- see §8.2 levers in the response report", worst30At4, worstQuery)
	} else {
		t.Logf("GATE: single-query worst case PASSES at 1000ms/query. See the response's own total-across-card-groups figure for the full-dashboard-read interpretation.")
	}
}

func runRawDayCrossCheck(t *testing.T, ctx context.Context, conn *sql.Conn, siteID string, day time.Time, tz string) {
	t.Logf("=== raw single-day build-time cross-check (real production derivation, ~440k rows/day target) ===")
	cfg := DefaultRawDayConfig(siteID, day)
	buildStart := time.Now()
	if err := BuildRawDayFixture(ctx, conn, cfg); err != nil {
		t.Logf("build raw day fixture FAILED (non-fatal to the rest of the gate): %v", err)
		return
	}
	t.Logf("raw fixture insert took %s", time.Since(buildStart))

	var rowCount uint64
	row := conn.QueryRowContext(ctx, "SELECT count() FROM pulse.events")
	if err := row.Scan(&rowCount); err == nil {
		t.Logf("pulse.events row count: %d", rowCount)
	}

	for _, th := range []int{2, 4} {
		res, err := RunRawDayBuild(ctx, conn, siteID, day, tz, th)
		if err != nil {
			t.Logf("raw day build (threads=%d) error: %v", th, err)
			continue
		}
		t.Logf("raw day build, threads=%d: total=%.1fms stages=%v final_query=%.1fms final_rows=%d exception=%q",
			th, res.TotalMS, res.StageMS, res.FinalQueryMS, res.FinalRowCount, res.Exception)
	}

	if err := DropPulseDatabase(ctx, conn); err != nil {
		t.Logf("drop pulse database (cleanup): %v", err)
	} else {
		t.Logf("dropped transient 'pulse' database (leaves ClickHouse as found for the next lane)")
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envOrInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
