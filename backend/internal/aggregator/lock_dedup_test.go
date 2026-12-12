package aggregator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/redis/go-redis/v9"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-213 — ONE CYCLE PER INTERVAL, FLEET-WIDE.
//
// Step 1a (#929) held the key for whatever remained of `interval`, measured from the cycle's own
// start, instead of releasing it the instant a cycle finished. That was still broken, measured in
// production for 10 minutes across 2 pods AFTER it shipped: 8 cycles instead of 10, gaps
// alternating 82s/98s instead of a steady ~60s (02-10-2026 17:04:10-17:14:10 UTC,
// an internal note §3.2). Cause: `cycleStart` was
// taken AFTER lock.Acquire returned, so the held-until instant (cycleStart+interval) always ran
// slightly PAST the holder's own next tick (which the fleet's own unaligned ticker fires at a
// fixed offset from when THIS call started, before any Acquire latency) — and because every tick,
// including the holder's own, only ever knew how to do a FRESH Acquire (a new random token via
// SET NX), the holder's own next tick always found its own key still set, failed to acquire a new
// token over it, and skipped itself. Ownership passed to whichever pod's unaligned tick happened
// to land first after the key actually expired — a ping-pong between pods, not a steady
// one-pod-at-a-time cadence.
//
// Step 1b (this file) fixes it with a RENEWABLE LEASE: an Aggregator remembers the token of a
// lease it believes it holds (a.lockOwner) and tries Extend with that token FIRST on every tick,
// falling back to a fresh Acquire only when that fails. The end-of-cycle hold reaches
// interval+margin (aggregatorLockMarginFraction), not bare interval, so the holder's own next tick
// — arriving at close to tick+interval — lands comfortably inside the window it just renewed and
// keeps renewing indefinitely, while a different pod's tick always falls through to Acquire and
// fails safely while that lease is live. See aggregator.go's own comment on runWithLock for the
// full design.
//
// These tests drive runWithLock DIRECTLY (not Start, which uses a real unbounded ticker) so the
// "trigger" schedule is the test's own, against a *distributed.Lock backed by miniredis — no
// database. cycleForTest is the seam that makes this possible: it stands in for a.aggregate with
// a short real sleep (so the acquire/renew/extend/release sequence runs against REAL elapsed
// time, which is what the fix's own math is built on) plus an atomic counter, instead of querying
// events/daily_stats.
//
// 🔴 miniredis does NOT expire keys against real wall-clock time: a TTL set by SET/PEXPIRE is a
// fixed duration that only ever moves when something calls Miniredis.FastForward(d) — proven by
// hand (PEXPIRE 485ms, sleep 550ms real, key still EXISTS). Every other lock test in this package
// (rollup_writer_lock_test.go) sidesteps this by never waiting on a real expiry — it always
// either calls Release (an explicit DEL) or pokes the key directly through the *miniredis.Miniredis
// handle. The trigger-driven tests below are the ones that actually need a key to expire on its
// own, so driveLockDedupTriggers keeps miniredis's virtual clock caught up to the real time each
// test's own Sleep calls (and cycleForTest's own) spend, at each checkpoint — real time is
// unavoidable here because runWithLock's hold math is built on actual time.Now()/time.Since(),
// not an injectable clock, and introducing one is more machinery than this fix needs.
// ══════════════════════════════════════════════════════════════════════════

// lockDedupTrigger is one simulated pod's attempt to run a cycle, `offset` after the test starts.
type lockDedupTrigger struct {
	offset time.Duration
	pod    *Aggregator
}

// driveLockDedupTriggers runs each trigger's pod.runWithLock at its recorded offset from a fresh
// start instant, synchronising miniredis's virtual clock (see the package doc comment above)
// before AND after every call so a TTL set by one trigger is visible — expired or not — to the
// very next one, whether that next trigger belongs to the same pod or a different one.
func driveLockDedupTriggers(ctx context.Context, mr interface{ FastForward(time.Duration) }, triggers []lockDedupTrigger) {
	start := time.Now()
	var lastFF time.Duration
	advanceClock := func() {
		if now := time.Since(start); now > lastFF {
			mr.FastForward(now - lastFF)
			lastFF = now
		}
	}
	for _, tr := range triggers {
		if wait := tr.offset - time.Since(start); wait > 0 {
			time.Sleep(wait)
		}
		advanceClock()
		tr.pod.runWithLock(ctx)
		advanceClock()
	}
}

