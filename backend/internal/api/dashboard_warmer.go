package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * DashboardWarmer keeps open "Today" dashboards' cache entries warm, off the request
// * path, so a request landing the instant an entry expires finds a fresh one instead of
// * triggering the dashboard build itself (PULSE-201). Before the ingest cut it never adds
// * load to the primary: every pass is gated on the replica being healthy, and every read
// * it makes is replica-only. After the cut the build reads ClickHouse and the gate is
// * open (warmGateOpen).
// *
// * Shape, in order, once per tick:
// *  1. Skip the whole pass unless warmGateOpen (outcome skipped_replica).
// *  2. List (and prune) the registry of recently-viewed Today dashboards, capped at
// *     dashboardWarmerMaxKeys per pass.
// *  3. For each key: resolve Today for that site, check the cached entry's remaining
// *     TTL, and warm it — under a cross-pod lock, BUILDING DIRECTLY (not through
// *     GetDashboardHandler's singleflight group — PULSE-223, see warmOne) — only when
// *     it is missing or about to expire.
type DashboardWarmer struct {
	db    *database.Client
	cache *cache.DashboardCache
	lock  *distributed.Lock

	// * sem is the pod-wide cap on concurrent BUILDS (dashboardWarmerConcurrency). A FIELD, not a
	// * channel allocated fresh inside runPass: passes dispatched a tick apart now routinely
	// * overlap in time (round-2 review finding 3 — see runPass's own comment), so the cap has to
	// * be shared across every tick's dispatch, not reset every time runPass is called.
	sem chan struct{}

	// * inflightMu/inflight track which registered keys THIS POD currently has a build running
	// * for, keyed by warmKeyID. Checked at the START of every tick's evaluation of a key, before
	// * any Redis or Postgres call: a key already building is skipped outright, cheaply, rather
	// * than re-evaluated or re-queued. This is a same-process optimisation layered OVER the
	// * existing cross-pod Redis lock (buildAndCache still acquires it) — not a replacement for
	// * it: two different pods' in-flight maps know nothing of each other, and the lock is what
	// * actually prevents two pods racing to rebuild the same key.
	//
	// * This is deliberately NOT where the backoff below lives, even though both are
	// * "per-key, same-process" at first glance: a key already building is a fact ONLY this
	// * pod's own goroutine can know (the build is its own in-flight call), so an in-memory map
	// * loses nothing by being per-pod. A backoff is the opposite — it describes a FLEET-WIDE
	// * fact (this key's build keeps failing, wherever it runs), so per-pod storage for IT loses
	// * exactly what makes it useful. See recordFailure's own comment (PULSE-235 round 3).
	inflightMu sync.Mutex
	inflight   map[string]struct{}

	// * buildFn is the warmer's own call into the dashboard build (normally buildDashboard) —
	// * a seam so a test (same package) can make one key's build controllably slow or make it
	// * fail, without touching the database layer. Production code never overrides it.
	buildFn func(ctx context.Context, db *database.Client, dashboardCache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error)
}

// NewDashboardWarmer constructs a warmer. lock should be a distributed.Lock scoped to
// its own key prefix (never the one shared with the aggregator/flow-aggregator jobs —
// this lock's names are per-cache-key, not per-job, and sharing a namespace with a
// fixed-name job lock is merely unnecessary, but giving it its own keeps the two
// families of lock names impossible to confuse when reading Redis directly).
func NewDashboardWarmer(db *database.Client, dashboardCache *cache.DashboardCache, lock *distributed.Lock) *DashboardWarmer {
	return &DashboardWarmer{
		db:       db,
		cache:    dashboardCache,
		lock:     lock,
		sem:      make(chan struct{}, dashboardWarmerConcurrency),
		inflight: make(map[string]struct{}),
		buildFn:  buildDashboard,
	}
}

