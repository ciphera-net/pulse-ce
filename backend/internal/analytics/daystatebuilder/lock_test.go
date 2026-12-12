package daystatebuilder_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

func TestTryBuilderLockMutualExclusion(t *testing.T) {
	db := pgTestDB(t)
	ctx := context.Background()

	release1, _, got1, err := daystatebuilder.TryBuilderLock(ctx, db)
	if err != nil {
		t.Fatalf("first TryBuilderLock: %v", err)
	}
	if !got1 {
		t.Fatal("first TryBuilderLock did not acquire — is another process on this same database holding it?")
	}

	release2, _, got2, err := daystatebuilder.TryBuilderLock(ctx, db)
	if err != nil {
		t.Fatalf("second TryBuilderLock: %v", err)
	}
	if got2 {
		t.Fatal("second TryBuilderLock acquired while the first still holds it — mutual exclusion is broken")
	}
	release2() // no-op, but must not panic or error on an unheld lock

	release1()

	release3, _, got3, err := daystatebuilder.TryBuilderLock(ctx, db)
	if err != nil {
		t.Fatalf("third TryBuilderLock (after release): %v", err)
	}
	if !got3 {
		t.Fatal("TryBuilderLock did not re-acquire after the holder released it")
	}
	release3()
}

// TestTryBuilderLockReleasesWhenHolderBackendDies proves the crash-recovery argument
// lock.go's own doc comment makes: a holder that disappears WITHOUT calling release
// (the crash case — the process exits, the OS closes its sockets) still frees the lock,
// because Postgres itself releases every advisory lock a backend held the instant that
// backend's connection dies, with no lease to outrun. A plain Go-level db.Close() cannot
// simulate this reliably: database/sql never force-closes a connection it has checked
// out to a caller (only idle ones), so closing the pool out from under a leaked *sql.Conn
// leaves the physical backend connection — and the lock — alive. Instead, this finds the
// REAL backend pid holding the lock and terminates it server-side with
// pg_terminate_backend, which is what the server actually sees on a crash.
func TestTryBuilderLockReleasesWhenHolderBackendDies(t *testing.T) {
	db := pgTestDB(t)
	ctx := context.Background()

	_, _, got, err := daystatebuilder.TryBuilderLock(ctx, db)
	if err != nil {
		t.Fatalf("TryBuilderLock: %v", err)
	}
	if !got {
		t.Fatal("did not acquire")
	}
	// Deliberately never calling release() — this test's whole point is "no clean
	// release happened".

	admin := pgTestDB(t)
	var pid int
	if err := admin.QueryRowContext(ctx,
		`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted LIMIT 1`,
	).Scan(&pid); err != nil {
		t.Fatalf("find the lock-holding backend: %v (is another advisory lock held concurrently on this database?)", err)
	}
	if _, err := admin.ExecContext(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatalf("pg_terminate_backend(%d): %v", pid, err)
	}

	// pg_terminate_backend is asynchronous (it sends SIGTERM-equivalent and the backend
	// exits on its own); poll briefly rather than assume it has already happened the
	// instant the call returns.
	db3 := pgTestDB(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		release, _, got3, err := daystatebuilder.TryBuilderLock(ctx, db3)
		if err != nil {
			t.Fatalf("TryBuilderLock after terminating the holder: %v", err)
		}
		if got3 {
			release()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("lock was not released after its holder's backend was terminated — a crashed builder would wedge every replica forever")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
