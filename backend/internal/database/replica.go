package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * READ-REPLICA ROUTING (PULSE-196, ruling D6 01-10-2026: Today must be exact AND fast).
//
// * Dashboard reads run on postgres-main's hot standby instead of the primary that ingest,
// * billing and every other service write to. Measured on 01-10-2026: the real 21-query
// * Today open for a 10M-pageview/month site passed 63/63 on the replica with >= 50% margin;
// * on the primary the same reads compete with ingest on a node that paused for 1-3 s three
// * times that day. The replica is streamed (lag ~10 ms), so Today stays exact in practice.
//
// * How a query ends up on the replica, and only then:
//  1. the request was marked by WithReadReplica (the authenticated stats routes do this,
//     api.RegisterStatsRoutes);
//  2. a replica pool is configured (DATABASE_READ_URL; absent = routing off, no behaviour
//     change at all) and its last health check passed (reachable, lag <= replicaMaxLag);
//  3. it is a QueryContext/QueryRowContext call whose statement is a plain read: it starts
//     with SELECT, or with WITH and contains no INSERT/UPDATE/DELETE/MERGE. ExecContext,
//     BeginTx, Conn and anything else ALWAYS go to the primary, so a write that happens to run
//     under a marked request can never reach a read-only server.
// * Any doubt routes to the primary: the replica is an optimisation, never a dependency.
//
// * FALLBACK (PULSE-223, incident 02-10-2026 19:10-19:12 UTC): the health check above only
// * flips routing AFTER the fact — on a sudden standby-recovery conflict it was still saying
// * "healthy" while every card query in flight got cancelled, and 26 of them surfaced as an
// * HTTP 500 instead of a slightly slower page. So routing failure is now handled in two
// * places, not one: the periodic checkReplica() keeps steering FUTURE calls away from a bad
// * replica, and QueryContext/QueryRowContext now retry the CURRENT call on the primary the
// * moment the replica fails it, rather than waiting for the next tick to notice.
// *
// * The retry is exactly one hop to the primary, using the caller's own ctx (so it runs on
// * whatever deadline budget is left), and is skipped when:
// *   - the caller's own ctx is already done (ctx.Err() != nil) — that is the caller giving
// *     up, not the replica failing, and spending a primary connection on it serves nobody;
// *   - the call is replica-only (WithReplicaOnly, the dashboard warmer, PULSE-201) — it must
// *     add zero load to the primary even when the replica turns bad mid-pass, so it is left
// *     to fail exactly as it does today;
// *   - the call was never routed to the replica in the first place (nothing to fall back
// *     FROM).
// * Every other error is treated the same way, deliberately coarse: a recovery-conflict
// * cancel, a connection the replica dropped, and a replica-side statement timeout all mean
// * one thing to the caller — the replica could not answer — so classification
// * (classifyReplicaErr) only feeds the pulse_replica_read_fallbacks_total `reason` label, not
// * whether the fallback happens.
// *
// * NOT COVERED: a *sql.Rows that returns a first row successfully and then fails partway
// * through iteration (the replica cancelling a long-running scan after it had already started
// * streaming back results). QueryContext's own error is nil in that case — the failure only
// * shows up later, on rows.Next()/rows.Err() — and by then the caller has already consumed
// * some of the replica's answer, so there is no single corrected response to hand back; retrying
// * would mean re-running the whole query and risks returning a row twice. This is rare for the
// * aggregate, single-statement queries every dashboard card issues (one round trip, one result
// * set, no caller-driven pagination mid-stream) — the 02-10 incident's 26 failures were all
// * caught at QueryContext/QueryRowContext's own return, not mid-iteration. The caller still gets
// * a real error in this case; it is just not retried here.

type replicaCtxKey struct{}

// * WithReadReplica marks ctx so plain reads made with it may be served by the replica.
func WithReadReplica(ctx context.Context) context.Context {
	return context.WithValue(ctx, replicaCtxKey{}, true)
}

func wantsReplica(ctx context.Context) bool {
	v, _ := ctx.Value(replicaCtxKey{}).(bool)
	return v
}

type replicaOnlyCtxKey struct{}

// * ErrReplicaUnavailable is the cause a replica-only call is refused with.
var ErrReplicaUnavailable = errors.New("read replica unavailable for a replica-only read")

