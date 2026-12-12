// Package chdash is the ClickHouse dashboard engine's client (PULSE-236): a pooled native-protocol
// connection to the self-hosted ClickHouse node, the CDC watermark gate, and GetDashboardCH — the
// one entry point internal/api/stats.go calls to build a dashboard from pulse.events on
// ClickHouse instead of the Postgres per-card fan-out.
//
// This package owns NO SQL and NO row-to-struct mapping of its own: the statement text lives in
// database.TodaySinglePassClickHouseSetupSQL/TodaySinglePassClickHouseSQL (today_single_pass_ch_sql.go)
// and the row mapping is database.ScanTodaySinglePassRows — the SAME mapping the Postgres single
// pass uses. This package is purely the driver plumbing: connection pooling, parameter binding
// (clickhouse.Named, never string interpolation of request input), context deadlines, and the
// watermark wait.
package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Config is the ClickHouse dashboard engine's connection configuration.
type Config struct {
	// Addr is one or more "host:port" native-protocol endpoints.
	Addr []string
	// Database, Username, Password authenticate the native-protocol connection.
	Database, Username, Password string
	// MaxOpenConns/MaxIdleConns/ConnMaxLifetime size the pool exactly like any other
	// database/sql-backed client in this codebase (database.Client's own pool, pulse-backend's
	// Postgres pool) — never left at Go's unbounded default.
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	// DialTimeout bounds a single connection attempt.
	DialTimeout time.Duration
	// MaxQueryThreads bounds `max_threads` on every statement this client sends (config.go's
	// CLICKHOUSE_MAX_QUERY_THREADS, default 2, valid 1..4 — the pulse_dashboard profile's own
	// constraint). Zero (a test that builds Config directly without setting it) means "send no
	// max_threads override at all" — the same "leave the server profile default alone" contract
	// MaxQueryMemoryBytes below documents for zero.
	MaxQueryThreads int
	// MaxQueryMemoryBytes bounds every statement this client sends (config.go's
	// CLICKHOUSE_MAX_QUERY_MEMORY_BYTES, default 1 GiB) — see GetDashboardCH's own doc comment
	// for why an unbounded query here is a server-wide risk, not just a slow request. Zero means
	// "use ClickHouse's own server-side default" (never zero in practice: config.Load's own
	// default is non-zero, and a test that leaves this unset gets that same safety net the moment
	// it is wired, not a silent no-op).
	MaxQueryMemoryBytes int64
	// MaxRows is the resolved DASHBOARD_CH_MAX_ROWS cap (config.go's own doc comment on
	// DashboardCHMaxRows carries the derivation): a POSITIVE value is the row-count ceiling
	// estimateRowCount's result is checked against before any setup stage runs; zero or negative
	// disables the guard outright (every build runs, as it did before PULSE-254 — a test that
	// leaves this unset gets exactly that, same as every other "zero means off" field above). A
	// test that wants the guard sets a small positive value directly; config.Load() is the only
	// caller that derives one from the memory cap.
	MaxRows int
	// WatermarkTolerance is how far the watermark may trail a read's target instant and still
	// count as caught up (config.go's DashboardCHWatermarkTolerance). Zero is the strict wait:
	// every read blocks until ClickHouse holds a commit at or after its snapshot.
	WatermarkTolerance time.Duration
	// PreCutWatermark is for TEST FIXTURES loaded the pre-cut way, and nothing else (see its type).
	// Nil, as every production caller leaves it, is the only production shape: every wait and every
	// per-day state verdict reads the ingest writer's watermark (pulse.ingest_state, target events),
	// the freshness signal of the table readers read since the ingest cut (Phase 4 step 7).
	PreCutWatermark PreCutWatermark
}

// Client is a pooled ClickHouse connection for the dashboard engine.
type Client struct {
	db *sql.DB
	// tempSchemas caches each setup stage's temporary-table columns, so a repeated stage is created
	// from the list and filled with INSERT … SELECT, analysed once (setup_stage.go).
	tempSchemas         tempSchemaCache
	maxQueryMemoryBytes int64
	maxQueryThreads     int
	dialTimeout         time.Duration
	// maxRows is Config.MaxRows, carried through unchanged — <= 0 disables the row-count guard
	// (checkRowGuard's own doc comment).
	maxRows int

	// available is the fail-open availability flag PULSE-236's completeness work adds: false
	// until the first successful probe or successful query, flipped by either the background
	// prober (StartAvailabilityProbe) or a real query's own outcome (recordQueryAvailability) —
	// see both doc comments. internal/api's chDashboardEligible reads it through Available() to
	// skip a request entirely rather than dial a server already known to be unreachable.
	available atomic.Bool
	// everProbed distinguishes the FIRST probe/query outcome (always logged, even when it is
	// "still false" — a boot-time unreachable engine is an incident) from a later TRANSITION
	// (also always logged, but only once per flip — never per request). Without this, the very
	// first failure would look identical to "no change" (false -> false) and go unlogged.
	everProbed atomic.Bool

	// probeCancel/probeDone back StartAvailabilityProbe/Close: cancelling the probe's own context
	// and waiting for its goroutine to actually exit, so Close() leaves no goroutine running
	// (checked by TestAvailabilityProbeStopsOnClose). Both stay nil when the probe was never
	// started (Mode == "postgres", or a test that only calls Open) — Close() guards on that.
	probeCancel context.CancelFunc
	probeDone   chan struct{}
	// pingFunc is what the probe actually calls — c.Ping by default, overridable ONLY from a
	// test in this package (an injectable pinger, PULSE-236 task 4's own term) so
	// TestAvailabilityProbeTransitions can drive "down"/"up" deterministically with no live
	// ClickHouse and no network at all.
	pingFunc func(context.Context) error

	// watermarkFunc is what WaitForWatermark reads the watermark with — c.IngestWatermark (or the
	// pre-cut fixture reader's commit time), overridable ONLY from a test in this package, exactly
	// like pingFunc above.
	watermarkFunc func(context.Context) (time.Time, error)
	// preCutWatermark is Config.PreCutWatermark: nil in production, where every wait and every
	// per-day state verdict reads the ingest watermark (daystateWatermark).
	preCutWatermark PreCutWatermark
	// watermarkMemo is the newest watermark this client has observed, and watermarkMemoAt
	// when the READ that returned it was issued (PULSE-308); see observeWatermark. Guarded by
	// watermarkMu: the two fields move together.
	watermarkMu      sync.Mutex
	watermarkMemo    time.Time
	watermarkMemoAt  time.Time
	watermarkMemoTTL time.Duration
	// watermarkTolerance: Config.WatermarkTolerance, applied by WaitForWatermark.
	watermarkTolerance time.Duration
	// check is the newest watermark read this client started for its waiters, in flight or done
	// (PUL-95, watermarkCheckFor); guarded by checkMu. checkTimeout bounds each one
	// (watermarkCheckTimeout; a test in this package may shorten it, as it does watermarkMemoTTL).
	checkMu      sync.Mutex
	check        *watermarkCheck
	checkTimeout time.Duration
}

// DefaultAvailabilityProbeInterval/Timeout are the fixed values cmd/server starts the background
// probe with (PULSE-236 task 4's own numbers: "every 15s with a 2s timeout") — not configurable
// via env, unlike the per-query settings above: this is a liveness check, not a per-request
// budget, and the task gave it a single fixed shape rather than a knob.
const (
	DefaultAvailabilityProbeInterval = 15 * time.Second
	DefaultAvailabilityProbeTimeout  = 2 * time.Second
)

// Open builds the pool (clickhouse-go v2's stdlib driver: database/sql-compatible, NATIVE
// protocol — not HTTP, confirmed from the driver's own `Protocol` default) WITHOUT contacting
// ClickHouse. clickhouse.OpenDB dials lazily, one connection at a time as database/sql borrows
// them, so a Client opened while ClickHouse is unreachable starts answering on the first request
// after the server comes back, with no process restart.
//
// cmd/server opens the engine's client this way and treats a failed Ping as a warning, never a
// reason to exit: the engine fails OPEN to Postgres. A ClickHouse outage at boot must not take
// the Postgres-served dashboards (and the rest of the API) down with it. While ClickHouse is
// unreachable every eligible request fails inside GetDashboardCH/GetDashboardCHFiltered (the
// watermark read is the first statement and returns the dial error at once), and internal/api
// serves the Postgres build, counted as pulse_dashboard_engine_fallback_total{reason="ch_error"}.
func Open(cfg Config) *Client {
	db := clickhouse.OpenDB(&clickhouse.Options{
		Addr: cfg.Addr,
		Auth: clickhouse.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: cfg.Password,
		},
		DialTimeout: cfg.DialTimeout,
	})
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	c := &Client{
		db:                  db,
		maxQueryMemoryBytes: cfg.MaxQueryMemoryBytes,
		maxQueryThreads:     cfg.MaxQueryThreads,
		dialTimeout:         cfg.DialTimeout,
		maxRows:             cfg.MaxRows,
		watermarkMemoTTL:    watermarkMemoTrust,
		watermarkTolerance:  cfg.WatermarkTolerance,
		checkTimeout:        watermarkCheckTimeout,
	}
	c.pingFunc = c.Ping
	c.watermarkFunc = c.IngestWatermark
	if cfg.PreCutWatermark != nil {
		c.preCutWatermark = cfg.PreCutWatermark
		c.watermarkFunc = c.preCutCommitTime
	}
	return c
}

// Ping checks that ClickHouse answers, bounded by the configured DialTimeout (when set) and by
// ctx.
func (c *Client) Ping(ctx context.Context) error {
	if c.dialTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.dialTimeout)
		defer cancel()
	}
	if err := c.db.PingContext(ctx); err != nil {
		return fmt.Errorf("chdash: ping: %w", err)
	}
	return nil
}

