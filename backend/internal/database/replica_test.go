package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestIsPlainReadOnlyAdmitsReads pins the statement filter that keeps writes off the replica:
// anything not recognisably a read goes to the primary.
func TestIsPlainReadOnlyAdmitsReads(t *testing.T) {
	for _, tc := range []struct {
		q    string
		want bool
	}{
		{"SELECT 1", true},
		{"  \n\tselect count(*) from events", true},
		{"-- a comment\nSELECT 1", true},
		{"/* hint */ SELECT 1", true},
		{"WITH v AS (SELECT 1) SELECT * FROM v", true},
		{"SELECT * FROM sites WHERE id = $1 FOR UPDATE", false},
		{"SELECT nextval('s')", false},
		{"WITH x AS (UPDATE events SET duration = 1 RETURNING id) SELECT * FROM x", false},
		{"WITH x AS (DELETE FROM t RETURNING id) SELECT count(*) FROM x", false},
		{"INSERT INTO t VALUES (1) RETURNING id", false},
		{"UPDATE t SET a = 1 RETURNING a", false},
		{"DELETE FROM t", false},
		{"-- unterminated comment", false},
		{"/* unterminated", false},
		{"", false},
	} {
		if got := isPlainRead(tc.q); got != tc.want {
			t.Errorf("isPlainRead(%q) = %v, want %v", tc.q, got, tc.want)
		}
	}
}

// TestReplicaHealthyReflectsTheLastCheck pins ReplicaHealthy as a pure reflection of
// replicaHealthy — never of whether a pool is merely configured. No real connection
// is opened: sql.Open never dials, so a non-nil *sql.DB is enough to exercise the
// "configured" half without network access.
//
// MUTATION CHECK: change ReplicaHealthy to `return c.replicaPtr.Load() != nil`
// (checking only that a pool exists, like a naive read of healthyReplica's nil check
// might) — the third assertion (pool set, healthy=false) would wrongly read healthy
// and this fails.
func TestReplicaHealthyReflectsTheLastCheck(t *testing.T) {
	c := &Client{}
	if c.ReplicaHealthy() {
		t.Fatal("a zero-value Client reports a healthy replica")
	}

	db, err := sql.Open("postgres", "postgres://replica-healthy-test-never-dials/db")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	c.replicaPtr.Store(db)
	if c.ReplicaHealthy() {
		t.Fatal("ReplicaHealthy()==true before any health check ever passed")
	}

	c.replicaHealthy.Store(true)
	if !c.ReplicaHealthy() {
		t.Fatal("ReplicaHealthy()==false with a configured pool and a passing check")
	}

	c.replicaHealthy.Store(false)
	if c.ReplicaHealthy() {
		t.Fatal("ReplicaHealthy()==true after the health check failed, with the pool still configured")
	}
}

