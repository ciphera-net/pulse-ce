package aggregator

// The legacy aggregator's memory ceiling (PR-3, L6; see legacyWorkMem's doc comment in
// aggregator.go). work_mem alone is not a bound: hash_mem_multiplier and parallel workers
// multiply it — the same loophole rollupHashMemMultiplier (rollups.go) closes for the dashboard-
// rollups writer. These tests pin that both legacy writer paths apply all three bounds, LOCAL to
// their own transaction, and that nothing leaks to the connection afterwards — mirroring
// rollup_memory_bounds_internal_test.go's TestWriterMemoryBoundsApplyInsideTheTransactionOnly /
// TestFunnelsWriterAppliesTheMemoryBounds for the rollup writer's own two write paths.

import (
	"context"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ensureLegacyAggregatorPartitions and insertLegacyAggregatorPageview are this file's OWN
// fixture helpers, not a reuse of recompute_test.go's ensurePartitions/seedPageview: those live
// in package aggregator_test (the external test package for this same directory), which this
// file's package aggregator cannot see — the two are genuinely different Go packages despite
// sharing a directory. ensureFunnelRollupPartitions (funnels_rollup_internal_test.go) is this
// package's existing precedent for the same split.
func ensureLegacyAggregatorPartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

func insertLegacyAggregatorPageview(t *testing.T, c *database.Client, siteID string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
		id, siteID, uuid.New().String(), ts,
	); err != nil {
		t.Fatalf("insert pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

func TestLegacyWriterMemoryBoundsApplyInsideTheTransactionOnly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	settings := func(label string, row interface{ Scan(...any) error }) [3]string {
		var s [3]string
		if err := row.Scan(&s[0], &s[1], &s[2]); err != nil {
			t.Fatalf("%s: read settings: %v", label, err)
		}
		return s
	}
	const q = `SELECT current_setting('work_mem'), current_setting('hash_mem_multiplier'),
	                  current_setting('max_parallel_workers_per_gather')`

	before := settings("before", conn.QueryRowContext(ctx, q))

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := setLegacyWriterMemoryBounds(ctx, tx); err != nil {
		t.Fatalf("setLegacyWriterMemoryBounds: %v", err)
	}
	inside := settings("inside", tx.QueryRowContext(ctx, q))
	want := [3]string{legacyWorkMem, legacyHashMemMultiplier, legacyMaxParallelWorkers}
	if inside != want {
		t.Fatalf("inside the legacy writer's transaction: work_mem/hash_mem_multiplier/max_parallel_workers_per_gather = %v, want %v", inside, want)
	}

	// A second session must never see the writer's bounds.
	other := settings("other session", c.DB().QueryRowContext(ctx, q))
	if other == want {
		t.Fatalf("another session sees the legacy writer's bounds %v: they are not LOCAL", other)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	after := settings("after", conn.QueryRowContext(ctx, q))
	if after != before {
		t.Fatalf("bounds leaked past the transaction on the same connection: before %v, after %v", before, after)
	}
}

// TestAggregateSiteMemoryBoundsDoNotLeak checks the settings a CONCURRENT second connection would
// NOT see aggregateSite's bounds leak into (the pool-wide guarantee) by confirming the pool's
// baseline is restored immediately after aggregateSite returns — the same shape
// TestWriterMemoryBoundsApplyInsideTheTransactionOnly pins for the rollup writer's rollupWorkMem.
// That the page_daily read applies them at all is TestPageDailyBeginsItsOwnMemoryBounds. (This
// was the daily_stats write's bounds test until that write was retired, D2/PULSE-236.)
func TestAggregateSiteMemoryBoundsDoNotLeak(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureLegacyAggregatorPartitions(t, c)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, site.ID)
	})

	day := time.Now().UTC().Truncate(24 * time.Hour)
	insertLegacyAggregatorPageview(t, c, site.ID, day.Add(9*time.Hour))

	agg := NewAggregator(c, time.Hour)
	ctx := context.Background()
	if err := agg.aggregateSite(ctx, site.ID, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregateSite: %v", err)
	}

	// The pool's OWN baseline (never touched by SET LOCAL on a different, already-returned
	// connection) must read the server defaults, not the writer's bounds — proving the bounds
	// did not leak past aggregateSite's own transaction onto a connection now sitting idle in
	// the pool for a later caller to inherit by accident.
	var workMem string
	if err := c.DB().QueryRowContext(ctx, `SELECT current_setting('work_mem')`).Scan(&workMem); err != nil {
		t.Fatalf("read pool work_mem: %v", err)
	}
	if workMem == legacyWorkMem {
		t.Errorf("pool-wide work_mem reads the writer's bound (%s) after aggregateSite returned — it leaked past the transaction", legacyWorkMem)
	}
}