// NewClient is Open followed by Ping: a client known to reach ClickHouse, or an error (and no
// client). For tests and tools that want an unreachable server to fail at once; cmd/server
// deliberately uses Open (see its doc comment).
func NewClient(ctx context.Context, cfg Config) (*Client, error) {
	c := Open(cfg)
	if err := c.Ping(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// Close stops the background availability probe (if StartAvailabilityProbe was ever called) and
// releases the pool. Blocks until the probe's own goroutine has actually exited — "no goroutine
// leak" (PULSE-236 task 4) — never call StartAvailabilityProbe again on a Client after Close.
func (c *Client) Close() error {
	if c.probeCancel != nil {
		c.probeCancel()
	}
	if c.probeDone != nil {
		<-c.probeDone
	}
	return c.db.Close()
}

// Available reports whether this client is currently believed to be able to reach ClickHouse:
// false until the first probe or query succeeds, flipped by StartAvailabilityProbe's background
// loop and by recordQueryAvailability's own per-query signal — see both doc comments. Read by
// internal/api's chDashboardEligible to skip a request entirely rather than dial (or wait out a
// connection timeout on) a server already known to be unreachable.
func (c *Client) Available() bool { return c.available.Load() }

// setAvailable records one probe or query outcome. The FIRST outcome is always logged (even
// "still false" — an engine configured on but unreachable at boot is an incident, not routine
// noise); every later TRANSITION is logged exactly once, never per request/probe, so a sustained
// outage produces one ERROR log line and one metric step, not one of each per 15s tick.
func (c *Client) setAvailable(ok bool, err error) {
	first := !c.everProbed.Swap(true)
	was := c.available.Swap(ok)
	metrics.DashboardEngineAvailable.Set(boolToFloat64(ok))
	switch {
	case first && ok:
		slog.Info("clickhouse dashboard engine reachable")
	case first && !ok:
		slog.Error("clickhouse dashboard engine unreachable at boot; dashboards are served by postgres until it answers", "error", err)
	case was != ok && ok:
		slog.Warn("clickhouse dashboard engine became available again")
	case was != ok && !ok:
		slog.Error("clickhouse dashboard engine became unavailable; dashboards fall back to postgres", "error", err)
	}
}

func boolToFloat64(ok bool) float64 {
	if ok {
		return 1
	}
	return 0
}

// recordQueryAvailability updates Available() from a REAL attempt's own outcome — the other half
// of the availability signal alongside the background probe: a success marks it true at once
// (no need to wait up to one probe interval), and a connection-class failure marks it false at
// once (no need to wait for the NEXT probe to notice, when the build that just ran already
// proved it). A logical ClickHouse exception (a bad setting, a missing grant, the server
// genuinely busy, a stale watermark) is reachable BY DEFINITION — it answered — so it leaves
// Available() exactly where it already was; only IsConnectionError's own cases say anything about
// reachability.
func (c *Client) recordQueryAvailability(err error) {
	switch {
	case err == nil:
		c.setAvailable(true, nil)
	case IsConnectionError(err):
		c.setAvailable(false, err)
	}
}

// StartAvailabilityProbe begins a background loop that pings ClickHouse every interval (each
// attempt bounded by probeTimeout) and updates Available() accordingly — this is what lets
// chDashboardEligible skip a request outright while ClickHouse is down, instead of every single
// eligible request paying its own dial/connect timeout (PULSE-236 task 4's own motivation: a
// blackholed address otherwise adds up to the dial timeout to every build, logged per request).
//
// Probes once immediately (so Available() can become true within one probe of boot, not after a
// full interval), then every `interval` thereafter, until ctx handed to the loop is cancelled by
// Close(). cmd/server calls this exactly once, right after Open() — calling it twice on the same
// Client starts two loops and leaks one goroutine; it is not guarded against because nothing in
// this codebase does that.
func (c *Client) StartAvailabilityProbe(interval, probeTimeout time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	c.probeCancel = cancel
	c.probeDone = make(chan struct{})
	go func() {
		defer close(c.probeDone)
		c.runAvailabilityProbe(ctx, interval, probeTimeout)
	}()
}

func (c *Client) runAvailabilityProbe(ctx context.Context, interval, probeTimeout time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		c.probeOnce(ctx, probeTimeout)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Client) probeOnce(ctx context.Context, timeout time.Duration) {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pingFunc := c.pingFunc
	if pingFunc == nil {
		pingFunc = c.Ping
	}
	err := pingFunc(pingCtx)
	c.setAvailable(err == nil, err)
}

// ErrWatermarkStale is returned when the watermark (the ingest writer's, IngestWatermark) is older
// than the request's own snapshot instant and does not catch up within the caller's wait budget (PULSE-236 step 3: "wait
// briefly (<= 1s) ... else fall back to Postgres"). internal/api/stats.go's wiring counts this
// under pulse_dashboard_engine_fallback_total{reason="stale_watermark"} and serves Postgres — the
// engine never serves a result whose data might be missing rows the snapshot promised. Its text
// keeps the word "cdc": internal/database's error classification and the Cerberus pass retry match on
// it (chread_dispatch.go, cerberus/pass_retry.go).
var ErrWatermarkStale = errors.New("chdash: cdc watermark has not reached the request snapshot")

// watermarkPollInterval is how often WaitForWatermark re-checks the watermark while waiting —
// short enough that a sub-second ingest lag resolves well inside a 1s budget, long enough not to
// hammer ClickHouse with a query every microsecond. Since PUL-95 it is the cadence of the client,
// not of each waiter: every poller wakes this long after the end of the read it last took, so the
// pollers of one server share one read per tick (watermarkCheckFor).
const watermarkPollInterval = 50 * time.Millisecond

// watermarkCheckTimeout bounds one shared watermark read (PUL-95). The read runs on a context of its
// own, detached from the waiter that started it, so that waiter's cancellation cannot fail the others
// sharing it; without a bound of its own, a hung read would keep the in-flight check, and every later
// waiter on the server would join it and wait out its own deadline. The read takes milliseconds (p99
// 30 ms in production, 23-11-2026); five seconds is the default wait budget
// (DashboardCHWatermarkBudget).
const watermarkCheckTimeout = 5 * time.Second

// watermarkCheck is one read of the watermark that every waiter of the client needing a reading
// while it runs shares, and that polls coming due after it began may take (watermarkCheckFor).
// wm, err and doneAt are written once, before done is closed; read them only after <-done.
type watermarkCheck struct {
	issuedAt time.Time
	done     chan struct{}
	wm       time.Time
	err      error
	doneAt   time.Time
}

// watermarkCheckFor returns the watermark read a waiter takes next, given the issue time of the
// newest reading it already took (seen; the zero time for a wait's first reading), and whether this
// call started it, in which case the caller runs it (runWatermarkCheck) — PUL-95. Every waiter used
// to send its own read: on 23-11-2026, 81% of one pod's watermark reads came 3 to 12 to a 50 ms
// window, which was 84% of all its ClickHouse queries.
//
//   - A wait's first reading joins the read in flight, or starts one. It never takes a read that had
//     finished before it began, so a wait always sees a reading taken after it started (a watermark
//     that went backwards reaches the memo before the next wait trusts it, as it always did).
//   - A poll takes any read issued after its last reading, in flight or finished and successful, or
//     starts one. A poller sleeps until its last read's end plus watermarkPollInterval, so every
//     poller that took the same read wakes together and the first to wake starts the one they share.
func (c *Client) watermarkCheckFor(seen time.Time) (chk *watermarkCheck, started bool) {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	if cur := c.check; cur != nil && cur.issuedAt.After(seen) {
		select {
		case <-cur.done:
			if !seen.IsZero() && cur.err == nil {
				return cur, false
			}
		default:
			return cur, false
		}
	}
	chk = &watermarkCheck{issuedAt: time.Now(), done: make(chan struct{})}
	c.check = chk
	return chk, true
}

// runWatermarkCheck reads the watermark for chk on a context of its own (the starting waiter's
// values, none of its cancellation, c.checkTimeout as its deadline), puts the reading in the memo
// once, and releases every waiter on chk. A panic in the read ends chk with an error rather than
// leaving its waiters to their deadlines: this runs on its own goroutine, where nothing recovers it.
func (c *Client) runWatermarkCheck(ctx context.Context, chk *watermarkCheck, read func(context.Context) (time.Time, error)) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.checkTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			chk.wm, chk.err = time.Time{}, fmt.Errorf("chdash: watermark read panicked: %v", r)
		}
		chk.doneAt = time.Now()
		close(chk.done)
	}()
	chk.wm, chk.err = read(readCtx)
	if chk.err == nil {
		c.observeWatermark(chk.wm, chk.issuedAt)
	}
}

// preCutCommitTime is the pre-cut fixture watermark's commit time, read the way every statement of
// this client is (the driver's deadline clamped, so the profile's max_execution_time constraint never
// sees a larger auto-injected value). Nothing stamped yet reads as the zero time, which is stale
// against any snapshot, never "caught up".
func (c *Client) preCutCommitTime(ctx context.Context) (time.Time, error) {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	_, commit, err := c.preCutWatermark(driverCtx, c.db)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, fmt.Errorf("chdash: read the pre-cut watermark: %w", err)
	}
	return commit, nil
}

// watermarkMemoTrust is how long an observed watermark may answer WaitForWatermark without a fresh
// read (PULSE-308), counted from when the read that returned it was issued. The watermark only moves
// forward while the writers are healthy, so a watermark once seen at or past a snapshot stays past
// it. The bound exists for the cases where it does not — a pod whose acknowledged instant trails the
// others coming back live, or a ClickHouse rebuild — for which observeWatermark also drops the memo
// the moment any reading shows the watermark went backwards. Ten seconds is ten of the ingest
// writer's freshness rows (one a second), far longer than a request's arms take to run in series.
const watermarkMemoTrust = 10 * time.Second

// observeWatermark records wm, read by a statement issued at issuedAt. Readings are ordered by
// when their read was ISSUED, never by when they completed: two concurrent waits can finish in
// either order, and a read issued before a slot reset can return after one issued after it.
//
//   - a reading from a read issued after the memo's own read: at or above the memo it advances it;
//     below it, the watermark went backwards between the two reads — the memo is dropped.
//   - a reading from a read issued before the memo's own read: at or below the memo it is old
//     news and is ignored; ABOVE it, the watermark again went backwards between the two reads —
//     the memo is dropped.
//
// A dropped memo answers nothing, so every wait reads the watermark again, exactly as before
// PULSE-308, until a new reading is taken. In steady state the watermark never goes backwards and
// nothing is dropped.
func (c *Client) observeWatermark(wm, issuedAt time.Time) {
	if wm.IsZero() {
		return
	}
	c.watermarkMu.Lock()
	defer c.watermarkMu.Unlock()
	switch {
	case c.watermarkMemo.IsZero():
		c.watermarkMemo, c.watermarkMemoAt = wm, issuedAt
	case !issuedAt.Before(c.watermarkMemoAt):
		if wm.Before(c.watermarkMemo) {
			c.watermarkMemo, c.watermarkMemoAt = time.Time{}, time.Time{}
			return
		}
		c.watermarkMemo, c.watermarkMemoAt = wm, issuedAt
	default:
		if wm.After(c.watermarkMemo) {
			c.watermarkMemo, c.watermarkMemoAt = time.Time{}, time.Time{}
		}
	}
}

