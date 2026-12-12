package aggregator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/lib/pq"
)

// Decision 3 (PULSE-182 fix-round) constants — named here rather than buried in the pass logic.
const (
	// rollupMaxConcurrentWriters bounds how many WriteKindRollupForDay calls run at once. Combined
	// with rollupWorkMem (rollups.go), this is what keeps the writer's worst-case memory footprint
	// bounded against the 2 GiB pod — see rollupWorkMem's own doc comment for the arithmetic.
	rollupMaxConcurrentWriters = 2

	// rollupPassStartBudget: once a pass has spent this long STARTING writes, it stops starting
	// new ones — already-started writes run to completion, and whatever is left in the due list
	// simply reappears (still overdue) in the next pass's freshly-rebuilt due list. There is
	// nothing to "carry over" in memory: rollup_state IS the carry-over.
	rollupPassStartBudget = 45 * time.Second

	// rollupTodayFloor is the "60s" half of decision 3's max(60s, 10×duration_ms) today-due
	// threshold — the floor for a site that has never been written, or whose last write was fast.
	rollupTodayFloor = 60 * time.Second

	// rollupClosedDayInterval is how stale a closed (non-today, non-dirty) day's computed_at must
	// be before the writer rewrites it again — yesterday and the day before, inherited from
	// recomputeDays' own reasoning (aggregator.go): the delayed evaluator's ~24h quarantine
	// horizon, with room for a missed pass.
	rollupClosedDayInterval = 30 * time.Minute
)

// Due-list tiers — lower sorts first. A (site, date, kind) that is BOTH "today" and dirty is
// processed once, as "today" (tier 1): it is already about to be rewritten on its own schedule,
// and double-counting it as a dirty row too would only cost an extra entry in the due list, never
// more work, but IS worth avoiding for the metric's sake (pulse_rollup_due_rows should not count
// the same site-day twice). A6 (PULSE-182 fix-round w3): this is what the code must DO, not only
// say — buildDueList's today/closed loop below is what makes it true; before the w3 fix, a dirty
// row was unconditionally deferred to the dirty tier EVEN on back==0 (today), contradicting this
// very comment.
//
// 🔴 L3 (disk-saturation audit 04-10-2026 §3/§5/§6 D2): rollupTierJustClosed sorts AHEAD of
// today. A site-day that closed within the last `recomputeDays` window and has NOT YET had a
// write land AT OR AFTER its own site-local end (see buildDueList's isJustClosed branch, and
// L5's gate at internal/database/rollup_confirmed.go) must win a slot before today's own rows,
// however many of those are due — otherwise the gate keeps serving a closed day raw for as long
// as the writer stays saturated with today's own permanently-due rows, which is exactly the
// starvation this audit measured (3h47m and 7h54m stale against the closed-day's ordinary
// 30-minute rule). Worst case for this tier is NOT simply rollupPassStartBudget (45s), even
// though it is the FIRST thing the NEXT pass considers: Start() runs passes strictly
// sequentially (no overlap — the ticker case calls runWithLock/RunOnce synchronously), and
// RunOnce does not return until processDueList's wg.Wait() unblocks, which waits for every
// write STARTED in the CURRENT pass to finish — including one admitted just before the 45s
// start-budget check tripped. So if a site-local day closes while the running pass is still
// finishing such a write, the just-closed tier's first consideration is delayed by however
// long that write takes, not by 45s: empirically ~252s for the busiest site's dashboard kind
// today (§3's "Arithmetic"), and architecturally by however many of a write's internal raw
// passes each run up to rollupStatementTimeout (180s), since a single write's measured
// cumulative duration already exceeds that one-statement timeout. 45s IS the bound only when
// the pass running at day-close is not itself blocked on an in-flight write. Once a post-close
// write lands, the row falls through to the ordinary rollupTierClosed 30-minute rule like any
// other closed day — this tier only guarantees the FIRST post-close write is fast (and only
// under that condition), never that the day stays privileged.
const (
	rollupTierJustClosed = iota
	rollupTierToday
	rollupTierDirty
	rollupTierClosed
	// rollupTierDefinition (PUL-97): a funnels day stored before one of its site's funnels was created or changed
	// its steps, rewritten for those funnels alone (buildDueList's source (c)). Last: until it is rewritten the
	// readers' per-funnel floor reads the day live for that funnel, which is slower but exact.
	rollupTierDefinition
)

// RollupWriter is the dashboard-rollups writer's own loop (PULSE-182 fix-round, 01-10-2026) — the
// SAME shape as Aggregator (a ticker, an optional Redis distributed lock, single-instance
// fallback when nil — see runWithLock) but on its OWN interval and its OWN lock key. A rollup
// write is materially more expensive than daily_stats' own UPSERT (review:perf measured ~47s for
// one site-day at the trial-floor scale under the server's default work_mem), so riding the
// 1-minute daily_stats cycle meant every site paid that cost every 60s whether or not anything had
// changed — see migrations/207_dashboard_rollups.sql's rollup_state comment for the full
// reasoning. There is deliberately no shared code with Aggregator beyond the lock dance and a
// couple of small package-level helpers (siteLocation, localDayStart, recomputeDays): decision 2
// of the same fix-round keeps aggregator.go/selfheal.go/recompute.go byte-for-byte origin/main, so
// this writer's own site discovery is its own small, separately-maintained query rather than a
// factored-out shared one — see discoverActiveSiteIDsForRollups.
type RollupWriter struct {
	db       *database.Client
	interval time.Duration
	lock     *distributed.Lock

	// convictionScanGate throttles markConvictionDirtyRollups to at most once per
	// convictionScanInterval (PR-1, L2a; selfheal.go names the constant and the reason this
	// writer keeps its own gate instead of sharing selfheal.go's convictionSpanCache). Zero
	// value is correct: hasRun starts false, so the first pass after process start always
	// computes.
	convictionScanGate convictionMarkGate

	// markConvictionDirtyRollupsForTest, when set, replaces the throttled call's underlying DB
	// write with a fake — the same test-seam shape as Aggregator.convictionSpansForTest
	// (aggregator.go), for the same reason: the throttle test needs to count calls and control
	// their outcome without a database. Every production RollupWriter leaves this nil.
	markConvictionDirtyRollupsForTest func(ctx context.Context, now time.Time) error

	// catchUpRef is the registered kinds' last completed write as it stood BEFORE this writer's first
	// pass wrote anything (captureCatchUpRef), and catchUpRefRead whether it has been read. The first
	// conviction derivation reaches back from it (convictionCatchUpSince) and every retry of that
	// derivation reuses it: re-read after a failed first derivation, it would be the failed pass's own
	// writes, and the catch-up would collapse to the ordinary 48 hours. convictionsCaughtUp is set by
	// the first successful derivation. All three are touched only by the pass goroutine (runOnceAt and
	// the derivation it runs synchronously under convictionScanGate's mutex).
	catchUpRef          sql.NullTime
	catchUpRefRead      bool
	convictionsCaughtUp bool

	// lastRollupWriteForTest, when set, replaces lastRollupWrite (the registered kinds' last
	// completed write) — a test's shared database always holds a recent write of some other test's
	// site, so a writer that was off cannot be staged there otherwise. Every production RollupWriter
	// leaves this nil.
	lastRollupWriteForTest func(ctx context.Context) (sql.NullTime, error)

	// deriveConvictionsForTest, when set, replaces markConvictionDirtyRollups inside the throttled
	// derivation (so the catch-up's retry can be driven without a database). Production leaves it nil.
	deriveConvictionsForTest func(ctx context.Context, since time.Time) error
}