const (
	// * dashboardWarmerTick is how often a pass runs.
	dashboardWarmerTick = 10 * time.Second

	// * dashboardWarmerSeenWindow is how far back the registry is consulted: a
	// * dashboard nobody has requested in this long is not kept warm.
	dashboardWarmerSeenWindow = 10 * time.Minute

	// * dashboardWarmerMaxKeys bounds how many sites one pass warms, so a registry that
	// * somehow grew large cannot turn one tick into an unbounded fan-out of fan-outs.
	// * runPass enforces this by slicing keys[:dashboardWarmerMaxKeys] with no re-sort
	// * of its own — that is only correct because ListTodayDashboards is contracted to
	// * return most-recently-touched first, so the slice keeps the newest touches, not
	// * whichever the registry happened to store first (PULSE-225 review).
	dashboardWarmerMaxKeys = 50

	// * dashboardWarmerFreshTTL is the FLOOR of dashboardWarmerRefreshThreshold (PULSE-235) and,
	// * for a site whose last build is unmeasured or fast, its whole value — an entry whose
	// * remaining TTL is at least this long is left alone. Below it (including missing, which
	// * reads as a TTL of 0) the warmer rebuilds. 35 s of the 60 s TTL: a background build runs on
	// * only dashboardWarmerQuerySlots concurrent queries, so it is slower than a request's
	// * build, and it must finish before the entry it replaces expires. With the 10 s tick a
	// * rebuild starts with 25-35 s of the old entry left, which covers a build at the
	// * relaxed per-query budget below. A SLOWER site needs more head start than this fixed
	// * number gives it, which is what dashboardWarmerRefreshThreshold scales up for.
	dashboardWarmerFreshTTL = 35 * time.Second

	// * dashboardWarmerThresholdBuildMultiple and dashboardWarmerThresholdPad are
	// * dashboardWarmerRefreshThreshold's (PULSE-235) scaling constants: a site whose last build
	// * took buildDuration needs roughly that long again for the NEXT background build (the
	// * warmer's relaxed, query-slot-limited pace is not meaningfully faster than its own last
	// * run), so the warmer starts that rebuild with 1.25x headroom over the measured build time
	// * plus a flat 10 s pad for scheduling/lock/tick jitter — never less than
	// * dashboardWarmerFreshTTL, which the threshold function's own max() enforces.
	dashboardWarmerThresholdBuildMultiple = 1.25
	dashboardWarmerThresholdPad           = 10 * time.Second

	// * dashboardWarmerRelaxedDeadline is the per-query timeout floor a warmer build
	// * runs with (WithRelaxedDeadline) — longer than the request path's 8-12s because
	// * nothing is waiting on it, and kept under the replica's
	// * max_standby_streaming_delay (30s) so a slow query is cancelled by this context
	// * before the replica itself would cancel it as a standby conflict.
	dashboardWarmerRelaxedDeadline = 25 * time.Second

	// * dashboardWarmerLockTTL bounds how long one pod may hold a per-key build lock.
	dashboardWarmerLockTTL = 60 * time.Second

	// * dashboardWarmerPerKeyTimeout bounds one site's whole warm attempt (site lookup
	// * + TTL check + lock + build), independent of any other key in the same pass.
	// *
	// * 🔑 PULSE-235 round 2, finding 4 asked whether this should scale with a site's own last
	// * measured build time (bounded, e.g. min(max(40s, 1.5×lastBuild), 60s)), the same way
	// * dashboardWarmerRefreshThreshold already does. DECIDED AGAINST, for now: the per-key
	// * backoff this round introduces (dashboardWarmerFailureBackoffMultiple/Min/Max) already
	// * solves the actual problem finding 4 reported — a failing site being retried every 10s
	// * forever — by making retries LESS FREQUENT, which is a strictly safer lever than making
	// * each individual attempt run LONGER. Extending this constant would let a single key hold
	// * one of only dashboardWarmerConcurrency (2) pod-wide build slots for up to 60s instead of
	// * 40s, worsening exactly the contention finding 3's non-blocking pass model exists to
	// * relieve, for a site that is — by definition, if it's taking that long — already the one
	// * most likely to be struggling. It would also need justifying against the replica's own
	// * max_standby_streaming_delay (30s, dashboardWarmerRelaxedDeadline's own comment) and the
	// * request path's per-query budget, neither of which a longer OUTER per-key bound changes
	// * anything about — the relaxed per-query deadline (25s) already caps what one query inside
	// * the build may take, independent of this constant. Revisit only if the backoff alone proves
	// * insufficient, with real production data on how often a site's build time grows so much
	// * between attempts that 40s truncates an otherwise-successful build.
	dashboardWarmerPerKeyTimeout = 40 * time.Second

	// * dashboardWarmerConcurrency caps how many builds one pod runs at once — the
	// * warmer shares the dashboard fan-out's own per-site/global query semaphores, so
	// * this is about not flooding the singleflight group and the replica with more
	// * concurrent 21-query builds than the pod can usefully run in parallel.
	dashboardWarmerConcurrency = 2

	// * dashboardWarmerQuerySlots is the pod-wide number of warmer QUERIES in flight at once,
	// * across every build (warmerQuerySem). A background build never takes the per-site or
	// * global slots a person's request queues on (review of PULSE-201: holding those for up to
	// * the relaxed 25 s would make the person this exists for wait behind it for any other view
	// * of the same site). 4 of the replica pool's 10 connections per pod leaves the rest to
	// * requests.
	dashboardWarmerQuerySlots = 4

	// * dashboardWarmerSlowBuildLog: a successful build at or above this is worth one
	// * INFO line (siteID, seconds) — small sites build in well under a second and
	// * would otherwise make every tick noisy for nothing anyone needs to read.
	dashboardWarmerSlowBuildLog = 2 * time.Second

	// * dashboardWarmerLockReleaseTimeout bounds the Release call, deliberately run
	// * against its OWN short-lived background context rather than the per-key context
	// * that just expired or was cancelled — a lock must still be released even when
	// * the build that held it ran out the clock.
	dashboardWarmerLockReleaseTimeout = 5 * time.Second

	// * dashboardWarmerFailureBackoffMultiple/Min/Max (PULSE-235 round 2, finding 4) size the
	// * per-key backoff recordFailure applies after a failed or timed-out build: clamp(multiple ×
	// * attemptDuration, min, max). A site whose build reaches the fixed
	// * dashboardWarmerPerKeyTimeout deadline (40s) without ever succeeding used to be retried
	// * EVERY pass (10s later) with no backoff at all, because only a success writes
	// * BuildDuration — a failing site never earns the cost-proportional TTL that would otherwise
	// * slow its own re-check cadence down. 4× is the same reasoning dashboardWarmerRefreshThreshold
	// * uses for a SUCCESSFUL build's next rebuild (roughly as long again, since the warmer's own
	// * pace is not meaningfully faster than its last attempt) — a failed attempt gets the same
	// * multiple applied to how long IT took to fail, not to a successful build's time (there
	// * isn't one). The 60s floor keeps a merely-slow-but-fast-failing site (a quick connection
	// * refusal, say) from being retried faster than the warmer's own tick granularity would make
	// * useful; the 300s ceiling matches closedRangeCacheTTL/the open-range TTL's own ceiling, so
	// * a failing key is never backed off longer than a successful one's TTL would have lasted.
	dashboardWarmerFailureBackoffMultiple = 4
	dashboardWarmerFailureBackoffMin      = 60 * time.Second
	dashboardWarmerFailureBackoffMax      = 300 * time.Second

	// * dashboardWarmerBackoffWriteTimeout bounds the Redis write that records a failure's
	// * backoff (PULSE-235 round 3, finding 1) — run, like the lock release above, on a context
	// * DETACHED from the attempt's own (parentCtx is typically already Done on this path: a
	// * "timeout" failure means it just expired), so the one outcome most worth recording a
	// * backoff for is never the one case this write cannot reach Redis in time for.
	dashboardWarmerBackoffWriteTimeout = 5 * time.Second

	// * dashboardWarmerBackoffCheckTimeout bounds the Redis EXISTS behind isBackingOff. That check
	// * runs in runPass's SEQUENTIAL per-key loop, before the key's own 40s budget exists, so
	// * without its own bound one stalled Redis call would hold up every key after it in the same
	// * tick. A check that times out fails open (the key is treated as not backing off).
	dashboardWarmerBackoffCheckTimeout = 1 * time.Second
)