// watermarkCovers reports whether a watermark read within the trust window is already at or past
// snapshotAt, so a wait for snapshotAt can return without reading the watermark.
func (c *Client) watermarkCovers(snapshotAt time.Time) bool {
	c.watermarkMu.Lock()
	defer c.watermarkMu.Unlock()
	if c.watermarkMemo.IsZero() || time.Since(c.watermarkMemoAt) > c.watermarkMemoTTL {
		return false
	}
	return !c.watermarkMemo.Before(snapshotAt)
}

// WaitForWatermark polls Watermark until it reaches snapshotAt or budget elapses. A caller with a
// strict deadline (DASHBOARD_CH_TIMEOUT) should pass a budget that leaves room for the setup
// statements and the final query after it returns — GetDashboardCH does this by taking the
// watermark wait OUT of the per-attempt context timeout the caller applies to the rest of the
// call (see its own doc comment).
//
// PULSE-308: every reading is remembered (observeWatermark), and a snapshot the memo already
// covers returns at once without a query. With one snapshot per request
// (database.ReadSnapshotAt), the first arm of a request pays the wait and every later arm, and
// every concurrent request that began before that watermark, skips it.
//
// Ruling 06-10-2026: the watermark only has to reach snapshotAt minus the client's
// watermarkTolerance (Config.WatermarkTolerance, default 3s), so a read may be a few seconds behind
// rather than wait for the next CDC commit. Measured before: ~2 in 5 requests paid 1.1-1.4 s here
// even when the CDC lag was well under a second, because the next commit only lands with the next
// event-buffer flush. A watermark further behind than the tolerance still polls up to budget and
// then returns ErrWatermarkStale, so a lagging CDC is never served as current.
func (c *Client) WaitForWatermark(ctx context.Context, snapshotAt time.Time, budget time.Duration) error {
	if c.watermarkTolerance > 0 {
		snapshotAt = snapshotAt.Add(-c.watermarkTolerance)
	}
	return c.WaitForWatermarkExact(ctx, snapshotAt, budget)
}

// WaitForWatermarkExact is WaitForWatermark without the freshness tolerance: it returns only once
// the CDC watermark is at or past snapshotAt itself. For a writer whose correctness depends on its
// read covering every commit before an instant (the page_daily writer's conviction self-heal,
// PULSE-333), never for an interactive read.
func (c *Client) WaitForWatermarkExact(ctx context.Context, snapshotAt time.Time, budget time.Duration) error {
	if c.watermarkCovers(snapshotAt) {
		metrics.CHWatermarkWaitTotal.WithLabelValues("memo").Inc()
		return nil
	}
	read := c.watermarkFunc
	if read == nil {
		read = c.IngestWatermark
	}
	deadline := time.Now().Add(budget)
	// seen is the issue time of the newest reading this wait took; polled, whether it has polled;
	// retried, whether it has used its one retry of a read it only joined (PUL-95).
	var seen time.Time
	polled, retried := false, false
	for {
		chk, started := c.watermarkCheckFor(seen)
		if started {
			go c.runWatermarkCheck(ctx, chk, read)
		}
		// A poll that begins before the budget ends gives up when it ends. The first reading (a wait
		// takes at least one, its budget 0 included) and a poll that begins after the budget ended
		// (the pause crossed it) are awaited, as every reading was before PUL-95: bounded by ctx and
		// by the read's own timeout.
		var expired <-chan time.Time
		var budgetTimer *time.Timer
		if left := time.Until(deadline); polled && left > 0 {
			budgetTimer = time.NewTimer(left)
			expired = budgetTimer.C
		}
		select {
		case <-chk.done:
		case <-ctx.Done():
			stopTimer(budgetTimer)
			metrics.CHWatermarkWaitTotal.WithLabelValues("canceled").Inc()
			return ctx.Err()
		case <-expired:
			metrics.CHWatermarkWaitTotal.WithLabelValues("stale").Inc()
			return ErrWatermarkStale
		}
		stopTimer(budgetTimer)
		if chk.err != nil {
			// A read this wait only joined failed: it gets one read of its own (shared with the other
			// waiters retrying it), as it had before reads were shared, so one failed read does not
			// fail every waiter that was on it. The waiter that started it returns the error, as
			// every waiter did on its own failed read.
			if !started && !retried {
				retried = true
				seen = chk.issuedAt
				continue
			}
			metrics.CHWatermarkWaitTotal.WithLabelValues("error").Inc()
			return chk.err
		}
		seen = chk.issuedAt
		if !chk.wm.Before(snapshotAt) {
			if polled {
				metrics.CHWatermarkWaitTotal.WithLabelValues("waited").Inc()
			} else {
				metrics.CHWatermarkWaitTotal.WithLabelValues("ready").Inc()
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			metrics.CHWatermarkWaitTotal.WithLabelValues("stale").Inc()
			return ErrWatermarkStale
		}
		polled = true
		// Poll again one interval after this read ended: every waiter that took it wakes together.
		if wait := time.Until(chk.doneAt.Add(watermarkPollInterval)); wait > 0 {
			pause := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				pause.Stop()
				metrics.CHWatermarkWaitTotal.WithLabelValues("canceled").Inc()
				return ctx.Err()
			case <-pause.C:
			}
		}
	}
}

// stopTimer stops t when there is one.
func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// ErrTooManyRows is PULSE-254's own guard: returned when a build's row-count estimate
// (estimateRowCount) exceeds the configured cap (Client.maxRows, config.go's
// DASHBOARD_CH_MAX_ROWS) — BEFORE the pinned connection is acquired or any setup stage runs.
//
// Measured on production 03-10-2026: a 7-day range of one site read 1.11M rows and exceeded the
// per-query memory cap (code 241 MEMORY_LIMIT_EXCEEDED) ~2.4s and 1.40 GiB into ch_marks's own
// setup statement, four times in five minutes, each one paying that cost before falling back to
// Postgres; a 510k-row single-day range succeeded at 731 MiB. This guard turns that wasted
// attempt into an immediate, cheap refusal: estimateRowCount runs concurrently with the
// watermark wait (checkRowGuard) rather than after it, so a build that was never going to fit
// pays no extra latency for finding that out.
//
// GetDashboardCH/GetDashboardCHFiltered wrap this with the measured count and the configured
// limit via fmt.Errorf's %w (checkRowGuard's own return), so errors.Is(err, ErrTooManyRows)
// finds it under that wrapping while the message itself still carries both numbers for a human
// reading the fallback log line.
var ErrTooManyRows = errors.New("chdash: estimated row count exceeds DASHBOARD_CH_MAX_ROWS")

// estimateRowCountQuery is the row-count estimate's own statement — deliberately NO FINAL and
// none of ch_marks' own `ev` CTE filters (`_deleted = 0`, `NOT excluded`,
// `cerberus_verdict_id IS NULL`). Both omissions make this an UPPER BOUND, never an undercount,
// which is the safe direction for a guard whose whole purpose is refusing a build that cannot
// fit: an unmerged ReplacingMergeTree can only hold MORE rows than the FINAL-deduped count the
// setup stages actually scan (duplicate CDC versions of the same (site_id, timestamp, id), plus
// any tombstoned row FINAL would collapse away), and `_deleted=0`/`NOT excluded`/
// `cerberus_verdict_id IS NULL` can each only SHRINK the real scan further once applied. A
// request this guard refuses was therefore never going to fit — the true scan is always <= this
// estimate — and a request it admits was measured against a number at least as large as what it
// will actually cost.
const estimateRowCountQuery = `SELECT count() FROM pulse.events
	WHERE site_id = {site_id:UUID} AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}`

// estimateRowCount runs estimateRowCountQuery on its own pooled connection — never the pinned
// connection GetDashboardCH/GetDashboardCHFiltered acquire for the setup-stage TEMPORARY TABLE
// sequence, because this is a single stateless SELECT with no connection-scoped state to protect
// (LateRowCount's own doc comment makes the identical argument for the same reason). It carries
// the SAME per-query settings and max_execution_time handling every other statement in this
// client uses (withQuerySettings, clampedExecutionCtx, chMaxExecutionTimeSeconds/
// appendMaxExecutionTime — see their own doc comments for the auto-injection landmine this must
// dodge identically; skipping any one of them here would let this query alone violate the
// profile's own constraints).
func (c *Client) estimateRowCount(ctx context.Context, siteID string, start, end time.Time) (int64, error) {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := estimateRowCountQuery
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	row := c.db.QueryRowContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()))
	var n int64
	if err := row.Scan(&n); err != nil {
		return 0, fmt.Errorf("chdash: estimate row count: %w", err)
	}
	return n, nil
}

// RangeRowCount is estimateRowCount for a caller outside this package: the row versions of the
// site in [start, end], no FINAL, an upper bound on what a build's `pulse.events FINAL` scan reads.
// A filtered build over DASHBOARD_CH_MAX_RANGE checks it against its own scan budget before the
// build runs (internal/api's chFilteredOverRangeScanGuard): the filtered row guard inside
// GetDashboardCHFiltered bounds memory (the rows of qualifying sessions) but not time, and the
// FINAL scan reads every column of every version in range BEFORE the filter applies, so a filter
// keeping 0.19 % of the rows costs what one keeping 5 % does (measured on production 10-10-2026,
// the largest site's 10 days: 6.7 M versions, 9.5-9.8 s for both). 11-12 ms on that range: the
// count is answered from the primary key, reading ~160 k rows of `timestamp` at the two edges.
func (c *Client) RangeRowCount(ctx context.Context, siteID string, start, end time.Time) (int64, error) {
	return c.estimateRowCount(ctx, siteID, start, end)
}

