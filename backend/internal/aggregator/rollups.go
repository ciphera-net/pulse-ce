package aggregator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/lib/pq"
)

// Day-kind labels for pulse_rollup_write_duration_seconds (internal/metrics/rollup_metrics.go) —
// named here, once, so RollupWriter and WriteKindRollupRange cannot spell a label differently.
const (
	DayKindToday    = "today"
	DayKindClosed   = "closed"
	DayKindDirty    = "dirty"
	DayKindBackfill = "backfill"
	// DayKindDefinition (PUL-97): a funnels day rewritten for the funnels created or changed after it alone.
	DayKindDefinition = "definition"
)

// rollupWorkMem and rollupStatementTimeout are the per-transaction resource bounds every
// dashboard-rollup write runs under (PULSE-182 fix-round, 01-10-2026 — decisions 1 and 5). Both
// are SET LOCAL, inside the SAME transaction the advisory lock below is taken in, so they apply
// ONLY to this one write's connection and revert automatically at COMMIT/ROLLBACK — none of
// postgres-main's other up to 100 connections is ever touched.
//
// rollupWorkMem=64MB, justified against production's 2 GiB pod / 512MB shared_buffers / 100
// max_connections (the estate's documented production facts) and the measured cost at the trial-floor scale:
// review:perf's EXPLAIN (ANALYZE, BUFFERS) on the 'page' dimension at a 400k-pageview/159,991-
// visit synthetic day found a 24MB HashAggregate AND a 24MB external-merge Sort spilling to disk
// under the server DEFAULT (4MB) — two concurrent spilling nodes in the SAME query. 64MB holds
// either of those with room to spare. At MOST rollupMaxConcurrentWriters (2) writers run at once
// (rollup_writer.go), and a realistic worst case of a handful (say 4) of simultaneously-active
// hash/sort nodes within ONE writer's own statement (a GROUP BY feeding a DISTINCT feeding an HLL
// aggregate transition state, for the highest-cardinality dimension) puts the add-on at roughly
// 2 writers × 4 nodes × 64MB ≈ 512MB on top of the 512MB shared_buffers — comfortably inside the
// 2 GiB pod, with the other ~98 connections' work_mem untouched because SET LOCAL cannot leak to
// them. See the PULSE-182 fix-round report for the 530k-pageview/day timing this was measured
// against.
// 🔴 PER PROCESS, NOT ESTATE-WIDE (A5, PULSE-182 fix-round w3). rollupMaxConcurrentWriters (2,
// rollup_writer.go) bounds how many writers run at once INSIDE ONE pulse-backend REPLICA — it is
// a Go-level semaphore, not a cluster-wide one. RollupWriter's own distributed Redis lock
// (NewRollupWriterWithLock) is what keeps only ONE replica's writer loop active at a time in the
// ordinary case, so the arithmetic above (2 writers x a handful of in-statement hash/sort nodes x
// 64MB) is the steady-state add-on. When Redis coordination is UNAVAILABLE, runWithLock's
// Acquire failure path does not retry into a degraded single-instance mode — but a Redis outage
// is also the one time NewRollupWriter's own no-lock fallback (single-instance mode, used in
// tests and when no distributed.Lock is configured at all) matters operationally: every replica
// that is running without a successfully-acquired lock runs its OWN independent pass, so the
// true worst case is rollupMaxConcurrentWriters x REPLICA COUNT, not x1 — 2 x 2 replicas = 4
// concurrent writers today, ~1 GiB of transient work_mem headroom against the 2 GiB pod. Size any
// future rollupWorkMem/rollupMaxConcurrentWriters change against THAT product, not against a
// single replica's own cap.
const rollupWorkMem = "64MB"