// expectedLockDedupCycles is a reference model, deliberately independent of runWithLock's own
// code (so a bug cannot be shared between the implementation and its own test oracle): given a
// time-ordered list of (offset, pod) triggers, it predicts how many of them actually run a cycle
// under the RENEWABLE LEASE runWithLock implements:
//
//   - The lock starts free, so the first trigger always wins.
//   - A trigger belonging to the CURRENT HOLDER, arriving before that holder's own lease has
//     expired, RENEWS: it runs a cycle and pushes the lease out to (this trigger's own offset) +
//     interval + margin — the same tick+interval+margin hold runWithLock itself sets, since every
//     cycleForTest stub below sleeps for a duration negligible against margin.
//   - A trigger belonging to a DIFFERENT pod, arriving before the lease has expired, skips: a
//     fresh Acquire cannot succeed while any token — the holder's own included — still occupies
//     the key.
//   - A trigger arriving AT OR AFTER the lease's expiry wins outright — whether that is the
//     previous holder's own late tick re-acquiring after a gap, or a different pod taking over —
//     and becomes the new holder, with its own lease again ending at its own offset+interval+margin.
//
// margin is passed in explicitly (every caller below computes it as interval/aggregatorLockMarginFraction,
// the same fraction runWithLock itself uses — written out again here, independently, rather than
// imported) so each test's derivation is visible at its own call site.
func expectedLockDedupCycles(triggers []lockDedupTrigger, interval, margin time.Duration) int {
	var holder *Aggregator
	deadline := -1 * time.Nanosecond // sentinel: the lock starts free, so offset 0 always qualifies
	n := 0
	for _, tr := range triggers {
		if tr.offset < deadline && tr.pod != holder {
			continue // a different pod, and the current holder's lease is still live: skip
		}
		// Either the lease has already expired (tr.offset >= deadline), or this trigger IS the
		// current holder renewing its own still-live lease. Both run a cycle.
		n++
		holder = tr.pod
		deadline = tr.offset + interval + margin
	}
	return n
}