// * WithReplicaOnly marks ctx so its reads are served by a HEALTHY replica or not at all
// * (PULSE-201). WithReadReplica alone falls back to the primary whenever the replica is
// * down, which is right for a person waiting on a dashboard and wrong for background work
// * that exists only to keep load OFF the primary: the dashboard warmer runs a 21-query
// * fan-out with relaxed deadlines, and that must never land on the primary because the
// * replica turned unhealthy halfway through a build. Under this mark every call the replica
// * cannot serve (a write, a non-plain read, any read while the replica is unhealthy) gets
// * a context that is already cancelled with ErrReplicaUnavailable as its cause, so
// * database/sql returns before it takes a primary connection.
func WithReplicaOnly(ctx context.Context) context.Context {
	return context.WithValue(WithReadReplica(ctx), replicaOnlyCtxKey{}, true)
}

func wantsReplicaOnly(ctx context.Context) bool {
	v, _ := ctx.Value(replicaOnlyCtxKey{}).(bool)
	return v
}

// * WithoutReadReplica strips a WithReadReplica mark so every later plain read made with ctx
// * goes to the primary, regardless of what an ANCESTOR context set — context.WithValue values
// * are looked up from the most recently attached down, so this `false` shadows an earlier
// * `true` rather than being overridden by it.
// *
// * Built for the dashboard build's OWN retry (PULSE-223 review finding 3,
// * WithBuildLevelFallback below): once a build has decided to re-run entirely on the primary,
// * every one of its queries must actually land there — a retry that merely stopped asking for
// * the replica's HEALTH to matter, but left wantsReplica(ctx) true, would still route to the
// * replica if route() ever changed to not require both.
func WithoutReadReplica(ctx context.Context) context.Context {
	return context.WithValue(ctx, replicaCtxKey{}, false)
}

// * refusedCtx is ctx already cancelled with ErrReplicaUnavailable as its cause.
func refusedCtx(ctx context.Context) context.Context {
	c, cancel := context.WithCancelCause(ctx)
	cancel(ErrReplicaUnavailable)
	return c
}

// * buildFallbackCtxKey is the context key WithBuildLevelFallback stores a *BuildFallbackSignal
// * under.
type buildFallbackCtxKey struct{}

// * BuildFallbackSignal is what WithBuildLevelFallback marks a context with (PULSE-223 review
// * finding 3). A dashboard build is many plain reads issued under ONE context; a replica
// * failure on any one of them must not be retried in place (that is finding 3's bug: a
// * per-query retry mixes a primary-served query into an otherwise replica-served response,
// * i.e. one dashboard built from two different servers' snapshots). Instead dbHandle records
// * the failure here and returns the replica's own error untouched — the BUILD, not the query,
// * owns the decision to retry, and retries ONCE, entirely on the primary.
type BuildFallbackSignal struct {
	failed atomic.Bool
	reason atomic.Value // string, set at most once (the FIRST qualifying failure)
	cancel context.CancelFunc
}

// * WithBuildLevelFallback marks ctx so a replica failure on any plain read made with it:
// *  1. is recorded on the returned signal instead of triggering dbHandle's own per-query
// *     retry-on-primary (see dbHandle.QueryContext/QueryRowContext), and
// *  2. immediately calls cancel — ONCE, on the first qualifying failure — so the build's OTHER
// *     still in-flight replica queries are cancelled right away rather than running out their
// *     full (possibly relaxed) deadlines before the caller ever gets to react.
// *
// * cancel is the caller's own cancel for ctx (or a context derived from it): WithBuildLevelFallback
// * does not create one itself, because the caller (buildDashboard) needs that SAME cancel to
// * guarantee cleanup on every return path regardless of what the build decides.
func WithBuildLevelFallback(ctx context.Context, cancel context.CancelFunc) (context.Context, *BuildFallbackSignal) {
	sig := &BuildFallbackSignal{cancel: cancel}
	return context.WithValue(ctx, buildFallbackCtxKey{}, sig), sig
}

func buildFallbackSignalFrom(ctx context.Context) *BuildFallbackSignal {
	v, _ := ctx.Value(buildFallbackCtxKey{}).(*BuildFallbackSignal)
	return v
}

