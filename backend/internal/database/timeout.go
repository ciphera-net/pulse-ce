// * Query timeout constants and helper.
// * Every database function wraps its context with one of these timeouts
// * to prevent slow queries from holding connections indefinitely.
// * A global statement_timeout on the PostgreSQL connection acts as a safety net.
package database

import (
	"context"
	"sync/atomic"
	"time"
)

const (
	// * Fast: simple CRUD, single-row lookups, counts
	FastQueryTimeout = 3 * time.Second

	// * Ingest: the synchronous database calls on the tracker's request path (the site
	// * lookup's cache-miss and the engagement UPDATE). 🔴 Longer than Fast ON PURPOSE
	// * (PULSE-193): postgres-main was measured to stop accepting connections for 1-3 s
	// * three times on 01-10-2026, and a 3 s deadline turned each of those pauses into a
	// * wave of 500s, i.e. lost events, because the tracker does not retry. A beacon's
	// * response time does not matter to the visitor; a lost event does. The ceiling
	// * still bounds how long a connection can be held.
	IngestQueryTimeout = 10 * time.Second

	// * Medium: aggregation queries (stats, top pages, referrers, etc.)
	MediumQueryTimeout = 8 * time.Second

	// * Slow: known expensive queries (entry/exit pages, filtered stats, funnels)
	SlowQueryTimeout = 12 * time.Second

	// * Background: a BACKGROUND SWEEP's bulk read, on no request path and with no user waiting.
	//
	// * It exists so that "this scan is slower than a dashboard query" does not have to be
	// * expressed by widening the timeout every dashboard query shares. The population sweep reads
	// * ninety days of arrival stream (40,242 rows on production, 10-08-2026) every six hours; at
	// * SlowQueryTimeout a corpus that merely grew would start failing as a timeout, which reads
	// * like an outage rather than like a sweep that needs a narrower window.
	BackgroundQueryTimeout = 60 * time.Second
)

// * relaxedDeadlineCtxKey is the context key WithRelaxedDeadline stores under.
type relaxedDeadlineCtxKey struct{}

// * WithRelaxedDeadline marks ctx so every withTimeout call it passes through uses
// * AT LEAST d, even for a query whose own constant (MediumQueryTimeout,
// * SlowQueryTimeout, …) is shorter. Built for the dashboard warmer (PULSE-201): its
// * replica build budgets 25s per query rather than the request path's 8-12s, because
// * nothing is waiting on it and the replica cancels a standby query that conflicts
// * with replay after max_standby_streaming_delay (30s) — 25s stays under that.
// *
// * An ordinary request never carries this flag, so withTimeout's behaviour on the
// * request path is byte-for-byte unchanged by its existence.
func WithRelaxedDeadline(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, relaxedDeadlineCtxKey{}, relaxedDeadlineSpec{d: d})
}

// * WithRelaxedDeadlineWhile is WithRelaxedDeadline with a condition that is re-checked by EVERY
// * withTimeout call, i.e. at the moment each query takes its deadline. Request middleware uses it
// * with the replica's health (ReadReplicaMiddleware): a query that would run on the replica gets
// * the relaxed floor; once the replica turns unhealthy, every later query of the same request
// * routes to the primary AND gets the primary's ordinary 3-12 s budget, never the relaxed one.
// * The check happens immediately before the query is issued, so the window between the check and
// * the routing decision is a handful of instructions, not the request's lifetime.
func WithRelaxedDeadlineWhile(ctx context.Context, d time.Duration, while func() bool) context.Context {
	return context.WithValue(ctx, relaxedDeadlineCtxKey{}, relaxedDeadlineSpec{d: d, while: while})
}

// * relaxedDeadlineSpec is what WithRelaxedDeadline(While) stores; while == nil means always.
type relaxedDeadlineSpec struct {
	d     time.Duration
	while func() bool
}

func relaxedDeadline(ctx context.Context) (time.Duration, bool) {
	spec, ok := ctx.Value(relaxedDeadlineCtxKey{}).(relaxedDeadlineSpec)
	if !ok {
		return 0, false
	}
	if spec.while != nil && !spec.while() {
		return 0, false
	}
	return spec.d, true
}

// * testDeadlineFloor is the process-wide floor SetDeadlineFloorForTests installs, in nanoseconds.
// * Zero, the value every binary has for its whole life, means no floor.
var testDeadlineFloor atomic.Int64

// * SetDeadlineFloorForTests puts a process-wide floor under every deadline withTimeout hands out,
// * exactly like WithRelaxedDeadline but for every context: the effective duration becomes
// * max(d, relaxed, floor), and a shorter parent deadline still wins. It returns the previous floor
// * so a caller can restore it. d <= 0 removes the floor.
// *
// * 🔴 TEST PROCESSES ONLY. No binary calls this, and none may: a floor raises EVERY query budget of
// * the process, so a binary that called it would silently stretch production's 3-12 s deadlines.
// * TestNoBinaryRaisesTheDeadlineFloor fails on any call outside a _test.go file and
// * internal/database/dbtesting, and on any non-test import of dbtesting.
// *
// * WHY (11-10-2026): integration tests run against a Postgres shared by several CI pipelines on
// * one node, which is CPU-starved at times. Fixture and handler calls then ran past their ordinary
// * per-call budgets and failed with "context deadline exceeded" in code the change under test never
// * touched, one new shape per day (invite links, data imports, funnels). dbtesting switches a 30 s
// * floor on for every process that runs DB-backed tests (TEST_DATABASE_URL set); a test that asserts
// * a production deadline turns it off for itself with dbtesting.WithoutDeadlineFloor.
func SetDeadlineFloorForTests(d time.Duration) (previous time.Duration) {
	if d < 0 {
		d = 0
	}
	return time.Duration(testDeadlineFloor.Swap(int64(d)))
}

// * DeadlineFloorForTests reports the floor SetDeadlineFloorForTests installed (zero: none).
func DeadlineFloorForTests() time.Duration {
	return time.Duration(testDeadlineFloor.Load())
}

// * withTimeout wraps a context with a deadline.
// * If the context already has a shorter deadline, it is returned unchanged.
// * If ctx carries WithRelaxedDeadline, the effective duration is max(d, relaxed) —
// * the "parent deadline shorter → return unchanged" rule below still applies on top
// * of that raised duration, so a caller's own tighter per-key budget (e.g. the
// * warmer's 40s-per-key context) still wins when it is the shorter of the two.
// * A test process's SetDeadlineFloorForTests floor raises d the same way; in a binary the
// * floor is zero and the comparison never changes d.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if relaxed, ok := relaxedDeadline(ctx); ok && relaxed > d {
		d = relaxed
	}
	if floor := time.Duration(testDeadlineFloor.Load()); floor > d {
		d = floor
	}
	if deadline, ok := ctx.Deadline(); ok {
		if time.Until(deadline) < d {
			return ctx, func() {}
		}
	}
	return context.WithTimeout(ctx, d)
}