// rollupConvictionCatchUpMax bounds how far back a writer's first conviction derivation reaches
// (convictionCatchUpSince): a writer off for longer than this leaves the convictions before it to a
// backfill (cmd/recompute-daily-stats -rollups), which is logged. Seven days, because the derivation
// reads every changed session's span in one statement per site: measured in production 11-10-2026,
// 12,744 sessions changed in 48 hours and 136,234 in 31 days, so seven days is about three and a half
// times an ordinary derivation, once.
const rollupConvictionCatchUpMax = 7 * 24 * time.Hour

// NewRollupWriter creates a writer with no distributed lock (single-instance mode) — mirrors
// aggregator.NewAggregator's own convention.
func NewRollupWriter(db *database.Client, interval time.Duration) *RollupWriter {
	return &RollupWriter{db: db, interval: interval}
}

// NewRollupWriterWithLock creates a writer guarded by the given distributed lock, so that of
// however many pulse-backend replicas are running, only one instance's RollupWriter does work in
// any one pass.
func NewRollupWriterWithLock(db *database.Client, interval time.Duration, lock *distributed.Lock) *RollupWriter {
	return &RollupWriter{db: db, interval: interval, lock: lock}
}

// Start runs the writer on its own ticker until ctx is cancelled — same shape as
// Aggregator.Start: run once immediately, then on every tick.
func (w *RollupWriter) Start(ctx context.Context) {
	warmRollupWriterMetrics()
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	w.runWithLock(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.runWithLock(ctx)
		}
	}
}

// runWithLock runs one pass under the distributed lock if configured — the SAME Acquire/renew/
// Release dance as Aggregator.runWithLock, just a different lock name so the two coordinate
// independently of each other.
func (w *RollupWriter) runWithLock(ctx context.Context) {
	if w.lock == nil {
		w.RunOnce(ctx)
		return
	}

	lockName := RollupWriterLockName
	ttl := 10 * time.Minute

	owner, err := w.lock.Acquire(ctx, lockName, ttl)
	if err != nil {
		slog.Error("failed to acquire rollup writer lock", "error", err)
		return
	}
	if owner == "" {
		slog.Info("another instance is running the rollup writer, skipping this pass")
		return
	}

	renewCtx, cancelRenew := context.WithCancel(ctx)
	defer cancelRenew()

	go func() {
		renewInterval := ttl / 3
		ticker := time.NewTicker(renewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if err := w.lock.Extend(renewCtx, lockName, owner, ttl); err != nil {
					slog.Error("failed to extend rollup writer lock", "error", err)
					return
				}
				slog.Debug("rollup writer lock renewed", "lockName", lockName)
			}
		}
	}()

	w.RunOnce(ctx)

	cancelRenew()
	if err := w.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release rollup writer lock", "error", err)
	}
}

// RunOnce executes exactly one pass, synchronously, without the ticker or the distributed lock —
// exported so a test can drive exactly one pass, the same reason Aggregator.RunOnce exists.
func (w *RollupWriter) RunOnce(ctx context.Context) {
	w.runOnceAt(ctx, time.Now())
}

// RunOnceAt is RunOnce with an injected clock — see Aggregator.RunOnceAt (recompute.go) for why
// this exists: PR-1's conviction-mark throttle (convictionScanGate) needs a test to simulate
// convictionScanInterval elapsing between two passes without a real sleep. Every production call
// goes through RunOnce/Start, never this.
func (w *RollupWriter) RunOnceAt(ctx context.Context, passStart time.Time) {
	w.runOnceAt(ctx, passStart)
}

func (w *RollupWriter) runOnceAt(ctx context.Context, passStart time.Time) {

	// * The conviction catch-up's reference point, read before this writer writes anything
	// * (captureCatchUpRef). A pass that cannot read it writes nothing: its writes would move the
	// * reference and lose the catch-up for good.
	if err := w.captureCatchUpRef(ctx); err != nil {
		slog.Error("rollup writer: failed to read its last write before its first pass; skipping the pass", "error", err)
		return
	}

	// * Decision 4's conviction-driven half: derive (site, date)s whose conviction state changed
	// * and mark them dirty — never rewrite them here. See markConvictionDirtyRollups' own doc
	// * comment for why this is idempotent against being re-run every pass.
	// *
	// * PR-1, L2a: throttled to at most once per convictionScanInterval (convictionScanGate) —
	// * the derivation itself is unchanged and stays idempotent; what changed is how often this
	// * pass is willing to pay for re-deriving it.
	if err := w.markConvictionDirtyRollupsThrottled(ctx, passStart); err != nil {
		slog.Error("rollup writer: failed to derive conviction-driven dirty rows", "error", err)
	}

	due, oldestToday, err := w.buildDueList(ctx, passStart)
	if err != nil {
		slog.Error("rollup writer: failed to build due list", "error", err)
		return
	}
	metrics.RollupDueRows.Set(float64(len(due)))
	// * A2 (PULSE-182 fix-round w3) — pre-warmed (rollup_metrics.go: a plain Gauge, not a Vec, so
	// * it always exists once promauto.NewGauge has run at package init). Watches the TODAY tier
	// * specifically: RollupOldestDirtySeconds (below) already watches the dirty backlog, but a
	// * today row can fall behind even with zero dirty rows if the writer itself is saturated.
	metrics.RollupOldestTodaySeconds.Set(oldestToday)

	if oldest, err := oldestDirtySeconds(ctx, w.db, passStart); err != nil {
		slog.Warn("rollup writer: failed to measure oldest dirty row", "error", err)
	} else {
		metrics.RollupOldestDirtySeconds.Set(oldest)
	}

	w.processDueList(ctx, due, passStart)
}

// rollupDueItem is one (site, date) the current pass considers due, with enough to process it
// (startDate/endDate, already resolved in the site's own timezone) and enough to order it
// (tier, within).
type rollupDueItem struct {
	siteID             string
	date               string
	kind               RollupKind
	startDate, endDate time.Time
	dayKind            string // metrics label: DayKindToday / DayKindDirty / DayKindClosed
	tier               int    // rollupTierJustClosed / rollupTierToday / rollupTierDirty / rollupTierClosed
	within             float64
	// rrRank is A3's round-robin rank — dirty tier only. 0 is a (site, kind) owner's OWN oldest
	// dirty day, 1 its second-oldest, and so on; sortRollupDueItems orders by rrRank BEFORE
	// within, so every owner's rank-0 row is drained before ANY owner's rank-1 row, which is what
	// stops one owner's deep backlog from occupying every slot a pass affords. The definition tier
	// ranks the same way, per site, newest day first (PUL-97).
	rrRank int
	// funnelsChangedAfter is a definition-tier item's scope (PUL-97): the day's stamp, so the write
	// recomputes only the funnels whose definition changed after it. Zero for every other item.
	funnelsChangedAfter time.Time
}

// siteDateKindKey is C's (lane contract) due-list key — PER (site, date, KIND), matching
// rollup_state's own primary key, so two different kinds' rollups for the same site-day are
// tracked, deduplicated and prioritised completely independently of each other.
type siteDateKindKey struct {
	site, date string
	kind       RollupKind
}

// rollupStateRow is what the due-list builder needs from one rollup_state row (or its absence).
type rollupStateRow struct {
	computedAt sql.NullTime
	durationMs sql.NullInt64
	dirtySince sql.NullTime
}