// * warmerQuerySem is the pod-wide budget for warmer queries (dashboardWarmerQuerySlots).
var warmerQuerySem = make(chan struct{}, dashboardWarmerQuerySlots)

// Run ticks every dashboardWarmerTick until ctx is done, warming any Today dashboard
// whose cache entry is missing or about to expire. flags carries the dashboard-warmer-disabled kill
// switch (fails open: the warmer is a pure optimisation, so a pod whose Unleash has not answered keeps
// warming) and is required: DASHBOARD_WARMER_ENABLED is gone, and this switch is the only way to stop it.
func (w *DashboardWarmer) Run(ctx context.Context, flags features.Flags) {
	if flags == nil {
		panic("api: DashboardWarmer.Run needs the feature flags that carry " + features.DashboardWarmerDisabled)
	}
	t := time.NewTicker(dashboardWarmerTick)
	defer t.Stop()
	var paused *bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.tick(ctx, flags, &paused)
		}
	}
}

// tick runs one pass unless the kill switch is engaged; a change of state is logged once, not every
// ten seconds. paused is the previous tick's answer, nil before the first.
func (w *DashboardWarmer) tick(ctx context.Context, flags features.Flags, paused **bool) {
	engaged := flags.Disabled(features.DashboardWarmerDisabled, features.FailOpen)
	if *paused == nil || **paused != engaged {
		if engaged {
			slog.Warn("dashboard warmer paused: the dashboard-warmer-disabled kill switch is engaged")
		} else if *paused != nil {
			slog.Info("dashboard warmer resumed: the dashboard-warmer-disabled kill switch is clear")
		}
		*paused = &engaged
	}
	if engaged {
		return
	}
	w.runPass(ctx)
}

// warmGateOpen reports whether a warm build may run now. Before the ingest cut a warm build IS the
// dashboard's Postgres fan-out, so it runs only while the read replica is healthy (PULSE-201). After
// the cut (database.PostgresEventsRetired) the build reads ClickHouse — the per-card Postgres path is
// refused (refusePerCardAfterCut) — and its only Postgres reads are the site row, the import scope and
// the goals, the same few indexed lookups every request makes. ClickHouse is protected the way it is
// for every background build: the live-concurrency gate turns the warm away (skipped_yield).
//
// 🔴 There is also no replica to wait for since postgres-main became one instance (Phase 6,
// 12-10-2026): gated on ReplicaHealthy alone, the warmer skipped every pass from that evening, so
// every open Today dashboard was rebuilt on the request path whenever its 60 s entry expired —
// /dashboard p50 0.10 → 0.67 s and requests under 100 ms 52–96 % → 26–30 % (13-10-2026). The same
// thing, measured before the cut, on 10-10 12:00–18:00: no warm builds, 0.4 % under 100 ms.
func (w *DashboardWarmer) warmGateOpen() bool {
	return database.PostgresEventsRetired() || w.db.ReplicaHealthy()
}

// warmReadCtx marks one of the warmer's Postgres reads: replica-only before the cut, so it can never
// land on the primary (database.WithReplicaOnly); replica-preferred after it (database.WithReadReplica:
// the primary when no replica is configured or healthy), for warmGateOpen's reason.
func warmReadCtx(ctx context.Context) context.Context {
	if database.PostgresEventsRetired() {
		return database.WithReadReplica(ctx)
	}
	return database.WithReplicaOnly(ctx)
}

// runPass is one tick: list the registry, then EVALUATE every key it names — cheaply, always —
// and dispatch a build for whichever ones are actually due. It never waits for a dispatched
// build to finish (round-2 review finding 3): Run() calls runPass synchronously, once per tick,
// and a build that outlives its own tick must not stretch every OTHER key's re-check cadence, or
// coalesce the ticker itself.
//
// 🔴 This used to wg.Wait() for every dispatched key's warmOne call to finish, behind a 2-slot
// semaphore allocated FRESH inside this function. One slow build (the busiest site's Today,
// measured 32-40s during the 02-10 peak) could hold one of those 2 slots for its whole duration;
// with only 50 keys max and 2 slots, the PASS itself took as long as its slowest key, and
// time.Ticker drops ticks nobody received in time rather than queuing them — so a 40s pass turned
// a 10s re-check cadence into a ~40s one, for every OTHER key in that pass too, not just the slow
// one. Now: the per-key EVALUATION (site lookup + TTL check, both cheap, replica-only reads) runs
// for every key every tick regardless of what else is building; only the expensive BUILD is
// gated, by a slot on w.sem (a POD-WIDE field, not a per-pass local, because builds dispatched a
// tick apart now routinely overlap) acquired NON-BLOCKINGLY — a due key with no free slot right
// now is left for the next tick, never queued, so a backlog can never grow. A key whose build
// from an earlier tick is still running is skipped at the very first check (inflight), before any
// Redis or Postgres call for it at all. The per-key cross-pod lock in buildAndCache is unchanged.
func (w *DashboardWarmer) runPass(ctx context.Context) {
	passStart := time.Now()
	defer func() {
		metrics.DashboardWarmerPassSeconds.Observe(time.Since(passStart).Seconds())
	}()

	// * The replica gate comes FIRST, before anything else in a pass touches Redis or
	// * Postgres: before the cut a warmer whose replica is down must do nothing, not fall
	// * back to warming from the primary, which is exactly the load this exists to keep off it.
	if !w.warmGateOpen() {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_replica").Inc()
		return
	}

	keys, err := w.cache.ListTodayDashboards(ctx, time.Now().Add(-dashboardWarmerSeenWindow))
	if err != nil {
		slog.Warn("dashboard warmer: listing the today-dashboard registry failed", "error", err)
		return
	}

	if len(keys) > dashboardWarmerMaxKeys {
		slog.Warn("dashboard warmer: more today-dashboards than one pass can warm",
			"total", len(keys), "cap", dashboardWarmerMaxKeys, "dropped", len(keys)-dashboardWarmerMaxKeys)
		// * Keeps the dashboardWarmerMaxKeys MOST recently touched keys, never the
		// * oldest: ListTodayDashboards is contracted to return most-recent-first, so
		// * this front slice is a "keep the newest" cut, not an arbitrary one. Do not
		// * reorder or re-sort keys here — that contract is the whole reason a plain
		// * slice is correct.
		keys = keys[:dashboardWarmerMaxKeys]
	}
	metrics.DashboardWarmerKeys.Set(float64(len(keys)))

	for _, key := range keys {
		w.evaluateKey(ctx, key)
	}
}