// * mark records reason as a build-level-fallback-eligible failure and cancels the rest of the
// * build's in-flight queries — but only on the FIRST call: CompareAndSwap means a second (or
// * twentieth) concurrently failing query in the same build neither re-triggers cancel nor
// * overwrites the reason the first failure already recorded.
func (s *BuildFallbackSignal) mark(reason string) {
	if s.failed.CompareAndSwap(false, true) {
		s.reason.Store(reason)
		s.cancel()
	}
}

// * ReplicaFailed reports whether any query under this signal's context hit a replica failure
// * that would otherwise have triggered dbHandle's own per-query fallback. Nil-safe so a caller
// * that built a *BuildFallbackSignal via the zero value (never expected in production, only in
// * a test that does not care) does not need its own nil check.
func (s *BuildFallbackSignal) ReplicaFailed() bool {
	if s == nil {
		return false
	}
	return s.failed.Load()
}

// * Reason is the classifyReplicaErr reason of the failure that first set ReplicaFailed — "other"
// * if, somehow, ReplicaFailed is true but no reason was ever stored (defensive; mark always
// * stores one together with the CompareAndSwap that flips failed).
func (s *BuildFallbackSignal) Reason() string {
	if s == nil {
		return "other"
	}
	if r, ok := s.reason.Load().(string); ok && r != "" {
		return r
	}
	return "other"
}

// * replicaMaxLag: past this the replica is not trusted for "Today" and reads go back to the
// * primary. Dashboard queries are capped at 8-12 s and max_standby_streaming_delay is 30 s, so
// * a healthy replica never legitimately trails by more than a few seconds.
const replicaMaxLag = 30 * time.Second

// * replicaCheckInterval is how often the replica's health is re-measured.
const replicaCheckInterval = 5 * time.Second

// * isPlainRead reports whether a statement is a read the replica may serve. Deliberately
// * conservative: anything it does not recognise is treated as a write.
func isPlainRead(query string) bool {
	q := strings.TrimSpace(query)
	for strings.HasPrefix(q, "--") || strings.HasPrefix(q, "/*") { // leading comments
		if strings.HasPrefix(q, "--") {
			i := strings.IndexByte(q, '\n')
			if i < 0 {
				return false
			}
			q = strings.TrimSpace(q[i+1:])
			continue
		}
		i := strings.Index(q, "*/")
		if i < 0 {
			return false
		}
		q = strings.TrimSpace(q[i+2:])
	}
	upper := strings.ToUpper(q)
	if strings.HasPrefix(upper, "SELECT") {
		return !strings.Contains(upper, "FOR UPDATE") && !strings.Contains(upper, "FOR SHARE") &&
			!strings.Contains(upper, "NEXTVAL(") && !strings.Contains(upper, "SETVAL(")
	}
	if strings.HasPrefix(upper, "WITH") {
		for _, w := range []string{"INSERT ", "UPDATE ", "DELETE ", "MERGE ", "FOR UPDATE", "FOR SHARE", "NEXTVAL(", "SETVAL("} {
			if strings.Contains(upper, w) {
				return false
			}
		}
		return true
	}
	return false
}

// * dbHandle is what getDB() returns: the primary pool with per-call replica routing for
// * plain reads. Its method set matches the *sql.DB methods this package calls, so every
// * `c.getDB().QueryContext(ctx, …)` call site routes without being edited.
type dbHandle struct {
	primary *sql.DB
	c       *Client
}

// * route picks the pool for a read, and the context to run it under: the replica when the
// * call is marked, is a plain read and the replica is healthy; otherwise the primary, except
// * that a replica-only call gets a refused context instead (see WithReplicaOnly).
func (h dbHandle) route(ctx context.Context, query string) (*sql.DB, context.Context) {
	if wantsReplica(ctx) && isPlainRead(query) {
		if r := h.c.healthyReplica(); r != nil {
			return r, ctx
		}
	}
	if wantsReplicaOnly(ctx) {
		return h.primary, refusedCtx(ctx)
	}
	return h.primary, ctx
}

