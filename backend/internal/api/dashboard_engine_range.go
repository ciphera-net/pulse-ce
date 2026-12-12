package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── PULSE-236 gate fixer: range/exactness eligibility + the live concurrency gate ────────────
//
// Plan: an internal note "Dashboard engine". Kept in
// its OWN file, deliberately separate from dashboard_engine.go's chDashboardEligible and
// chFallbackReason — a parallel change touches those two functions' bodies (an availability
// check + metric inside chDashboardEligible, and a chFallbackReason change) for a different
// reason (PULSE-236 fixer "ops"), and this file's whole point is that the two changes never
// have to touch the same lines to merge cleanly. internal/api/stats.go's call site combines
// both gates with a plain `&&`; neither gate knows the other exists.

// ─── Eligibility: range length ─────────────────────────────────────────────────────────────────

// dashboardCHGateConfig is this file's own runtime config — installed once at boot
// (SetDashboardCHGateConfig, called from cmd/server/main.go with config.Load's
// DASHBOARD_CH_MAX_RANGE / CLICKHOUSE_LIVE_CONCURRENCY /
// DASHBOARD_CH_QUEUE_WAIT fields). Mirrors DashboardEngineConfig's own
// install-once-behind-a-mutex pattern (dashboard_engine.go) so this file needs no import of
// that one's struct.
type dashboardCHGateConfig struct {
	// MaxRange is the longest [start,end] span chDashboardRangeEligible admits — see
	// config.Config.DashboardCHMaxRange's own doc comment. <= 0 disables the check.
	MaxRange time.Duration
	// liveSem is the pod-wide live-concurrency semaphore, sized by LiveConcurrency — built once
	// by SetDashboardCHGateConfig, never resized concurrently with a live request (set at boot,
	// before the server starts accepting traffic; a test that wants a fresh size calls the
	// setter again before issuing requests, never mid-flight).
	liveSem chan struct{}
	// QueueWait bounds how long acquireDashboardCHLiveSlot waits for a free liveSem slot.
	QueueWait time.Duration
}

var (
	dashboardCHGateMu  sync.RWMutex
	dashboardCHGateCfg = dashboardCHGateConfig{MaxRange: 25 * time.Hour, QueueWait: 500 * time.Millisecond}
)

// SetDashboardCHGateConfig installs this file's runtime config, rebuilding the live-concurrency
// semaphore at the given size. liveConcurrency <= 0 disables the live-concurrency gate entirely
// (acquireDashboardCHLiveSlot then returns a no-op release immediately) — never a size-zero
// channel, which would deadlock every caller forever. Called once at boot; a test that never
// calls it gets the zero-value defaults above (25h/500ms, no live gate — matching
// "never configured behaves exactly like before this change" for the live gate specifically,
// since a nil liveSem is itself the no-op).
func SetDashboardCHGateConfig(maxRange time.Duration, liveConcurrency int, queueWait time.Duration) {
	var sem chan struct{}
	if liveConcurrency > 0 {
		sem = make(chan struct{}, liveConcurrency)
	}
	dashboardCHGateMu.Lock()
	dashboardCHGateCfg = dashboardCHGateConfig{MaxRange: maxRange, liveSem: sem, QueueWait: queueWait}
	dashboardCHGateMu.Unlock()
}

func dashboardCHGateConfigSnapshot() dashboardCHGateConfig {
	dashboardCHGateMu.RLock()
	defer dashboardCHGateMu.RUnlock()
	return dashboardCHGateCfg
}

// chDashboardRangeEligible is PULSE-236 gate fixer's OWN eligibility check (step 1), called
// ALONGSIDE chDashboardEligible (dashboard_engine.go) at the stats.go call site — never folded
// into it, see this file's top comment. It restricts the raw ClickHouse engine to requests short
// enough: end-start <= cfg.MaxRange (default 25h). The 10M-fixture measurement this plan is built
// on (busiest single day ~2s/629 MiB; 7 days ~25s/3.35 GiB, not viable) makes this a cost gate as
// much as a product one; longer ranges go to per-day state. It applies regardless of filters: a
// filtered 7-day request is exactly as expensive on ClickHouse as an unfiltered one.
//
// (Its second half, "raw rows only" — DASHBOARD_CH_RAW_ONLY, which kept the engine away from a
// request whose Postgres per-card answer included a closed day summed from an HLL rollup — went
// with the dashboard rollups, PUL-17 Phase 2: every Postgres per-card answer is raw now.)
func chDashboardRangeEligible(start, end time.Time) bool {
	cfg := dashboardCHGateConfigSnapshot()
	return !(cfg.MaxRange > 0 && end.Sub(start) > cfg.MaxRange)
}

// ─── Live concurrency gate (step 2) ────────────────────────────────────────────────────────────

// errDashboardCHBusy is acquireDashboardCHLiveSlot's own "no free slot" signal. Checked
// explicitly at the stats.go call site BEFORE chFallbackReason (dashboard_engine.go, a parallel
// change's own function) ever sees it, via errors.Is — so this file never has to edit that
// function's body to add a "busy" label, keeping the two fixers' changes on disjoint lines.
var errDashboardCHBusy = errors.New("chdash: live concurrency gate: no free slot within the queue-wait budget")