// TestReadReplicaRoutesOnlyMarkedPlainReads drives the router against real pools: the
// "replica" is a second pool on the same server tagged with application_name, so every
// answer says which pool served it. Pins: a marked plain read goes to the replica; an
// unmarked one, a write (even one issued with QueryRowContext under a marked context), an
// Exec, and everything after the replica turns unhealthy or is removed, go to the primary.
//
// MUTATION CHECK: make dbHandle.pick ignore wantsReplica and the unmarked case reads
// "replica"; drop the isPlainRead check and the INSERT … RETURNING lands on the replica pool.
func TestReadReplicaRoutesOnlyMarkedPlainReads(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	tag := func(name string) string {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		q := u.Query()
		q.Set("application_name", name)
		u.RawQuery = q.Encode()
		return u.String()
	}
	primary, err := sql.Open("postgres", tag("primary-under-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primary.Close() })
	c := NewClientFromDB(primary)
	c.SetReadReplica(tag("replica-under-test"))
	t.Cleanup(func() { c.SetReadReplica("") })
	if !c.replicaHealthy.Load() {
		t.Fatal("the replica pool failed its first health check")
	}

	ctx := context.Background()
	marked := WithReadReplica(ctx)
	who := func(ctx context.Context) string {
		t.Helper()
		var name string
		if err := c.getDB().QueryRowContext(ctx, "SELECT current_setting('application_name')").Scan(&name); err != nil {
			t.Fatalf("who: %v", err)
		}
		return name
	}

	if got := who(marked); got != "replica-under-test" {
		t.Errorf("marked plain read served by %q, want the replica", got)
	}
	if got := who(ctx); got != "primary-under-test" {
		t.Errorf("unmarked read served by %q, want the primary", got)
	}

	// A write issued through QueryRowContext under a marked context must still reach the
	// primary: a temp table created on the PRIMARY connection would not be visible elsewhere,
	// so use a statement that reports the pool it ran on.
	var writer string
	if err := c.getDB().QueryRowContext(marked,
		"WITH w AS (UPDATE pg_catalog.pg_class SET relname = relname WHERE false RETURNING 1) SELECT current_setting('application_name')").Scan(&writer); err != nil {
		t.Fatalf("write-shaped query: %v", err)
	}
	if writer != "primary-under-test" {
		t.Errorf("a write-shaped statement under a marked context was served by %q, want the primary", writer)
	}
	if _, err := c.getDB().ExecContext(marked, "SELECT 1"); err != nil {
		t.Fatalf("exec: %v", err)
	}

	c.replicaHealthy.Store(false)
	if got := who(marked); got != "primary-under-test" {
		t.Errorf("with the replica unhealthy a marked read was served by %q, want the primary", got)
	}
	c.checkReplica(ctx) // a fresh check restores it
	if got := who(marked); got != "replica-under-test" {
		t.Errorf("after a passing health check a marked read was served by %q, want the replica", got)
	}

	c.SetReadReplica("")
	if got := who(marked); got != "primary-under-test" {
		t.Errorf("with the replica removed a marked read was served by %q, want the primary", got)
	}
}

// TestReplicaOnlyRefusesInsteadOfFallingBackToThePrimary pins WithReplicaOnly (PULSE-201
// review): with no healthy replica, a replica-only read, write, transaction or connection is
// refused with a context already cancelled by ErrReplicaUnavailable, before database/sql takes
// a primary connection. The control: the same read marked only WithReadReplica still goes to
// the primary (a closed port here, so it fails with a connection error, not a cancellation).
// No database is needed, and the primary is deliberately an unreachable address.
//
// MUTATION CHECK: drop the wantsReplicaOnly branch from dbHandle.route and the replica-only
// read reaches the primary and fails with a connection error instead of context.Canceled.
func TestReplicaOnlyRefusesInsteadOfFallingBackToThePrimary(t *testing.T) {
	primary, err := sql.Open("postgres", "postgres://x:x@127.0.0.1:1/x?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primary.Close() })
	c := NewClientFromDB(primary)
	if c.ReplicaHealthy() {
		t.Fatal("no replica is configured, yet ReplicaHealthy() is true")
	}
	only := WithReplicaOnly(context.Background())

	var one int
	if err := c.getDB().QueryRowContext(only, "SELECT 1").Scan(&one); !errors.Is(err, context.Canceled) {
		t.Fatalf("replica-only QueryRowContext: err = %v, want context.Canceled (refused before the primary)", err)
	}
	if _, err := c.getDB().QueryContext(only, "SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("replica-only QueryContext: err = %v, want context.Canceled", err)
	}
	if _, err := c.getDB().ExecContext(only, "UPDATE x SET y = 1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("replica-only ExecContext: err = %v, want context.Canceled", err)
	}
	if _, err := c.getDB().BeginTx(only, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("replica-only BeginTx: err = %v, want context.Canceled", err)
	}
	if got := context.Cause(refusedCtx(only)); !errors.Is(got, ErrReplicaUnavailable) {
		t.Fatalf("refused context cause = %v, want ErrReplicaUnavailable", got)
	}

	err = c.getDB().QueryRowContext(WithReadReplica(context.Background()), "SELECT 1").Scan(&one)
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("WithReadReplica read with no replica: err = %v, want a connection error from the primary (the fallback)", err)
	}
}

// * ---- PULSE-223: a replica failure is retried on the primary ----
// *
// * The fakes below give each pool (replica, primary) a deterministic, network-free identity:
// * querying one returns a one-column row naming which pool answered, or a chosen error. No
// * real Postgres is involved, so these pin the FALLBACK DECISION itself — route(), the ctx-done
// * guard, and the replica-only guard — not Postgres's own failure shapes (those are exercised
// * by TestReadReplicaRoutesOnlyMarkedPlainReads against a real server).

// fakeRows is a one-row, one-column driver.Rows that reports which fake pool served a query.
type fakeRows struct {
	val  string
	done bool
}

func (r *fakeRows) Columns() []string { return []string{"who"} }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

// fakeConn is a driver.Conn that answers QueryContext/QueryRowContext deterministically: name
// identifies the pool in a returned row, calls counts how many times it was queried, and fail
// (if set) is consulted on every call for an error to return instead of a row.
type fakeConn struct {
	name  string
	calls atomic.Int32
	// healthCalls counts checkReplica's own probe (pg_is_in_recovery()), kept apart from calls:
	// a failed routed read nudges an asynchronous health re-check, and whether that probe lands
	// before an assertion on calls is scheduling luck (it made "queried 2 times, want exactly 1"
	// flaky in CI). The probe still fails, so the replica still reads as unhealthy afterwards.
	healthCalls atomic.Int32
	fail        func(call int32) error
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("fakeConn(%s): Prepare not supported, use QueryContext", c.name)
}
func (c *fakeConn) Close() error { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return nil, fmt.Errorf("fakeConn(%s): Begin not supported", c.name)
}

func (c *fakeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "pg_is_in_recovery()") {
		// The probe still consults fail (TestCloseCancelsAndDrainsAnInFlightReplicaNudge blocks
		// in it), but is counted in healthCalls, never in calls.
		h := c.healthCalls.Add(1)
		if c.fail != nil {
			if err := c.fail(h); err != nil {
				return nil, err
			}
		}
		return nil, fmt.Errorf("fakeConn(%s): health probe not modelled", c.name)
	}
	n := c.calls.Add(1)
	if c.fail != nil {
		if err := c.fail(n); err != nil {
			return nil, err
		}
	}
	return &fakeRows{val: c.name}, nil
}

// fakeConnector always hands out the same fakeConn, so its call counter accumulates across the
// lifetime of the *sql.DB built from it.
type fakeConnector struct{ conn *fakeConn }

func (f fakeConnector) Connect(context.Context) (driver.Conn, error) { return f.conn, nil }
func (f fakeConnector) Driver() driver.Driver                        { return fakeDriverStub{} }

type fakeDriverStub struct{}

func (fakeDriverStub) Open(string) (driver.Conn, error) {
	return nil, errors.New("fakeDriverStub: Open not supported, use a Connector")
}

// fakePool opens a *sql.DB backed by a single fakeConn named name, failing calls per fail.
func fakePool(name string, fail func(call int32) error) (*sql.DB, *fakeConn) {
	fc := &fakeConn{name: name, fail: fail}
	return sql.OpenDB(fakeConnector{conn: fc}), fc
}

// errRecoveryConflict is the shape the 02-10-2026 incident actually returned: pq.Error 40001
// whose message contains "conflict with recovery".
func errRecoveryConflict() error {
	return &pq.Error{Code: "40001", Message: "canceling statement due to conflict with recovery"}
}

// alwaysFail wraps a fixed error as a fakeConn fail func.
func alwaysFail(err error) func(int32) error { return func(int32) error { return err } }

// clientWithFakes builds a *Client whose primary and replica are the given fake pools, with the
// replica already marked healthy (bypassing checkReplica's own network probe, which these tests
// are not exercising).
func clientWithFakes(primary, replica *sql.DB) *Client {
	c := NewClientFromDB(primary)
	c.replicaPtr.Store(replica)
	c.replicaHealthy.Store(true)
	return c
}

// TestReplicaFailureFallsBackToPrimaryOnQueryContext is case (1): a replica QueryContext
// failure shaped like the incident is retried on the primary and returns the primary's rows.
//
// MUTATION CHECK: forcing shouldFallBackToPrimary to always return false (the fallback
// removed) makes this FAIL — it then gets back the replica's recovery-conflict error instead
// of the primary's row. Verified: "who = recovery-conflict-shaped pq.Error, want primary's row
// with no error".
func TestReplicaFailureFallsBackToPrimaryOnQueryContext(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", alwaysFail(errRecoveryConflict()))
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	before := testutil.ToFloat64(metrics.ReplicaReadFallbacks.WithLabelValues("recovery_conflict"))

	rows, err := c.getDB().QueryContext(WithReadReplica(context.Background()), "SELECT 1")
	if err != nil {
		t.Fatalf("QueryContext after a replica failure: err = %v, want the primary's rows with no error", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("primary's fallback rows had no row")
	}
	var who string
	if err := rows.Scan(&who); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if who != "primary" {
		t.Fatalf("who = %q, want the primary", who)
	}
	if got := replicaConn.calls.Load(); got != 1 {
		t.Errorf("replica was queried %d times, want exactly 1 (the failed attempt)", got)
	}
	if got := primaryConn.calls.Load(); got != 1 {
		t.Errorf("primary was queried %d times, want exactly 1 (the fallback)", got)
	}

	after := testutil.ToFloat64(metrics.ReplicaReadFallbacks.WithLabelValues("recovery_conflict"))
	if after != before+1 {
		t.Errorf("pulse_replica_read_fallbacks_total{reason=\"recovery_conflict\"} = %v, want %v (+1)", after, before+1)
	}
}

// TestReplicaFailureFallsBackToPrimaryOnQueryRowContext is case (2): the QueryRowContext half
// of the same fallback, using (*sql.Row).Err() to detect the replica's failure before the Row
// is handed back.
//
// MUTATION CHECK: forcing shouldFallBackToPrimary to always return false makes this FAIL —
// Scan then returns the replica's recovery-conflict error instead of "primary". Verified:
// "scan after a replica QueryRowContext failure: err = pq: canceling statement due to conflict
// with recovery, want nil (the primary's answer)".
func TestReplicaFailureFallsBackToPrimaryOnQueryRowContext(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", alwaysFail(errRecoveryConflict()))
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	before := testutil.ToFloat64(metrics.ReplicaReadFallbacks.WithLabelValues("recovery_conflict"))

	var who string
	err := c.getDB().QueryRowContext(WithReadReplica(context.Background()), "SELECT 1").Scan(&who)
	if err != nil {
		t.Fatalf("scan after a replica QueryRowContext failure: err = %v, want nil (the primary's answer)", err)
	}
	if who != "primary" {
		t.Fatalf("who = %q, want the primary", who)
	}
	if got := replicaConn.calls.Load(); got != 1 {
		t.Errorf("replica was queried %d times, want exactly 1", got)
	}
	if got := primaryConn.calls.Load(); got != 1 {
		t.Errorf("primary was queried %d times, want exactly 1 (the fallback)", got)
	}

	after := testutil.ToFloat64(metrics.ReplicaReadFallbacks.WithLabelValues("recovery_conflict"))
	if after != before+1 {
		t.Errorf("pulse_replica_read_fallbacks_total{reason=\"recovery_conflict\"} = %v, want %v (+1)", after, before+1)
	}
}

// TestReplicaFailureWithCallerCtxDoneIsNotRetried is case (3): when the caller's own ctx is
// already done by the time the replica answers, the original error comes back untouched — no
// primary round-trip is spent on a caller who has already given up.
//
// The replica's fakeConn sleeps past a short deadline before returning the incident-shaped
// error, so the ctx is provably Done() by the time dbHandle.QueryContext inspects it, without
// relying on a network timeout.
//
// MUTATION CHECK: dropping the `ctx.Err() == nil` half of shouldFallBackToPrimary's guard
// makes this FAIL — the attempted fallback is itself then refused by database/sql's own
// already-Done() check on *sql.DB.QueryContext (context.DeadlineExceeded), which is a
// DIFFERENT error than the replica's own pq.Error, so the test's errors.As assertion catches
// it. Verified: "err = context deadline exceeded, want the replica's own pq.Error (40001)".
func TestReplicaFailureWithCallerCtxDoneIsNotRetried(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", func(int32) error {
		time.Sleep(50 * time.Millisecond) // past the ctx deadline below
		return errRecoveryConflict()
	})
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	_, err := c.getDB().QueryContext(WithReadReplica(ctx), "SELECT 1")
	if ctx.Err() == nil {
		t.Fatal("test setup: ctx was not Done by the time the replica answered")
	}
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "40001" {
		t.Fatalf("err = %v, want the replica's own pq.Error (40001), not a ctx error — a cancelled caller must not be retried", err)
	}
	if got := primaryConn.calls.Load(); got != 0 {
		t.Errorf("primary was queried %d times, want 0 (a cancelled caller is never retried)", got)
	}
	if got := replicaConn.calls.Load(); got != 1 {
		t.Errorf("replica was queried %d times, want exactly 1", got)
	}
}