// 🔴 THE ARITHMETIC ABOVE ONLY HOLDS WITH THESE TWO BOUNDS (production OOM, 01-10-2026 23:41 UTC).
// work_mem is not the most one hash or sort node can use. Two server settings multiply it:
// hash_mem_multiplier (2.0, PostgreSQL's default since 15) lets every HASH node take twice
// work_mem, and a parallel plan gives EACH of its workers (max_parallel_workers_per_gather = 2,
// the default) its own allowance per node. Unbounded, one writer statement could use
// 4 nodes x 128MB x 3 processes ~ 1.5GB, and two writers ~ 3GB: past the 2 GiB pod on their
// own. On 01-10 at 23:41:15 the primary's container reached its 2 GiB limit (working set
// 2,047 MiB; 21 long-lived pulse connections already held ~660 MiB of private memory, beside
// 512 MB of shared buffers) while a parallel rollup write for a 10M-pageview site was spilling
// hash batches; the kernel OOM-killed the container, CNPG failed over, and ingest lost 584
// engagement updates and one 2-event batch in 37 s. A backend also keeps most of the memory a
// big statement used for the rest of its connection's life (the allocator does not hand it back),
// so an unbounded write raises the primary's baseline, not only its peak.
// rollupHashMemMultiplier = 1 and rollupMaxParallelWorkers = 0 make "2 writers x a handful of
// nodes x 64MB" the true ceiling. The cost is wall-clock: the writer runs single-process. It is
// a background job whose due rule already scales with its own build time (rollup_writer.go).
const (
	rollupHashMemMultiplier  = "1"
	rollupMaxParallelWorkers = "0"
)

