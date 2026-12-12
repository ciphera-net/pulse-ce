package daystatebuilder_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// TestLoopReacquiresLockAfterConnectionDies is the regression test for the review finding
// that Loop.Run acquired the builder advisory lock ONCE, on a single long-lived *sql.Conn,
// and never issued another query on that connection for the rest of the process's life —
// so a silently severed connection (a postgres-main primary switchover, a pgbouncer
// idle-disconnect, a network blip) released the lock server-side immediately, but the loop
// had no occasion to notice and kept believing it was still exclusive.
//
// This kills the REAL backend holding the lock (pg_terminate_backend, the same technique
// lock_test.go's own TestTryBuilderLockReleasesWhenHolderBackendDies uses, for the same
// reason: a plain db.Close() cannot simulate a crash reliably) WHILE the loop is running,
// and asserts the loop notices within roughly one TickInterval and REACQUIRES the lock on
// a fresh connection (a new backend pid) — proving both halves of the fix: the dead
// connection is detected (not silently trusted forever) and the loop self-heals (not
// permanently wedged).
//
// Mutation check: reverting Loop.Run/runWithLock to hold the lock for the process lifetime
// with no checkAlive call (the pre-fix shape) makes this test time out waiting for a new
// backend pid to appear, because nothing on the old connection ever notices it died.
func TestLoopReacquiresLockAfterConnectionDies(t *testing.T) {
	pg := pgTestDB(t)
	ch := chTestDB(t) // empty `sites` table — sweepOnce/BuildPlan will find no stale work,
	// which keeps this test focused purely on the lock's own liveness behaviour.

	ctx, cancel := context.WithCancel(context.Background())

	loop := &daystatebuilder.Loop{
		Cfg: &daystatebuilder.Config{
			TickInterval:      100 * time.Millisecond,
			RetentionInterval: time.Hour, // never fires during this short test
			RecentClosedDays:  5,
			BackfillDays:      90,
		},
		CH:      ch,
		PG:      pg,
		Builder: daystate.NewBuilder(ch),
		Ready:   daystatebuilder.NewReadinessState(),
	}

	runErr := make(chan error, 1)
	go func() { runErr <- loop.Run(ctx) }()
	// Registered BEFORE any t.Fatalf-capable call below, and AFTER pgTestDB/chTestDB's own
	// t.Cleanup registrations (pg/ch's Close, run in LIFO order) — so this always cancels ctx
	// and waits for loop.Run's goroutine to actually exit BEFORE pg/ch close, on every exit
	// path including a t.Fatalf inside waitForAdvisoryLockHolder (which jumps straight to
	// runtime.Goexit and would otherwise skip any wait written inline after it, leaving the
	// loop's own in-flight ClickHouse/Postgres call to race the cleanup closing its connection
	// out from under it — a real flake this fix closes, not a condition of the code under test).
	t.Cleanup(func() {
		cancel()
		select {
		case <-runErr:
		case <-time.After(5 * time.Second):
			t.Error("loop.Run did not return after ctx cancellation")
		}
	})

	// Wait for the loop to actually acquire the lock and record the FIRST holder's backend
	// pid — polled, since acquisition happens asynchronously in the goroutine above.
	admin := pgTestDB(t)
	firstPID := waitForAdvisoryLockHolder(t, admin, ctx, 0)

	if _, err := admin.ExecContext(ctx, `SELECT pg_terminate_backend($1)`, firstPID); err != nil {
		t.Fatalf("pg_terminate_backend(%d): %v", firstPID, err)
	}

	// The loop's own liveness check runs at most TickInterval stale; give it a generous
	// multiple before concluding it never reacquired.
	secondPID := waitForAdvisoryLockHolder(t, admin, ctx, firstPID)
	if secondPID == firstPID {
		t.Fatalf("expected a NEW backend to hold the builder lock after the first was terminated, still saw pid %d", firstPID)
	}
}

// waitForAdvisoryLockHolder polls pg_locks for the builder lock's current holder pid,
// returning as soon as it sees one different from exclude (pass 0 to accept any holder at
// all). Fails the test if none appears within the deadline — 15s, not the usual few hundred
// ms this normally takes (reacquisition is near-instant in an unloaded run), because this
// package's other comments already document this repo's dev hosts as sometimes contended
// enough to stall a goroutine for seconds at a time.
func waitForAdvisoryLockHolder(t *testing.T, admin *sql.DB, ctx context.Context, exclude int) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var pid int
		err := admin.QueryRowContext(ctx,
			`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted AND pid <> $1 ORDER BY pid LIMIT 1`,
			exclude,
		).Scan(&pid)
		if err == nil {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no advisory lock holder (excluding pid %d) appeared within the deadline: %v", exclude, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