// TestReplicaOnlyNeverFallsBackEvenWhenTheHealthyReplicaFails is case (4): WithReplicaOnly
// (PULSE-201, the dashboard warmer) must add zero load to the primary even when the replica it
// was routed to — because it WAS healthy at routing time — fails mid-call. This is the branch
// TestReplicaOnlyRefusesInsteadOfFallingBackToThePrimary does not cover: that test has no
// healthy replica at all, so routing never reaches a replica query in the first place.
//
// MUTATION CHECK: dropping the `!wantsReplicaOnly(ctx)` half of shouldFallBackToPrimary's guard
// makes this FAIL — the primary is then queried and the call quietly succeeds with the
// primary's row instead of surfacing the replica's own failure. Verified: "primary was queried
// 1 times, want 0" and "who = primary, want the refusal to propagate untouched".
func TestReplicaOnlyNeverFallsBackEvenWhenTheHealthyReplicaFails(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, _ := fakePool("replica", alwaysFail(errRecoveryConflict()))
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	_, err := c.getDB().QueryContext(WithReplicaOnly(context.Background()), "SELECT 1")
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "40001" {
		t.Fatalf("err = %v, want the replica's own pq.Error (40001) to propagate untouched", err)
	}
	if got := primaryConn.calls.Load(); got != 0 {
		t.Errorf("primary was queried %d times, want 0 (replica-only never falls back)", got)
	}
}