// rollupDuePolicy is decision 3's due-ness test AND A2's overdue-ness ordering key for ONE
// (site, date, kind) candidate, given the pass's own clock — pure and DB-free so it is directly
// unit-testable with an injected `now` and a fabricated rollupStateRow (A2, B4), independent of
// site discovery, timezones or any SQL. buildDueList below is its only caller, and everything it
// does beyond calling this per candidate is assembling candidates, not deciding among them.
//
// 🔴 A2 (PULSE-182 fix-round w3, MAJOR, reproduced live): the TODAY ordering key used to be
// "smallest last duration_ms first" — so once a pass had more today-due sites than its
// concurrency/start-budget could reach in one pass, the SAME small, fast sites always sorted
// first and the largest site (whose writes are both the slowest AND, because of that, held to
// the loosest due threshold) was reliably pushed to the back, pass after pass. The fix is
// overdue-ness: due_at = computed_at + max(60s, 10×duration_ms) (the SAME threshold the due-ness
// test itself already used, just also used to ORDER). Never-written sorts first of all
// (-Inf — there is no completed write to measure an age from, and "we have never served this
// site at all" is categorically more urgent than "ours is merely late"); among written rows,
// the one most overdue (earliest due_at, i.e. the LARGEST now-due_at) sorts next. This makes
// urgency, not recency of being fast, decide who goes first — a large site's writes take longer,
// so it is naturally due less often, but once due it is no longer systematically deprioritised
// for being large.
func rollupDuePolicy(now time.Time, st rollupStateRow, isToday bool) (due bool, within float64) {
	if isToday {
		threshold := rollupTodayFloor
		if st.durationMs.Valid {
			if byLast := time.Duration(st.durationMs.Int64) * time.Millisecond * 10; byLast > threshold {
				threshold = byLast
			}
		}
		// 🔴 L3 (disk-saturation audit 04-10-2026 §3, "the throttle never applies"): today's own
		// throttle now applies EVEN when conviction-dirty. Before this fix, `due` included
		// `st.dirtySince.Valid` unconditionally here too — and the busiest site's own decisions
		// arrive every few seconds (markConvictionDirtyRollups re-marks today dirty on virtually
		// every pass: measured, a 252s dashboard write was re-marked dirty 4m17s later), so today
		// was rewritten back to back for zero reader-visible benefit: no reader ever served an open
		// day from rollups (the dashboard rollup read arms, retired in PUL-17 Phase 2, always
		// computed today live). Worst-case staleness for today is therefore UNCHANGED from the
		// non-dirty case: max(60s, 10×last_write_duration_ms) — for
		// the busiest site that is ~42min (10×251.9s). dirty_since is still stamped (and still
		// feeds pulse_rollup_oldest_dirty_seconds); it simply no longer bypasses this threshold.
		due = !st.computedAt.Valid || now.Sub(st.computedAt.Time) >= threshold
		if !st.computedAt.Valid {
			return due, math.Inf(-1)
		}
		return due, float64(st.computedAt.Time.Add(threshold).Unix())
	}

	// Closed day (yesterday / the day before, past the just-closed escalation — see
	// buildDueList's isJustClosed branch): worst-case staleness is rollupClosedDayInterval
	// (30 min) from the last write, or immediate once conviction-dirtied. Unlike today's branch
	// above, dirty_since still bypasses the interval here — a closed day has no "no reader looks
	// at it yet" excuse, every reader-visible closed day is served from storage right now, so a
	// retroactive correction should land as soon as the due list reaches it.
	due = st.dirtySince.Valid || !st.computedAt.Valid || now.Sub(st.computedAt.Time) >= rollupClosedDayInterval
	return due, 0
}