// warmKeyID identifies a registered key for the in-flight map — SiteID+Interval+Limit, the same
// identity the registry itself tracks (cache.TodayDashboardKey), never derived from a resolved
// cache key: resolving THAT needs a site lookup (for its timezone), which is exactly the Postgres
// call evaluateKey must be able to skip outright for a key it already knows is building.
func warmKeyID(k cache.TodayDashboardKey) string {
	return k.SiteID + "\x1f" + k.Interval + "\x1f" + strconv.Itoa(k.Limit)
}

// evaluateKey is runPass's per-key step, run for EVERY registered key on EVERY tick: cheap by
// construction (a same-process map check, then — only if not already in flight — a site lookup
// and a Redis TTL/build-duration read, all replica-only, never the 21-query fan-out), so one
// slow BUILD elsewhere can never stop this key from being checked on schedule.
//
//   - Already building (this pod): skipped immediately, before any Redis or Postgres call.
//   - Backing off (any pod, fleet-wide — isBackingOff): skipped immediately, before the site
//     lookup resolveWarmTarget would otherwise do (PULSE-235 round 3, finding 3) — this check
//     needs only the key's identity, never the resolved Today window.
//   - Not due (checkDue): skipped (its own "skipped_fresh" metric).
//   - Due, but no build slot free right now: skipped this tick ("skipped_busy") — tried again
//     next tick, never queued.
//   - Due, and a slot is free: dispatched in its own goroutine, which outlives this call.
func (w *DashboardWarmer) evaluateKey(parent context.Context, key cache.TodayDashboardKey) {
	id := warmKeyID(key)

	w.inflightMu.Lock()
	_, busy := w.inflight[id]
	w.inflightMu.Unlock()
	if busy {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_inflight").Inc()
		return
	}

	if w.isBackingOff(parent, key) {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_backoff").Inc()
		return
	}

	keyCtx, cancel := context.WithTimeout(parent, dashboardWarmerPerKeyTimeout)

	target, ok := w.resolveWarmTarget(keyCtx, key)
	if !ok {
		cancel()
		return
	}
	if !w.checkDue(keyCtx, key, target) {
		cancel()
		return
	}

	select {
	case w.sem <- struct{}{}:
	default:
		cancel()
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_busy").Inc()
		return
	}

	w.inflightMu.Lock()
	w.inflight[id] = struct{}{}
	w.inflightMu.Unlock()
	metrics.DashboardWarmerInflight.Inc()

	go func() {
		defer cancel()
		defer func() { <-w.sem }()
		defer func() {
			w.inflightMu.Lock()
			delete(w.inflight, id)
			w.inflightMu.Unlock()
			metrics.DashboardWarmerInflight.Dec()
		}()
		w.buildAndCache(keyCtx, key, target)
	}()
}