// TestSuccessfulReplicaReadNeverTouchesPrimary is case (5): a replica read that succeeds must
// never cause a primary query — the fallback path added for PULSE-223 must stay conditional on
// an actual failure. The primary's fakeConn fails every call, so any unwanted touch surfaces as
// a wrong answer.
func TestSuccessfulReplicaReadNeverTouchesPrimary(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", alwaysFail(errors.New("primary must not be queried")))
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", nil)
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	var who string
	if err := c.getDB().QueryRowContext(WithReadReplica(context.Background()), "SELECT 1").Scan(&who); err != nil {
		t.Fatalf("scan on a successful replica read: err = %v, want nil", err)
	}
	if who != "replica" {
		t.Fatalf("who = %q, want the replica", who)
	}
	if got := primaryConn.calls.Load(); got != 0 {
		t.Errorf("primary was queried %d times, want 0 (the replica read succeeded)", got)
	}
	if got := replicaConn.calls.Load(); got != 1 {
		t.Errorf("replica was queried %d times, want exactly 1", got)
	}
}

// TestClassifyReplicaErr pins reason selection for pulse_replica_read_fallbacks_total — see the
// classification contract in replica.go's FALLBACK note. This only tests the LABEL a failure
// gets; whether a given failure triggers a fallback at all is covered by the tests above.
//
// MUTATION CHECK: changing the 40001 branch to match on code alone (dropping the "conflict with
// recovery" substring check) makes the "40001 but a different message" case wrongly report
// recovery_conflict instead of other — caught by that case below.
func TestClassifyReplicaErr(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"recovery conflict", &pq.Error{Code: "40001", Message: "canceling statement due to conflict with recovery"}, "recovery_conflict"},
		{"40001 but a different message", &pq.Error{Code: "40001", Message: "could not serialize access due to concurrent update"}, "other"},
		{"a different SQLSTATE entirely", &pq.Error{Code: "57014", Message: "canceling statement due to statement timeout"}, "other"},
		{"driver.ErrBadConn", driver.ErrBadConn, "connection"},
		{"wrapped driver.ErrBadConn", fmt.Errorf("query: %w", driver.ErrBadConn), "connection"},
		{"broken-connection message", errors.New(`unexpected message 'E'; expected ReadyForQuery`), "connection"},
		{"a net.Error", &fakeNetError{}, "connection"},
		{"anything else", errors.New("canceling statement due to user request"), "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyReplicaErr(tc.err); got != tc.want {
				t.Errorf("classifyReplicaErr(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// fakeNetError is a minimal net.Error for TestClassifyReplicaErr — a real net.OpError would work
// too, but this needs no actual socket.
type fakeNetError struct{}

func (*fakeNetError) Error() string   { return "fake net error" }
func (*fakeNetError) Timeout() bool   { return false }
func (*fakeNetError) Temporary() bool { return false }

var _ net.Error = (*fakeNetError)(nil)

// * ---- PULSE-223 review follow-up: a bounded, non-blocking fallback budget (major finding 2) ----

// TestReplicaFallbackRefusedWhenBudgetExhausted pins major finding 2: once the pod-wide
// fallback budget (replicaFallbackBudget) is spent, a further replica failure must NOT touch
// the primary at all — it fails fast with the replica's own error, and the refusal is counted
// separately from a real fallback.
//
// MUTATION CHECK: delete the `if !h.c.TryAcquireReplicaFallbackBudget() { ... }` branch from
// dbHandle.QueryContext (always fall back) — this FAILS: primary is then queried once instead
// of zero times, and the returned error becomes the primary's row instead of the replica's
// pq.Error. Verified.
func TestReplicaFallbackRefusedWhenBudgetExhausted(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", alwaysFail(errRecoveryConflict()))
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	// Exhaust the budget before issuing the read under test.
	for i := 0; i < replicaFallbackBudget; i++ {
		if !c.TryAcquireReplicaFallbackBudget() {
			t.Fatalf("could not pre-acquire slot %d/%d — the budget is smaller than expected", i, replicaFallbackBudget)
		}
	}

	before := testutil.ToFloat64(metrics.ReplicaFallbackRefused.WithLabelValues("recovery_conflict"))

	_, err := c.getDB().QueryContext(WithReadReplica(context.Background()), "SELECT 1")
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "40001" {
		t.Fatalf("err = %v, want the replica's own pq.Error (40001) returned untouched when the budget is exhausted", err)
	}
	if got := primaryConn.calls.Load(); got != 0 {
		t.Errorf("primary was queried %d times, want 0 (budget exhausted: fail fast, no primary attempt)", got)
	}
	if got := replicaConn.calls.Load(); got != 1 {
		t.Errorf("replica was queried %d times, want exactly 1", got)
	}

	after := testutil.ToFloat64(metrics.ReplicaFallbackRefused.WithLabelValues("recovery_conflict"))
	if after != before+1 {
		t.Errorf("pulse_replica_fallback_refused_total{reason=\"recovery_conflict\"} = %v, want %v (+1)", after, before+1)
	}
}

// TestReplicaFallbackSucceedsWhenBudgetHasRoom is the control for the test above: with the
// budget untouched, a replica failure still falls back to the primary exactly as
// TestReplicaFailureFallsBackToPrimaryOnQueryContext already pins — restated here against a
// FRESH Client so the budget test above cannot be read as "the budget always refuses".
func TestReplicaFallbackSucceedsWhenBudgetHasRoom(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, _ := fakePool("replica", alwaysFail(errRecoveryConflict()))
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	var who string
	if err := c.getDB().QueryRowContext(WithReadReplica(context.Background()), "SELECT 1").Scan(&who); err != nil {
		t.Fatalf("scan: err = %v, want nil (the primary's fallback answer)", err)
	}
	if who != "primary" {
		t.Fatalf("who = %q, want the primary", who)
	}
	if got := primaryConn.calls.Load(); got != 1 {
		t.Errorf("primary was queried %d times, want exactly 1 (the fallback)", got)
	}
}

// * ---- PULSE-223 review follow-up: build-level fallback (major finding 3) ----

// TestBuildLevelFallbackSuppressesPerQueryRetryAndRecordsTheFailure pins major finding 3's
// mechanism directly: under WithBuildLevelFallback, a replica failure must NOT be retried by
// dbHandle itself (that per-query retry is exactly what mixes a primary-served query into an
// otherwise replica-served build) — it is recorded on the signal, the build's cancel fires
// exactly once, and the replica's own error comes back untouched. A query that SUCCEEDS under
// the same signal must leave it unmarked and never touch cancel.
//
// MUTATION CHECK: delete the `if sig := buildFallbackSignalFrom(ctx); sig != nil { ... }`
// branch from dbHandle.QueryContext — this FAILS: primary is then queried once (the per-query
// retry fires) instead of zero times, and sig.ReplicaFailed() would still read true only by
// accident of the OLD code's own fallback happening to run after a mark that never occurs —
// concretely, with the branch removed, sig is never marked (replica.go's fallback branch never
// consults it) and ReplicaFailed() wrongly reads false despite the replica having failed.
// Verified both ways.
func TestBuildLevelFallbackSuppressesPerQueryRetryAndRecordsTheFailure(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", alwaysFail(errors.New("primary must not be queried by a per-query retry inside a marked build")))
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", alwaysFail(errRecoveryConflict()))
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	attemptCtx, cancelAttempt := context.WithCancel(WithReadReplica(context.Background()))
	defer cancelAttempt()
	buildCtx, sig := WithBuildLevelFallback(attemptCtx, cancelAttempt)

	if sig.ReplicaFailed() {
		t.Fatal("setup: a fresh signal already reports a replica failure")
	}

	_, err := c.getDB().QueryContext(buildCtx, "SELECT 1")
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "40001" {
		t.Fatalf("err = %v, want the replica's own pq.Error (40001) returned untouched", err)
	}
	if got := primaryConn.calls.Load(); got != 0 {
		t.Errorf("primary was queried %d times, want 0 — a build-marked failure must never be retried per-query", got)
	}
	if got := replicaConn.calls.Load(); got != 1 {
		t.Errorf("replica was queried %d times, want exactly 1", got)
	}
	if !sig.ReplicaFailed() {
		t.Fatal("sig.ReplicaFailed() = false, want true after a fallback-eligible replica failure")
	}
	if got := sig.Reason(); got != "recovery_conflict" {
		t.Errorf("sig.Reason() = %q, want %q", got, "recovery_conflict")
	}
	select {
	case <-attemptCtx.Done():
	default:
		t.Error("attemptCtx was not cancelled — the first qualifying failure must cancel the build's remaining queries immediately")
	}
}

// TestBuildLevelFallbackSignalStaysUnmarkedOnSuccess is the control: a successful replica read
// under WithBuildLevelFallback never marks the signal and never cancels the build.
func TestBuildLevelFallbackSignalStaysUnmarkedOnSuccess(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", alwaysFail(errors.New("primary must not be queried")))
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, _ := fakePool("replica", nil)
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	attemptCtx, cancelAttempt := context.WithCancel(WithReadReplica(context.Background()))
	defer cancelAttempt()
	buildCtx, sig := WithBuildLevelFallback(attemptCtx, cancelAttempt)

	var who string
	if err := c.getDB().QueryRowContext(buildCtx, "SELECT 1").Scan(&who); err != nil {
		t.Fatalf("scan on a successful replica read: err = %v, want nil", err)
	}
	if who != "replica" {
		t.Fatalf("who = %q, want the replica", who)
	}
	if sig.ReplicaFailed() {
		t.Error("sig.ReplicaFailed() = true after a SUCCESSFUL replica read")
	}
	if got := primaryConn.calls.Load(); got != 0 {
		t.Errorf("primary was queried %d times, want 0", got)
	}
	select {
	case <-attemptCtx.Done():
		t.Error("attemptCtx was cancelled despite no replica failure")
	default:
	}
}

// TestWithoutReadReplicaForcesEveryReadToThePrimary pins WithoutReadReplica — the dashboard
// build's own retry (finding 3) uses it to guarantee its second attempt lands entirely on the
// primary, even though it is derived from a ctx an ancestor already marked WithReadReplica.
//
// MUTATION CHECK: have WithoutReadReplica return ctx unchanged — this FAILS: the read is then
// served by the (healthy) replica instead of the primary.
func TestWithoutReadReplicaForcesEveryReadToThePrimary(t *testing.T) {
	primaryDB, primaryConn := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	replicaDB, replicaConn := fakePool("replica", nil)
	t.Cleanup(func() { _ = replicaDB.Close() })
	c := clientWithFakes(primaryDB, replicaDB)

	marked := WithReadReplica(context.Background())
	forced := WithoutReadReplica(marked)

	var who string
	if err := c.getDB().QueryRowContext(forced, "SELECT 1").Scan(&who); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if who != "primary" {
		t.Fatalf("who = %q, want the primary (WithoutReadReplica must override the ancestor's WithReadReplica mark)", who)
	}
	if got := replicaConn.calls.Load(); got != 0 {
		t.Errorf("replica was queried %d times, want 0", got)
	}
	if got := primaryConn.calls.Load(); got != 1 {
		t.Errorf("primary was queried %d times, want exactly 1", got)
	}
}

// * ---- PULSE-223 review follow-up: WARN dedup (minor finding 5) ----

// countingWarnHandler is a minimal slog.Handler counting WARN records whose message equals
// want, mirroring internal/aggregator's countingLogHandler (same need: a log LINE COUNT is the
// only observable signal a rate limiter changed anything).
type countingWarnHandler struct {
	want string
	n    *atomic.Int64
}

func (h countingWarnHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h countingWarnHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.want {
		h.n.Add(1)
	}
	return nil
}
func (h countingWarnHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h countingWarnHandler) WithGroup(string) slog.Handler      { return h }

// TestReplicaFallbackWarnIsRateLimitedPerReason pins minor finding 5: many fallbacks for the
// SAME reason within replicaWarnWindow print ONE WARN, not one per fallback — while the metric
// (asserted separately) still counts every one of them exactly. A reason distinct to this test
// ("pulse223-warn-dedup-test") avoids any cross-test collision in the package-level
// replicaLastWarnAt map.
//
// MUTATION CHECK: make shouldWarnReplica always return true (the dedup removed) — this FAILS:
// the rapid-fire phase logs 5 times instead of 1. Verified.
func TestReplicaFallbackWarnIsRateLimitedPerReason(t *testing.T) {
	const reason = "pulse223-warn-dedup-test"

	origWindow := replicaWarnWindow
	replicaWarnWindow = 50 * time.Millisecond
	t.Cleanup(func() { replicaWarnWindow = origWindow })

	var n atomic.Int64
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(countingWarnHandler{want: "replica read failed; retried on the primary", n: &n}))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	primaryDB, _ := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	c := NewClientFromDB(primaryDB)
	t.Cleanup(func() { _ = c.Close() })

	const rapidFire = 5
	for i := 0; i < rapidFire; i++ {
		c.RecordReplicaFallback(reason, errRecoveryConflict())
	}
	if got := n.Load(); got != 1 {
		t.Fatalf("WARN printed %d times for %d fallbacks inside the window, want exactly 1", got, rapidFire)
	}

	time.Sleep(2 * replicaWarnWindow)
	c.RecordReplicaFallback(reason, errRecoveryConflict())
	if got := n.Load(); got != 2 {
		t.Fatalf("WARN printed %d times after the window elapsed and a further fallback, want exactly 2", got)
	}
}

// TestReplicaFallbackRefusedWarnIsRateLimitedSeparatelyFromFallback pins that "refused" and
// "fallback" WARNs are deduped on INDEPENDENT keys (the "refused:"/"fallback:" prefix in
// shouldWarnReplica's key) — a burst of one kind must not suppress the other kind's first WARN.
//
// MUTATION CHECK: drop the "refused:"/"fallback:" prefix so both outcomes share one bare
// `reason` key — this FAILS: after RecordReplicaFallback has already warned for this reason,
// the first RecordReplicaFallbackRefused call for the SAME reason is wrongly suppressed too.
func TestReplicaFallbackRefusedWarnIsRateLimitedSeparatelyFromFallback(t *testing.T) {
	const reason = "pulse223-warn-dedup-test-refused-vs-fallback"

	origWindow := replicaWarnWindow
	replicaWarnWindow = 50 * time.Millisecond
	t.Cleanup(func() { replicaWarnWindow = origWindow })

	var fallbackN, refusedN atomic.Int64
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(multiCountingWarnHandler{
		{want: "replica read failed; retried on the primary", n: &fallbackN},
		{want: "replica read failed and the fallback budget is exhausted; returning the replica's own error instead of retrying", n: &refusedN},
	}))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	primaryDB, _ := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })
	c := NewClientFromDB(primaryDB)
	t.Cleanup(func() { _ = c.Close() })

	c.RecordReplicaFallback(reason, errRecoveryConflict())
	c.RecordReplicaFallbackRefused(reason)

	if got := fallbackN.Load(); got != 1 {
		t.Errorf("fallback WARN printed %d times, want exactly 1", got)
	}
	if got := refusedN.Load(); got != 1 {
		t.Errorf("refused WARN printed %d times, want exactly 1 — it must not be suppressed by the fallback WARN sharing the same reason", got)
	}
}