// setWriterMemoryBounds applies the writer's memory ceiling to tx, SET LOCAL so it reverts at
// COMMIT/ROLLBACK and never reaches the pool's other connections. Every rollup writer path calls
// it; setting work_mem alone is not a bound (see rollupHashMemMultiplier above).
func setWriterMemoryBounds(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range []string{
		`SET LOCAL work_mem = '` + rollupWorkMem + `'`,
		`SET LOCAL hash_mem_multiplier = ` + rollupHashMemMultiplier,
		`SET LOCAL max_parallel_workers_per_gather = ` + rollupMaxParallelWorkers,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// rollupStatementTimeout bounds a SINGLE statement — it is Postgres's per-statement timeout, not a
// transaction-wide one, so it is the cost of the single WORST dimension write within one
// WriteRollupForDay call that this has to stay above, not the sum of all of them. It exists so a
// pathological day — a dimension-cardinality blow-up no fixture has exercised — fails LOUDLY and
// releases its snapshot and its advisory lock, instead of holding one open against postgres-main's
// shared pool indefinitely.
//
// Measured basis (PULSE-182 fix-round, 01-10-2026), two independent data points:
//   - review:perf measured 46.9s WALL-CLOCK for the WHOLE write (temp tables + all ~20 dimensions)
//     at 400k pageviews/159,991 visits, under the server's then-current DEFAULT work_mem (4MB),
//     with real disk spills on two dimensions. This file's own rollupWorkMem (64MB) should reduce
//     that, not increase it, by removing the spill overhead review:perf's own EXPLAIN identified.
//   - Re-measured directly against this exact code (WriteRollupForDay, rollupWorkMem=64MB) on a
//     synthetic 150k-pageview/60k-visit/2,000-path day: 58.8s TOTAL transaction wall-clock (50k
//     pageviews measured 33.0s on the same run of hardware — sub-linear, consistent with a large
//     fixed per-statement-count overhead dominating at this scale). That measuring environment
//     (a local Docker container on commodity laptop hardware with a virtualized filesystem) is
//     NOT representative of postgres-main's dedicated node and reads meaningfully slower per row
//     than review:perf's own target-matching numbers above — so these two figures bracket the
//     likely range rather than pin it exactly. A naive linear extrapolation of the second point to
//     530k pageviews puts the WHOLE transaction (not one statement) at roughly 155-160s on that
//     same slow hardware; the single most expensive statement within it (page/referrer, the
//     highest-cardinality dimensions) was a minority fraction of that total in every run observed.
//
// 180s is set with real margin above the slower of the two readings even taken as if it applied to
// one statement rather than the whole transaction — so no single dimension write at the stated
// 350k-530k/day ceiling should approach it in normal operation, on hardware considerably slower
// than postgres-main's own; only a shape the fixtures never tested should ever trip it. Re-measure
// against postgres-main itself (or an equivalent node) before trusting this to the single digit.
//
// ⚠️ BOTH figures above (46.9s, 58.8s/33.0s) PREDATE `4655ce00` (PULSE-182 fix-round, "add the
// hourly writer"), which added writeDashboardHourly's own GROUP BY pass to the SAME transaction
// this timeout bounds, and PULSE-182 integration's unchanged-row guard (which changes per-write
// COST, not measured wall-clock on a fixture that was already cold — every INSERT in this package
// still runs, the guard only skips the final UPDATE when nothing moved). Neither changed the
// reasoning above (one more small GROUP BY over an already-materialised row set is cheap, per
// writeDashboardHourly's own doc comment; a day whose numbers are steady costs LESS after the
// guard, never more) — but the two NUMBERS quoted were never re-measured after either change, so
// treat them as directional, not current, until they are.
//
// RE-MEASURED 02-10-2026 (round-3 review PS-5) on the 10M load-test fixture (2 CPUs, 2 GiB,
// ~440k pageviews and ~130k distinct page paths per day), with this round's extra per-row work
// (page timing columns, entry bounce, hourly scroll/visible, visitor_month_presence) AND the
// writer's memory bounds (work_mem 64MB, hash_mem_multiplier 1, no parallel workers): one whole
// day, all three kinds, took 19.8 / 32.4 / 37.7 s (for 09-30 / 09-20 / 09-10), against 14.8 /
// 27.5 / 29.5 s before the round. That is the WHOLE transaction set for the day, so no single
// statement came near 180s.
const rollupStatementTimeout = "180s"

// rollupLockTimeout bounds how long ONE writer waits to acquire the per-(site, date, kind)
// advisory lock below before giving up — set, like rollupStatementTimeout, inside the SAME
// transaction and BEFORE the lock-acquiring statement (A1, PULSE-182 fix-round w3). It is
// deliberately its own setting rather than relying on rollupStatementTimeout alone to bound the
// wait: a lock-contention failure (Postgres error 55P03, "lock not available") and a
// genuinely-slow-query failure (57014, "query canceled") are different operational signals, and
// giving the lock wait its own (shorter) budget makes a stuck writer fail with the right one.
// Bounded <= rollupStatementTimeout, with margin, so a write that DOES get the lock still has the
// full statement budget available for its own work afterward — lock_timeout only governs time
// spent WAITING, never time spent holding the lock and working.
const rollupLockTimeout = "150s"

// ══════════════════════════════════════════════════════════════════════════
// Rollup kind registry (PULSE-182 W/V/F lane contract, 01-10-2026).
// ══════════════════════════════════════════════════════════════════════════
// A "kind" is one rollup product sharing this file's loop shell — the lock, the resource bounds,
// the rollup_state due-list/dirty-marking bookkeeping and the compare-and-clear — while owning
// its OWN tables and its OWN per-site-day writer. 'funnels' registers its own in its own file, per
// lanes-contract.md, and is the one kind left: 'visits' went with visit_rollup (09/10-10-2026) and
// 'dashboard' with dashboard_daily (PUL-17 Phase 2, migration 242, which also deletes its
// rollup_state rows). A retired kind's leftover rollup_state rows are inert anyway, because the
// writer reads the rows of registered kinds only (rollupKindsArg). Nothing but the shared shell is
// shared: two kinds for
// the SAME (site, date) take DISTINCT advisory locks (the kind is part of the lock key) and are
// independent rows in rollup_state, so one kind's slow write never blocks another's for the same
// site-day.
type RollupKind string

// RollupKindWriter is one kind's per-site-day writer: given an OPEN transaction that has already
// taken this (kind, site, date)'s advisory lock and set the shared resource bounds, it writes
// (and, if the kind needs one, prunes) that kind's own rows for exactly this site-local day.
// Idempotent: calling it twice for the same (site, date) replaces that day's rows exactly.
type RollupKindWriter func(ctx context.Context, tx *sql.Tx, siteID string, dayStart, dayEnd time.Time) error

// rollupKindRegistry and rollupKindOrder are the single source of truth for which kinds exist.
// rollupKindOrder is separate from the map because map iteration order is randomised and the
// due-list builder (rollup_writer.go) needs a stable, deterministic order to walk for tests to
// pin against. RegisterRollupKind is the only way to add to either, and nothing removes an entry
// at runtime — see its own doc comment for the test-only exception.
var (
	rollupKindRegistry = map[RollupKind]RollupKindWriter{}
	rollupKindOrder    []RollupKind
)

// RegisterRollupKind adds a new rollup kind to the registry that the writer loop's due-list and
// every dirty-marking call site range over (rollup_writer.go's buildDueList, MarkRollupsDirtyForRange,
// markConvictionDirtyRollups) — called once, typically from an `init()` in the kind's own file
// (lanes-contract.md: V's and F's own files, at integration). It panics on a duplicate kind: a
// silent second registration would make the first writer's rows unreachable from the due list
// without anyone noticing, which is worse than failing loudly at process start.
func RegisterRollupKind(kind RollupKind, writer RollupKindWriter) {
	if _, exists := rollupKindRegistry[kind]; exists {
		panic("aggregator: rollup kind already registered: " + string(kind))
	}
	rollupKindRegistry[kind] = writer
	rollupKindOrder = append(rollupKindOrder, kind)
}

// RegisteredRollupKinds returns every registered kind, in registration order — the due-list
// builder and the dirty-marking batch statements both range over exactly this.
func RegisteredRollupKinds() []RollupKind {
	out := make([]RollupKind, len(rollupKindOrder))
	copy(out, rollupKindOrder)
	return out
}

// rollupKindsArg is every registered kind as a Postgres text[] argument — the filter on every
// writer-side read of rollup_state (rollup_writer.go: loadRollupStates, loadDirtyRollupStates,
// oldestDirtySeconds). rollup_state is shared by kind, and a kind whose writer is retired leaves
// rows behind until a migration deletes them: read unfiltered, a leftover DIRTY row would be due on
// every pass, fail WriteKindRollupForDay as an unregistered kind (counted on
// pulse_rollup_write_failures_total each time) and hold pulse_rollup_oldest_dirty_seconds up
// forever. Filtered, it is invisible to the writer from the deploy that unregisters the kind.
func rollupKindsArg() any {
	names := make([]string, len(rollupKindOrder))
	for i, k := range rollupKindOrder {
		names[i] = string(k)
	}
	return pq.Array(names)
}

// lockKeyForKind matches lanes-contract.md's key shape exactly: 'pulse:rollup:<kind>:<site>:<date>'.
func lockKeyForKind(kind RollupKind, siteID, date string) string {
	return "pulse:rollup:" + string(kind) + ":" + siteID + ":" + date
}

// ErrRollupDayFrozen is what WriteKindRollupForDay returns, without writing, for a day that starts
// before the site's retention cutoff (database.EventsRetentionCutoff): the day's stored rollups are
// all that remain of it and are left as they are. Callers treat it as "nothing to do", never as a
// failure.
var ErrRollupDayFrozen = errors.New("rollup day is past the site's retention cutoff and is frozen")

// WriteKindRollupForDay is the kind-generic entry point (PULSE-182 lane contract): it is the ONE
// function that ever writes a rollup_state row or takes a rollup advisory lock — the
// RollupWriter's own due-list (rollup_writer.go), WriteKindRollupRange's backfill loop below, and
// every equivalence test all call this and nothing else, which is what decision 1 (PULSE-182
// fix-round) means by "every caller goes through the same function": a second writer for the
// IDENTICAL (kind, site, date) always waits on the advisory lock below rather than racing this
// one's snapshot or its prune.
//
// Each kind's own writer owns its source reads (funnels: funnels_rollup.go). The dashboard kind's
// one raw-events pass per population (the rollup_src temp tables) went with dashboard_daily, PUL-17
// Phase 2.
func WriteKindRollupForDay(ctx context.Context, db *database.Client, kind RollupKind, siteID string, startDate, endDate time.Time, dayKind string) (time.Duration, error) {
	start := time.Now()
	date := startDate.Format("2006-01-02")

	writer, registered := rollupKindRegistry[kind]
	if !registered {
		return 0, fmt.Errorf("rollups: unregistered rollup kind %q", kind)
	}

	fail := func(stage string, err error) (time.Duration, error) {
		metrics.RollupWriteFailures.Add(1)
		return time.Since(start), fmt.Errorf("rollups: %s %s %s %s: %w", kind, stage, siteID, date, err)
	}

	// * The writer's own pool (database/writer_pool.go): writer-sized memory stays in at most two
	// * short-lived backends instead of accumulating across the shared pool (INFRA-110).
	tx, err := db.WriterDB().BeginTx(ctx, nil)
	if err != nil {
		return fail("begin", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * A1 (PULSE-182 fix-round w3, BLOCKER, reproduced live): the resource bounds are now the
	// * FIRST statements in the transaction, BEFORE the advisory lock below — not after it. A
	// * waiter that blocks on pg_advisory_xact_lock is itself inside a statement, so Postgres times
	// * THAT statement against whatever statement_timeout the connection already had when it was
	// * taken — the pool's first connection carries 15s (internal/database/client.go:70 only
	// * reaches that one connection), so a waiter behind a holder taking longer than 15s to finish
	// * died waiting for the lock, before this function ever got to set its own 180s budget. Setting
	// * both bounds first means the LOCK WAIT ITSELF is governed by this write's own numbers, not
	// * whatever the connection happened to inherit.
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '`+rollupStatementTimeout+`'`); err != nil {
		return fail("set statement_timeout", err)
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+rollupLockTimeout+`'`); err != nil {
		return fail("set lock_timeout", err)
	}

	// * DECISION 1 (PULSE-182 fix-round) — serialize every writer of this exact (kind, site, date).
	// * Now that the two SETs above run first, a second concurrent call for the identical
	// * (kind, site, date) waits here under ITS OWN 150s/180s budget rather than racing this one's
	// * rollup_dim_keys snapshot (the prune bug) or its dimension_daily ON CONFLICT upserts (the
	// * lost-update bug) — both reproduced live against this exact prune shape before this lock
	// * existed. hashtextextended(key, 0) matches the codebase's existing xact-advisory-lock idiom
	// * (internal/database/sweeplock.go), just transaction- rather than session-scoped: it releases
	// * automatically on COMMIT or ROLLBACK, with no separate release call to forget and no way to
	// * leak it across a panic that unwinds past the deferred Rollback above. The key is namespaced
	// * by KIND (lanes-contract.md) so two different kinds' writers for the same site-day never
	// * contend with each other.
	lockKey := lockKeyForKind(kind, siteID, date)
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		return fail("advisory lock", err)
	}

	// * A day that starts before the site's retention cutoff is FROZEN (round-3 pre-deploy review,
	// * 02-10-2026). Its raw events are purged or about to be, so recomputing it would overwrite the
	// * aggregates kept for it (they outlive the raw data by design: retention/purge.go keeps
	// * historical charts intact) with zeros and prune its dimension and hourly rows. Measured: the
	// * 01-10-2026 backfill did exactly that to one site's 15 already-purged days. Nothing about a
	// * frozen day can change any more, so a dirty mark on it is cleared rather than retried every
	// * pass, and the caller is told with ErrRollupDayFrozen, which is not a failure.
	// * The boundary is database.RollupsFrozenBefore: the later of what the purge has recorded deleting
	// * (migration 217) and what the current retention will delete, so raising a site's retention never
	// * reopens a day whose events are already gone (third round-3 review, 02-10-2026, reproduced).
	// * It trips at the day's START: a day the cutoff has entered may still hold most of its events
	// * for a few hours, but recomputing it could read a partly purged day, and an undercount written
	// * as fact is worse than a late correction left out.
	frozenBefore, err := database.RollupsFrozenBefore(ctx, tx, siteID, time.Now())
	if err != nil {
		return fail("read retention", err)
	}
	if !frozenBefore.IsZero() && startDate.Before(frozenBefore) {
		if _, err := tx.ExecContext(ctx, `
			UPDATE rollup_state SET dirty_since = NULL
			 WHERE site_id = $1 AND date = $2::date AND kind = $3 AND dirty_since IS NOT NULL`,
			siteID, date, string(kind)); err != nil {
			return fail("clear frozen dirty mark", err)
		}
		if err := tx.Commit(); err != nil {
			return fail("commit frozen", err)
		}
		metrics.RollupDaysFrozen.WithLabelValues(string(kind), dayKind).Inc()
		return time.Since(start), ErrRollupDayFrozen
	}

	// * DECISION 5 — the remaining resource bound, scoped to this transaction only, set AFTER the
	// * lock (ordering is not load-bearing for this one — work_mem only matters for the writer's
	// * OWN work below, never for the lock wait — but setting it here keeps every SET LOCAL for
	// * this write grouped at the top rather than split around the lock for no reason).
	if err := setWriterMemoryBounds(ctx, tx); err != nil {
		return fail("set memory bounds", err)
	}

	// * DECISION 3's compare-and-clear, half one: capture dirty_since as it stands right after we
	// * took the lock above, scoped to THIS kind's row. No OTHER writer of this exact
	// * (kind, site, date) can be touching rollup_state from here on (they would block on the
	// * lock), but a dirty-mark from reprocess.Trigger or the conviction self-heal below does NOT
	// * take this lock — it only UPSERTs rollup_state — so one can still land between this read and
	// * the write at the bottom. Half two, at the bottom, is what makes that race safe rather than
	// * silently losing the mark.
	var dirtySnapshot sql.NullTime
	err = tx.QueryRowContext(ctx,
		`SELECT dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = $3`,
		siteID, date, string(kind),
	).Scan(&dirtySnapshot)
	if err != nil && err != sql.ErrNoRows {
		return fail("read dirty_since", err)
	}

	if err := writer(ctx, tx, siteID, startDate, endDate); err != nil {
		return fail("write", err)
	}

	// * DECISION 3's compare-and-clear, half two — see finishRollupWrite's own doc comment.
	durationMs := int(time.Since(start).Milliseconds())
	if err := finishRollupWrite(ctx, tx, siteID, date, kind, durationMs, dirtySnapshot); err != nil {
		return fail("rollup_state upsert", err)
	}

	if err := tx.Commit(); err != nil {
		return fail("commit", err)
	}

	d := time.Since(start)
	metrics.RollupWriteDuration.WithLabelValues(dayKind).Observe(d.Seconds())
	return d, nil
}

// finishRollupWrite is DECISION 3's compare-and-clear, half two — a small, separately-testable
// function so its one subtle property (a dirty mark that lands WHILE a write is in flight is
// never silently lost) can be exercised directly, without needing to control real goroutine
// timing against the full WriteKindRollupForDay.
//
// It records the write (computed_at, duration_ms) and clears dirty_since back to NULL ONLY IF
// dirty_since is STILL exactly dirtySnapshot — the value this write observed when it captured its
// snapshot (half one, in WriteKindRollupForDay). IS NOT DISTINCT FROM also matches the common
// NULL/NULL case: an ordinary today/closed-day write that was never dirty to begin with. A
// FRESHER mark means something invalidated this site-day AFTER the snapshot was taken, so this
// write's own data may not reflect whatever changed — the row is left dirty rather than cleared,
// and the next pass picks it straight back up instead of this write silently discarding a signal
// it never saw. When the guard does not match, the statement still runs as an ON CONFLICT no-op
// (0 rows updated) — computed_at/duration_ms are NOT bumped either, so a write whose own
// dirtySnapshot is already stale does not misreport itself as "freshly computed".
func finishRollupWrite(ctx context.Context, tx *sql.Tx, siteID, date string, kind RollupKind, durationMs int, dirtySnapshot sql.NullTime) error {
	const upsertState = `
		INSERT INTO rollup_state (site_id, date, kind, computed_at, duration_ms, dirty_since)
		VALUES ($1, $2::date, $3, NOW(), $4, NULL)
		ON CONFLICT (site_id, date, kind) DO UPDATE SET
			computed_at = EXCLUDED.computed_at,
			duration_ms = EXCLUDED.duration_ms,
			dirty_since = NULL
		 WHERE rollup_state.dirty_since IS NOT DISTINCT FROM $5`
	_, err := tx.ExecContext(ctx, upsertState, siteID, date, string(kind), durationMs, dirtySnapshot)
	return err
}

// WriteKindRollupRange is the kind-generic backfill path (PULSE-182 lane contract, integration):
// cmd/recompute-daily-stats' -rollups flag loops this once per kind named by its -kinds filter
// (default: every registered kind, aggregator.RegisteredRollupKinds()), and the equivalence
// tests' "does the backfill produce the same row as the live writer" check drives it too. It
// writes every site-local day in [from, to] through the EXACT SAME locked WriteKindRollupForDay
// every other caller of the given kind uses — there is no second, backfill-specific writer, for
// 'funnels' or any kind registered after it.
//
// siteID="" means every site, matching RecomputeRange's own convention (reused here via a
// zero-value *Aggregator purely for its siteDays/dayBounds helpers — this does not start a
// ticker, acquire a lock, or touch daily_stats/page_daily).
func WriteKindRollupRange(ctx context.Context, db *database.Client, kind RollupKind, siteID string, from, to time.Time) (int, error) {
	a := &Aggregator{db: db}
	timezones, err := a.siteDays(ctx, siteID, from, to)
	if err != nil {
		return 0, err
	}

	written, frozen := 0, 0
	for id, tz := range timezones {
		for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
			start, end := dayBounds(day, tz)
			if _, err := WriteKindRollupForDay(ctx, db, kind, id, start, end, DayKindBackfill); err != nil {
				if errors.Is(err, ErrRollupDayFrozen) {
					frozen++
					continue
				}
				return written, fmt.Errorf("write %s rollup range %s on %s: %w", kind, id, day.Format("2006-01-02"), err)
			}
			written++
		}
		if frozen > 0 {
			slog.Warn("backfill left days before the site's retention cutoff untouched (frozen: their raw events are purged)",
				"kind", kind, "site", id, "frozen_days", frozen)
			frozen = 0
		}
	}
	return written, nil
}

// WriteRollupRangeForKind is the kind-aware method wrapper over WriteKindRollupRange — what
// cmd/recompute-daily-stats' -rollups/-kinds path drives once per kind.
func (a *Aggregator) WriteRollupRangeForKind(ctx context.Context, siteID string, from, to time.Time, kind RollupKind) (int, error) {
	return WriteKindRollupRange(ctx, a.db, kind, siteID, from, to)
}

// MarkRollupsDirtyForRange UPSERTs rollup_state.dirty_since for every site-local day in [from, to]
// for one site, for EVERY REGISTERED KIND (C, lane contract), in ONE batched statement — never a
// rollup rewrite. This is reprocess.Trigger's half of decision 4 (PULSE-182 fix-round): a
// page-rule edit or a newly learned dynamic parent still rebuilds page_daily/journeys for the
// window it always did (via RecomputeRange, now rollup-free per decision 2), but no longer ALSO
// rewrites every rollup in that window inline. It only marks them due; each kind's share of the
// RollupWriter's due list picks them up on its own schedule, prioritised as dirty rows
// (rollup_writer.go).
//
// 🔴 A3 (PULSE-182 fix-round w3, MAJOR, reproduced live): keeps the OLDEST dirty_since, never
// re-stamps an already-dirty row to NOW(). The PRIOR version unconditionally set dirty_since =
// NOW() on every call, including a already-dirty row's — so a caller that fires more than once
// over a backlog (see this function's own callers' analysis in the PULSE-182 w3 report) kept
// resetting that backlog's age to "freshly dirty" forever, which both starves it behind the
// due-list's age-ordering (rollup_writer.go's buildDueList) and defeats
// pulse_rollup_oldest_dirty_seconds as a staleness signal — a row stuck for days would keep
// reporting as newly dirty. COALESCE(rollup_state.dirty_since, EXCLUDED.dirty_since) marks a
// previously-CLEAN row dirty (the ordinary case) and leaves an already-dirty row's mark exactly
// where it was, so its true age is what the due list and the gauge both see. No day cap here —
// intentionally: a page-rule edit legitimately changes how EVERY historical day groups its paths,
// so every day in the window must eventually be rewritten, however old.
func MarkRollupsDirtyForRange(ctx context.Context, db *database.Client, siteID string, from, to time.Time) error {
	kinds := make([]string, 0, len(rollupKindOrder))
	for _, k := range RegisteredRollupKinds() {
		kinds = append(kinds, string(k))
	}
	const query = `
		INSERT INTO rollup_state (site_id, date, kind, dirty_since)
		SELECT $1, d::date, k, NOW()
		FROM generate_series($2::date, $3::date, interval '1 day') d
		CROSS JOIN unnest($4::text[]) AS k
		ON CONFLICT (site_id, date, kind) DO UPDATE SET
			dirty_since = COALESCE(rollup_state.dirty_since, EXCLUDED.dirty_since)`
	_, err := db.GetDB().ExecContext(ctx, query, siteID, from, to, pq.Array(kinds))
	return err
}

// MarkRollupsDirtyForChangedRows dirty-marks, for every registered kind, the site-local days whose
// rollups can read a stored row in [firstHour, lastHour + 1 h): the days of those rows, and the days
// before them that a funnel still reads into — a later step counts up to database.FunnelScanLookahead
// after the session's entry, so a row at instant r is part of every day that meets [r - 26 h, r]. Its
// caller is the page-rule rewrite on ClickHouse (reprocess.Trigger, through eventstore.BeforeChange,
// before each window's rows are written), the cut's twin of MarkRollupsDirtyForRange, narrowed to the
// rows that change. Days are the site's own (its timezone, UTC when unknown), passed to
// MarkRollupsDirtyForRange as UTC midnights of those dates so the `::date` cast reads them unchanged.
func MarkRollupsDirtyForChangedRows(ctx context.Context, db *database.Client, siteID string, firstHour, lastHour time.Time) error {
	tz, err := db.GetSiteTimezones(ctx, []string{siteID})
	if err != nil {
		return fmt.Errorf("mark rollups dirty for changed rows: site timezone: %w", err)
	}
	loc := siteLocation(siteID, tz)
	first := localDayStart(firstHour.Add(-database.FunnelScanLookahead), loc)
	last := localDayStart(lastHour.Add(time.Hour-time.Nanosecond), loc)
	asDate := func(d time.Time) time.Time { return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC) }
	return MarkRollupsDirtyForRange(ctx, db, siteID, asDate(first), asDate(last))
}

// MarkRollupsDirtyForRange is a thin method wrapper over the free-standing MarkRollupsDirtyForRange
// above, so cmd/recompute-daily-stats' recomputer interface (A4, PULSE-182 fix-round w3) can drive
// it too — see the free function's own doc comment for what it actually does.
func (a *Aggregator) MarkRollupsDirtyForRange(ctx context.Context, siteID string, from, to time.Time) error {
	return MarkRollupsDirtyForRange(ctx, a.db, siteID, from, to)
}