// dashboardWarmerRefreshThreshold decides the remaining-TTL threshold below which warmOne
// rebuilds a Today entry (PULSE-235): refresh when the remaining TTL is below
// max(dashboardWarmerFreshTTL, min(1.25×lastBuild+10s, entryTTL/2)), i.e. a slow site gets a head
// start proportional to how long its OWN last build took, rather than everyone sharing one fixed
// 35s number sized for a fast build — capped so a sufficiently slow build is never told to refresh
// with less than half its own entry's remaining life ahead of it.
//
// 🔴 The outer max(floor, …) is applied LAST, after the half-TTL cap — not the other way around,
// which is how an earlier version of this function was written and the round-2 review's first
// finding (PULSE-235): clamping to the floor FIRST and the half-cap SECOND let a half-TTL that was
// itself below the floor pull an already-floored result back down. For lastBuild in the narrow
// band (~15s–17.5s) where 4×lastBuild has JUST pushed entryTTL past its 60s class minimum, half of
// that barely-extended TTL (e.g. half of 61s is 30.5s) is still under 35s — the old order gave
// 15s→35s, 15.001s→30.002s, 16s→32s, 17.5s→35s: a threshold that DROPS as lastBuild grows, and
// briefly sits below the 35s floor this function's own contract promises unconditionally. Taking
// the max with the floor after the half-cap makes the floor an absolute lower bound no matter what
// half of entryTTL happens to be, and the whole expression is monotonic non-decreasing in
// lastBuild — proven across a millisecond sweep of the full practical range in
// TestDashboardWarmerRefreshThresholdIsMonotonicNeverBelowFloorAndBelowEntryTTL. The half-cap and
// the floor still each do their own job (damping an unbounded lastBuild once entryTTL itself caps
// at closedRangeCacheTTL; never returning less than today's 35s for a fast site) — they just no
// longer fight each other at the one boundary where both used to have an opinion.
//
// lastBuild<=0 ("not measured" — see cache.DashboardCachedData.BuildDuration) still returns
// dashboardWarmerFreshTTL exactly — today's pre-PULSE-235 behaviour — but no longer as a special
// early return: raw (1.25×lastBuild+10s) is at most 10s whenever lastBuild<=0, always below both
// the floor and entryTTL/2 (which ResolveDashboardTTL's own floor keeps at 30s or more), so
// min(raw, half) is always below the floor and max() resolves to the floor on this ordinary point
// of the curve, not a carved-out branch. Explicit comment, not a cute coincidence to rely on
// silently: TestDashboardWarmerRefreshThresholdMissingBuildIsFixedFloor pins it as its own case.
//
// entryTTL is the TOTAL TTL cache.ResolveDashboardTTL assigned this same lastBuild at the Today
// class (DashboardRangeOpen, cache.DashboardCacheTTL) — recomputed by the caller from the SAME
// pure function SetDashboard used to WRITE the entry, never read back from Redis, so it cannot
// disagree with what is actually sitting there.
//
// 🔑 PULSE-235 round 3, finding 4: the precise condition for "threshold is always strictly below
// entryTTL" on classMinimum, worked from the arithmetic above rather than assumed. Split on which
// branch wins:
//   - If min(raw, half) >= floor, the function returns exactly that value, which is <= half =
//     entryTTL/2 < entryTTL whenever entryTTL > 0 — true unconditionally, no constraint on
//     classMinimum at all.
//   - If min(raw, half) < floor, the function returns floor, so the guarantee needs floor <
//     entryTTL. Since entryTTL >= classMinimum always (ResolveDashboardTTL's own clamp), this
//     holds whenever classMinimum > dashboardWarmerFreshTTL — NOT classMinimum >= 2x it. The
//     2x figure describes a DIFFERENT, stronger property (half ALSO clearing the floor, so the
//     half-cap stays load-bearing even at entryTTL==classMinimum) that this function's doc never
//     promised and TestDashboardWarmerRefreshThresholdNeverReachesHalfTTLOnceExtended explicitly
//     carves out as the floor's own, equally correct regime.
//
// The only real caller (checkDue, below) passes cache.DashboardCacheTTL (60s) as classMinimum —
// 25s clear of the 35s floor, the worst case occurring at lastBuild<=0 where entryTTL sits at its
// classMinimum floor of 60s exactly. TestDashboardWarmerRefreshThresholdCallersClassMinimumClearsTheFloor
// pins this margin as a number, and a parametrised sweep in the same test demonstrates the
// guarantee already holds for any classMinimum strictly above the floor — including values well
// under 70s — so the real caller's 60s needed no runtime guard: the precondition it actually
// needs is already true, with margin to spare, and is documented here precisely instead.
//
// MUTATION CHECK 1: apply the floor clamp BEFORE the half-cap (the original, buggy order) —
// TestDashboardWarmerRefreshThresholdIsMonotonicNeverBelowFloorAndBelowEntryTTL fails within the
// first few hundred milliseconds past lastBuild=15s.
//
// MUTATION CHECK 2: delete the half-cap entirely (`threshold := raw`, no half comparison) —
// TestDashboardWarmerRefreshThresholdNeverReachesHalfTTLOnceExtended and
// TestDashboardWarmerRefreshThresholdAtThePerKeyDeadlineAndBeyond both fail at a large lastBuild
// (the threshold would then exceed entryTTL/2 — and at lastBuild=1000s, entryTTL itself — letting
// the warmer attempt a refresh on nearly every tick for an expensive site instead of damping them).
func dashboardWarmerRefreshThreshold(entryTTL, lastBuild time.Duration) time.Duration {
	threshold := time.Duration(dashboardWarmerThresholdBuildMultiple*float64(lastBuild)) + dashboardWarmerThresholdPad
	if half := entryTTL / 2; half < threshold {
		threshold = half
	}
	if threshold < dashboardWarmerFreshTTL {
		threshold = dashboardWarmerFreshTTL
	}
	return threshold
}

// warmTarget is what resolveWarmTarget resolves once per key, per evaluation: the site this key
// names and the Today window it currently resolves to. checkDue and buildAndCache both take one,
// so neither re-derives (and risks disagreeing with the other about) what this evaluation is for.
type warmTarget struct {
	site                                        *database.Site
	start, end                                  time.Time
	startFormatted, endFormatted, cacheInterval string
}

// resolveWarmTarget does the one Postgres read every evaluation of a key needs: the site lookup
// (replica-only), from which it resolves Today exactly as GetDashboardHandler does for
// period=today, and the cache-key parts that window maps to. Records "skipped_site" and returns
// false on a missing/deleted site or an (effectively unreachable) resolution failure.
func (w *DashboardWarmer) resolveWarmTarget(ctx context.Context, key cache.TodayDashboardKey) (warmTarget, bool) {
	// * Replica-only from this first read before the cut: the site lookup runs every tick for
	// * every key, and none of the warmer's reads may land on the primary (warmReadCtx).
	site, err := w.db.GetSiteByID(warmReadCtx(ctx), key.SiteID)
	if err != nil || site == nil || site.DeletedAt != nil {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_site").Inc()
		if err != nil {
			slog.Debug("dashboard warmer: site lookup failed", "siteID", key.SiteID, "error", err)
		}
		return warmTarget{}, false
	}

	// * Resolve Today exactly as GetDashboardHandler does for period=today — same
	// * helper, same arguments, so the window can never drift from the request path's.
	start, end, err := parseDateRange("", "", site.Timezone, "today")
	if err != nil {
		// * ResolvePeriod("today", …) only errors on an unrecognised period, which this
		// * call never passes — effectively unreachable, kept as a guard rather than a
		// * panic so a future change to ResolvePeriod fails a pass, not the process.
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_site").Inc()
		slog.Debug("dashboard warmer: resolving today failed", "siteID", key.SiteID, "error", err)
		return warmTarget{}, false
	}

	startFormatted, endFormatted, cacheInterval := dashboardCacheKeyParts(start, end, key.Interval, "today", false, 0)
	return warmTarget{
		site: site, start: start, end: end,
		startFormatted: startFormatted, endFormatted: endFormatted, cacheInterval: cacheInterval,
	}, true
}