// buildDueList assembles decision 3's due list from its two sources — (a) today/yesterday/the-
// day-before for every currently active site, (b) every row with dirty_since NOT NULL, however
// far outside that 3-day window — de-duplicates, and orders it (sortRollupDueItems): L3's
// just-closed escalation first (source (a)'s back==1, when unconfirmed — see the isJustClosed
// branch below), then today rows by A2's overdue-ness, then dirty rows round-robin by A3, then
// closed-day rows. Per C (lane contract), every candidate is considered once per REGISTERED
// KIND, not once per site-day — rollup_state's own grain. Returns the due list and A2's
// pulse_rollup_oldest_today_seconds value (the largest now-computed_at over every today row of
// an active site, due or not, kind-agnostic — a snapshot of the SAME kind of staleness
// oldestDirtySeconds already reports for the dirty backlog, just for the today tier, which can
// fall behind even with nothing dirty at all if the writer itself is saturated).
func (w *RollupWriter) buildDueList(ctx context.Context, now time.Time) ([]rollupDueItem, float64, error) {
	siteIDs, err := discoverActiveSiteIDsForRollups(ctx, w.db, now)
	if err != nil {
		return nil, 0, err
	}

	siteTimezones, err := w.db.GetSiteTimezones(ctx, siteIDs)
	if err != nil {
		slog.Warn("rollup writer: failed to load site timezones, falling back to UTC", "error", err)
		siteTimezones = make(map[string]string)
	}

	states, err := loadRollupStates(ctx, w.db, siteIDs)
	if err != nil {
		return nil, 0, err
	}

	kinds := RegisteredRollupKinds()
	seen := make(map[siteDateKindKey]bool)
	var due []rollupDueItem
	oldestTodaySeconds := 0.0

	// * Source (a): today, yesterday, the day before — for every site the discovery query found,
	// * for every REGISTERED KIND.
	for _, siteID := range siteIDs {
		loc := siteLocation(siteID, siteTimezones)
		localNow := now.In(loc)
		for back := 0; back < recomputeDays; back++ {
			d := localNow.AddDate(0, 0, -back)
			dayStart := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
			if dayStart.After(now) {
				continue
			}
			dayEnd := dayStart.AddDate(0, 0, 1)
			date := dayStart.Format("2006-01-02")
			isToday := back == 0

			// 🔴 L3 (disk-saturation audit 04-10-2026 §3/§5/§6 D2): back==1 is "yesterday" — the
			// ONE calendar day that, for this site, closed most recently (recomputeDays' own
			// today/yesterday/day-before window). back==2 ("the day before") deliberately does
			// NOT get this escalation: it has already had a full extra day under the ordinary
			// closed-day rule to pick up a post-close write, so starving IT would be a different,
			// much rarer bug than the one this audit measured.
			isJustClosed := back == 1

			for _, kind := range kinds {
				key := siteDateKindKey{siteID, date, kind}
				if seen[key] {
					continue
				}
				st := states[key]

				if isToday && st.computedAt.Valid {
					if age := now.Sub(st.computedAt.Time).Seconds(); age > oldestTodaySeconds {
						oldestTodaySeconds = age
					}
				}

				if isJustClosed {
					// L5's confirmed-day gate (internal/database/rollup_confirmed.go) now
					// requires a write AT OR AFTER dayEnd before it calls this day confirmed —
					// mirror that exact test here so the writer's own notion of "not yet exact"
					// matches the reader's. Due UNCONDITIONALLY, same reasoning as "never
					// written": every second spent waiting is a second the gate is still serving
					// raw for a day that has already ended, and deferring it to the dirty tier
					// (which sorts AFTER today, below) would reintroduce exactly the starvation
					// this tier exists to remove — so this check runs BEFORE the dirty-tier
					// deferral below, intentionally.
					unconfirmed := !st.computedAt.Valid || st.computedAt.Time.Before(dayEnd)
					if unconfirmed {
						seen[key] = true
						due = append(due, rollupDueItem{
							siteID: siteID, date: date, kind: kind,
							startDate: dayStart, endDate: dayEnd,
							dayKind: DayKindClosed, tier: rollupTierJustClosed,
						})
						continue
					}
					// Already confirmed (a post-close write landed) — fall through to the
					// ordinary closed-day test below, same as back==2, including deferring to
					// the dirty tier if markConvictionDirtyRollups has since dirtied it again.
				}

				// * A6 (PULSE-182 fix-round w3): a row already marked dirty is normally deferred
				// * to source (b) below, at dirty priority — EXCEPT today's own row, which this
				// * file's top comment on the tier constants has always said is processed ONCE, in
				// * the TODAY tier. Before this fix the skip below had no `&& !isToday` guard, so
				// * a dirty TODAY row was deferred to the dirty tier too — contradicting that
				// * comment, which this is what makes true.
				if st.dirtySince.Valid && !isToday {
					continue
				}

				// 🔴 L3 (disk-saturation audit 04-10-2026 §3): a dirty TODAY row must be marked
				// `seen` here UNCONDITIONALLY, even when rollupDuePolicy below says it is not due
				// yet (still inside its own throttle) — source (b)'s dirty-tier loop
				// (loadDirtyRollupStates) reads dirty_since with NO throttle of its own, so a key
				// left unseen here would fall straight through into that unthrottled tier instead,
				// reproducing the exact back-to-back-rewrite bug L3 removes from the today tier,
				// just one tier over. A6 (above) already relies on every today+dirty key being
				// marked seen for the SAME reason; this only widens it to the "not due yet" case
				// A6 predates.
				if isToday && st.dirtySince.Valid {
					seen[key] = true
				}

				isDue, within := rollupDuePolicy(now, st, isToday)
				if !isDue {
					continue
				}
				seen[key] = true

				item := rollupDueItem{
					siteID: siteID, date: date, kind: kind,
					startDate: dayStart, endDate: dayEnd,
				}
				if isToday {
					item.dayKind, item.tier, item.within = DayKindToday, rollupTierToday, within
				} else {
					item.dayKind, item.tier = DayKindClosed, rollupTierClosed
				}
				due = append(due, item)
			}
		}
	}

	// * Source (b): every dirty row, however far outside the 3-day window above — a reprocess
	// * trigger or a self-heal span can reach back months, and a dirty (site, date, kind) is due
	// * regardless of how recently (or never) it was last computed.
	dirtyRows, err := loadDirtyRollupStates(ctx, w.db)
	if err != nil {
		return nil, 0, err
	}
	if len(dirtyRows) > 0 {
		dirtySiteIDs := make([]string, 0, len(dirtyRows))
		for _, r := range dirtyRows {
			dirtySiteIDs = append(dirtySiteIDs, r.siteID)
		}
		dirtyTZ, err := w.db.GetSiteTimezones(ctx, dirtySiteIDs)
		if err != nil {
			slog.Warn("rollup writer: failed to load timezones for dirty rows, falling back to UTC", "error", err)
			dirtyTZ = make(map[string]string)
		}

		// * A3 (PULSE-182 fix-round w3, MAJOR, reproduced live): round-robin fairness, per
		// * (site, kind) OWNER rather than one global oldest-dirty_since-first order. Group every
		// * dirty row by its owner, sort each owner's OWN rows oldest-first, and rank them 0, 1,
		// * 2, ... within that owner — sortRollupDueItems then orders by rrRank BEFORE within, so
		// * every owner's rank-0 (its own single oldest day) is drained, across every owner, before
		// * ANY owner's rank-1 row is even considered. One site's long reprocess backlog — which,
		// * with no day cap (by design: a page-rule edit legitimately changes every historical
		// * day), can be thousands of same-priority rows — therefore cannot occupy every slot one
		// * pass's rollupMaxConcurrentWriters/rollupPassStartBudget affords; it is interleaved with
		// * every other owner's own corrections instead of starving them behind it.
		type dirtyOwner struct {
			site string
			kind RollupKind
		}
		bySite := make(map[dirtyOwner][]dirtyStateRow, len(dirtyRows))
		for _, r := range dirtyRows {
			ow := dirtyOwner{r.siteID, r.kind}
			bySite[ow] = append(bySite[ow], r)
		}
		for ow, rows := range bySite {
			sort.SliceStable(rows, func(i, j int) bool {
				return rows[i].dirtySince.Time.Before(rows[j].dirtySince.Time)
			})
			bySite[ow] = rows
		}

		for ow, rows := range bySite {
			loc := siteLocation(ow.site, dirtyTZ)
			for rank, r := range rows {
				key := siteDateKindKey{r.siteID, r.date, r.kind}
				if seen[key] {
					continue
				}
				seen[key] = true

				dayStart, err := time.ParseInLocation("2006-01-02", r.date, loc)
				if err != nil {
					slog.Error("rollup writer: unparseable dirty row date, skipping", "site", r.siteID, "date", r.date, "kind", r.kind, "error", err)
					continue
				}
				due = append(due, rollupDueItem{
					siteID: r.siteID, date: r.date, kind: r.kind,
					startDate: dayStart, endDate: dayStart.AddDate(0, 0, 1),
					dayKind: DayKindDirty, tier: rollupTierDirty,
					within: float64(r.dirtySince.Time.Unix()),
					rrRank: rank,
				})
			}
		}
	}

	// * Source (c), PUL-97: the funnels days stored before one of their site's funnels was created or changed
	// * its steps. A funnel edit used to mark every stored day of the site dirty, and a dirty day recomputes
	// * every funnel of the site, so one new funnel cost (funnels x days) day reads; each of these is rewritten
	// * for the changed funnels alone. A day already due above (dirty, or inside the 3-day window) rewrites
	// * every funnel anyway and is left to that. A failure here costs only this tier: the days stay readable
	// * live through the readers' per-funnel floor, so the pass goes on without it.
	if rollupKindRegistered(RollupKindFunnels) {
		stale, err := loadFunnelDefinitionStaleDays(ctx, w.db)
		if err != nil {
			slog.Error("rollup writer: failed to load the funnels days older than a funnel definition; this pass skips the definition tier", "error", err)
		} else {
			metrics.RollupFunnelDefinitionStaleDays.Set(float64(len(stale)))
			if len(stale) > 0 {
				staleSiteIDs := make([]string, 0, len(stale))
				for _, r := range stale {
					staleSiteIDs = append(staleSiteIDs, r.siteID)
				}
				staleTZ, err := w.db.GetSiteTimezones(ctx, staleSiteIDs)
				if err != nil {
					slog.Warn("rollup writer: failed to load timezones for the definition tier, falling back to UTC", "error", err)
					staleTZ = make(map[string]string)
				}
				due = append(due, definitionTierItems(stale, seen, staleTZ, now)...)
			}
		}
	}

	sortRollupDueItems(due)
	return due, oldestTodaySeconds, nil
}

// funnelStaleRow is one funnels day stored before one of its site's funnel definitions (PUL-97): the day and the
// stamp its stored rows were computed at.
type funnelStaleRow struct {
	siteID, date string
	computedAt   time.Time
}

