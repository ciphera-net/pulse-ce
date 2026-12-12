package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
)

// builderLockKey is the cluster-wide Postgres advisory-lock key for "one active
// pulse-daystate builder" (design doc §4.1: "one build at a time to start"). A fixed,
// deliberately-chosen value distinct from every other advisory lock already live in
// this codebase: internal/cerberus.SweepLockKeys (8215031, the population sweep) and
// internal/database's orgProvisioningLockNamespace (4207) / pageRulesReprocessLockNamespace
// (4208). Advisory locks share one 64-bit keyspace per Postgres database regardless of
// which subsystem took them, so a new one picks a value nothing else uses rather than
// deriving one, the same explicit-constant discipline those three already follow.
const builderLockKey = 9660260

// TryBuilderLock takes the cluster-wide advisory lock that serialises the builder's main
// loop across replicas — the Deployment is meant to run one replica (design doc §4.1),
// but the lock is what actually enforces "one active builder" through a rolling update,
// a crash-loop, or an operator running a second copy by hand.
//
// Mirrors internal/database/sweeplock.go's TrySweepLock exactly, including why: a
// Postgres advisory lock, not a Redis lease (internal/distributed.Lock) — held until
// released or until the backend disconnects, so a crashed holder frees it immediately
// and a slow build never gets pre-empted by a lease timer that guessed wrong about how
// long one chunk takes. Returns (release, checkAlive, false, nil) when another replica
// holds it — the ordinary case, not an error: skip this tick, the other replica is doing
// the work.
//
// ⚠️ SESSION-SCOPED: needs its own *sql.Conn, unlocked on that SAME conn, then released
// back to the pool — never acquired and released through the pool's ambient *sql.DB,
// which could run the two calls on different backends and leave the lock held forever.
//
// checkAlive is the liveness half of the review finding this function's doc comment used
// to leave open: unlike TrySweepLock (which re-acquires a FRESH lock every tick — a short
// hold that self-heals on its own next call), this lock is taken ONCE and held for the
// builder daemon's entire lifetime, with no other query on this connection to notice a
// silent disconnect (sweepOnce/RunRetention run on the pooled l.pg()/l.CH, never on this
// specific conn). A severed connection — a postgres-main primary switchover, a pgbouncer
// idle-disconnect, a network blip — releases the advisory lock server-side immediately,
// but without checkAlive this process has no occasion to learn that and keeps building
// while believing it still holds exclusivity, which is how two builders can end up running
// concurrently (see Loop.Run's own use of this). The caller is expected to call it on a
// bounded cadence (Loop does so every TickInterval) and treat an error as "the lock is
// gone" — never as a transient blip to retry on the SAME connection, since a connection
// that failed a bare `SELECT 1` is not coming back.
func TryBuilderLock(ctx context.Context, db *sql.DB) (release func(), checkAlive func(context.Context) error, acquired bool, err error) {
	noop := func(context.Context) error { return fmt.Errorf("daystatebuilder: builder lock: not held") }
	conn, err := db.Conn(ctx)
	if err != nil {
		return func() {}, noop, false, fmt.Errorf("daystatebuilder: builder lock: connection: %w", err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, builderLockKey).Scan(&got); err != nil {
		_ = conn.Close()
		return func() {}, noop, false, fmt.Errorf("daystatebuilder: builder lock: %w", err)
	}
	if !got {
		_ = conn.Close()
		return func() {}, noop, false, nil
	}
	release = func() {
		// context.WithoutCancel: shutdown may already have cancelled ctx; the unlock must
		// still run so the next replica (or this one, on restart) is not left waiting
		// behind a lock Postgres would otherwise only release when the connection drops.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, builderLockKey)
		_ = conn.Close()
	}
	checkAlive = func(ctx context.Context) error {
		var one int
		if err := conn.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
			return fmt.Errorf("daystatebuilder: builder lock: liveness check: %w", err)
		}
		return nil
	}
	return release, checkAlive, true, nil
}