// checkDue is the freshness decision: whether target's cached entry is missing or close enough to
// expiring that it is worth rebuilding. Records "skipped_fresh" and returns false otherwise.
//
// 🔴 The backoff check (PULSE-235 round 2, finding 4) used to live HERE, first, before the
// existing-entry lookup. Round 3, finding 3 moved it out: it only needs the key's identity (never
// target, which needs the site lookup resolveWarmTarget already paid for by the time checkDue
// runs), so evaluateKey and warmOne now check it themselves, before resolveWarmTarget — see
// isBackingOff's own comment. checkDue is left with exactly the TTL-based freshness decision.
func (w *DashboardWarmer) checkDue(ctx context.Context, key cache.TodayDashboardKey, target warmTarget) bool {
	ttl, exists := w.cache.DashboardTTL(ctx, key.SiteID, target.startFormatted, target.endFormatted, target.cacheInterval, key.Limit, "")
	if !exists {
		return true
	}
	// * lastBuild<=0 (not found, or an entry written before PULSE-235/with an unmeasured
	// * build) makes dashboardWarmerRefreshThreshold return dashboardWarmerFreshTTL, so this
	// * is a pure widening of the freshness check, never a behaviour change for a site whose
	// * build time is unknown.
	lastBuild, _ := w.cache.DashboardBuildDuration(ctx, key.SiteID, target.startFormatted, target.endFormatted, target.cacheInterval, key.Limit, "")
	entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, lastBuild, cache.DashboardCacheTTL)
	if ttl >= dashboardWarmerRefreshThreshold(entryTTL, lastBuild) {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_fresh").Inc()
		return false
	}
	return true
}

// isBackingOff reports whether key is currently inside the window a failed or timed-out build set
// for it (recordFailure) — FLEET-WIDE (PULSE-235 round 3, finding 1): the marker lives in Redis,
// next to the per-key build lock's own namespace (distributed.Lock.IsBackingOff), not in a
// per-pod map, so the OTHER replica's warmer sees the same key as backing off on its own very next
// tick instead of dispatching its own hopeless build against it. Checked by identity alone
// (warmKeyID: SiteID+Interval+Limit) — never the resolved, date-formatted lock name — which is
// exactly what lets evaluateKey/warmOne ask this BEFORE resolveWarmTarget's site lookup (finding
// 3): the key's identity is all this needs, and is already known from the registry entry itself.
//
// Every Redis error here FAILS OPEN: a check that cannot reach Redis treats the key as not backing
// off (today's pre-fix behaviour), logged once (this method is called at most once per key per
// evaluation), never fatal — a flaky backoff check must never be the reason the warmer stops
// warming an otherwise-healthy key.
func (w *DashboardWarmer) isBackingOff(ctx context.Context, key cache.TodayDashboardKey) bool {
	ctx, cancel := context.WithTimeout(ctx, dashboardWarmerBackoffCheckTimeout)
	defer cancel()
	backingOff, err := w.lock.IsBackingOff(ctx, warmKeyID(key))
	if err != nil {
		slog.Warn("dashboard warmer: backoff check failed, treating the key as not backing off", "siteID", key.SiteID, "error", err)
		return false
	}
	return backingOff
}

// recordFailure sets key's backoff window after a failed or timed-out build (PULSE-235 round 2,
// finding 4; made fleet-visible in round 3, finding 1): clamp(dashboardWarmerFailureBackoffMultiple
// × attemptDuration, Min, Max) from now — see the constants' own comment for the reasoning. The
// marker is written to Redis (distributed.Lock.SetBackoff), so every pod sharing this warmer's
// lock honours it, not just this one. Also increments pulse_dashboard_warmer_failures_total{reason}
// and logs a WARN naming the site id, so a site stuck failing is visible without having to notice
// its re-check cadence slowing down.
//
// A Redis error here FAILS OPEN, logged once, never fatal (same contract as isBackingOff): the
// build already failed, and a key that cannot be backed off is simply retried on the ordinary
// cadence instead — never worse than today's behaviour before this fix existed.
func (w *DashboardWarmer) recordFailure(ctx context.Context, key cache.TodayDashboardKey, attemptDuration time.Duration, reason string) {
	backoff := attemptDuration * dashboardWarmerFailureBackoffMultiple
	if backoff < dashboardWarmerFailureBackoffMin {
		backoff = dashboardWarmerFailureBackoffMin
	}
	if backoff > dashboardWarmerFailureBackoffMax {
		backoff = dashboardWarmerFailureBackoffMax
	}

	value := fmt.Sprintf("%s:%s", reason, attemptDuration)
	if err := w.lock.SetBackoff(ctx, warmKeyID(key), value, backoff); err != nil {
		slog.Warn("dashboard warmer: recording backoff failed, this key may be retried sooner than intended", "siteID", key.SiteID, "error", err)
	}

	metrics.DashboardWarmerFailuresTotal.WithLabelValues(reason).Inc()
	slog.Warn("dashboard warmer: build failed, backing off this key", "siteID", key.SiteID,
		"reason", reason, "attempt_seconds", attemptDuration.Seconds(), "backoff_seconds", backoff.Seconds())
}