// definitionTierItems turns the stale funnels days into due items of the definition tier (PUL-97), skipping a key
// already due (seen: dirty, or due in the 3-day window) and any day inside a site's own 3-day window, whose
// rows change with every event and which source (a) rewrites for every funnel. Each site's days are ranked newest
// first, the days a funnel's default ranges show, and round-robin across sites like the dirty tier. Pure, so the
// tier's rules are unit-tested without a database.
func definitionTierItems(rows []funnelStaleRow, seen map[siteDateKindKey]bool, timezones map[string]string, now time.Time) []rollupDueItem {
	bySite := make(map[string][]funnelStaleRow, len(rows))
	for _, r := range rows {
		bySite[r.siteID] = append(bySite[r.siteID], r)
	}
	var out []rollupDueItem
	for siteID, siteRows := range bySite {
		sort.SliceStable(siteRows, func(i, j int) bool { return siteRows[i].date > siteRows[j].date })
		loc := siteLocation(siteID, timezones)
		windowStart := localDayStart(now, loc).AddDate(0, 0, -(recomputeDays - 1))
		rank := 0
		for _, r := range siteRows {
			key := siteDateKindKey{r.siteID, r.date, RollupKindFunnels}
			if seen[key] {
				continue
			}
			dayStart, err := time.ParseInLocation("2006-01-02", r.date, loc)
			if err != nil {
				slog.Error("rollup writer: unparseable definition-tier date, skipping", "site", r.siteID, "date", r.date, "error", err)
				continue
			}
			if !dayStart.Before(windowStart) {
				continue
			}
			seen[key] = true
			out = append(out, rollupDueItem{
				siteID: r.siteID, date: r.date, kind: RollupKindFunnels,
				startDate: dayStart, endDate: dayStart.AddDate(0, 0, 1),
				dayKind: DayKindDefinition, tier: rollupTierDefinition,
				within: -float64(dayStart.Unix()), rrRank: rank,
				funnelsChangedAfter: r.computedAt,
			})
			rank++
		}
	}
	return out
}