// estimateFilteredRowCountQueryFmt bounds the rows a FILTERED build's window-function stages
// read (PULSE-297): ch_marks reads the rows the filter admits, and the entry/exit qualification
// (PULSE-229) reads EVERY row of every session with at least one admitted row — chfilter.Compile's
// sessionScope is the same ANDed predicate as its row-level `where`, evaluated per row and ORed
// over the session. Both are subsets of "every row of a session that has an admitted row", which
// is what this counts. Like estimateRowCountQuery it reads no FINAL and none of the _deleted /
// excluded / verdict guards, so it can only over-count. %s is the bound `where` fragment
// (bindFilterPlaceholders, prefix "wf"), spliced exactly as buildCHMarksSQL splices it, and the
// statement binds the build's own named parameters (namedParams), so a clause referencing any of
// them resolves identically. Measured on production 05-10-2026 (largest site, 7 days): 1,902,640
// rows in range, 1,952 admitted by a single-page filter in 1,595 sessions — the unfiltered
// estimate refused that build against the 750,000-row cap; this one admits it.
const estimateFilteredRowCountQueryFmt = `SELECT count() FROM pulse.events
	WHERE site_id = {site_id:UUID} AND timestamp >= {start_date:DateTime64(6)} AND timestamp <= {end_date:DateTime64(6)}
		AND session_id IN (
			SELECT session_id FROM pulse.events
			WHERE site_id = {site_id:UUID} AND timestamp >= {start_date:DateTime64(6)} AND timestamp <= {end_date:DateTime64(6)}%s
		)`

// estimateFilteredRowCount runs estimateFilteredRowCountQueryFmt with whereSQL and the build's
// own arguments, on a pooled connection with the same settings estimateRowCount carries.
func (c *Client) estimateFilteredRowCount(ctx context.Context, whereSQL string, args []any) (int64, error) {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := fmt.Sprintf(estimateFilteredRowCountQueryFmt, whereSQL)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	var n int64
	if err := c.db.QueryRowContext(settingsCtx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("chdash: estimate filtered row count: %w", err)
	}
	return n, nil
}

// checkRowGuard waits for the CDC watermark (WaitForWatermark, unchanged) and, when the row
// guard is enabled (c.maxRows > 0), runs estimateRowCount CONCURRENTLY with that wait rather
// than after it — the watermark wait alone already costs >= ~0.55s (pulse-backend#959), so
// running the estimate in series would add that same cost again to every eligible build, large
// or small. Both run on their own connections (WaitForWatermark's existing *sql.DB call,
// estimateRowCount's own doc comment) and this joins them before the caller ever acquires the
// pinned connection the setup-stage TEMPORARY TABLE sequence needs — ErrTooManyRows is returned
// without that connection ever being taken, and without a single setup statement reaching
// ClickHouse.
//
// Error precedence when both fail: the watermark error wins, unchanged from before this guard
// existed (GetDashboardCH/GetDashboardCHFiltered's own prior behaviour) — a stale watermark
// means the data this estimate would have counted cannot be trusted either, so there is nothing
// useful ErrTooManyRows could add.
//
// A failed estimate (a ClickHouse hiccup on the count query itself) does NOT fail the build on
// its own: logged at WARN (an operational failure, not a misconfiguration — chFallbackIsMisconfiguration's
// own convention) and the build proceeds as if the guard were disabled for this one attempt. The
// per-query memory cap on the setup stages still protects the server either way, so this can
// never turn a ClickHouse hiccup into a silently wrong answer — the worst case is the SAME
// MEMORY_LIMIT_EXCEEDED fallback this guard exists to avoid, not an incorrect result; a request
// a real estimate would have refused that then exceeds the memory cap still falls back to
// Postgres exactly as it did before PULSE-254.
func (c *Client) checkRowGuard(ctx context.Context, siteID string, start, end, snapshotAt time.Time, watermarkBudget time.Duration) error {
	// * A range that ENDED before the request began only needs the watermark to reach its own end:
	// * nothing committed after that can belong to it (ruling 06-10-2026: skip the wait for
	// * ranges that end before today). Expressed as an earlier target rather than a skip, so a CDC
	// * that is hours behind still holds a closed range back instead of serving it short.
	waitAt := snapshotAt
	if end.Before(waitAt) {
		waitAt = end
	}
	return c.checkRowGuardWith(ctx, siteID, waitAt, watermarkBudget, "in range", func(ctx context.Context) (int64, error) {
		return c.estimateRowCount(ctx, siteID, start, end)
	})
}

// checkRowGuardWith is checkRowGuard with the estimate supplied by the caller: the unfiltered
// count (checkRowGuard) or a filtered build's tighter bound (estimateFilteredRowCount). what names
// the population in the refusal message.
func (c *Client) checkRowGuardWith(ctx context.Context, siteID string, snapshotAt time.Time, watermarkBudget time.Duration, what string, estimate func(context.Context) (int64, error)) error {
	if c.maxRows <= 0 {
		return c.WaitForWatermark(ctx, snapshotAt, watermarkBudget)
	}

	var wmErr, countErr error
	var count int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		wmErr = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget)
	}()
	go func() {
		defer wg.Done()
		count, countErr = estimate(ctx)
	}()
	wg.Wait()

	if wmErr != nil {
		return wmErr
	}
	if countErr != nil {
		slog.Warn("chdash: row-count estimate failed; proceeding without the row guard for this build", "siteID", siteID, "error", countErr)
		return nil
	}
	if count > int64(c.maxRows) {
		return fmt.Errorf("chdash: estimated %d rows %s exceeds the %d-row cap (DASHBOARD_CH_MAX_ROWS): %w", count, what, c.maxRows, ErrTooManyRows)
	}
	return nil
}

// ErrorClass is a canonical classification of an error this client can return, independent of
// the specific ClickHouse exception code or Go network error type beneath it. internal/api's
// chFallbackReason (dashboard_engine.go) maps every ErrorClass straight onto a
// pulse_dashboard_engine_fallback_total reason string, and shadow mode's compare_total does the
// same (prefixed "ch_") — keeping the mapping here, where clickhouse-go's exception codes live,
// means a future ClickHouse upgrade that renumbers or adds a code only needs an edit in this one
// file, not a change spread across internal/api too.
type ErrorClass string

const (
	ErrorClassStaleWatermark ErrorClass = "stale_watermark"
	ErrorClassTimeout        ErrorClass = "timeout"
	ErrorClassMemoryLimit    ErrorClass = "memory_limit"
	ErrorClassBusy           ErrorClass = "busy"
	ErrorClassConfig         ErrorClass = "config"
	ErrorClassUnavailable    ErrorClass = "unavailable"
	// ErrorClassTooManyRows (PULSE-254) is checkRowGuard's own refusal — a range the row-count
	// estimate measured as too large to fit the per-query memory cap, never started. It is NOT a
	// misconfiguration (logged at WARN, like the other operational fallback reasons below it,
	// never ERROR): a request can land here under perfectly correct configuration simply by
	// asking for a wide enough range.
	ErrorClassTooManyRows ErrorClass = "too_many_rows"
	ErrorClassOther       ErrorClass = "ch_error"
)

// ClickHouse exception codes this classifier switches on — numeric, not symbolic: clickhouse-go's
// *Exception (vendor/github.com/ClickHouse/clickhouse-go/v2/lib/proto/exception.go) carries only
// Code (int32); CodeName is "best-effort... currently only set over HTTP" per its own doc
// comment, and this client is native-protocol only (Open's own doc comment). Every one of these
// was MEASURED directly against a container running the real pulse_dashboard profile (readonly=2,
// the six production constraints), ClickHouse 25.8.33.6 — not taken from memory or from
// ClickHouse's own docs, per this task's own instruction. See client_test.go's
// TestClassifyError_RealExceptions for the exact queries that produced each one:
//
//	241 MEMORY_LIMIT_EXCEEDED           `SELECT ... GROUP BY ...` under a tiny max_memory_usage
//	159 TIMEOUT_EXCEEDED                `SELECT sleepEachRow(...) ...` under a tiny max_execution_time
//	202 TOO_MANY_SIMULTANEOUS_QUERIES   two concurrent queries under max_concurrent_queries_for_user=1
//	452 SETTING_CONSTRAINT_VIOLATION    max_memory_usage/max_execution_time/max_threads past the
//	                                    profile's MAX, or any attempt to set max_memory_usage_for_user at all
//	164 READONLY                       an attempt to change `readonly` itself (CONST in the profile)
//	497 ACCESS_DENIED                   a query needing a grant pulse_dashboard does not hold
//	516 AUTHENTICATION_FAILED           a wrong password OR an unknown username — ClickHouse
//	                                    25.8 returns the SAME code and message for both, measured
//	                                    on both the native and HTTP interfaces, so there is no
//	                                    separate UNKNOWN_USER (192) to distinguish from this
//	                                    client's vantage point; both are "config" below.
const (
	chCodeTimeoutExceeded            = 159
	chCodeTooManySimultaneousQueries = 202
	chCodeReadonly                   = 164
	chCodeMemoryLimitExceeded        = 241
	chCodeAccessDenied               = 497
	chCodeSettingConstraintViolation = 452
	chCodeAuthenticationFailed       = 516
	chCodeUnknownUser                = 192 // kept defensively; measured UNREACHABLE on 25.8.33.6 (see above)
)

// ClassifyError maps a chdash-returned error onto one ErrorClass. Order matters: ErrTooManyRows
// is checked FIRST of all (PULSE-254) — it is returned by checkRowGuard, ahead of ever touching
// the watermark-stale or connection-class checks below, and nothing about its own wrapping could
// be confused with either of them, but checking it first keeps this function's precedence
// explicit rather than relying on that being true by accident. ErrWatermarkStale and a
// connection-class failure are then checked BEFORE a bare context.DeadlineExceeded, because a
// blackholed address's own dial timeout satisfies net.Error (and even looks like a timeout) but
// must classify as ErrorClassUnavailable, not ErrorClassTimeout — measured directly: a dial
// timeout to a non-routable address is a *net.OpError and is NOT errors.Is(context.DeadlineExceeded),
// while the Go-side ctx budget expiring mid-query (ClickHouse itself still working) IS, and
// genuinely means "timeout" rather than "server unreachable".
func ClassifyError(err error) ErrorClass {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrTooManyRows) {
		return ErrorClassTooManyRows
	}
	if errors.Is(err, ErrWatermarkStale) {
		return ErrorClassStaleWatermark
	}
	if IsConnectionError(err) {
		return ErrorClassUnavailable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorClassTimeout
	}
	var chEx *clickhouse.Exception
	if errors.As(err, &chEx) {
		switch chEx.Code {
		case chCodeMemoryLimitExceeded:
			return ErrorClassMemoryLimit
		case chCodeTimeoutExceeded:
			return ErrorClassTimeout
		case chCodeTooManySimultaneousQueries:
			return ErrorClassBusy
		case chCodeSettingConstraintViolation, chCodeReadonly, chCodeAccessDenied,
			chCodeAuthenticationFailed, chCodeUnknownUser:
			return ErrorClassConfig
		}
	}
	return ErrorClassOther
}