// TestAggregateSiteRecordsLegacyAggregatorStateOnlyOnFullSuccess pins the ordering PR-3's
// due-ness depends on: legacy_aggregator_state.computed_at is set after aggregateSite succeeds,
// and markLegacyAggregatorWritten is the upsert that does it — matching rollup_state's own
// "computed_at set together on every successful write" convention
// (migrations/207_dashboard_rollups.sql).
func TestAggregateSiteRecordsLegacyAggregatorStateOnlyOnFullSuccess(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureLegacyAggregatorPartitions(t, c)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, site.ID)
	})

	day := time.Now().UTC().Truncate(24 * time.Hour)
	dateStr := day.Format("2006-01-02")
	insertLegacyAggregatorPageview(t, c, site.ID, day.Add(9*time.Hour))

	// before/after are read from the DATABASE's own clock, not the Go process's — this test
	// runs against a Postgres in a separate container (possibly a different VM/host), and
	// comparing a container-side NOW() against a host-side time.Now() is exactly the kind of
	// cross-clock comparison that fails on ordinary clock drift between the two, independent
	// of anything aggregateSite does. Bracketing with two of the SAME clock's reads removes
	// that class of flake entirely.
	queryNow := func() time.Time {
		t.Helper()
		var now time.Time
		if err := c.DB().QueryRow(`SELECT NOW()`).Scan(&now); err != nil {
			t.Fatalf("read db now(): %v", err)
		}
		return now
	}

	before := queryNow()
	agg := NewAggregator(c, time.Hour)
	if err := agg.aggregateSite(context.Background(), site.ID, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregateSite: %v", err)
	}
	after := queryNow()

	var computedAt time.Time
	if err := c.DB().QueryRow(
		`SELECT computed_at FROM legacy_aggregator_state WHERE site_id = $1 AND date = $2`,
		site.ID, dateStr,
	).Scan(&computedAt); err != nil {
		t.Fatalf("read legacy_aggregator_state: %v", err)
	}
	if computedAt.Before(before) || computedAt.After(after) {
		t.Errorf("computed_at = %v, want between %v and %v (all three read from the database's own clock)", computedAt, before, after)
	}
}

// TestPageDailyBeginsItsOwnMemoryBounds is a SOURCE-LEVEL check, not a runtime one — and
// deliberately so. Since page_daily moved to ClickHouse the write runs no Postgres statement; the
// one Postgres statement left is the day's read of raw events (database.ComputePageDailyDay's
// Postgres leaf, for CH_READ_PAGE_DAILY off), which runs the caller's pgPrepare inside its own
// read-only transaction before the SELECT. Nothing outside that call can observe the SET LOCAL
// settings while the transaction is open, and comparing the pool's baseline before/after (as
// TestAggregateSiteMemoryBoundsDoNotLeak does) only proves nothing LEAKED — it would stay green
// even if the bounds were never applied in the first place.
//
// Proven by mutation: passing nil instead of setLegacyWriterMemoryBounds leaves every TestPageDaily*
// test green (they assert VALUES, not settings) — this is the test that catches it.
func TestPageDailyBeginsItsOwnMemoryBounds(t *testing.T) {
	src, err := os.ReadFile("pagedaily.go")
	if err != nil {
		t.Fatalf("read pagedaily.go: %v", err)
	}
	pattern := regexp.MustCompile(`(?s)a\.db\.ComputePageDailyDay\([^;]*?setLegacyWriterMemoryBounds\)`)
	if !pattern.MatchString(string(src)) {
		t.Fatalf("pagedaily.go does not pass setLegacyWriterMemoryBounds to ComputePageDailyDay — the day's Postgres read would run under the POOL'S default work_mem/hash_mem_multiplier/max_parallel_workers_per_gather instead of the PR-3 bounds")
	}
}