// * readOnlyTx begins a READ ONLY transaction, routed like a plain read (PULSE-224): a healthy
// * replica when ctx is marked (WithReadReplica/WithReplicaOnly), else the primary — except that
// * a replica-only call with no healthy replica is refused (ErrReplicaUnavailable) rather than
// * silently falling back, the same contract WithReplicaOnly already gives every other read.
// *
// * dbHandle.BeginTx (above) does NOT do this: it always goes to the primary, because an
// * ordinary transaction might write. This helper exists for the one caller that is read-only BY
// * CONSTRUCTION (the Today single-pass statement, internal/database/today_single_pass.go) and
// * therefore safe on the hot standby — `BEGIN READ ONLY` is rejected outright if anything inside
// * it attempts a write, so the read-only claim is enforced by Postgres itself, not merely by
// * this helper's own judgment.
func (c *Client) readOnlyTx(ctx context.Context) (*sql.Tx, error) {
	if wantsReplica(ctx) {
		if r := c.healthyReplica(); r != nil {
			return r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		}
		if wantsReplicaOnly(ctx) {
			return nil, ErrReplicaUnavailable
		}
	}
	return c.primaryDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

// * primaryCtx is the context a primary-only call runs under: refused when replica-only.
func primaryCtx(ctx context.Context) context.Context {
	if wantsReplicaOnly(ctx) {
		return refusedCtx(ctx)
	}
	return ctx
}

func (h dbHandle) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db, rctx := h.route(ctx, query)
	rows, err := db.QueryContext(rctx, query, args...)
	if !h.shouldFallBackToPrimary(ctx, db, err) {
		return rows, err
	}
	reason := classifyReplicaErr(err)
	if sig := buildFallbackSignalFrom(ctx); sig != nil {
		// * PULSE-223 review finding 3: a dashboard build owns ITS OWN fallback decision (see
		// * WithBuildLevelFallback) — this call's failure is recorded for the build to act on,
		// * never retried here, which is exactly what would mix a primary-served query into an
		// * otherwise replica-served response.
		sig.mark(reason)
		return rows, err
	}
	if !h.c.TryAcquireReplicaFallbackBudget() {
		// * PULSE-223 review finding 2: fail fast with the replica's OWN error rather than queue
		// * for a primary connection ingest may need more than this read does.
		h.c.RecordReplicaFallbackRefused(reason)
		return rows, err
	}
	defer h.c.ReleaseReplicaFallbackBudget()
	h.c.RecordReplicaFallback(reason, err)
	return h.primary.QueryContext(ctx, query, args...)
}

func (h dbHandle) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	db, rctx := h.route(ctx, query)
	row := db.QueryRowContext(rctx, query, args...)
	if !h.shouldFallBackToPrimary(ctx, db, row.Err()) {
		return row
	}
	reason := classifyReplicaErr(row.Err())
	if sig := buildFallbackSignalFrom(ctx); sig != nil {
		sig.mark(reason)
		return row
	}
	if !h.c.TryAcquireReplicaFallbackBudget() {
		h.c.RecordReplicaFallbackRefused(reason)
		return row
	}
	defer h.c.ReleaseReplicaFallbackBudget()
	h.c.RecordReplicaFallback(reason, row.Err())
	return h.primary.QueryRowContext(ctx, query, args...)
}

// * shouldFallBackToPrimary reports whether a QueryContext/QueryRowContext call that was
// * routed to db should be retried on the primary. ctx is the CALLER's original context (not
// * the possibly-rewritten one route() ran the call under), because only the caller's own
// * cancellation is grounds to give up instead of retrying.
func (h dbHandle) shouldFallBackToPrimary(ctx context.Context, db *sql.DB, err error) bool {
	if err == nil || db == h.primary || wantsReplicaOnly(ctx) {
		return false
	}
	return ctx.Err() == nil
}

// * classifyReplicaErr maps a replica-read failure to a pulse_replica_read_fallbacks_total
// * `reason`. See the FALLBACK note above: this only labels the metric, it never decides
// * whether the fallback happens.
func classifyReplicaErr(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "40001" && strings.Contains(pqErr.Message, "conflict with recovery") {
		return "recovery_conflict"
	}
	if errors.Is(err, driver.ErrBadConn) || strings.Contains(err.Error(), "expected ReadyForQuery") {
		return "connection"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return "connection"
	}
	return "other"
}