// TestRunWithLockDedupesOneCycleFleetWide is the core property: two Aggregators sharing one lock,
// triggered out of phase (neither on the other's schedule), run exactly as many cycles in total as
// expectedLockDedupCycles predicts — not one per trigger, and not one per pod's own first win
// either: the schedule below deliberately includes a HANDOFF (pod A holds, times out, pod B takes
// over) as well as two same-pod RENEWALS, so it cannot pass by accident of only ever testing one
// of those two mechanisms.
//
// Derivation (interval=500ms, margin=100ms=interval/5):
//
//	t=0    A : lock free                                  -> WINS,  n=1, deadline=0+600=600
//	t=200  A : 200 < 600, same pod as holder (A)           -> RENEWS, n=2, deadline=200+600=800
//	t=600  B : 600 < 800, different pod                    -> skip
//	t=1350 B : 1350 >= 800 (A's lease has expired)         -> WINS,  n=3, deadline=1350+600=1950
//	t=1700 A : 1700 < 1950, different pod (holder is now B) -> skip
//	t=1750 B : 1750 < 1950, same pod as holder (B)         -> RENEWS, n=4, deadline=1750+600=2350
//	t=2150 A : 2150 < 2350, different pod (holder is B)    -> skip
//
// Every decision above clears its boundary by >= 150ms (even the tightest, the two same-pod
// renewals at 150-200ms before their own deadline), well above anything scheduler jitter in this
// environment has shown.
//
// MUTATION CHECK: restore the unconditional `a.lock.Release(ctx, lockName, owner)` at the end of
// runWithLock (the pre-#929 behaviour) and this fails hard: every one of the 7 triggers below
// finds the lock released within ~15ms of the previous cycle ending, so all 7 run (7 cycles, not
// 4) — see RunGate's own mutation-check note for the measured result.
func TestRunWithLockDedupesOneCycleFleetWide(t *testing.T) {
	lock, mr := newWriterLockAndServerForTest(t) // shared *distributed.Lock over miniredis; see rollup_writer_lock_test.go

	const interval = 500 * time.Millisecond
	const margin = interval / aggregatorLockMarginFraction // 100ms — written out, not imported; see the doc comment above
	const cycleSleep = 15 * time.Millisecond

	var cycles int32
	stub := func(ctx context.Context) {
		time.Sleep(cycleSleep)
		atomic.AddInt32(&cycles, 1)
	}

	podA := &Aggregator{interval: interval, lock: lock, cycleForTest: stub}
	podB := &Aggregator{interval: interval, lock: lock, cycleForTest: stub}

	triggers := []lockDedupTrigger{
		{0, podA},
		{200 * time.Millisecond, podA},
		{600 * time.Millisecond, podB},
		{1350 * time.Millisecond, podB},
		{1700 * time.Millisecond, podA},
		{1750 * time.Millisecond, podB},
		{2150 * time.Millisecond, podA},
	}
	want := expectedLockDedupCycles(triggers, interval, margin)
	if want != 4 {
		t.Fatalf("test setup: expectedLockDedupCycles = %d, want 4 — the trigger schedule above was changed without updating the hand-derivation in its comments", want)
	}

	driveLockDedupTriggers(context.Background(), mr, triggers)

	if got := int(atomic.LoadInt32(&cycles)); got != want {
		t.Fatalf("ran %d cycles across %d out-of-phase triggers spanning %s, want exactly %d — the lock is not deduplicating to one cycle per interval fleet-wide",
			got, len(triggers), triggers[len(triggers)-1].offset, want)
	}
}

// clockSync keeps miniredis's virtual TTL clock caught up to real elapsed time from ONE shared
// start instant, no matter which of several callers last advanced it — the test's own waits
// between ticks, AND a redis.Hook firing on every command a lock call makes. A single shared
// `lastFF` is what makes this safe: miniredis.FastForward DECREMENTS every existing key's
// remaining TTL by the duration given (it is not a clock you set, it is a one-shot "time just
// passed" event), so advancing it twice for the SAME span of real time — once from a hook firing
// mid-call and again from an outer helper spanning the whole call — double-decrements whatever
// TTL happens to be on the key at that second moment. That is not a theoretical risk: it is
// exactly what made an earlier version of TestRunWithLockHolderTicksAloneAcrossFourIntervals
// below falsely PASS against the pre-step-1b code (see its own comment).
type lockDedupClockSync struct {
	mu     sync.Mutex
	mr     *miniredis.Miniredis
	start  time.Time
	lastFF time.Duration
}

func newLockDedupClockSync(mr *miniredis.Miniredis) *lockDedupClockSync {
	return &lockDedupClockSync{mr: mr, start: time.Now()}
}

func (c *lockDedupClockSync) sync() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := time.Since(c.start); now > c.lastFF {
		c.mr.FastForward(now - c.lastFF)
		c.lastFF = now
	}
}

// lockDedupLatencyHook adds a fixed delay before every Redis command a *distributed.Lock makes,
// syncing the clock immediately after — modelling a REAL network Redis (same-datacenter RTT is
// commonly 0.5-5ms) against which this repo's other lock tests otherwise run over an in-process
// miniredis (measured ~80-150µs per call, via TestHeadCheck-style direct benchmarking during this
// fix's own development) — several orders of magnitude faster than what runWithLock sees in
// production, and too fast to exercise the race margin exists to cover (see the next test's own
// comment).
type lockDedupLatencyHook struct {
	d  time.Duration
	cs *lockDedupClockSync
}