// clearFailureBackoff removes any backoff a PREVIOUS failed attempt set for key — called on every
// successful build, so a site that was failing and then recovers goes straight back to its
// ordinary cost-proportional cadence rather than waiting out a backoff window it no longer needs.
// Fleet-wide (PULSE-235 round 3): a success on ANY pod clears it for ALL of them, since the
// marker lives in Redis, not in that pod's own map.
//
// A Redis error here FAILS OPEN too, logged once: the success is cached regardless (that write is
// independent of this one), and at worst a key that recovered is retried a little later than
// necessary rather than not at all.
func (w *DashboardWarmer) clearFailureBackoff(ctx context.Context, key cache.TodayDashboardKey) {
	if err := w.lock.ClearBackoff(ctx, warmKeyID(key)); err != nil {
		slog.Warn("dashboard warmer: clearing backoff failed, a recovered key may be retried later than intended", "siteID", key.SiteID, "error", err)
	}
}

// warmOne runs the FULL pipeline for one key synchronously — resolve, check due, build and
// cache — with one shared per-key timeout budget covering all three steps, exactly as the
// warmer's own evaluation did before round-2 split it in two. Kept for direct callers (notably
// this package's own tests) that want one call to mean "warm this key, completely, right now,"
// with no slot or in-flight bookkeeping of its own: that bookkeeping belongs to runPass's
// dispatch loop (evaluateKey), not to what a single key's warm attempt means.
func (w *DashboardWarmer) warmOne(parent context.Context, key cache.TodayDashboardKey) {
	if w.isBackingOff(parent, key) {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_backoff").Inc()
		return
	}

	keyCtx, cancel := context.WithTimeout(parent, dashboardWarmerPerKeyTimeout)
	defer cancel()

	target, ok := w.resolveWarmTarget(keyCtx, key)
	if !ok {
		return
	}
	if !w.checkDue(keyCtx, key, target) {
		return
	}
	w.buildAndCache(keyCtx, key, target)
}