// * RecordReplicaFallback logs and counts one replica-read fallback (a per-query retry outside
// * a dashboard build, or a dashboard build's OWN single build-level retry —
// * WithBuildLevelFallback), and nudges the health check so routing learns the replica is bad
// * before the next periodic tick (up to replicaCheckInterval later) rather than keep sending
// * traffic there in the meantime. No query text or args in the log — pq.Error's Error() carries
// * only the server's message (e.g. "pq: canceling statement due to conflict with recovery"),
// * never the statement. Exported: internal/api's buildDashboard calls this directly for its
// * build-level retry (PULSE-223 review finding 3), so the two paths can never diverge on what
// * counts, logs or nudges.
func (c *Client) RecordReplicaFallback(reason string, err error) {
	metrics.ReplicaReadFallbacks.WithLabelValues(reason).Inc()
	if shouldWarnReplica("fallback:"+reason, time.Now()) {
		slog.Warn("replica read failed; retried on the primary", "reason", reason, "error", err)
	}
	c.nudgeReplicaHealth()
}

// * RecordReplicaFallbackRefused counts a fallback that was REFUSED because the pod-wide
// * budget (TryAcquireReplicaFallbackBudget) was exhausted: the caller got the replica's own
// * error back immediately instead of adding another connection to the primary. The replica
// * still failed — same underlying signal RecordReplicaFallback nudges on — so this nudges
// * health too.
func (c *Client) RecordReplicaFallbackRefused(reason string) {
	metrics.ReplicaFallbackRefused.WithLabelValues(reason).Inc()
	if shouldWarnReplica("refused:"+reason, time.Now()) {
		slog.Warn("replica read failed and the fallback budget is exhausted; returning the replica's own error instead of retrying", "reason", reason)
	}
	c.nudgeReplicaHealth()
}

// * replicaWarnWindow bounds how often ONE (outcome, reason) pair's WARN repeats (PULSE-223
// * review, minor finding 5). pulse_replica_read_fallbacks_total / pulse_replica_fallback_refused_total
// * count every event EXACTLY — "fast AND exact" — but a replica outage makes every concurrent
// * dashboard read hit the same failure at once, and a WARN per occurrence floods the log store
// * with an identical line dozens of times a second while saying nothing a human did not already
// * know from the first one. A var, not a const, so a test can shrink it instead of sleeping out
// * a real 10s.
var replicaWarnWindow = 10 * time.Second

// * replicaLastWarnAt tracks, per (outcome, reason) key, the unix-nano instant its WARN was last
// * allowed to print. The CompareAndSwap in shouldWarnReplica is the SAME shape as
// * replicaRecheckInFlight's (nudgeReplicaHealth): it is what lets exactly one of many
// * concurrent callers win the right to log. Unlike that flag, no background goroutine resets
// * it — the next caller simply finds the window has elapsed on its own.
var replicaLastWarnAt sync.Map // key string -> *atomic.Int64 (unix nano)

// * shouldWarnReplica reports whether the caller may print a WARN for key right now — at most
// * once per replicaWarnWindow. The retry loop is a standard lock-free "only the CAS winner
// * proceeds" pattern: a caller that loses the race against a fresher `prev` simply re-checks
// * against the value that beat it, rather than retrying against its own now-stale read.
func shouldWarnReplica(key string, now time.Time) bool {
	v, _ := replicaLastWarnAt.LoadOrStore(key, new(atomic.Int64))
	last := v.(*atomic.Int64)
	nowNano := now.UnixNano()
	for {
		prev := last.Load()
		if nowNano-prev < replicaWarnWindow.Nanoseconds() {
			return false
		}
		if last.CompareAndSwap(prev, nowNano) {
			return true
		}
	}
}

// * replicaFallbackBudget bounds how many fallback-to-primary attempts may run AT ONCE,
// * pod-wide (PULSE-223 review, major finding 2). The metric above stays exact regardless of
// * this budget, but during a full replica outage EVERY in-flight dashboard read would
// * otherwise retry on the primary simultaneously, and the primary pool is
// * DB_MAX_OPEN_CONNS=12 per pod in production — the SAME pool ingest's synchronous writes
// * depend on (IngestQueryTimeout, timeout.go) and that the dashboard warmer is deliberately
// * forbidden from ever touching (WithReplicaOnly). Four leaves 8 of 12 connections for ingest
// * and everything else even in the worst case, while still letting several concurrent
// * dashboard reads succeed via fallback instead of ALL of them failing outright the moment the
// * replica goes down.
const replicaFallbackBudget = 4

// * fallbackSem lazily creates (once) the Client's own replicaFallbackBudget-sized semaphore —
// * same &Client{}-literal-safety reason as closeContext (client.go).
func (c *Client) fallbackSem() chan struct{} {
	c.fallbackSemOnce.Do(func() {
		c.fallbackSemCh = make(chan struct{}, replicaFallbackBudget)
	})
	return c.fallbackSemCh
}