// loadFunnelDefinitionStaleDays reads every funnels day that is not dirty and was stamped before one of its site's
// funnels was created or changed its steps (funnels.definition_changed_at; PUL-97). A dirty day is the dirty tier's,
// which rewrites every funnel; a day stamped at or after every definition is current for all of them.
func loadFunnelDefinitionStaleDays(ctx context.Context, db *database.Client) ([]funnelStaleRow, error) {
	const query = `SELECT rs.site_id, rs.date::text, rs.computed_at
		FROM rollup_state rs
		JOIN (SELECT site_id, max(definition_changed_at) AS changed FROM funnels GROUP BY site_id) f
		  ON f.site_id = rs.site_id
		WHERE rs.kind = $1 AND rs.dirty_since IS NULL AND rs.computed_at IS NOT NULL
		  AND rs.computed_at < f.changed`
	rows, err := db.GetDB().QueryContext(ctx, query, string(RollupKindFunnels))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []funnelStaleRow
	for rows.Next() {
		var r funnelStaleRow
		if err := rows.Scan(&r.siteID, &r.date, &r.computedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// rollupKindRegistered reports whether kind's writer is registered (RegisteredRollupKinds).
func rollupKindRegistered(kind RollupKind) bool {
	for _, k := range RegisteredRollupKinds() {
		if k == kind {
			return true
		}
	}
	return false
}

// sortRollupDueItems applies decision 3's ordering — a small, separately-testable function so the
// tier/within contract can be pinned directly against synthetic items, without needing real
// wall-clock due-ness to populate a due list.
func sortRollupDueItems(due []rollupDueItem) {
	sort.SliceStable(due, func(i, j int) bool {
		if due[i].tier != due[j].tier {
			return due[i].tier < due[j].tier
		}
		// * A3: within the dirty tier, round-robin rank decides BEFORE age — every owner's rank-0
		// * row sorts ahead of any owner's rank-1 row, regardless of how old that rank-1 row is.
		if (due[i].tier == rollupTierDirty || due[i].tier == rollupTierDefinition) && due[i].rrRank != due[j].rrRank {
			return due[i].rrRank < due[j].rrRank
		}
		return due[i].within < due[j].within
	})
}

// processDueList runs WriteKindRollupForDay for the due list, at most rollupMaxConcurrentWriters
// at once, and stops STARTING new writes once the pass has spent rollupPassStartBudget OR once
// ctx is done — an already-started write is never cancelled, only the decision to start another
// is gated. The ctx check (PULSE-182 integration, W3 review minor) matters distinctly from the
// budget check above it: on shutdown (workerCtx cancelled in cmd/server) or a lost distributed
// lock mid-pass, every write WriteKindRollupForDay starts after that point is doomed to fail on
// its own first DB call anyway (ctx is threaded through every statement), so starting it at all
// is pure waste — an extra goroutine, an extra advisory-lock attempt, an extra log line for a
// write that was never going to complete. Checked first, since a done ctx makes the time budget
// moot.
func (w *RollupWriter) processDueList(ctx context.Context, due []rollupDueItem, passStart time.Time) {
	sem := make(chan struct{}, rollupMaxConcurrentWriters)
	var wg sync.WaitGroup

	started := 0
	for _, item := range due {
		if ctx.Err() != nil {
			slog.Info("rollup writer: context done, stopping before starting more writes",
				"started", started, "remaining", len(due)-started, "cause", ctx.Err())
			break
		}
		if time.Since(passStart) >= rollupPassStartBudget {
			slog.Info("rollup writer: pass start-budget reached, carrying the remainder to the next pass",
				"started", started, "remaining", len(due)-started)
			break
		}

		sem <- struct{}{}
		wg.Add(1)
		started++
		go func(it rollupDueItem) {
			defer wg.Done()
			defer func() { <-sem }()
			writeCtx := ctx
			if !it.funnelsChangedAfter.IsZero() {
				writeCtx = withFunnelRewriteScope(ctx, it.funnelsChangedAfter)
			}
			if _, err := WriteKindRollupForDay(writeCtx, w.db, it.kind, it.siteID, it.startDate, it.endDate, it.dayKind); err != nil {
				if errors.Is(err, ErrRollupDayFrozen) {
					slog.Info("rollup writer: day past retention left frozen", "site", it.siteID, "date", it.date, "kind", it.kind)
					return
				}
				slog.Error("rollup writer: write failed", "site", it.siteID, "date", it.date, "kind", it.kind, "day_kind", it.dayKind, "error", err)
			}
		}(item)
	}
	wg.Wait()
}

// discoverActiveSiteIDsForRollupsProbeSQL is the per-site probe discoverActiveSiteIDsForRollups
// runs once per row of `sites` — named and package-level for the same reason
// activeSiteIDsInWindowProbeSQL (aggregator.go) is: so the plan-shape test can EXPLAIN the EXACT
// text production runs. It is its own copy, not a reference to that constant, per decision 2.
const discoverActiveSiteIDsForRollupsProbeSQL = `
	-- cerberus-visibility-exempt: picks which SITES the rollup writer considers for its
	-- today/yesterday/day-before window, not which events count — see aggregator.go's
	-- identically-reasoned discovery query, which this one deliberately does not share code
	-- with (PULSE-182 fix-round decision 2).
	SELECT EXISTS (SELECT 1 FROM events WHERE site_id = $1 AND timestamp >= $2 AND timestamp < $3)`

// discoverActiveSiteIDsForRollups is deliberately a SEPARATE query from aggregator.go's aggregate()
// discovery, not a shared helper — PULSE-182 fix-round decision 2 keeps aggregator.go and this
// writer's own discovery independent of each other, so this writer's own discovery lives here.
// Same window shape and the same reasoning as its aggregator.go sibling: NOT filtered on
// `excluded`, because this selects which SITES to consider for today/yesterday/day-before, not
// which events to count — a site whose only recent traffic is convicted must still have its
// rollups re-derived (possibly down to zero).
//
// 🔑 Routed under CH_READ_ROLLUP_DISCOVERY (database.CHRollupDiscoverySurface, through
// database.DiscoverSites — the same shape as the page_daily aggregator's and Journeys' discovery, cut
// gate 9b). Postgres `events` receives nothing after the ingest cut, and the writer keeps running there
// (the funnels kind: pulse.funnel_daily, read by every saved-funnel view), so a Postgres probe would
// find no site in any window after it: no post-cut day would ever be confirmed (each computed live,
// forever). With the surface on, the same set comes from ClickHouse (chdash EventSiteIDsCH: every site
// with a live row in the window, filtered to `sites`); after the cut the Postgres probe is refused, so
// the pass logs the error and retries, never answering from a frozen table. Measured in production
// 11-10-2026 20:01 UTC on the same instant: both engines returned the same 14 sites; the ClickHouse
// statement read 2.35 M rows (53.7 MiB) in 198 ms with 9.2 MiB of memory, the Postgres probes 601 ms
// on the standby.
func discoverActiveSiteIDsForRollups(ctx context.Context, db *database.Client, now time.Time) ([]string, error) {
	utcNow := now.UTC()
	discoveryStart := utcNow.AddDate(0, 0, -(recomputeDays + 1))
	discoveryEnd := utcNow.AddDate(0, 0, 1)
	return db.DiscoverSites(ctx, database.CHRollupDiscoverySurface, discoveryStart, discoveryEnd,
		func(ctx context.Context) ([]string, error) {
			return discoverActiveSiteIDsForRollupsPG(ctx, db, discoveryStart, discoveryEnd)
		})
}

// RollupWriterSites is the writer's site discovery for a pass at now, exported for the
// engine-equivalence test in internal/database (the same traffic on both engines, real ClickHouse).
// Production reaches it only through a pass (RunOnce, Start).
func RollupWriterSites(ctx context.Context, db *database.Client, now time.Time) ([]string, error) {
	return discoverActiveSiteIDsForRollups(ctx, db, now)
}

// discoverActiveSiteIDsForRollupsPG is the Postgres leaf: one bound-parameter probe per row of `sites`.
//
// 🔴 PR-1, L1 (an internal note §5): this used to
// be `SELECT DISTINCT site_id FROM events WHERE timestamp >= $1 AND timestamp < $2`, scanning the
// whole discovery window across every partition on every pass. The obvious replacement —
// `SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id AND
// <window>)` — is FLATTENED by the planner into a semijoin that still forces a full Seq Scan of
// the current month's partition (measured on the production standby; an inner LIMIT 1 does not
// help, because Postgres strips LIMIT from EXISTS before planning). This writer, like
// aggregator.go's activeSiteIDsInWindow, instead reads `sites` once and probes each site with its
// own statement — the site id bound as a plain parameter, nothing for the planner to flatten — so
// each probe gets the per-partition index on (site_id, timestamp, ...) instead. This is its own
// copy of that shape rather than a call to aggregator.go's function, per decision 2 above.
//
// The returned set is identical to the old DISTINCT query's for every database state —
// events.site_id references sites(id) ON DELETE CASCADE, so every events row's site_id names a
// real sites row, including a soft-deleted one — and this deliberately probes every row of
// `sites` unfiltered by deleted_at or anything else, for the same reason the comment above gives.
func discoverActiveSiteIDsForRollupsPG(ctx context.Context, db *database.Client, discoveryStart, discoveryEnd time.Time) ([]string, error) {
	siteRows, err := db.GetDB().QueryContext(ctx, `SELECT id FROM sites`)
	if err != nil {
		return nil, err
	}
	var allSites []string
	for siteRows.Next() {
		var id string
		if err := siteRows.Scan(&id); err != nil {
			siteRows.Close()
			return nil, err
		}
		allSites = append(allSites, id)
	}
	if err := siteRows.Err(); err != nil {
		siteRows.Close()
		return nil, err
	}
	siteRows.Close()

	var siteIDs []string
	for _, id := range allSites {
		var hit bool
		if err := db.GetDB().QueryRowContext(ctx, discoverActiveSiteIDsForRollupsProbeSQL, id, discoveryStart, discoveryEnd).Scan(&hit); err != nil {
			return nil, err
		}
		if hit {
			siteIDs = append(siteIDs, id)
		}
	}
	return siteIDs, nil
}

// loadRollupStates reads rollup_state for every given site, EVERY REGISTERED KIND included and no
// other (rollupKindsArg) — not just the 3-day candidate dates: filtering further in Go is simpler
// than a composite-key IN-list, and rollup_state is small.
func loadRollupStates(ctx context.Context, db *database.Client, siteIDs []string) (map[siteDateKindKey]rollupStateRow, error) {
	out := make(map[siteDateKindKey]rollupStateRow)
	if len(siteIDs) == 0 {
		return out, nil
	}
	const query = `
		SELECT site_id, date::text, kind, computed_at, duration_ms, dirty_since
		FROM rollup_state WHERE site_id = ANY($1) AND kind = ANY($2)`
	rows, err := db.GetDB().QueryContext(ctx, query, pq.Array(siteIDs), rollupKindsArg())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var siteID, date, kind string
		var r rollupStateRow
		if err := rows.Scan(&siteID, &date, &kind, &r.computedAt, &r.durationMs, &r.dirtySince); err != nil {
			return nil, err
		}
		out[siteDateKindKey{siteID, date, RollupKind(kind)}] = r
	}
	return out, rows.Err()
}

type dirtyStateRow struct {
	siteID     string
	date       string
	kind       RollupKind
	dirtySince sql.NullTime
}

// loadDirtyRollupStates reads every rollup_state row of a registered kind (rollupKindsArg) with
// dirty_since NOT NULL, regardless of site or how far outside any discovery window it falls — the
// partial index on dirty_since (migrations/207_dashboard_rollups.sql) makes this cheap even though
// it is unscoped by site.
func loadDirtyRollupStates(ctx context.Context, db *database.Client) ([]dirtyStateRow, error) {
	const query = `SELECT site_id, date::text, kind, dirty_since FROM rollup_state
		WHERE dirty_since IS NOT NULL AND kind = ANY($1)`
	rows, err := db.GetDB().QueryContext(ctx, query, rollupKindsArg())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dirtyStateRow
	for rows.Next() {
		var r dirtyStateRow
		var kind string
		if err := rows.Scan(&r.siteID, &r.date, &kind, &r.dirtySince); err != nil {
			return nil, err
		}
		r.kind = RollupKind(kind)
		out = append(out, r)
	}
	return out, rows.Err()
}

// oldestDirtySeconds feeds pulse_rollup_oldest_dirty_seconds — the age of the single oldest
// dirty_since value among the registered kinds' rollup_state rows, or 0 when nothing is dirty.
func oldestDirtySeconds(ctx context.Context, db *database.Client, now time.Time) (float64, error) {
	var oldest sql.NullTime
	err := db.GetDB().QueryRowContext(ctx,
		`SELECT MIN(dirty_since) FROM rollup_state WHERE dirty_since IS NOT NULL AND kind = ANY($1)`,
		rollupKindsArg(),
	).Scan(&oldest)
	if err != nil {
		return 0, err
	}
	if !oldest.Valid {
		return 0, nil
	}
	return now.Sub(oldest.Time).Seconds(), nil
}

// convictionMarkGate throttles markConvictionDirtyRollups to at most one real derivation per
// convictionScanInterval (PR-1, L2a; selfheal.go names the constant). It is this writer's own
// gate, independent of selfheal.go's convictionSpanCache — per PULSE-182 fix-round decision 2,
// which keeps this package's two loops from sharing code with each other.
//
// Unlike convictionSpanCache, there is no RESULT to cache: markConvictionDirtyRollups writes
// directly to rollup_state and returns only an error. "Reusing the last result" here means
// skipping the call entirely and leaving whatever dirty marks the last successful call already
// wrote in place — safe precisely because markConvictionDirtyRollups is idempotent
// (TestMarkConvictionDirtyRollupsIsIdempotentAgainstRederivation pins that): skipping a pass
// never permanently loses a mark that is still outstanding, because the computed_at-vs-decided_at
// guard means the NEXT due call derives from cerberus_decisions again and marks anything still
// unmarked — it does not depend on having run every single pass to find it.
//
// 🔴 The asymmetry with convictionSpanCache is deliberate and is the one easy way to get this
// gate wrong: convictionSpanCache may safely re-return a STALE cached slice forever (re-deriving
// it later is a no-op, since aggregateSite re-derives the same correct value whether this cycle
// runs it now or five minutes from now). This gate may NOT suppress the mark forever, and may
// NOT re-mark already-incorporated work on every pass either — both failure shapes are real:
// skipping markConvictionDirtyRollups past the point where a conviction has aged out of
// selfHealLookback would lose the mark with nothing left to re-derive it from, and removing the
// computed_at guard entirely (not this gate's job, but easy to reach for "simplicity") would
// reproduce the exact unthrottled-for-48h shape this function's own doc comment below describes.
// This gate only ever widens the GAP between derivations; it never changes what a derivation,
// once it runs, decides to mark.
type convictionMarkGate struct {
	mu         sync.Mutex
	hasRun     bool
	computedAt time.Time
}

// run calls compute() if the gate is due (never run, or last successful run was
// convictionScanInterval or more ago), and records the outcome. It returns nil without calling
// compute at all when the gate is not due — that skip IS the throttle.
//
// 🔴 The mutex is held across the ENTIRE due-check + compute() + record sequence, mirroring
// convictionSpanCache.get() exactly (selfheal.go) — both already accept serializing a real DB
// call under the lock, so this is not a new tradeoff. A lock-check-unlock-compute-relock shape
// is a TOCTOU gap: every concurrent caller observes `due == true` before the first one finishes
// and records the outcome, so none of them are actually throttled against each other. Today's
// only caller runs on a single goroutine (see Aggregator's lockOwner comment in aggregator.go /
// the identical note on convictionSpanCache), so the gap is latent, not live — the lock is held
// end to end anyway so this stays true if that invariant ever changes, and so a concurrent-call
// test can pin it without relying on the invariant holding forever (see
// TestConvictionMarkGateSerializesConcurrentCallers in conviction_scan_gate_test.go).
//
// 🔴 An error is NEVER cached: hasRun/computedAt are left exactly as they were, so the very next
// pass (≤45s later in production) retries immediately rather than leaving dirty-marking off for
// the rest of the interval because of one transient failure.
func (g *convictionMarkGate) run(now time.Time, compute func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	due := !g.hasRun || now.Sub(g.computedAt) >= convictionScanInterval
	if !due {
		return nil
	}

	if err := compute(); err != nil {
		return err
	}

	g.hasRun = true
	g.computedAt = now
	return nil
}

// markConvictionDirtyRollupsThrottled is RunOnce's own entry point into markConvictionDirtyRollups
// — gated by convictionScanGate, with markConvictionDirtyRollupsForTest as the same kind of test
// seam Aggregator.convictionSpansForTest is in aggregator.go.
func (w *RollupWriter) markConvictionDirtyRollupsThrottled(ctx context.Context, now time.Time) error {
	compute := w.markConvictionDirtyRollupsForTest
	if compute == nil {
		compute = func(ctx context.Context, now time.Time) error {
			since := now.Add(-selfHealLookback)
			if !w.convictionsCaughtUp {
				if err := w.captureCatchUpRef(ctx); err != nil {
					return err
				}
				since = convictionCatchUpSince(now, w.catchUpRef)
			}
			derive := w.deriveConvictionsForTest
			if derive == nil {
				derive = func(ctx context.Context, since time.Time) error { return markConvictionDirtyRollups(ctx, w.db, since) }
			}
			if err := derive(ctx, since); err != nil {
				return err
			}
			w.convictionsCaughtUp = true
			return nil
		}
	}
	return w.convictionScanGate.run(now, func() error { return compute(ctx, now) })
}

// convictionCatchUpSince is where a writer's FIRST conviction derivation starts, given the registered
// kinds' last completed write (lastRollupWrite): selfHealLookback before that write, or before now when
// nothing was ever written — the window the last derivation before that write covered. A writer that
// was not running (ROLLUP_WRITER_ENABLED off, the ingest cut flipped with it off, a crash loop) derived
// no conviction meanwhile, and a conviction decided in the gap would otherwise age out of the 48-hour
// window before anything marked its days, so the funnel days it changed would keep their stored numbers
// forever (the readers serve a confirmed day dirty or not).
// Re-deriving an already-incorporated conviction is a no-op (the upsert's computed_at < decided_at
// guard), so reaching back further than needed costs one wider read, once per process. Bounded by
// rollupConvictionCatchUpMax; past it the older convictions are left to a backfill, logged.
func convictionCatchUpSince(now time.Time, last sql.NullTime) time.Time {
	since := now.Add(-selfHealLookback)
	if !last.Valid {
		return since
	}
	if back := last.Time.Add(-selfHealLookback); back.Before(since) {
		since = back
	}
	if floor := now.Add(-rollupConvictionCatchUpMax); since.Before(floor) {
		slog.Warn("rollup writer: it last wrote longer ago than the conviction catch-up reaches; convictions decided before the floor are not re-derived (backfill their days with cmd/recompute-daily-stats -rollups)",
			"last_write", last.Time, "floor", floor)
		since = floor
	}
	if since.Before(now.Add(-selfHealLookback - convictionScanInterval)) {
		slog.Info("rollup writer: first conviction derivation reaches back to cover the time the writer was not running",
			"since", since, "last_write", last.Time)
	}
	return since
}

// captureCatchUpRef reads the registered kinds' last completed write once, the first time it is called
// on this writer (lastRollupWrite, or its test seam), and keeps it for every later call.
func (w *RollupWriter) captureCatchUpRef(ctx context.Context) error {
	if w.catchUpRefRead {
		return nil
	}
	read := w.lastRollupWriteForTest
	if read == nil {
		read = func(ctx context.Context) (sql.NullTime, error) { return lastRollupWrite(ctx, w.db) }
	}
	last, err := read(ctx)
	if err != nil {
		return err
	}
	w.catchUpRef, w.catchUpRefRead = last, true
	return nil
}

// lastRollupWrite is the registered kinds' last completed write, MAX(computed_at) in rollup_state
// (NULL when nothing was ever written) — while the writer runs, today's rows are rewritten every few
// minutes, so this is when it last ran.
func lastRollupWrite(ctx context.Context, db *database.Client) (sql.NullTime, error) {
	var last sql.NullTime
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT MAX(computed_at) FROM rollup_state WHERE kind = ANY($1)`, rollupKindsArg(),
	).Scan(&last); err != nil {
		return sql.NullTime{}, fmt.Errorf("rollup writer: last completed write: %w", err)
	}
	return last, nil
}

// markConvictionDirtyRollups finds every (site, session) whose conviction state changed since since
// (selfHealLookback before the pass; further back on a writer's first pass, convictionCatchUpSince) —
// the SAME underlying signal selfheal.go's convictionChangedSpans reads for
// daily_stats/page_daily's own self-heal — and marks the implicated (site, date)s dirty for
// rollups, IDEMPOTENTLY: a (site, date) already dirty, or already recomputed AFTER the latest
// conviction that implicates it, is left untouched.
//
// That second guard (computed_at < decided_at) is load-bearing and is WHY this is not simply a
// call to convictionChangedSpans followed by an unconditional dirty-mark: the underlying
// conviction keeps appearing in the 48h lookback window on every pass whether or not it has
// already been incorporated, and an unconditional re-mark would re-mark the SAME (site, date)
// dirty on every ~45s pass for the full 48h — clear it, re-mark it, clear it again — reproducing
// exactly the "unthrottled, every cycle, for 48 hours" shape review:perf measured in the inline-
// rewrite design this decouples from. Gating on computed_at vs. the conviction's own decided_at
// makes the mark fire once per actual state change rather than once per re-derivation of an
// unchanged fact.
//
// Deliberately NOT a call to (a *Aggregator).convictionChangedSpans: that method is the legacy
// loop's cached face (convictionSpanCache), and PULSE-182 fix-round decision 2 keeps this writer's
// throttle its own (convictionScanGate). Both read the SAME derivation, database.ConvictionChangedSpans,
// unfiltered by action for the reason selfheal.go gives (an allowlist would silently exclude any
// action added later, including the several other cerberus_decisions writers beyond
// MoveToQuarantine/RestoreFromQuarantine — population sweeps, the cerberus-* operator tools, the admin
// console).
//
// 🔑 Cut gate 9c, for this writer (design §4A.14, "The funnels rollup kind after the cut"). Until
// 11-10-2026 this was its own copy of that statement: cerberus_decisions joined to Postgres `events`.
// After the ingest cut a session convicted, restored or released has its rows in ClickHouse only (or
// both, for one from before the cut), so the join would find no post-cut session and never dirty its
// days. database.ConvictionChangedSpans is the cut-aware derivation: the sessions from
// cerberus_decisions (the ledger is written the same way after the cut, holds or marks), their spans
// from ClickHouse once the hold is the conviction, and an error, never the Postgres join, when the cut
// is on with no spans source installed. A dirtied day of ANY age is then recomputed by the funnels
// kind, which matters because the saved-funnel readers still serve a merely-dirty confirmed day
// (funnels_rollup_read.go): without the mark its stored numbers would stay wrong forever.
func markConvictionDirtyRollups(ctx context.Context, db *database.Client, since time.Time) error {
	changed, err := db.ConvictionChangedSpans(ctx, since)
	if err != nil {
		return err
	}
	type span struct {
		siteID      string
		first, last time.Time
		decidedAt   time.Time
	}
	spans := make([]span, 0, len(changed))
	for _, c := range changed {
		spans = append(spans, span{siteID: c.SiteID, first: c.First, last: c.Last, decidedAt: c.DecidedAt})
	}

	if len(spans) == 0 {
		return nil
	}

	siteIDs := make([]string, 0, len(spans))
	seenSite := make(map[string]bool)
	for _, s := range spans {
		if !seenSite[s.siteID] {
			seenSite[s.siteID] = true
			siteIDs = append(siteIDs, s.siteID)
		}
	}
	siteTimezones, err := db.GetSiteTimezones(ctx, siteIDs)
	if err != nil {
		slog.Warn("rollup writer: failed to load timezones for conviction spans, falling back to UTC", "error", err)
		siteTimezones = make(map[string]string)
	}

	// * Expand each span into its local calendar days (mirroring buildJobs' source-2 loop in
	// * selfheal.go, deliberately not shared code with it — see this function's own doc comment),
	// * capped at maxSelfHealDaysPerSession for the same reason selfheal.go caps it: a session_id
	// * spanning months is a client recycling an identifier, not a visit.
	type pending struct {
		siteID, date string
		decidedAt    time.Time
	}
	// * Keyed on (site, date) only, NOT (site, date, kind) — this is deriving WHICH site-days a
	// * conviction implicates, before any kind exists in the picture at all; the per-kind fanout
	// * happens once, below, in the upsert's own CROSS JOIN.
	type convictionSpanKey struct{ site, date string }
	byKey := make(map[convictionSpanKey]pending)
	for _, s := range spans {
		loc := siteLocation(s.siteID, siteTimezones)
		last := localDayStart(s.last, loc)
		day := localDayStart(s.first, loc)
		for n := 0; !day.After(last); n++ {
			if n >= maxSelfHealDaysPerSession {
				break
			}
			date := day.Format("2006-01-02")
			key := convictionSpanKey{s.siteID, date}
			if existing, ok := byKey[key]; !ok || s.decidedAt.After(existing.decidedAt) {
				byKey[key] = pending{siteID: s.siteID, date: date, decidedAt: s.decidedAt}
			}
			day = day.AddDate(0, 0, 1)
		}
	}
	if len(byKey) == 0 {
		return nil
	}

	siteArr := make([]string, 0, len(byKey))
	dateArr := make([]string, 0, len(byKey))
	decidedArr := make([]string, 0, len(byKey))
	for _, p := range byKey {
		siteArr = append(siteArr, p.siteID)
		dateArr = append(dateArr, p.date)
		// * RFC3339Nano (no space), passed as text and cast in SQL — pq's GenericArray does not
		// * quote a bare time.Time element when serializing a []time.Time array, which would
		// * otherwise emit an unquoted timestamp containing a space into the array literal.
		// * []string always goes through pq's StringArray, which always quotes.
		decidedArr = append(decidedArr, p.decidedAt.UTC().Format(time.RFC3339Nano))
	}

	// * ONE batched statement for however many (site, date) pairs this pass found — decision 4's
	// * "one cheap statement, batched". The correlated subquery against `incoming` is what lets
	// * the ON CONFLICT...WHERE guard compare against EACH row's own decided_at, which a plain
	// * EXCLUDED reference cannot do (decided_at is not a column of rollup_state).
	// * C (lane contract): fan out to EVERY REGISTERED KIND via a CROSS JOIN — a conviction
	// * invalidates every kind's rollup for the implicated site-day, not only the dashboard's, so
	// * one dirty-marking pass here is what keeps V's and F's own corrections flowing without
	// * either lane needing its own conviction-reading code. The correlated decided_at subquery
	// * still keys on (site_id, date) alone — `incoming` carries exactly one row per (site, date)
	// * regardless of how many kinds the CROSS JOIN fans it out to for the INSERT itself.
	kinds := make([]string, 0, len(rollupKindOrder))
	for _, k := range RegisteredRollupKinds() {
		kinds = append(kinds, string(k))
	}
	const upsert = `
		WITH incoming (site_id, date, decided_at) AS (
			SELECT unnest($1::uuid[]), unnest($2::date[]), unnest($3::text[])::timestamptz
		)
		INSERT INTO rollup_state (site_id, date, kind, dirty_since)
		SELECT i.site_id, i.date, k, NOW() FROM incoming i CROSS JOIN unnest($4::text[]) AS k
		ON CONFLICT (site_id, date, kind) DO UPDATE SET
			dirty_since = NOW()
		 WHERE rollup_state.dirty_since IS NULL
		   AND (rollup_state.computed_at IS NULL
		        OR rollup_state.computed_at < (
		            SELECT i.decided_at FROM incoming i
		             WHERE i.site_id = rollup_state.site_id AND i.date = rollup_state.date
		        ))`
	_, err = db.GetDB().ExecContext(ctx, upsert, pq.Array(siteArr), pq.Array(dateArr), pq.Array(decidedArr), pq.Array(kinds))
	return err
}

// warmRollupWriterMetrics creates every (kind, day_kind) cell of the writer's labelled counters at
// boot, from the kind registry itself, so an increase() alert on one sees its first occurrence (a
// cell born at 1 shows no increase; internal/metrics/warming_test.go has the history).
func warmRollupWriterMetrics() {
	for _, kind := range RegisteredRollupKinds() {
		for _, dayKind := range []string{DayKindToday, DayKindClosed, DayKindDirty, DayKindBackfill, DayKindDefinition} {
			metrics.RollupDaysFrozen.WithLabelValues(string(kind), dayKind).Add(0)
		}
	}
}