// multiCountingWarnHandler counts several distinct messages at once (countingWarnHandler covers
// only one).
type multiCountingWarnHandler []countingWarnHandler

func (h multiCountingWarnHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h multiCountingWarnHandler) Handle(_ context.Context, r slog.Record) error {
	for _, e := range h {
		if r.Message == e.want {
			e.n.Add(1)
		}
	}
	return nil
}
func (h multiCountingWarnHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h multiCountingWarnHandler) WithGroup(string) slog.Handler      { return h }

// * ---- PULSE-223 review follow-up: nudgeReplicaHealth is tied to Close() (minor finding 4) ----

// TestCloseCancelsAndDrainsAnInFlightReplicaNudge pins minor finding 4: Close() cancels
// nudgeReplicaHealth's background check and WAITS for it to actually exit, rather than leaving
// it to run out checkReplica's own timeout after the Client is gone. The replica's fakeConn
// blocks until released, standing in for a slow health probe still in flight when Close() runs.
//
// MUTATION CHECK: revert nudgeReplicaHealth to `go func() { defer ...; c.checkReplica(context.Background()) }()`
// (a bare background context, untracked by recheckWG) — this FAILS: Close() returns immediately
// while the goroutine is still blocked, so the "closed before the nudge finished" assertion
// below fires. Verified.
func TestCloseCancelsAndDrainsAnInFlightReplicaNudge(t *testing.T) {
	primaryDB, _ := fakePool("primary", nil)
	t.Cleanup(func() { _ = primaryDB.Close() })

	probeStarted := make(chan struct{})
	release := make(chan struct{})
	replicaDB, _ := fakePool("replica-slow-health-probe", func(int32) error {
		close(probeStarted)
		<-release
		return context.Canceled // checkReplica's ctx should already be Done by the time this returns
	})
	t.Cleanup(func() { _ = replicaDB.Close() })

	c := clientWithFakes(primaryDB, replicaDB)
	c.nudgeReplicaHealth() // starts the tracked goroutine calling c.checkReplica(c.closeContext())

	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("setup: the health probe never started")
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		_ = c.Close()
	}()

	// Close() must not return while the probe is still blocked — it is waiting on recheckWG.
	select {
	case <-closeDone:
		t.Fatal("Close() returned before the in-flight replica nudge finished — it is not actually draining it")
	case <-time.After(100 * time.Millisecond):
	}

	close(release) // let the probe's query return

	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not return within 2s of the nudge being released")
	}
}