// IsConnectionError reports whether err is a network/transport-level failure — a refused or
// timed-out dial, a reset connection, a stream ending mid-read, the connection pool's own
// acquire-timeout sentinel — as opposed to a logical ClickHouse exception (the TCP connection
// worked; the server answered) or a Go-side context deadline/cancellation (a time BUDGET, not a
// transport failure). Order matters for the SAME reason ClassifyError's doc comment explains:
// context.DeadlineExceeded/Canceled are checked and excluded FIRST, because
// context.deadlineExceededError itself happens to implement net.Error (Timeout() == true) —
// measured directly: without this exclusion, an ordinary Go-side request timeout while
// ClickHouse was still working would misclassify as "unavailable".
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var chEx *clickhouse.Exception
	if errors.As(err, &chEx) {
		return false
	}
	if errors.Is(err, clickhouse.ErrAcquireConnTimeout) ||
		errors.Is(err, clickhouse.ErrAcquireConnNoAddress) ||
		errors.Is(err, clickhouse.ErrConnectionClosed) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, sql.ErrConnDone) {
		return true
	}
	return false
}

// maxQueryExecutionTimeCeilingSeconds is the pulse_dashboard profile's own hard
// `max_execution_time` constraint (measured; see config.go's identical constant and doc
// comment) — this client's own backstop, independent of whatever config.Load() already
// validated DASHBOARD_CH_TIMEOUT to, because clickhouse-go v2's own queryOptions()
// (vendor/github.com/ClickHouse/clickhouse-go/v2/context.go) unconditionally overwrites any
// max_execution_time this client sets via clickhouse.WithSettings with
// `int(time.Until(ctx.Deadline()).Seconds()) + 5` whenever ctx has more than 1s left — measured
// directly: a 40s ctx deadline made the driver send 44, clobbering an explicit lower value
// outright, and getSetting('max_execution_time') confirmed the clobbered value is what the
// server actually sees. The one thing proven to win over that override is an inline SQL
// `SETTINGS max_execution_time = N` clause on the statement TEXT itself (same measurement: an
// inline clause of 1 still threw at ~1s against a 40s ctx that would have made the driver send
// 44) — appendMaxExecutionTime below is that splice, and chMaxExecutionTimeSeconds computes the
// clamped value that goes into it.
const maxQueryExecutionTimeCeilingSeconds = 60