// errBackgroundYielded is what a BACKGROUND build (the dashboard warmer, PULSE-313) gets when the
// live-concurrency gate has no slot it may take: it never waits for one and never takes the last
// one (acquireDashboardCHLiveSlotForShadow's admission), because nobody is waiting for it and live
// requests are. It wraps errDashboardCHBusy so any caller that classifies a gate refusal — a live
// request that joined this build's singleflight in the instant before the refusal, the dashboard
// engine's fallback metric — reads it as "busy". buildDashboard returns it for a background build
// instead of falling through to the Postgres per-card build, and the warmer counts the warm as
// skipped ("skipped_yield"): a refused warm is retried on the next pass, never sent to Postgres.
var errBackgroundYielded = fmt.Errorf("%w: a background build yielded to live traffic", errDashboardCHBusy)

type backgroundBuildKey struct{}

// withBackgroundBuild marks ctx as a build nobody is waiting for (PULSE-313): sharedBuildOrDirect's
// gatedBuild then gives it the shadow admission (never block, never take the last slot).
func withBackgroundBuild(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundBuildKey{}, true)
}

// isBackgroundBuild reports whether ctx carries withBackgroundBuild.
func isBackgroundBuild(ctx context.Context) bool {
	v, _ := ctx.Value(backgroundBuildKey{}).(bool)
	return v
}

// acquireDashboardCHLiveSlot takes one slot of the pod-wide CLICKHOUSE_LIVE_CONCURRENCY
// semaphore (sized at boot by SetDashboardCHGateConfig), for BOTH the request path and the
// warmer — buildDashboardViaClickHouse's own doc comment on why neither had any limit before
// this change, unlike shadow mode's chDashboardShadowSem. Waits at most QueueWait, and never
// longer than ctx allows either (ctx is the per-attempt chCtx the caller already bounds with
// DashboardCHTimeout — this wait is taken OUT of that budget in spirit the same way
// WaitForWatermark's is, by racing a shorter, independent timer against the same ctx rather than
// subtracting from it).
//
// Returns:
//   - (noop release, nil) immediately if the gate is disabled (liveSem nil — LiveConcurrency <= 0).
//   - (release, nil) once a slot is free. release is idempotent (sync.Once) and never blocks,
//     safe to defer unconditionally on every return path, including a panic unwinding through
//     the caller — see buildDashboardViaClickHouse's own use.
//   - (nil, errDashboardCHBusy) if the QueueWait budget elapses first.
//   - (nil, ctx.Err()) if ctx is done first — propagated as-is so the caller's existing
//     "ctx.Err() != nil means do not count this as a fallback" handling (stats.go) applies
//     identically to a gate-wait cancellation and a query-time one.
func acquireDashboardCHLiveSlot(ctx context.Context) (func(), error) {
	cfg := dashboardCHGateConfigSnapshot()
	sem := cfg.liveSem
	if sem == nil {
		return func() {}, nil
	}

	waitStart := time.Now()
	waitCtx := ctx
	if cfg.QueueWait > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, cfg.QueueWait)
		defer cancel()
	}

	select {
	case sem <- struct{}{}:
		metrics.DashboardEngineCHGateWaitSeconds.Observe(time.Since(waitStart).Seconds())
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, nil
	case <-waitCtx.Done():
		metrics.DashboardEngineCHGateWaitSeconds.Observe(time.Since(waitStart).Seconds())
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errDashboardCHBusy
	}
}

// ─── PULSE-291: a SHADOW caller's own admission policy for the live-concurrency gate ────────────
//
// The issue this fixes (pulse-backend#1005): every Track A surface's shadow arm (chStatsArm,
// chSeriesArm, chListArm, chGoalsArm, via sharedBuildOrDirect's gatedBuild) used to call
// acquireDashboardCHLiveSlot — the IDENTICAL gate, with the IDENTICAL blocking wait, a live
// dashboard build uses — from a goroutine that is monitoring-only and detached from any request
// (runCHReadShadowCompare's own doc comment). A shadow attempt holding a slot for up to
// chreadShadowTimeout (30s) could make a concurrent LIVE build wait out the whole QueueWait
// budget (500ms) and fall back to Postgres, reason "busy" — shadow traffic was changing a
// different request's own serving path, which is exactly backwards for a mechanism that exists
// purely to measure.

// chLiveShadowAdmitMu serializes the take-then-verify window below across every shadow attempt,
// pod-wide, for every Track A surface — a SEPARATE, narrower lock from liveSem itself. A live
// caller (acquireDashboardCHLiveSlot) never touches this mutex and is therefore never slowed by
// it; it exists only so two concurrent SHADOW attempts can never both observe "one slot free",
// both take it, and leave the gate with nothing free between them with neither having verified
// against the other (see acquireDashboardCHLiveSlotForShadow's own doc comment for the full race
// analysis). Held only across a channel send, a length check and (on the losing branch) a channel
// receive — a handful of instructions — never across the build itself.
var chLiveShadowAdmitMu sync.Mutex