// buildAndCache is the expensive half: acquire the cross-pod lock, rebuild under it, and cache
// the result. PULSE-223: the build runs directly, NOT through GetDashboardHandler's singleflight
// group — see the build's own comment below for why sharing it with a user request was the bug.
func (w *DashboardWarmer) buildAndCache(parentCtx context.Context, key cache.TodayDashboardKey, target warmTarget) {
	// * lockName reuses dashboardSFKey's shape purely so a human reading Redis can tell a
	// * warmer lock and the matching cache/handler key apart at a glance — it is NOT a
	// * singleflight key here (PULSE-223: it used to also be one, shared with
	// * GetDashboardHandler's own build; see the build's comment below for why that stopped).
	// * This lock alone is what stops two pods (or two overlapping passes) racing to rebuild
	// * the same key.
	lockName := dashboardSFKey(key.SiteID, target.startFormatted, target.endFormatted, target.cacheInterval, key.Limit)

	owner, err := w.lock.Acquire(parentCtx, lockName, dashboardWarmerLockTTL)
	if err != nil {
		slog.Debug("dashboard warmer: lock acquire failed", "siteID", key.SiteID, "error", err)
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_lock").Inc()
		return
	}
	if owner == "" {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_lock").Inc()
		return
	}
	defer func() {
		relCtx, relCancel := context.WithTimeout(context.Background(), dashboardWarmerLockReleaseTimeout)
		defer relCancel()
		if err := w.lock.Release(relCtx, lockName, owner); err != nil {
			slog.Debug("dashboard warmer: lock release failed", "siteID", key.SiteID, "error", err)
		}
	}()

	// * Re-check the replica right before the build: the pass-level gate in runPass can be tens
	// * of seconds old by the time a key's turn comes (replica health is re-measured every 5 s).
	if !w.warmGateOpen() {
		metrics.DashboardWarmerTotal.WithLabelValues("skipped_replica").Inc()
		return
	}

	// * PULSE-223 (02-10-2026 incident): this used to run through dashboardSFGroup.Do(lockName,
	// * ...) — the SAME in-process singleflight.Group and key GetDashboardHandler's own build
	// * uses, on purpose (dashboardSFKey's comment used to say so): a user request landing
	// * mid-warm would join this flight instead of building a second time. That is a real win
	// * when the warmer's build is healthy and fast. It stopped being one the moment the
	// * warmer's build FAILS: singleflight does not run a joining caller's own closure at all —
	// * every joiner just receives the exact (nil, err) the first caller got — so a real
	// * request inherited this build's WithReplicaOnly refusal (it never falls back to the
	// * primary, unlike a request's own build) and its 40 s per-key budget. Measured live: three
	// * requests waited ~40 s for a 500 that was never their own failure.
	// *
	// * The cross-pod lock above is what actually prevents duplicate warmer work (two pods, or
	// * two overlapping passes, racing to rebuild the same key); the in-process in-flight map
	// * (evaluateKey) is what stops THIS pod re-dispatching a key whose earlier build hasn't
	// * returned yet. Building directly means a user request's own singleflight call is always
	// * independent: it is subject only to ITS OWN ctx and the replica→primary fallback
	// * (replica.go), never to this one's.
	// *
	// * No cache double-check before the build, deliberately: checkDue already decided this
	// * entry needs rebuilding, and the warmer's whole job is to replace an entry that is still
	// * technically valid but about to expire — re-reading the cache would just hand back the
	// * same stale-soon payload.
	// *
	// * Replica-ONLY before the cut, not merely WithReadReplica: if the replica turns unhealthy
	// * mid-build, the remaining reads are refused (database.ErrReplicaUnavailable) instead of
	// * falling back to the primary under a 25 s deadline (review of PULSE-201) — this warmer must
	// * add zero load to the primary, which is a DIFFERENT concern from PULSE-223's and stays
	// * unchanged. After the cut, see warmReadCtx.
	buildStart := time.Now()
	buildCtx := database.WithRelaxedDeadline(warmReadCtx(parentCtx), dashboardWarmerRelaxedDeadline)
	resp, snapshotAt, buildErr := w.buildFn(buildCtx, w.db, w.cache, dashboardBuildInput{
		site: target.site, siteID: key.SiteID, startDate: target.start, endDate: target.end,
		interval: key.Interval, limit: key.Limit, filters: nil,
		period: "today", background: true,
	})
	elapsed := time.Since(buildStart)

	if buildErr != nil {
		// * PULSE-313: the live-concurrency gate turned this build away to keep a slot for live
		// * traffic (errBackgroundYielded). Skipped, not failed: no backoff, no failure count —
		// * the key is still due and the next pass tries again.
		if errors.Is(buildErr, errBackgroundYielded) {
			metrics.DashboardWarmerTotal.WithLabelValues("skipped_yield").Inc()
			slog.Debug("dashboard warmer: yielded the live gate to live traffic", "siteID", key.SiteID, "seconds", elapsed.Seconds())
			return
		}
		// * A build refused because the replica went away mid-build is the gate working, not an
		// * error: count it with the other replica skips and say so at INFO. Deliberately NOT a
		// * per-key failure (no backoff, no DashboardWarmerFailuresTotal): the whole warmer is
		// * already refusing every key while the replica is down, so backing off this one site
		// * individually would do nothing — it will be re-evaluated, and build normally, the
		// * moment the replica recovers. After the cut the gate is always open, so a failed build
		// * is a failure.
		if !w.warmGateOpen() {
			metrics.DashboardWarmerTotal.WithLabelValues("skipped_replica").Inc()
			slog.Info("dashboard warmer: build abandoned, the replica turned unhealthy mid-build", "siteID", key.SiteID, "seconds", elapsed.Seconds())
			return
		}
		// * PULSE-235 round 2, finding 4: a build that reaches its own per-key deadline
		// * (parentCtx — the SAME context budget resolveWarmTarget/checkDue/buildAndCache all
		// * share, whether it came from warmOne's single dashboardWarmerPerKeyTimeout or
		// * evaluateKey's) is a TIMEOUT, distinguished from any other failure by asking the
		// * context itself rather than inspecting buildErr's text — buildDashboard's own error
		// * wraps individual query failures (often a Postgres-level cancellation message, not
		// * Go's context.DeadlineExceeded verbatim), so string-matching it would be fragile where
		// * asking the context that actually bounded this attempt is exact.
		reason := "error"
		if parentCtx.Err() == context.DeadlineExceeded {
			reason = "timeout"
		}
		metrics.DashboardWarmerTotal.WithLabelValues("error").Inc()
		slog.Warn("dashboard warmer: build failed", "siteID", key.SiteID, "error", buildErr, "seconds", elapsed.Seconds())
		// * A DETACHED context, bounded by its own short timeout, not parentCtx: on the "timeout"
		// * branch parentCtx is already Done (that is WHY reason=="timeout"), and a Redis call
		// * against an already-cancelled context would fail before it even reached the wire — the
		// * one build outcome most worth recording a backoff for would then never get one.
		backoffCtx, backoffCancel := context.WithTimeout(context.WithoutCancel(parentCtx), dashboardWarmerBackoffWriteTimeout)
		w.recordFailure(backoffCtx, key, elapsed, reason)
		backoffCancel()
		return
	}
	// * A success clears any backoff a PREVIOUS attempt set — see clearFailureBackoff's own
	// * comment. Before anything else below, so an error between here and the end of this
	// * function (none exist today, but if one is ever added) cannot leave a cleared backoff
	// * alongside a cache write that didn't actually happen. Detached and bounded like the
	// * failure path's write: a build that succeeds right at its deadline leaves parentCtx
	// * nearly Done, and the clear should still reach Redis.
	clearCtx, clearCancel := context.WithTimeout(context.WithoutCancel(parentCtx), dashboardWarmerBackoffWriteTimeout)
	w.clearFailureBackoff(clearCtx, key)
	clearCancel()
	cachedData := cachedFromResponse(resp)
	// * SnapshotAt is what SetDashboard's compare-and-set arbitrates on (PULSE-223 review major
	// * finding 1) — the warmer's build is no less subject to it than a user request's: a
	// * warmer pass that started before a concurrent user rebuild, but finishes after it, must
	// * not clobber the user's more current entry with this older one.
	cachedData.SnapshotAt = snapshotAt
	// * BuildDuration (PULSE-235) is THIS build's own elapsed time — the same `elapsed` the
	// * slow-build log and metrics.DashboardWarmerBuildSeconds already use — so
	// * cache.ResolveDashboardTTL can size this entry's TTL to how expensive it actually was to
	// * produce, and a later evaluation can size its own refresh threshold off the same number
	// * (dashboardWarmerRefreshThreshold above).
	cachedData.BuildDuration = elapsed
	// * Always cache.DashboardRangeOpen, never resolved through dashboardTTLClass: the warmer
	// * only ever rebuilds Today (see the parseDateRange("", "", site.Timezone, "today") call
	// * in resolveWarmTarget), and Today's range can never be closed by construction — PULSE-232
	// * leaves the warmer's Today handling untouched.
	w.cache.SetDashboard(parentCtx, key.SiteID, target.startFormatted, target.endFormatted, target.cacheInterval, key.Limit, "", cachedData, cache.DashboardRangeOpen)

	// * Only a successful build is timed (the histogram's documented contract).
	metrics.DashboardWarmerBuildSeconds.Observe(elapsed.Seconds())
	metrics.DashboardWarmerTotal.WithLabelValues("ok").Inc()
	if elapsed >= dashboardWarmerSlowBuildLog {
		slog.Info("dashboard warmer: built a slow site", "siteID", key.SiteID, "seconds", elapsed.Seconds())
	}
}