// * TryAcquireReplicaFallbackBudget makes a NON-BLOCKING attempt to reserve one of the
// * pod-wide replicaFallbackBudget slots a read falling back from the replica to the primary
// * may use. false means the budget is fully spent: the caller must fail fast with the
// * replica's own error (RecordReplicaFallbackRefused) rather than queue for a primary
// * connection.
func (c *Client) TryAcquireReplicaFallbackBudget() bool {
	select {
	case c.fallbackSem() <- struct{}{}:
		return true
	default:
		return false
	}
}

// * ReleaseReplicaFallbackBudget returns a slot reserved by a successful
// * TryAcquireReplicaFallbackBudget call. Callers must call it exactly once per successful
// * acquire (typically via defer).
func (c *Client) ReleaseReplicaFallbackBudget() {
	<-c.fallbackSem()
}

// * nudgeReplicaHealth triggers an immediate, deduplicated replica health re-check. A single
// * fallback already proved the replica could not answer; there is no reason to wait out the
// * rest of replicaCheckInterval to find that out a second way, and deduping means a
// * dashboard's 21-query fan-out hitting the same dying replica triggers one re-check, not 21.
// *
// * Review follow-up (PULSE-223, minor): the goroutine runs under closeContext() — a
// * Client-owned context Close() cancels — and is tracked by recheckWG, which Close() waits on.
// * Before this it ran on a bare context.Background(), so a Client (or a test) that was torn
// * down while a nudge was still in flight left the goroutine running past its own lifetime,
// * racing whatever the test closed next (reproduced: the fallback tests' t.Cleanup closing the
// * fake replica pool while this goroutine was still calling QueryRowContext on it).
func (c *Client) nudgeReplicaHealth() {
	if !c.replicaRecheckInFlight.CompareAndSwap(false, true) {
		return
	}
	c.recheckWG.Add(1)
	go func() {
		defer c.recheckWG.Done()
		defer c.replicaRecheckInFlight.Store(false)
		c.checkReplica(c.closeContext())
	}()
}

func (h dbHandle) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return h.primary.ExecContext(primaryCtx(ctx), query, args...)
}

func (h dbHandle) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return h.primary.BeginTx(primaryCtx(ctx), opts)
}

func (h dbHandle) Conn(ctx context.Context) (*sql.Conn, error) {
	return h.primary.Conn(primaryCtx(ctx))
}

func (h dbHandle) PingContext(ctx context.Context) error { return h.primary.PingContext(ctx) }

func (h dbHandle) Stats() sql.DBStats { return h.primary.Stats() }

func (h dbHandle) Close() error { return h.primary.Close() }

// * The context-free *sql.DB methods (used by tests and a few jobs) always use the primary.
func (h dbHandle) Exec(query string, args ...any) (sql.Result, error) {
	return h.primary.Exec(query, args...)
}

func (h dbHandle) Query(query string, args ...any) (*sql.Rows, error) {
	return h.primary.Query(query, args...)
}

func (h dbHandle) QueryRow(query string, args ...any) *sql.Row {
	return h.primary.QueryRow(query, args...)
}

func (h dbHandle) Begin() (*sql.Tx, error) { return h.primary.Begin() }

func (h dbHandle) Prepare(query string) (*sql.Stmt, error) { return h.primary.Prepare(query) }

func (h dbHandle) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return h.primary.PrepareContext(primaryCtx(ctx), query)
}

func (h dbHandle) Ping() error { return h.primary.Ping() }

// * ReplicaHealthy reports whether a replica pool is configured and its last health
// * check passed. Exported for a caller that must gate its OWN behaviour on replica
// * health without routing a query through it — the dashboard warmer (PULSE-201) must
// * add zero load to the primary, so it checks this before doing anything else in a
// * pass rather than discovering the primary is all it has mid-build.
func (c *Client) ReplicaHealthy() bool {
	return c.healthyReplica() != nil
}

// * healthyReplica returns the replica pool when one is configured and its last check passed.
func (c *Client) healthyReplica() *sql.DB {
	if !c.replicaHealthy.Load() {
		return nil
	}
	return c.replicaPtr.Load()
}

