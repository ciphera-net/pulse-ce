package aggregator_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-182 fix-round decision 1 — two concurrent writers for the same (kind, site, day) must not
// run at once.
// ══════════════════════════════════════════════════════════════════════════
//
// Two reviews independently reproduced this against the inline design: a prune built from a
// private per-transaction snapshot deleted a row a CONCURRENT writer's own, fresher snapshot just
// committed, and a plain ON CONFLICT...DO UPDATE lets a slower, staler writer silently overwrite a
// fresher one's numbers downward. The fix is a Postgres transaction-scoped advisory lock, taken
// inside WriteKindRollupForDay before any work, keyed on (kind, site, date) — see rollups.go's own
// comment on it.
//
// TestRollupWritersForTheSameKindSiteDaySerialize proves the mechanism directly: a second
// WriteKindRollupForDay call for the IDENTICAL (kind, site, day) cannot even START its own work
// while a first one holds the lock — it blocks on pg_advisory_xact_lock until the first releases
// it. If two writers can never run concurrently for the same site-day, neither the lost-row nor
// the lost-update class of bug can occur, by construction. (It ran on the dashboard kind, with a
// second test asserting dashboard_daily's end state after five concurrent writers, until that kind
// was retired with dashboard_daily, PUL-17 Phase 2; the lock is the funnels kind's too.)
//
// MUTATION CHECK: take the advisory lock out of WriteKindRollupForDay → the write returns while the
// holder still holds the key, and this fails.
func TestRollupWritersForTheSameKindSiteDaySerialize(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	dateStr := day.Format("2006-01-02")
	start, end := day, day.AddDate(0, 0, 1)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	// Hold the IDENTICAL advisory lock key WriteKindRollupForDay would take, from a SEPARATE
	// connection — simulating "another writer is already mid-write for this exact site-day".
	holder, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer holder.Close()
	holderTx, err := holder.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Before holder.Close (defers run last-in first-out): Close waits for an open transaction, so a
	// failure below that leaves the holder's transaction open would hang the test instead of
	// failing it. A rollback after the commit below is a no-op.
	defer func() { _ = holderTx.Rollback() }()
	lockKey := "pulse:rollup:funnels:" + site.ID + ":" + dateStr
	if _, err := holderTx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		t.Fatalf("holder lock: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := aggregator.WriteKindRollupForDay(ctx, c, aggregator.RollupKindFunnels, site.ID, start, end, aggregator.DayKindToday)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("WriteKindRollupForDay returned (err=%v) while a concurrent writer for the SAME site-day was still holding the lock — the two writers were NOT serialized", err)
	case <-time.After(300 * time.Millisecond):
		// Expected: still blocked on the advisory lock behind the holder transaction.
	}

	if err := holderTx.Commit(); err != nil {
		t.Fatalf("holder commit: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WriteKindRollupForDay (after the lock was released): %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("WriteKindRollupForDay did not complete within 10s of the lock being released")
	}

	var computed bool
	if err := c.DB().QueryRow(`SELECT computed_at IS NOT NULL FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		site.ID, dateStr).Scan(&computed); err != nil || !computed {
		t.Errorf("the serialized write left no computed rollup_state row (computed=%v, err=%v)", computed, err)
	}
}