// hasTrailingTopLevelSettings reports whether stmt ends with its OWN top-level SETTINGS clause
// (ClickHouse allows exactly one per SELECT) so appendMaxExecutionTime can EXTEND it with a comma
// rather than emit a second one, which ClickHouse refuses outright. Measured against this
// codebase's own generated SQL (internal/database/today_single_pass_ch_sql.go): buildCHMarksSQL
// ends with "SETTINGS do_not_merge_across_partitions_select_final = 1".
//
// 🔴 TOP-LEVEL MEANS PARENTHESIS DEPTH 0, OUTSIDE QUOTES AND COMMENTS, WITH NO SELECT AFTER IT. Until
// 12-10-2026 this was a regex, `(?is)\sSETTINGS\s+\S.*$`, which matched a SETTINGS keyword ANYWHERE
// in the text. chevents.Source in Join mode (CH_ENGAGEMENT_READ=join) renders a subquery carrying its
// own `SETTINGS join_algorithm = 'full_sorting_merge'`, so every statement that composed the fragment
// and carried no trailing clause of its own had `, max_execution_time = N` glued onto its last clause
// — a GROUP BY list, a WHERE predicate, an IN list: code 62 (syntax error) or 47 (unknown identifier
// max_execution_time) on every Cerberus read, the day the ingest cut first switched join mode on in
// production (11-10-2026 21:49 UTC). TestEverySourceConsumerExecutesInBothModes (internal/database)
// executes every consumer through this splice, in both modes, as the production dashboard user.
func hasTrailingTopLevelSettings(stmt string) bool {
	depth, settingsAt, n := 0, -1, len(stmt)
	for i := 0; i < n; {
		c := stmt[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			// A string literal or a quoted identifier: backslash escapes and a doubled quote.
			i++
			for i < n {
				if stmt[i] == '\\' {
					i += 2
					continue
				}
				if stmt[i] == c {
					if i+1 < n && stmt[i+1] == c {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		case c == '-' && i+1 < n && stmt[i+1] == '-':
			for i < n && stmt[i] != '\n' {
				i++
			}
			continue
		case c == '/' && i+1 < n && stmt[i+1] == '*':
			if end := strings.Index(stmt[i+2:], "*/"); end >= 0 {
				i += 2 + end + 2
			} else {
				i = n
			}
			continue
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z'):
			j := i + 1
			for j < n && (stmt[j] == '_' || (stmt[j]|0x20 >= 'a' && stmt[j]|0x20 <= 'z') || (stmt[j] >= '0' && stmt[j] <= '9')) {
				j++
			}
			if depth == 0 {
				switch word := stmt[i:j]; {
				case strings.EqualFold(word, "SETTINGS"):
					settingsAt = i
				case strings.EqualFold(word, "SELECT"):
					settingsAt = -1 // a later SELECT (UNION, INSERT … SELECT): that earlier clause is not the last one
				}
			}
			i = j
			continue
		}
		i++
	}
	return settingsAt >= 0
}

// appendMaxExecutionTime splices `max_execution_time = <seconds>` onto stmt's own SETTINGS clause
// (extending one if stmt already carries one at top level, adding one if not) — see
// maxQueryExecutionTimeCeilingSeconds' own doc comment for why this, rather than
// clickhouse.WithSettings, is what actually governs the value ClickHouse enforces. seconds is
// always this package's own already-clamped, already-ceil'd, already-whole-number value
// (chMaxExecutionTimeSeconds) — never request-derived text, so there is nothing here for a
// caller to inject.
func appendMaxExecutionTime(stmt string, seconds int64) string {
	clause := fmt.Sprintf("max_execution_time = %d", seconds)
	if hasTrailingTopLevelSettings(stmt) {
		return stmt + ", " + clause
	}
	return stmt + "\nSETTINGS " + clause
}

// AppendMaxExecutionTime is appendMaxExecutionTime, for tests outside this package that execute a
// statement exactly as this client sends it (internal/database's
// TestEverySourceConsumerExecutesInBothModes).
func AppendMaxExecutionTime(stmt string, seconds int64) string {
	return appendMaxExecutionTime(stmt, seconds)
}

// chDriverAutoInjectBuffer is the clickhouse-go v2 driver's OWN fixed buffer
// (vendor/github.com/ClickHouse/clickhouse-go/v2/context.go's queryOptions():
// `opt.settings["max_execution_time"] = int(time.Until(deadline).Seconds() + 5)`) — reproduced
// here, not guessed, because the fix below depends on its exact value.
//
// 🔴 THE INLINE SETTINGS CLAUSE ALONE IS NOT ENOUGH, measured directly: the driver's own
// auto-injected value is validated against the server's constraint BEFORE the query text (and
// therefore this package's own inline SETTINGS clause) is ever consulted — a bare 60s ctx makes
// the driver send 65, and ClickHouse rejects that assignment outright
// (SETTING_CONSTRAINT_VIOLATION), regardless of what max_execution_time the query text itself
// asks for. clampedExecutionCtx is the second half of the fix: it keeps the ctx handed to the
// ACTUAL driver call far enough from its real deadline that `remaining + 5` can never itself
// exceed maxQueryExecutionTimeCeilingSeconds, so the driver's own auto-injected value always
// clears the constraint — at which point appendMaxExecutionTime's inline clause is free to win on
// EXECUTION (verified separately: ClickHouse honours the query-text SETTINGS clause over the
// protocol-level one once BOTH individually pass the constraint check).
const chDriverAutoInjectBuffer = 5 * time.Second

// chSafeDriverCtxWindow is the largest "remaining" a ctx can carry into a driver call without
// the driver's own auto-injection landmine (chDriverAutoInjectBuffer's own doc comment) pushing
// its value past the server's hard ceiling: maxQueryExecutionTimeCeilingSeconds - 5 = 55s. The
// driver computes `int(seconds + 5)` (truncating, not rounding), so remaining == exactly this
// window still yields int(60.0) == 60, which the constraint allows (<=60, not <60) — no extra
// slop needed.
const chSafeDriverCtxWindow = maxQueryExecutionTimeCeilingSeconds*time.Second - chDriverAutoInjectBuffer

// clampedExecutionCtx derives the ctx actually handed to one driver call (conn.ExecContext,
// conn.QueryContext, c.db.QueryRowContext) from the caller's own ctx: unchanged when its
// deadline is already within chSafeDriverCtxWindow (or it has none), otherwise a new,
// shorter-lived ctx bounded by chSafeDriverCtxWindow. The RETURNED cancel must be deferred —
// context.WithTimeout's own contract — even though its own timer is bounded and harmless if
// skipped; a ctx returned unchanged carries a no-op cancel so every call site can defer
// unconditionally.
//
// This NEVER shortens the caller's own overall budget: the outer ctx (DashboardEngineConfig.
// CHTimeout, applied once in buildDashboardViaClickHouse) still governs how long the WHOLE
// GetDashboardCH/GetDashboardCHFiltered attempt is allowed to run — a derived ctx here only
// protects the one statement it wraps from the driver's own unrelated side effect, and a later
// statement gets its own fresh derivation from whatever the outer ctx's remaining deadline then
// is (chMaxExecutionTimeSeconds' own per-statement recomputation, same pattern).
func clampedExecutionCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	if time.Until(deadline) <= chSafeDriverCtxWindow {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, chSafeDriverCtxWindow)
}

// chMaxExecutionTimeSeconds computes the whole-second, ceil'd, [1, 60]-clamped execution-time cap
// to splice onto every statement this client sends, from ctx's OWN remaining deadline — the
// single source of truth for "how much time is actually left", recomputed per statement rather
// than once per call, so a later setup stage never gets allotted more time than truly remains.
//
// ctx with no deadline, or one already past, returns 0 ("send no clause at all" — the caller
// skips appendMaxExecutionTime entirely, leaving the server's own profile default in force,
// mirroring withQuerySettings' identical zero-means-server-default contract for memory below).
// A real caller (GetDashboardCH, GetDashboardCHFiltered) always has a deadline, because
// internal/api's buildDashboardViaClickHouse always wraps ctx in context.WithTimeout
// (DashboardEngineConfig.CHTimeout) before calling in — the no-deadline case exists for a
// manual-bench or shadow-style caller that deliberately passes a bare context.
func chMaxExecutionTimeSeconds(ctx context.Context) int64 {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	seconds := int64(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxQueryExecutionTimeCeilingSeconds {
		seconds = maxQueryExecutionTimeCeilingSeconds
	}
	return seconds
}

// bindFilterPlaceholders rewrites a chfilter.Compile fragment's "?" positional placeholders (the
// database/sql convention chfilter deliberately uses — see its own doc comment) into this
// client's own ClickHouse named parameters, one {prefixN:String} per occurrence, and returns the
// Named args to append to the call's existing arg list.
//
// Why rewrite at all, rather than pass filter args positionally alongside the Named ones: the
// vendored driver's bind() (bind.go, checkAllNamedArguments) REJECTS a query whose args mix
// driver.NamedValue and plain values — ErrBindMixedParamsFormats — and every other parameter this
// statement binds (site_id, start_date, …) is already Named, so chfilter's own "?" convention can
// only be used here by converting it, never by binding it alongside the rest.
//
// Every chfilter-bound value is a dimension filter value — database.DimensionFilter.Values is
// []string, and chfilter's own rowClauses (contains/not_contains) only ever appends a string
// (pgCompatibleLikePattern's return) — so {name:String} is the one type this ever needs to
// declare; a non-string value is a chfilter contract violation this asserts on rather than
// silently stringifying (fmt.Sprint would mask exactly the kind of bug the exactness contract
// exists to catch).
//
// prefix distinguishes the SAME underlying filterArgs rewritten for TWO different fragments used
// in TWO different statements (chfilter.Compile's own doc comment: "a caller ... must bind args
// TWICE, once per occurrence") — "wf" for the row-level `where` spliced into the setup
// statements' ev CTE, "sf" for the bare `sessionScope` spliced into the `ch_eq_visits` setup
// statement's qualifying-session filter. Both walk filterArgs from index 0 independently, because each fragment renders ALL
// filters' clauses once (Compile's doc comment again), so the two never share a counter.
func bindFilterPlaceholders(fragment string, filterArgs []any, prefix string) (string, []any) {
	if fragment == "" {
		return fragment, nil
	}
	var b strings.Builder
	named := make([]any, 0, len(filterArgs))
	idx := 0
	for _, r := range fragment {
		if r != '?' {
			b.WriteRune(r)
			continue
		}
		if idx >= len(filterArgs) {
			panic(fmt.Sprintf("chdash: filter fragment has more '?' placeholders than bound args (idx=%d, len=%d)", idx, len(filterArgs)))
		}
		v, ok := filterArgs[idx].(string)
		if !ok {
			panic(fmt.Sprintf("chdash: filter arg %d is %T, not string — chfilter contract violation", idx, filterArgs[idx]))
		}
		name := fmt.Sprintf("%s%d", prefix, idx)
		b.WriteString("{" + name + ":String}")
		named = append(named, clickhouse.Named(name, v))
		idx++
	}
	return b.String(), named
}

// namedParams converts database.TodaySinglePassClickHouseParams' plain map into clickhouse-go's
// own driver.NamedValue args — the ONE place in this codebase that imports clickhouse-go's Named
// helper, so internal/database stays driver-agnostic (today_single_pass_ch_sql.go's own doc
// comment on TodaySinglePassClickHouseParams).
func namedParams(in database.TodaySinglePassInput) []any {
	params := database.TodaySinglePassClickHouseParams(in)
	args := make([]any, 0, len(params))
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}
	return args
}

// dropTempTables runs every statement in database.TodaySinglePassClickHouseDropSQL, best-effort
// (a DROP IF EXISTS failing is never fatal to the caller — it is cleanup, not the request).
func dropTempTables(ctx context.Context, conn *sql.Conn) {
	dropTempTablesList(ctx, conn, database.TodaySinglePassClickHouseDropSQL)
}

// dropTempTablesList is dropTempTables over an explicit list (a merging build drops two more).
func dropTempTablesList(ctx context.Context, conn *sql.Conn, stmts []string) {
	for _, stmt := range stmts {
		_, _ = conn.ExecContext(ctx, stmt)
	}
}

// withQuerySettings attaches the per-query memory/thread guard every setup stage AND the final
// query carry (PULSE-236 perf stream, task 2's decoupling) — never the DROP statements above,
// which are cheap, best-effort cleanup that must never itself fail on the very cap it is trying
// to enforce. Each of maxMemoryBytes/maxThreads is now independent, by task 2's own instruction:
// a zero memory cap must not also silently drop the thread cap, as it did before this change.
//
// max_execution_time is deliberately NOT here any more — see maxQueryExecutionTimeCeilingSeconds'
// own doc comment on why clickhouse.WithSettings cannot carry it reliably (clickhouse-go v2's own
// queryOptions() clobbers it based on ctx's deadline) and appendMaxExecutionTime/
// chMaxExecutionTimeSeconds for where it actually goes instead (an inline SQL SETTINGS clause,
// spliced onto each statement at its own call site in GetDashboardCH/GetDashboardCHFiltered).
//
// 🔴 PRODUCTION PROFILE, measured directly against a container running the EXACT production
// `pulse_reader` users.d config (Infra/Kubernetes/workloads/clickhouse/clickhouse.yaml):
// `readonly=1` (production's setting today) rejects BOTH halves of what this engine needs —
// `CREATE TEMPORARY TABLE` outright (`Cannot execute query in readonly mode`, before the grant
// check even runs) and any per-query `SETTINGS` override, including `max_memory_usage`
// (`Cannot modify 'max_memory_usage' setting in readonly mode`) — so the engine as built cannot
// run under today's profile AT ALL, not even unsafely. `readonly=2` plus an explicit
// `GRANT CREATE TEMPORARY TABLE ON *.*` (verified: `readonly=2` alone, no grant, still denies it
// with `ACCESS_DENIED`) allows both; `readonly=2` still refuses to let a query touch the
// `readonly` setting itself, or `max_memory_usage_for_user` at all (even to its own current
// value) — never add either to the settings map below.
func withQuerySettings(ctx context.Context, maxMemoryBytes int64, maxThreads int) context.Context {
	settings := clickhouse.Settings{}
	if maxThreads > 0 {
		settings["max_threads"] = maxThreads
	}
	if maxMemoryBytes > 0 {
		spillBytes := maxMemoryBytes / 2
		settings["max_memory_usage"] = maxMemoryBytes
		settings["max_bytes_before_external_group_by"] = spillBytes
		settings["max_bytes_before_external_sort"] = spillBytes
	}
	if len(settings) == 0 {
		return ctx
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(settings))
}

// daystateDimMergeMaxMemoryCeilingBytes is the pulse_dashboard ClickHouse profile's OWN
// `<constraints><max_memory_usage><max>…</max></max_memory_usage>` ceiling
// (Infra/Kubernetes/workloads/clickhouse/clickhouse.yaml) — the most a per-query
// `max_memory_usage` SETTING may ever request on that profile; a value above it fails every
// query outright with SETTING_CONSTRAINT_VIOLATION, never a graceful downgrade. Already
// ops-approved headroom, not a number this package invents.
const daystateDimMergeMaxMemoryCeilingBytes = 1_450_000_000

// daystateDimMergeMaxMemoryBytes overrides the client's SHARED per-query memory cap
// (c.maxQueryMemoryBytes, config.go's ClickHouseMaxQueryMemoryBytes — 1 GiB by default) for the
// day-state dimension-merge card group specifically (mergeDim), up to the ceiling above — never
// for any other query this client sends.
//
// PULSE-260 review finding: a from-scratch benchmark combining all 12 dimensions into ONE
// `GROUP BY dim, value, parent` scan (internal/analytics/daystatebench/queries.go's own
// dimMergeSQL, used only by the Phase 0 gate test) measured 1.38-1.41 GB for a 30-day range at
// the busiest-site shape — above the shared 1 GiB default. Verified, independently, that this is
// NOT the query the shipped read path issues: daystate_read.go's own dimension loop calls
// daystate.MergeDimSQL ONCE PER DIMENSION (`WHERE d.dim = '<one>'`), never combined — so the real
// per-call aggregation state is bounded by ONE dimension's own distinct-value cardinality, not
// all twelve's summed together, and the two largest standard dimensions (city ~15k, screen
// resolution ~33k distinct values, an internal note
// design.md's own fixture cardinalities) are each well short of all twelve combined. Re-running
// the Phase 0 gate's own all-dims-combined query is therefore the WRONG artifact to size this
// against; it was never re-measured per-dimension against the real shipped SQL (building the
// busiest-site fixture to do so costs real time this pass could not safely spend on a
// resource-contended host).
//
// Raising the per-query cap for this ONE card group, bounded at the SAME ceiling ops already
// approved for every OTHER pulse_dashboard query (no new server-side trust), is accordingly a
// strictly safe hedge regardless of which number turns out right: inert if the real per-dimension
// cost sits well under the shared 1 GiB default (the likely case, per the reasoning above), and
// exactly the needed headroom if a single dimension's own cost is closer to the combined figure
// than this comment assumes. It costs nothing on every cheaper call (ClickHouse does not reserve
// memory it never uses) and can only ever reduce how often this ONE card group falls back to the
// raw ClickHouse/Postgres path on MEMORY_LIMIT_EXCEEDED.
//
// 🔴 UPDATED 07-10-2026 (PULSE-335): the all-dimensions-combined shape IS now shipped, for small
// ranges only — daystate.MergeAllDimsSQL, through mergeAllDims, under this same ceiling — gated by
// daystateOnePassMaxRows (3,500,000 events in range since PULSE-350, 1,000,000 before). The 1.38-1.41 GB measured above for 30 days
// at the busiest-site shape is exactly why it is gated: measured on production, that statement
// cost 171 MiB for the largest site's one closed day (~425k events) and 893 MiB for seven days
// (~2.4M events); larger ranges keep the per-dimension pruned merge this paragraph describes.
//
// 🔴 UPDATED 05-10-2026 (PULSE-293): the last paragraph here used to say an exact candidate-pruned
// rewrite for dims was not possible because `visitors` is exact-merged and non-additive, unlike
// MergePathSQL's purely-additive ranking column. That reasoning held only because `pageviews` (an
// additive, per-row upper bound on `visitors` — a value's visitor count can never exceed its own
// pageview count) was never used to pick candidates for `visitors` itself; merge.go's MergeDimSQL
// now does exactly that (its own doc comment carries the correctness proof), so the memory this
// setting exists to cover is a measured-safe hedge for the worst case — an anti-correlated
// fixture where pruning degenerates to "merge everyone" (MergeDimSQL's own doc comment) — not the
// routine case any more. This is still a capacity knob, not a ranking behaviour: raising it never
// changes which values a response contains, only whether ClickHouse is allowed to finish
// computing them.
func (c *Client) daystateDimMergeMaxMemoryBytes() int64 {
	if c.maxQueryMemoryBytes <= 0 || c.maxQueryMemoryBytes >= daystateDimMergeMaxMemoryCeilingBytes {
		return c.maxQueryMemoryBytes
	}
	return daystateDimMergeMaxMemoryCeilingBytes
}

// GetDashboardCH builds a dashboard over pulse.events on ClickHouse for in, after waiting up to
// watermarkBudget for the CDC watermark to reach snapshotAt (PULSE-236 #943's own snapshotAt — the
// instant internal/api captured BEFORE the Postgres fan-out it is standing in for would have
// started reading). It pins ONE connection for the whole request — ClickHouse TEMPORARY TABLEs
// are connection-scoped, so the four-statement setup sequence
// (database.TodaySinglePassClickHouseSetupSQL) and the final query
// (database.TodaySinglePassClickHouseSQL) must share the same underlying session — and drops its
// own temporary tables BOTH before use (undoing a previous borrower's leftovers, if its cleanup
// never ran: a panic, a cancelled request) and after (leaving the pooled connection clean for
// whichever caller borrows it next).
func (c *Client) GetDashboardCH(ctx context.Context, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration) (dash *database.TodayDashboard, err error) {
	// recordQueryAvailability is the per-query half of the availability signal (the background
	// probe, StartAvailabilityProbe, is the other) — see its own doc comment. Named returns +
	// defer so every one of the early returns below (watermark stale, acquire-connection
	// failure, a setup stage, the final query, the scan) is covered with zero change to the
	// control flow itself.
	defer func() { c.recordQueryAvailability(err) }()

	if in.Imported != nil && in.WantsMinuteSeries() {
		return nil, ErrImportedMergeShape
	}
	// The unfiltered build has nowhere to put an event condition: a caller that reached it with one
	// would answer for every visitor. GetDashboardCHFiltered is the build that honours them.
	if len(in.Events) > 0 {
		return nil, database.ErrEventConditionsNeedFilteredBuild
	}
	if err = c.checkRowGuard(ctx, in.SiteID, in.StartDate, in.EndDate, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}

	conn, connErr := c.db.Conn(ctx)
	if connErr != nil {
		err = fmt.Errorf("chdash: acquire connection: %w", connErr)
		return nil, err
	}
	defer conn.Close()

	args := namedParams(in)
	setupSQL, finalBase, dropSQL := dashboardStatements(in.Imported != nil)
	if in.Imported != nil {
		for k, v := range database.ImportedCHParams(in.Imported) {
			args = append(args, clickhouse.Named(k, v))
		}
	}

	// driverCtx, not bare ctx, is what EVERY statement on this connection actually executes on
	// from here on — INCLUDING the pre-cleanup DROP below, not only the setup/final statements.
	// clampedExecutionCtx's own doc comment explains why: without it, clickhouse-go's own
	// ctx-deadline-based max_execution_time auto-injection can itself exceed the server's
	// constraint at DASHBOARD_CH_TIMEOUT's own 60s ceiling — and this is NOT merely a failed
	// statement: measured directly, a SETTING_CONSTRAINT_VIOLATION on the pre-cleanup DROP (which
	// dropTempTables's error is silently discarded, by design) left the underlying native
	// connection unusable — EVERY later call on the SAME *sql.Conn then failed with
	// "sql: connection is already closed", including the very first setup statement, surfaced as
	// a boot-sequence ERROR log from recordQueryAvailability. The caller's own overall budget is
	// unaffected by this — see clampedExecutionCtx's own doc comment.
	driverCtx, driverCancel := clampedExecutionCtx(ctx)
	defer driverCancel()

	dropTempTablesList(driverCtx, conn, dropSQL)
	defer dropTempTablesList(context.Background(), conn, dropSQL)

	// 🔴 settingsCtx, not bare driverCtx — every setup stage AND the final query below carries
	// the memory/thread guard (withQuerySettings' own doc comment: readonly=2 is the production
	// profile this needs, and it permits exactly this). DROP statements (dropTempTables above)
	// deliberately do NOT get it — best-effort cleanup must never itself fail on the cap it is
	// enforcing for everything else. max_execution_time rides separately, inline on each
	// statement's own text (appendMaxExecutionTime's own doc comment on why), computed from the
	// ORIGINAL ctx (not driverCtx) so it reflects the caller's real remaining budget rather than
	// the artificially-shortened safety window.
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	for i, stmt := range setupSQL {
		if execErr := c.execSetupStage(ctx, settingsCtx, conn, stmt, args...); execErr != nil {
			err = fmt.Errorf("chdash: setup stage %d: %w", i, execErr)
			return nil, err
		}
	}

	finalSQL := finalBase
	if in.WantsMinuteSeries() {
		finalSQL = database.TodaySinglePassClickHouseMinuteSQL
	}
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		finalSQL = appendMaxExecutionTime(finalSQL, secs)
	}
	rows, queryErr := conn.QueryContext(settingsCtx, finalSQL, args...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: query: %w", queryErr)
		return nil, err
	}

	loc := in.Loc
	if loc == nil {
		loc = time.UTC
	}
	dash, scanErr := database.ScanTodaySinglePassRows(rows, in, loc)
	closeErr := rows.Close()
	if scanErr != nil {
		err = fmt.Errorf("chdash: scan: %w", scanErr)
		return nil, err
	}
	if closeErr != nil {
		err = fmt.Errorf("chdash: rows: %w", closeErr)
		return nil, err
	}
	if err = c.applyImported(settingsCtx, dash, in); err != nil {
		return nil, err
	}
	return dash, nil
}

// dashboardStatements returns the setup, final and drop statements of one unfiltered build. A build
// that merges imported history (PUL-17) runs two more setup stages (ch_imp, the request's
// generation's rows; ch_dim_merged) and the merged final statement; every other build runs the
// statements below byte for byte as before.
//
// Rendered per call, never frozen in a package var: the setup's ch_marks stage composes the
// held-session anti-join, which follows CERBERUS_HOLDS_VISIBILITY as NewClient applied it, after
// package init. A frozen copy would keep hiding held sessions after the lever is set to off, so
// imported builds and every other build would disagree during a rollback
// (TestDashboardStatementsFollowHoldsVisibility).
func dashboardStatements(imported bool) (setup []string, finalBase string, drop []string) {
	if imported {
		return database.BuildTodaySinglePassClickHouseImportedSetupSQL(), database.TodaySinglePassClickHouseImportedSQL, database.TodaySinglePassClickHouseImportedDropSQL
	}
	return database.TodaySinglePassClickHouseSetupSQL(), database.TodaySinglePassClickHouseSQL, database.TodaySinglePassClickHouseDropSQL
}

// LateRowCount counts rows in pulse.events (FINAL-deduped, undeleted) for siteID whose event
// `timestamp` falls in [start, end] and whose `created_at` is strictly after `since` — PULSE-236
// gate fixer step 3's "did more rows land after the Postgres build's own snapshot" measurement.
// `created_at` is CDC-replicated verbatim from Postgres `events.created_at`, which
// internal/api/events.go's ingest handler stamps at HTTP-receipt time, not a ClickHouse-side
// INSERT default (api.shadowSkewCreatedAtMargin's own doc comment has the full reasoning for the
// margin a caller should subtract before passing `since`).
//
// 🔑 PULSE-291 review finding 2 (blocker, pulse-backend#1005): the WHERE clause also requires
// `excluded = false AND cerberus_verdict_id IS NULL` — the SAME row-population guard every real
// dashboard statement applies (today_single_pass_ch_sql.go's `ev`/`eq_base` CTEs, buildCHMarksSQL's
// own doc comment; the Postgres leaves share the identical predicate, e.g. stats.go). This count
// feeds ClassifyShadowDiff's shadowDiffWithinMagnitude as an exact ceiling on how big a diff is
// allowed to be before it stops being called "ingest_skew" — so it MUST be scoped to the same row
// population the compared numbers were computed from. `excluded` is set SYNCHRONOUSLY at ingest
// for test-traffic rules (internal/database/billing.go's own doc comment) and retroactively by
// page-rule reprocessing, so a burst of newly-excluded or newly-convicted rows can land inside the
// margin window exactly like a genuine late-arriving row — without this guard, such a burst would
// inflate the late-row ceiling without being able to explain any part of a real diff, letting a
// genuine ClickHouse aggregation bug of a smaller magnitude hide behind it as ingest_skew. Before
// this fix the comment here argued the omission was SAFE because this function only ever fed a
// "safe upper bound" guard elsewhere — true of the ESTIMATE query this package also has, never true
// of this one, which is read as an exact ceiling.
//
// Runs with the SAME per-query settings (withQuerySettings) every dashboard statement carries,
// on its OWN pooled connection — never literally the dashboard query's own connection, which by
// the time a caller has a *database.TodayDashboard back from GetDashboardCH/GetDashboardCHFiltered
// has already been closed (both `defer conn.Close()` before returning). That is harmless here:
// unlike the four-stage TEMPORARY TABLE setup those use, this is a single plain SELECT with no
// connection-scoped state, so it needs no connection affinity for correctness — only the
// settings profile, which this reproduces exactly via the same withQuerySettings helper.
func (c *Client) LateRowCount(ctx context.Context, siteID string, start, end, since time.Time) (int, error) {
	settingsCtx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	row := c.db.QueryRowContext(settingsCtx, `
		SELECT count() FROM pulse.events FINAL
		 WHERE site_id = {site_id:UUID} AND _deleted = 0
		   AND excluded = false`+database.MarkedRowsExcludedCH("")+database.HeldSessionsExcludedCH("", database.HoldsScopeSite)+`
		   AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		   AND created_at > {since:DateTime64(6)}`,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("since", since.UTC()))
	var n int
	if err := row.Scan(&n); err != nil {
		return 0, fmt.Errorf("chdash: late row count: %w", err)
	}
	return n, nil
}

// LateRowCountFiltered is LateRowCount plus a compiled dashboard filter's row-level WHERE
// fragment (api.CompiledDashboardFilter.Where/Args, chfilter.Compile's own "? "-bound output,
// rewritten here onto this client's own named parameters exactly as GetDashboardCHFiltered
// rewrites the identical fragment — bindFilterPlaceholders's own doc comment) — PULSE-291's own
// late-row counter for a FILTERED Track A shadow comparison.
//
// Without this, a filtered surface's shadow comparison would measure late rows for the WHOLE
// site/range regardless of the filter, which can only ever OVER-count relative to the true
// filtered late-row population (filterWhere can only REMOVE rows LateRowCount's own unfiltered
// scan already counted, the identical "safe upper bound" relationship GetDashboardCHFiltered's own
// doc comment states for reusing the unfiltered row-count GUARD on the filtered build path — but
// here the count is not a guard, it is the exact number ClassifyShadowDiff's own
// shadowDiffWithinMagnitude bounds a diff's magnitude BY, so an inflated count would let a bigger,
// REAL mismatch wave itself off as ingest_skew than the filtered comparison could actually
// justify). filterWhere == "" (an unfiltered caller, or a surface with no filters on this request)
// reproduces LateRowCount's own query BYTE FOR BYTE but for formatting — bindFilterPlaceholders
// returns ("", nil) for an empty fragment (its own doc comment), so the appended clause is empty
// and every bound parameter is identical.
//
// Deliberately the SAME base WHERE shape LateRowCount already uses (site_id, _deleted=0,
// excluded/cerberus_verdict_id, timestamp range, created_at > since — PULSE-291 review finding 2,
// pulse-backend#1005: these two guards are no longer omitted here, see LateRowCount's own doc
// comment for why an exact magnitude ceiling cannot safely drop them the way an upper-bound-only
// guard elsewhere in this package can) plus a filter — this is LateRowCount's own population,
// never a DIFFERENT (and narrower, or wider) one, so an unfiltered caller's count is byte-for-byte
// LateRowCount's own.
//
// events are the build's event conditions (nil for none), in the estimate form
// (database.EventConditionsCHEstimate): a skew provenance number needs an upper bound, never an
// exact count, and the estimate form leaves out FINAL and every negated condition.
func (c *Client) LateRowCountFiltered(ctx context.Context, siteID string, start, end, since time.Time, filterWhere string, filterArgs []any, events []database.EventCondition) (int, error) {
	settingsCtx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	if len(events) > 0 {
		evParams := map[string]any{}
		whereSQL += database.EventConditionsCHEstimate(events, siteID, start, end, evParams)
		for k, v := range evParams {
			whereNamed = append(whereNamed, clickhouse.Named(k, v))
		}
	}
	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("since", since.UTC()),
	}, whereNamed...)
	row := c.db.QueryRowContext(settingsCtx, `
		SELECT count() FROM pulse.events FINAL
		 WHERE site_id = {site_id:UUID} AND _deleted = 0
		   AND excluded = false`+database.MarkedRowsExcludedCH("")+database.HeldSessionsExcludedCH("", database.HoldsScopeSite)+`
		   AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		   AND created_at > {since:DateTime64(6)}`+whereSQL,
		args...)
	var n int
	if err := row.Scan(&n); err != nil {
		return 0, fmt.Errorf("chdash: late row count filtered: %w", err)
	}
	return n, nil
}