// * SetReadReplica opens (or replaces, or with "" removes) the replica pool. Called at boot and
// * on every credential rotation, so the replica always uses the same rotated credentials as
// * the primary. A replica that cannot be opened is logged and left off: never fatal.
func (c *Client) SetReadReplica(readURL string) {
	if readURL == "" {
		c.replicaURL.Store(nil)
		if old := c.replicaPtr.Swap(nil); old != nil {
			c.replicaHealthy.Store(false)
			go closeAfterGrace(old)
			slog.Info("read replica routing OFF (DATABASE_READ_URL not set)")
		}
		return
	}
	c.replicaURL.Store(&readURL)
	maxOpen, maxIdle := 10, 5
	if c.config != nil && c.config.DBReadMaxOpenConns > 0 {
		maxOpen, maxIdle = c.config.DBReadMaxOpenConns, c.config.DBReadMaxIdleConns
	}
	// * Credentials rotate every 15 minutes and each rotation creates a NEW role on the primary;
	// * the standby learns it by replication (milliseconds). A pod that reloads inside that
	// * window can fail its first login, so the open is retried briefly; if it still fails, the
	// * health loop retries with the latest URL (reopenIfNeeded). Reads use the primary meanwhile.
	var db *sql.DB
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if db, err = openPool(readURL, maxOpen, maxIdle); err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		c.replicaHealthy.Store(false)
		slog.Error("read replica unavailable; dashboard reads stay on the primary", "error", err)
		return
	}
	old := c.replicaPtr.Swap(db)
	c.applyDrain(db) // after the swap, as in Reconnect
	c.checkReplica(context.Background())
	if old != nil {
		go closeAfterGrace(old)
	}
	slog.Info("read replica routing ON", "max_open_conns", maxOpen, "healthy", c.replicaHealthy.Load())
}

// * SetReadReplicaFromDB wires an already-configured *sql.DB as the healthy read replica pool
// * directly, bypassing SetReadReplica's own dial/retry/health-check dance — mirrors
// * NewClientFromDB's role for the primary pool. For a test that needs precise control over the
// * replica pool itself (its own connection limit, its own session-level statement_timeout) that
// * SetReadReplica's config-driven defaults do not expose.
func (c *Client) SetReadReplicaFromDB(db *sql.DB) {
	c.replicaPtr.Store(db)
	c.replicaHealthy.Store(true)
}

func closeAfterGrace(db *sql.DB) {
	time.Sleep(10 * time.Second)
	_ = db.Close()
}

// * checkReplica measures the replica once: reachable, and (when it is a standby) replaying
// * within replicaMaxLag. The result gates every routed read until the next check.
func (c *Client) checkReplica(ctx context.Context) {
	r := c.replicaPtr.Load()
	if r == nil {
		c.replicaHealthy.Store(false)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var inRecovery bool
	var lagSeconds sql.NullFloat64
	err := r.QueryRowContext(ctx,
		`SELECT pg_is_in_recovery(), EXTRACT(EPOCH FROM (now() - pg_last_xact_replay_timestamp()))`).
		Scan(&inRecovery, &lagSeconds)
	healthy := err == nil
	if healthy && inRecovery && lagSeconds.Valid && lagSeconds.Float64 > replicaMaxLag.Seconds() {
		healthy = false
	}
	if was := c.replicaHealthy.Swap(healthy); was != healthy {
		slog.Warn("read replica health changed", "healthy", healthy, "error", err, "lag_seconds", lagSeconds.Float64)
	}
}

// * reopenIfNeeded re-opens the replica pool with the latest URL when it is missing or
// * unhealthy, at most once per replicaReopenInterval.
func (c *Client) reopenIfNeeded() {
	u := c.replicaURL.Load()
	if u == nil || *u == "" || c.replicaHealthy.Load() {
		return
	}
	now := time.Now().Unix()
	last := c.replicaReopenAt.Load()
	if now-last < int64(replicaReopenInterval.Seconds()) || !c.replicaReopenAt.CompareAndSwap(last, now) {
		return
	}
	c.SetReadReplica(*u)
}

const replicaReopenInterval = 30 * time.Second

// * RunReplicaHealth re-checks the replica every replicaCheckInterval until ctx is done.
func (c *Client) RunReplicaHealth(ctx context.Context) {
	t := time.NewTicker(replicaCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.checkReplica(ctx)
			c.reopenIfNeeded()
		}
	}
}