// acquireDashboardCHLiveSlotForShadow is gatedBuild's admission check for a SHADOW caller
// (ctx carries analytics.IsShadowRead — set by routeRead's shadow branch on the detached ctx it
// hands the ClickHouse arm, chread_dispatch.go's runCHReadShadowCompare). It differs from
// acquireDashboardCHLiveSlot (the live/request-path gate above, BYTE-FOR-BYTE UNCHANGED by this
// fix) in both of the ways shadow traffic needs to:
//
//   - It NEVER BLOCKS. A shadow attempt gets a slot this instant or gives up immediately — it
//     never waits out QueueWait the way a live caller does. Shadow traffic must never be observed
//     by, or wait behind, live traffic (the same reasoning chDashboardShadowSem/chreadShadowSem
//     already apply one level up: shadow attempts skip rather than queue when THEIR OWN semaphore
//     is full).
//   - It only KEEPS a slot it takes if, immediately after taking it, at least one slot of the
//     gate is still free — it refuses to be the attempt that leaves live traffic with zero. Go
//     has no single atomic "take iff the gate would still have a slot free afterwards" operation
//     on a channel-based semaphore, so this takes the slot unconditionally first and then
//     VERIFIES, releasing immediately on a failed verification ("a re-check after the send that
//     releases on loss").
//
// 🔑 THE RACE, reasoned through (chLiveShadowAdmitMu's own doc comment names the lock; this is
// why it is needed and why live callers are still provably never delayed by a shadow attempt):
//
//  1. Two shadow attempts, no lock: gate size 2, both slots free. Attempt A sends (gate now 1/2
//     free), attempt B sends concurrently before A's own verify runs (gate now 0/2 free — FULL).
//     A verifies: sees the gate full, releases. B verifies: ALSO sees the gate full (A has not
//     released yet, or has and B's own send already landed), releases too. Both give up even
//     though the gate genuinely had room for exactly one shadow attempt a moment before — safe
//     (never over-admits), but needlessly conservative under shadow-vs-shadow contention.
//     chLiveShadowAdmitMu removes this by serializing the whole take-then-verify window: B's own
//     send cannot even START until A's verify (and, on the keep branch, A's own mutex unlock) has
//     finished, so from B's point of view the gate's occupancy from shadow callers is always
//     exactly what it was left at by the last shadow attempt to finish admitting itself.
//  2. A shadow attempt vs a LIVE acquire, which never takes this mutex: gate size 2, both free.
//     Shadow (holding the mutex) sends — gate 1/2 free — and is about to verify. A live caller's
//     OWN sem<-struct{}{} can land at this exact instant (it is a plain, un-mutexed channel op,
//     by design: "Live callers are byte-for-byte unchanged"), taking the one remaining slot —
//     gate now 0/2 free. Shadow's verify then observes the gate full and releases ITS OWN slot —
//     not the live caller's — immediately. Net effect: the live caller got its slot the instant
//     it asked (the shadow attempt's own presence added ZERO wait for it, because shadow never
//     occupies a slot a live caller is simultaneously trying to take — it only ever gives way),
//     and the shadow attempt correctly counts itself as having been squeezed out. This is the
//     "never delayed" property: a live acquire's own channel send either succeeds immediately (a
//     slot was free) or queues on sem exactly as it always has when the gate is genuinely full of
//     OTHER LIVE work — a shadow attempt never contributes queuing delay, because the instant a
//     live caller needs the slot a shadow attempt is sitting on, this function's own verify step
//     (running under its own separate mutex, unable to block a live caller which never takes that
//     mutex) hands it back the next time anyone checks, bounded by this function's own near-zero
//     critical section, not by QueueWait or anything a live caller waits on.
//  3. The reverse order (live takes first, shadow's send then simply fails because the gate was
//     already full) is the common case and needs no special reasoning: shadow's own non-blocking
//     send just returns the "no slot" sentinel without ever touching the channel's occupied slot.
func acquireDashboardCHLiveSlotForShadow(ctx context.Context) (func(), error) {
	cfg := dashboardCHGateConfigSnapshot()
	sem := cfg.liveSem
	if sem == nil {
		// Gate disabled entirely (LiveConcurrency <= 0) — nothing to protect, nothing to skip.
		return func() {}, nil
	}

	chLiveShadowAdmitMu.Lock()
	defer chLiveShadowAdmitMu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		return nil, analytics.ErrShadowLiveBusy
	}
	if len(sem) >= cap(sem) {
		// Took what turned out to be the last free slot (or a live caller landed the instant
		// after this send — case 2 above) — give it back. A live caller is entitled to every
		// slot a shadow attempt would otherwise occupy; this attempt counts itself skipped.
		<-sem
		return nil, analytics.ErrShadowLiveBusy
	}
	var once sync.Once
	return func() { once.Do(func() { <-sem }) }, nil
}