// GetDashboardCHFiltered is GetDashboardCH plus a compiled dashboard filter (chfilter.Compile's
// three outputs, as api.CompiledDashboardFilter carries them): filterWhere is spliced into the
// setup statements' ev CTE (row-level, feeds every card except entry/exit — see
// buildCHMarksSQL's doc comment) and sessionScope into the SETUP statements' `ch_eq_visits` CTE
// (entry/exit's own qualifying-session population, PULSE-229 — buildCHEqVisitsSQL's doc comment),
// not the final query: both filter fragments are now fully resolved before the final query ever
// runs, which only reads the two already-materialized temporary tables (ch_marks's descendants
// and ch_eq_visits) that resulted. Both fragments are rewritten onto this client's own named
// parameters (bindFilterPlaceholders) rather than bound positionally, because they arrive as
// chfilter's "?"-style fragments and every other parameter here is already Named.
//
// filterArgs is shared, UNCHANGED, between both rewrites: chfilter.Compile's own doc comment
// says where and sessionScope "render the SAME underlying per-filter clauses" and so "consume
// args identically" — there is one filterArgs slice, walked from index 0 once per fragment.
func (c *Client) GetDashboardCHFiltered(ctx context.Context, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filterWhere string, filterArgs []any, sessionScope string) (dash *database.TodayDashboard, err error) {
	// Same per-query availability signal as GetDashboardCH — see its own doc comment.
	defer func() { c.recordQueryAvailability(err) }()

	if in.Imported != nil {
		return nil, ErrImportedMergeShape
	}
	baseArgs := namedParams(in)
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	scopeSQL, scopeNamed := bindFilterPlaceholders(sessionScope, filterArgs, "sf")

	// Event conditions (in.Events; design an internal note
	// §6.2) keep or drop whole visitor-days, so they go where every card reads its rows:
	//   - ch_src, through whereSQL: every card of the build reads its population from it.
	//   - ch_eq_visits, through scopeSQL, when a dimension filter builds that stage: a session qualifies
	//     when it holds a row matching the dimension filter AND is a visitor-day the conditions keep. With
	//     conditions alone the stage is not built: ch_src then holds whole visitor-days, so their entry and
	//     exit pages are read from their own visits, as on an unfiltered page.
	//   - the row guard's estimate, in the estimate form (no FINAL, no guards, a negated condition left
	//     out), which can only over-count.
	// The conditions' parameters are named (ec<i>_…) and carry their own site and range.
	estimateWhere := whereSQL
	if len(in.Events) > 0 {
		evParams := map[string]any{}
		events := database.EventConditionsCH(in.Events, in.SiteID, in.StartDate, in.EndDate, evParams)
		estimateWhere += database.EventConditionsCHEstimate(in.Events, in.SiteID, in.StartDate, in.EndDate, evParams)
		if whereSQL == "" {
			scopeSQL = ""
		} else if scopeSQL != "" {
			scopeSQL = "(" + scopeSQL + ")" + events
		}
		whereSQL += events
		for k, v := range evParams {
			whereNamed = append(whereNamed, clickhouse.Named(k, v))
		}
	}

	// Extra Named args a particular setup statement does not reference are harmless — the same
	// property TodaySinglePassClickHouseParams' own doc comment relies on for the unfiltered
	// five-statement sequence, now also true of whereNamed/scopeNamed. setupArgs carries BOTH:
	// whereNamed for ch_marks' own `ev` CTE and scopeNamed for the sixth setup stage,
	// `ch_eq_visits` (buildCHEqVisitsSQL) — every setup statement binds whichever subset it
	// references. finalArgs is baseArgs alone: sessionScope's own {sfN} placeholders no longer
	// appear in the final query text now that ch_eq_visits is built once during setup rather than
	// inlined there (today_single_pass_ch_sql.go's buildCHEqVisitsSQL doc comment has the measured
	// production cost this split fixes).
	setupArgs := append(append(append([]any{}, baseArgs...), whereNamed...), scopeNamed...)
	finalArgs := append([]any{}, baseArgs...)

	// The row guard (PULSE-297): a filtered build's window-function stages read only the rows of
	// sessions with an admitted row (estimateFilteredRowCountQueryFmt's own doc comment), so it is
	// measured against that population, not the range's unfiltered row count — which used to
	// refuse every filtered multi-day build of a large site however narrow the filter (a
	// single-page filter admitting 0.1 % of a 7-day range was refused against 1.9 M rows). An
	// empty fragment (no row filter at all, or only negated event conditions, which an estimate
	// leaves out) keeps the unfiltered estimate. The per-query memory cap (withQuerySettings)
	// remains the backstop either way.
	if estimateWhere == "" {
		err = c.checkRowGuard(ctx, in.SiteID, in.StartDate, in.EndDate, snapshotAt, watermarkBudget)
	} else {
		err = c.checkRowGuardWith(ctx, in.SiteID, snapshotAt, watermarkBudget, "in the filter's qualifying sessions", func(ctx context.Context) (int64, error) {
			return c.estimateFilteredRowCount(ctx, estimateWhere, setupArgs)
		})
	}
	if err != nil {
		return nil, err
	}

	conn, connErr := c.db.Conn(ctx)
	if connErr != nil {
		err = fmt.Errorf("chdash: acquire connection: %w", connErr)
		return nil, err
	}
	defer conn.Close()

	// driverCtx — same clampedExecutionCtx fix as GetDashboardCH (its own doc comment, including
	// WHY the pre-cleanup DROP below must also run on driverCtx, not bare ctx: a
	// SETTING_CONSTRAINT_VIOLATION there — discarded by dropTempTables, by design — was measured
	// to leave the underlying connection unusable for every statement after it).
	driverCtx, driverCancel := clampedExecutionCtx(ctx)
	defer driverCancel()

	dropTempTables(driverCtx, conn)
	defer dropTempTables(context.Background(), conn)

	// Same memory/thread guard as GetDashboardCH (withQuerySettings' own doc comment) — a
	// filtered build runs the identical setup-stage shape over the identical row population, so
	// it is exactly as capable of exhausting the server as the unfiltered path, and DROP
	// statements above deliberately do not carry it for the same best-effort-cleanup reason.
	// max_execution_time rides inline on each statement's text, same as GetDashboardCH.
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	setupSQL := database.BuildTodaySinglePassClickHouseSetupSQLFiltered(whereSQL, scopeSQL)
	for i, stmt := range setupSQL {
		if execErr := c.execSetupStage(ctx, settingsCtx, conn, stmt, setupArgs...); execErr != nil {
			err = fmt.Errorf("chdash: filtered setup stage %d: %w", i, execErr)
			return nil, err
		}
	}

	finalSQL := database.BuildTodaySinglePassClickHouseFinalQueryOpts(scopeSQL, in.WantsMinuteSeries())
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		finalSQL = appendMaxExecutionTime(finalSQL, secs)
	}
	rows, queryErr := conn.QueryContext(settingsCtx, finalSQL, finalArgs...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: filtered query: %w", queryErr)
		return nil, err
	}

	loc := in.Loc
	if loc == nil {
		loc = time.UTC
	}
	dash, scanErr := database.ScanTodaySinglePassRows(rows, in, loc)
	closeErr := rows.Close()
	if scanErr != nil {
		err = fmt.Errorf("chdash: filtered scan: %w", scanErr)
		return nil, err
	}
	if closeErr != nil {
		err = fmt.Errorf("chdash: filtered rows: %w", closeErr)
		return nil, err
	}
	return dash, nil
}