func (h lockDedupLatencyHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h lockDedupLatencyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		time.Sleep(h.d)
		h.cs.sync()
		return next(ctx, cmd)
	}
}
func (h lockDedupLatencyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestRunWithLockHolderTicksAloneAcrossFourIntervals models two REAL periodic tickers — the shape
// production actually runs, unlike the hand-picked schedule above — and is the test the PULSE-213
// step 1b design asked for directly: pod A ticks at its own period (0, I, 2I, 3I) and pod B ticks
// at the SAME period, offset by 0.4I (0.4I, 1.4I, 2.4I, 3.4I). Exactly 4 cycles must run, ALL of
// them by pod A: every one of A's own later ticks renews its own still-live lease (clearance is
// exactly margin, 100ms, at I=500ms — the tightest case this file exercises, and precisely the
// case the production bug broke), and every one of B's ticks always lands while A's lease — just
// renewed — is still live, so it always skips.
//
// This FAILS on the pre-step-1b code (#929), reliably (5/5 runs observed): "ran 3 cycles across
// two out-of-phase periodic tickers over 4 intervals, want exactly 4" with cyclesA=2, cyclesB=1 —
// a real ping-pong, not merely a short count: the holder's own tick skips itself exactly as
// described in the package doc comment above, and ownership passes to pod B. See RunGate's own
// note for the full captured failure text.
//
// 🔴 TWO deliberate departures from driveLockDedupTriggers (the Sleep-until-offset helper every
// other test in this file uses), BOTH load-bearing — dropping either one makes this test falsely
// PASS against the pre-fix code, measured during this fix's own development:
//
//  1. Real time.Ticker instances, not Sleep-until-offset. A manual time.Sleep(wait) measured
//     0.5-2ms of overshoot past its target on this machine — comfortably more than the
//     plain-miniredis Acquire/Extend latency (~80-150µs) the #929 bug turns on, so a Sleep-driven
//     "tick" reliably arrives late enough to dodge the very race this test exists to exercise
//     (confirmed: this test with Sleep-driven offsets instead of real Tickers passed 10/10 runs
//     against the pre-fix code — a false negative). A real Ticker's own jitter (measured ~2ms on
//     this machine, see TestRunWithLockRenewsRatherThanReleasesAfterAnOverrunningCycle's sibling
//     benchmark during development) is still too close to call on its own, which is why (2) exists.
//  2. An artificial 3ms Redis latency (lockDedupLatencyHook), because even with real Tickers, an
//     in-process miniredis's own near-zero latency means cycleStart ends up only ~10-40µs after
//     tick — nowhere near enough to reliably push the deadline past a real Ticker's own ~2ms
//     jitter. 3ms approximates a real network Redis call, which is the regime the #929 bug and
//     this fix's margin both actually reason about. Every caller shares ONE lockDedupClockSync
//     (not a separate FastForward call per caller) — see its own comment for why that sharing is
//     load-bearing too.
func TestRunWithLockHolderTicksAloneAcrossFourIntervals(t *testing.T) {
	mr := miniredis.RunT(t)
	cs := newLockDedupClockSync(mr)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	client.AddHook(lockDedupLatencyHook{d: 3 * time.Millisecond, cs: cs})
	t.Cleanup(func() { _ = client.Close() })
	lock, err := distributed.NewLock(distributed.DefaultLockConfig(client))
	if err != nil {
		t.Fatalf("distributed.NewLock: %v", err)
	}

	const interval = 500 * time.Millisecond
	const cycleSleep = 15 * time.Millisecond

	var cyclesA, cyclesB int32
	stubA := func(ctx context.Context) { time.Sleep(cycleSleep); cs.sync(); atomic.AddInt32(&cyclesA, 1) }
	stubB := func(ctx context.Context) { time.Sleep(cycleSleep); cs.sync(); atomic.AddInt32(&cyclesB, 1) }

	podA := &Aggregator{interval: interval, lock: lock, cycleForTest: stubA}
	podB := &Aggregator{interval: interval, lock: lock, cycleForTest: stubB}

	ctx := context.Background()

	// t=0: the immediate run Start() itself does before entering its ticker loop
	// (aggregator.go:Start). tickerA is created right after, so its first tick lands at t=interval
	// — matching a real pod's own ticker, which starts counting from boot.
	tickerA := time.NewTicker(interval)
	defer tickerA.Stop()
	cs.sync()
	podA.runWithLock(ctx)
	cs.sync()

	// Pod B's own ticker starts 0.4*interval later — an unaligned boot time, same as production's
	// pods never sharing a start instant. A `time.Ticker` fires its FIRST tick one full period
	// after it is CREATED, not immediately — so creating it only after already sleeping
	// 0.4*interval would fire B's first tick at 0.4I+I=0.9I, not 0.4I. A one-shot Timer gets that
	// first tick at the right instant; a Ticker started once that timer fires produces every
	// subsequent one correctly spaced one full interval apart from it (0.4I, 1.4I, 2.4I, 3.4I).
	firstB := time.NewTimer(2 * interval / 5)
	defer firstB.Stop()
	bCh := firstB.C
	var tickerB *time.Ticker

	// 3 more ticks for A (at I, 2I, 3I) interleaved with 4 for B (at 0.4I, 1.4I, 2.4I, 3.4I): 7
	// more events, 8 total with the immediate run above — the same schedule the dedup test's own
	// derivation style documents.
	for i := 0; i < 7; i++ {
		select {
		case <-tickerA.C:
			cs.sync()
			podA.runWithLock(ctx)
			cs.sync()
		case <-bCh:
			cs.sync()
			podB.runWithLock(ctx)
			cs.sync()
			if tickerB == nil {
				tickerB = time.NewTicker(interval)
				defer tickerB.Stop()
				bCh = tickerB.C
			}
		}
	}

	totalCycles := int(atomic.LoadInt32(&cyclesA)) + int(atomic.LoadInt32(&cyclesB))
	if totalCycles != 4 {
		t.Fatalf("ran %d cycles across two out-of-phase periodic tickers over 4 intervals, want exactly 4", totalCycles)
	}
	if got := atomic.LoadInt32(&cyclesA); got != 4 {
		t.Fatalf("pod A (the first winner) ran %d of the 4 cycles, want all 4 — a healthy holder's own regular tick must keep renewing its own lease instead of skipping itself and losing a cycle to the other pod", got)
	}
	if got := atomic.LoadInt32(&cyclesB); got != 0 {
		t.Fatalf("pod B ran %d cycle(s), want 0 — it never held the lease and should never find it free while pod A keeps renewing on schedule", got)
	}
}

// TestRunWithLockHandsOverAfterTheHolderDies covers the other half of the design: pod A wins and
// then STOPS ticking entirely (simulating a crashed or evicted pod), and pod B — ticking on its
// own schedule throughout — must NOT take over before A's lease has actually expired, but MUST
// take over no later than its own first tick after that expiry, and then keep running once per
// interval exactly like any other holder.
//
// Derivation (interval=500ms, margin=100ms): A wins at t=0, lease valid to 600ms. B ticks at
// t=200 (200 < 600: skip — would be the premature-takeover bug if this ran a cycle), at t=700
// (700 >= 600: WINS — the first tick after expiry, with 100ms to spare on both sides: 100ms past
// the bare interval mark of 500ms, which margin>0 is what makes correct, and 100ms past the
// margin-extended deadline of 600ms), and at t=1200 (1200 < 700+600=1300: RENEWS, proving the new
// holder keeps running once per interval exactly as pod A did before it died).
func TestRunWithLockHandsOverAfterTheHolderDies(t *testing.T) {
	lock, mr := newWriterLockAndServerForTest(t)

	const interval = 500 * time.Millisecond
	const cycleSleep = 15 * time.Millisecond

	var cyclesA, cyclesB int32
	stubA := func(ctx context.Context) { time.Sleep(cycleSleep); atomic.AddInt32(&cyclesA, 1) }
	stubB := func(ctx context.Context) { time.Sleep(cycleSleep); atomic.AddInt32(&cyclesB, 1) }

	podA := &Aggregator{interval: interval, lock: lock, cycleForTest: stubA}
	podB := &Aggregator{interval: interval, lock: lock, cycleForTest: stubB}

	triggers := []lockDedupTrigger{
		{0, podA}, // A wins, then never ticks again (simulating a dead pod)
		{200 * time.Millisecond, podB},
		{700 * time.Millisecond, podB},
		{1200 * time.Millisecond, podB},
	}

	driveLockDedupTriggers(context.Background(), mr, triggers)

	if got := atomic.LoadInt32(&cyclesA); got != 1 {
		t.Fatalf("pod A ran %d cycles, want exactly 1 (its own initial win) — it never ticks again in this scenario", got)
	}
	if got := atomic.LoadInt32(&cyclesB); got != 2 {
		t.Fatalf("pod B ran %d cycles, want exactly 2: its tick at 200ms must SKIP (A's lease, protected by margin, is still live) and its ticks at 700ms and 1200ms must both RUN (takeover, then one renewal) — a count of 1 means B took over too early or not at all; a count of 3 means it took over too early at 200ms", got)
	}
}

// TestRunWithLockGracefulShutdownReleasesAtOnce pins the design's explicit shutdown case: "if ctx
// is done -> Release and clear the token (graceful shutdown hands over at once)". The cycle itself
// cancels ctx partway through (modelling SIGTERM arriving mid-cycle, which is exactly when a real
// server's context gets cancelled), and once runWithLock returns the lock must be gone — not held
// out for any part of the interval — and a_different_ pod must be able to acquire it immediately,
// with no FastForward and no wait, proving the release genuinely happened rather than merely
// clearing the struct field.
func TestRunWithLockGracefulShutdownReleasesAtOnce(t *testing.T) {
	lock := newWriterLockForTest(t)

	const interval = 200 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	agg := &Aggregator{interval: interval, lock: lock, cycleForTest: func(context.Context) {
		cancel() // SIGTERM arrives while the cycle is still running
		time.Sleep(10 * time.Millisecond)
	}}

	agg.runWithLock(ctx)

	if agg.lockOwner != "" {
		t.Fatalf("lockOwner = %q after a graceful shutdown, want \"\" — the aggregator must not believe it still holds a lease it just released", agg.lockOwner)
	}

	bg := context.Background()
	if locked, err := lock.IsLocked(bg, AggregatorDailyLockName); err != nil {
		t.Fatalf("IsLocked: %v", err)
	} else if locked {
		t.Fatalf("the lock is still held immediately after a graceful shutdown — it must release AT ONCE, not hold out any part of the interval")
	}

	other := &Aggregator{interval: interval, lock: lock}
	var otherRan bool
	other.cycleForTest = func(context.Context) { otherRan = true }
	other.runWithLock(bg)
	if !otherRan {
		t.Fatalf("a different pod could not acquire the lock immediately after the graceful shutdown released it")
	}
}

// TestRunWithLockMarginProtectsTheHoldersOwnNextTick isolates exactly what margin is for, with a
// single competing trigger placed deliberately BETWEEN the bare interval mark and the
// margin-extended deadline: at interval+100ms, which is
//
//   - 100ms AFTER the bare interval (1000ms) — so with margin=0 this point is already "expired"
//     and a different pod could wrongly take over, and
//   - 100ms BEFORE the real deadline (interval+margin=1200ms at this test's interval) — so with
//     the correct margin (interval/5=200ms here) pod A's lease is still live and B must skip.
//
// interval is 1000ms here, larger than the other tests in this file, specifically so both sides
// of that window have 100ms of real clearance (at this package's fixed interval/5 margin
// fraction, a smaller interval leaves less than 100ms on one side or the other).
//
// MUTATION CHECK: margin = 0 and this fails: pod B's trigger at interval+100ms finds the lease
// already "expired" at the bare interval mark and wins, so cyclesB becomes 1 instead of 0.
func TestRunWithLockMarginProtectsTheHoldersOwnNextTick(t *testing.T) {
	lock, mr := newWriterLockAndServerForTest(t)

	const interval = 1000 * time.Millisecond

	var cyclesA, cyclesB int32
	podA := &Aggregator{interval: interval, lock: lock, cycleForTest: func(context.Context) {
		atomic.AddInt32(&cyclesA, 1)
	}}
	podB := &Aggregator{interval: interval, lock: lock, cycleForTest: func(context.Context) {
		atomic.AddInt32(&cyclesB, 1)
	}}

	triggers := []lockDedupTrigger{
		{0, podA},
		{interval + 100*time.Millisecond, podB},
	}
	driveLockDedupTriggers(context.Background(), mr, triggers)

	if got := atomic.LoadInt32(&cyclesA); got != 1 {
		t.Fatalf("pod A ran %d cycles, want exactly 1 (its own initial win)", got)
	}
	if got := atomic.LoadInt32(&cyclesB); got != 0 {
		margin := interval / aggregatorLockMarginFraction
		t.Fatalf("pod B ran %d cycle(s) at interval+100ms, want 0 — margin exists precisely to keep pod A's lease (running to interval+margin=%s) live through this point; B winning here means the margin is not protecting the holder's own next tick", got, interval+margin)
	}
}

// TestRunWithLockRenewsRatherThanReleasesAfterAnOverrunningCycle pins the design's explicit
// overrun case: "if a cycle overran the interval, the next tick fires immediately (Go ticker) and
// must still renew rather than release-and-race". A cycle whose own duration already exceeds
// interval+margin computes a non-positive hold; runWithLock must clamp it to a short floor
// (aggregatorLockOverrunFloor) and keep the SAME owner token — never release outright, which would
// hand the lease to whichever pod's tick lands next, exactly the race this design replaces.
//
// Two back-to-back calls on ONE Aggregator, with nothing else contending, exercise this: the
// second call only runs a cycle if the first call's floor-extended key is both still present AND
// still owned by the token this Aggregator remembers (a renewal) — not a fresh Acquire, which
// would fail outright against a key still held by anyone, including this same pod's own previous
// token.
//
// MUTATION CHECK: drop the "if a.lockOwner != \"\" { try Extend }" block at the top of
// runWithLock (every tick always Acquires) and this fails: the second call's Acquire finds the
// key still present from the first call's floor-extended hold and skips, so only 1 cycle runs, not
// 2 — see RunGate's own mutation-check note for the measured result.
func TestRunWithLockRenewsRatherThanReleasesAfterAnOverrunningCycle(t *testing.T) {
	lock := newWriterLockForTest(t)

	const interval = 50 * time.Millisecond    // interval+margin = 60ms
	const cycleSleep = 140 * time.Millisecond // deliberately LONGER than interval+margin: hold <= 0

	var cycles int32
	agg := &Aggregator{interval: interval, lock: lock, cycleForTest: func(ctx context.Context) {
		time.Sleep(cycleSleep)
		atomic.AddInt32(&cycles, 1)
	}}

	ctx := context.Background()
	start := time.Now()
	agg.runWithLock(ctx)
	ownerAfterFirstCall := agg.lockOwner
	agg.runWithLock(ctx)
	elapsed := time.Since(start)

	if ownerAfterFirstCall == "" {
		t.Fatalf("lockOwner is empty after the first (overrunning) call — it must remember the lease it floor-extended, not a released one")
	}
	if agg.lockOwner != ownerAfterFirstCall {
		t.Fatalf("lockOwner changed between the two calls (%q -> %q) — the second call re-acquired a FRESH token instead of renewing the one the first call already held", ownerAfterFirstCall, agg.lockOwner)
	}
	if got := atomic.LoadInt32(&cycles); got != 2 {
		t.Fatalf("ran %d cycles, want 2 — the second call was refused the lock after a cycle that overran interval+margin", got)
	}
	// Generous margin (100ms) over the two cycles' own 2*140=280ms: comfortably below what an
	// extra interval-length hold would add, and nowhere near what TWO extra holds would add, so
	// this only passes if neither call waited out any part of a hold.
	if max := 2*cycleSleep + 100*time.Millisecond; elapsed > max {
		t.Fatalf("two overrunning cycles took %s, want at most ~%s — a renewal must not wait out any part of a hold either", elapsed, max)
	}
}
