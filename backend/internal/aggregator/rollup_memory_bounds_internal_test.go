package aggregator

// The rollup writer's memory ceiling (production OOM, 01-10-2026 23:41 UTC; see
// rollupHashMemMultiplier in rollups.go). work_mem alone is not a bound: hash_mem_multiplier and
// parallel workers multiply it. These tests pin that every writer path applies all three bounds,
// LOCAL to its own transaction, and that nothing leaks to the connection afterwards.

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestWriterMemoryBoundsApplyInsideTheTransactionOnly(t *testing.T) {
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
	// Registered after conn.Close, so it runs first: a sql.Conn waits for its open Tx before it
	// closes, and a failing assertion below would otherwise hang the test instead of failing it.
	defer func() { _ = tx.Rollback() }()
	if err := setWriterMemoryBounds(ctx, tx); err != nil {
		t.Fatalf("setWriterMemoryBounds: %v", err)
	}
	inside := settings("inside", tx.QueryRowContext(ctx, q))
	want := [3]string{rollupWorkMem, rollupHashMemMultiplier, rollupMaxParallelWorkers}
	if inside != want {
		t.Fatalf("inside the writer's transaction: work_mem/hash_mem_multiplier/max_parallel_workers_per_gather = %v, want %v", inside, want)
	}

	// A second session must never see the writer's bounds.
	other := settings("other session", c.DB().QueryRowContext(ctx, q))
	if other == want {
		t.Fatalf("another session sees the writer's bounds %v: they are not LOCAL", other)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	after := settings("after", conn.QueryRowContext(ctx, q))
	if after != before {
		t.Fatalf("bounds leaked past the transaction on the same connection: before %v, after %v", before, after)
	}
}

// The ceiling is only as good as its weakest path: the funnels writer runs inside the same
// transaction as the dashboard writer in production, but also stands alone (tests, direct calls),
// so it re-applies the bounds itself. A path that set work_mem alone would compile and pass every
// equivalence test while leaving the multipliers in place.
func TestFunnelsWriterAppliesTheMemoryBounds(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()

	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	day := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if err := writeFunnelsDay(ctx, tx, site.ID, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("writeFunnelsDay: %v", err)
	}
	var hm, par string
	if err := tx.QueryRowContext(ctx,
		`SELECT current_setting('hash_mem_multiplier'), current_setting('max_parallel_workers_per_gather')`,
	).Scan(&hm, &par); err != nil {
		t.Fatalf("read settings: %v", err)
	}
	if hm != rollupHashMemMultiplier || par != rollupMaxParallelWorkers {
		t.Fatalf("after writeFunnelsDay: hash_mem_multiplier=%s max_parallel_workers_per_gather=%s, want %s/%s",
			hm, par, rollupHashMemMultiplier, rollupMaxParallelWorkers)
	}
}

// The writer's pool (database.WriterPoolMaxOpen) must hold at least as many connections as the
// writer's own concurrency cap, or a writer the semaphore admitted would queue for a connection.
func TestWriterPoolFitsTheWriterConcurrencyCap(t *testing.T) {
	if database.WriterPoolMaxOpen < rollupMaxConcurrentWriters {
		t.Fatalf("database.WriterPoolMaxOpen = %d < rollupMaxConcurrentWriters = %d", database.WriterPoolMaxOpen, rollupMaxConcurrentWriters)
	}
}
