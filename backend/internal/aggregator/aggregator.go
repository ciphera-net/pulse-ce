package aggregator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"go.opentelemetry.io/otel"
)

// * WorkerPoolConfig defines the parallelization settings
type WorkerPoolConfig struct {
	// * MaxWorkers is the maximum number of concurrent aggregation workers
	// * Default: 10 (process 10 sites simultaneously)
	MaxWorkers int

	// * WorkerTimeout is the maximum time a single site aggregation can take
	// * Default: 5 minutes
	WorkerTimeout time.Duration
}

// * DefaultWorkerPoolConfig returns sensible defaults
func DefaultWorkerPoolConfig() WorkerPoolConfig {
	return WorkerPoolConfig{
		MaxWorkers:    10,
		WorkerTimeout: 5 * time.Minute,
	}
}

// * Aggregator is the legacy per-day writer: page_daily (and legacy_aggregator_state). It wrote
// * daily_stats too until D2 (PULSE-236).
type Aggregator struct {
	db       *database.Client
	interval time.Duration
	config   WorkerPoolConfig
	lock     *distributed.Lock // * Distributed lock for horizontal scaling (Fix 8.1)

	// lockOwner is the token of the lease THIS Aggregator currently believes it holds, or "" if
	// it does not (nil lock, never having won one, or having lost/released one). It is read and
	// written ONLY from runWithLock (PULSE-213 step 1b): Start calls runWithLock in a single loop
	// on one goroutine per Aggregator (see Start below — there is no second caller, and no
	// goroutine runs two overlapping runWithLock calls for the same Aggregator), so this field
	// needs no lock of its own despite being mutated across calls.
	//
	// Keeping it is what turns "acquire fresh every tick" into a renewable lease: a tick that
	// still holds a live token tries Extend FIRST (proving it is still the owner) and only falls
	// back to a fresh Acquire when that fails. Before this field existed, runWithLock had no
	// memory of ownership between calls, so even the pod that WON the lock had no way to tell its
	// own next tick apart from a stranger's — see the production measurement in the comment above
	// runWithLock for what that cost.
	lockOwner string

	// cycleForTest, when set, replaces aggregate() as what runWithLock executes for one cycle.
	// It exists ONLY as a test seam for PULSE-213's lock-dedup test (lock_dedup_test.go): that
	// test needs to run the REAL acquire/extend/release sequence in runWithLock, many times,
	// against a controllable cycle duration, without a database — something a.aggregate(ctx)
	// cannot do (it always queries events and writes page_daily). Every production Aggregator leaves this
	// nil, in which case runWithLock calls a.aggregate exactly as before.
	cycleForTest func(context.Context)

	// convictionSpanCache throttles convictionChangedSpans to at most one real derivation per
	// convictionScanInterval (PR-1, L2a — see selfheal.go). Zero value is correct: hasRun starts
	// false, so the first cycle after process start always computes.
	convictionSpanCache convictionSpanCache

	// convictionSpansForTest, when set, replaces convictionChangedSpans' underlying DB
	// derivation with a fake — the same test-seam shape as cycleForTest above, for the same
	// reason: the throttle test needs to count derivation calls and control their outcome
	// without a database. Every production Aggregator leaves this nil.
	convictionSpansForTest func() ([]convictionSpan, error)

	// afterReadStartForTest, when set, runs inside aggregatePageDaily's transaction after it reads
	// the clock and before it reads events. It exists ONLY so a test can stretch the write and
	// prove that legacy_aggregator_state.computed_at is the write's READ START, not its end (see
	// aggregatePageDaily). Every production Aggregator leaves this nil.
	afterReadStartForTest func()

	// pageDailyOrphanGate paces the ClickHouse page_daily orphan sweep (pagedaily_orphans.go).
	// Zero value is correct: the first cycle after process start sweeps.
	pageDailyOrphanGate pageDailyOrphanSweepGate

	// funnelDailyOrphanGate paces the ClickHouse funnel_daily orphan sweep
	// (funnel_daily_orphans.go): the same gate type and contract, its own state.
	funnelDailyOrphanGate pageDailyOrphanSweepGate
}

// aggregatorLockTTL is the TTL used both for a brand-new Acquire and for the "am I still the
// holder" Extend at the very top of every tick (PULSE-213 step 1b). It is also the ceiling on how
// long a lease a holder abandons without ANY further Extend (not even the in-cycle renewal
// goroutine below, which itself refreshes to this same TTL every ttl/3) can survive it.
const aggregatorLockTTL = 10 * time.Minute

// aggregatorLockMarginFraction sizes how far PAST exactly one interval the end-of-cycle hold
// below reaches, as a fraction of the interval: margin = interval/aggregatorLockMarginFraction.
//
// It exists for one reason: a pod's own next tick arrives at (this tick) + interval by the Go
// ticker's clock, but THIS call still has to run Acquire/Extend, the cycle itself, and the
// renewal-goroutine join before it can set that hold — so by the time it does, real elapsed time
// since the tick is already nonzero. Measured from the tick (not from cycleStart, see the comment
// on `tick` below) removes most of that, but the hold is still being computed and written some
// nonzero time AFTER the tick, and the holder's OWN next tick has to be found still inside the
// held window despite that latency and whatever scheduling jitter the runtime adds on top.
//
// 1/5 is chosen, not measured against a tight bound: this estate's own node-local acquire/Extend
// round trips are low-single-digit milliseconds against miniredis and local Redis alike, so even
// a two-orders-of-magnitude slowdown (hundreds of ms) stays inside a fifth of the production
// 1-minute interval (12s) with room left over. The cost of choosing it generously is bounded too
// — it only lengthens how long a DEAD holder's lease survives with no further renewal, from
// `interval` to `interval + interval/5`, i.e. at most 20% longer before another pod can take over.
const aggregatorLockMarginFraction = 5

// aggregatorLockOverrunFloor is the minimum TTL runWithLock ever sets on a lease it still holds.
// It exists for exactly one case: a cycle that itself ran longer than interval+margin, so the
// "ordinary" hold computation ((interval+margin) - elapsed) comes out zero or negative. Setting a
// non-positive TTL on a Redis key deletes it immediately (PEXPIRE with a negative value), which
// would hand the lease to whichever pod's tick lands next — the release-and-race this whole design
// replaces — even though the Go ticker already has this pod's own next tick queued and fires it
// on the very next loop iteration (ticker.C always keeps the most recent dropped tick). The floor
// only has to survive that one loop iteration: it is deliberately short so that if THIS pod is
// also the reason the cycle overran (stuck, or about to be killed), another pod can take over
// almost immediately rather than wait out a long hold for a cycle that already proved it cannot
// keep up with its own interval.
const aggregatorLockOverrunFloor = 250 * time.Millisecond

// AggregatorDailyLockName is the distributed lock name the legacy daily aggregator holds for
// each cycle, exported (mirroring RollupWriterLockName's own convention, rollup_writer_lock.go)
// so lock_dedup_test.go references the SAME literal runWithLock uses, rather than a second copy
// that could silently drift from it.
const AggregatorDailyLockName = "aggregator:daily"

// recomputeDays is how many local calendar days back each cycle rewrites,
// counting today as 1. Three means today, yesterday and the day before.
//
// It exists because a daily_stats row is written once and then frozen, while the
// events under it can still change: the quarantine path moves rows out of `events`
// up to ~24h after they were created. Two days was not enough — see the comment at
// the window construction in buildJobs (selfheal.go).
//
// ⚠️ It is sized against the DELAYED EVALUATOR's horizon and nothing else. It does
// not, and cannot, cover a retroactive conviction: the population sweep convicts
// across 90 days in one pass. Raising this constant is the wrong lever — it would
// rewrite every site's last 90 days every 60 seconds and STILL not reach a backfill
// sweep. The site-days whose conviction state actually changed are recomputed
// separately, from the decision ledger; see convictionChangedSpans.
const recomputeDays = 3

// legacyWorkMem, legacyHashMemMultiplier and legacyMaxParallelWorkers (PR-3, L6, audit §5/§6) are
// this package's SECOND memory ceiling, applied to the legacy aggregator's own write
// (aggregatePageDaily's upsert+prune; aggregateSite's daily_stats upsert too until D2) via
// setLegacyWriterMemoryBounds below.
//
// 🟢 D2 (PULSE-236, 06-10-2026) RETIRED THE STATEMENT MOST OF THIS NOTE MEASURES. The sort it
// sizes — the daily_stats upsert's LAG/LEAD window over a whole day in session order, which
// spilled at ~485k rows/day — is gone with that upsert (L7 below: "retire the legacy aggregator").
// page_daily's write is a GROUP BY path with no window sort. The measurements stay as the record
// of why the bound exists; the bound still applies to page_daily. They are sized separately from the dashboard-rollups
// writer's own ceiling (rollupWorkMem, rollups.go:58) rather than reusing it, because the two
// writers run under a DIFFERENT concurrency model — not because the underlying risk differs:
// PULSE-182's OOM (rollups.go:60-72, 01-10-2026 23:41 UTC) is the same failure mode this
// arithmetic exists to keep this package's OTHER writer from reproducing (audit §2.2-§2.3:
// 5-9 MB/s of temp-file spill at the server default 4MB work_mem, 17-43MB per sampled backend).
//
// RE-MEASURED 04-10-2026 against the LIVE manifests (not assumed from rollups.go's own comment,
// though it turns out unchanged since PULSE-182 sized that comment against them):
// Infra/Kubernetes/workloads/postgres-main/postgres-main.yaml — pod memory request AND limit
// 2Gi, shared_buffers 512MB, max_connections 100, work_mem (server default) 4MB;
// Infra/Kubernetes/workloads/pulse-backend/pulse-backend.yaml — replicas: 2,
// DB_MAX_OPEN_CONNS=12 per replica (the WHOLE backend's pool, shared with request-path traffic
// — the legacy aggregator has no dedicated pool the way the rollup writer does since
// INFRA-110).
//
// CONCURRENCY — re-derived from THIS package's code, not assumed. Unlike the rollup writer (a
// hand-sized rollupMaxConcurrentWriters=2 Go-level semaphore), aggregate()'s worker pool has no
// memory-aware cap: `workers` there is min(max(len(siteIDs)/2, 1), a.config.MaxWorkers), and
// DefaultWorkerPoolConfig sets MaxWorkers=10 — the STRUCTURAL ceiling per pod regardless of how
// many sites this estate ever onboards (the first min() term grows with site count, the second
// does not, so 10 is the asymptote, not a snapshot of today's ~15 sites). Each worker holds a
// connection from the shared DB_MAX_OPEN_CONNS=12 pool for the duration of one statement, which
// is also why 10 concurrent workers fits the per-pod connection budget with 2 left for request
// traffic. AggregatorDailyLockName keeps only ONE pod's cycle active in the ordinary case — but
// exactly like the rollup writer (same distLock object, same nil-on-Redis-unavailable
// fallback, main.go), a from-startup Redis outage runs EVERY replica's cycle lock-less
// (a.lock == nil, runWithLock's first branch), so the worst-case CONCURRENT STATEMENT COUNT is
// workers x replica count = 10 x 2 = 20, not 10.
//
// Multiplying that raw worst case through unchanged (20 statements x a handful of spill-capable
// nodes x rollupWorkMem's own 64MB) would be on the order of 2.5GB — more than the pod has,
// before shared_buffers or the rollup writer's own concurrent addition are even counted. That is
// not a realistic shape for THIS workload, the same way rollupWorkMem's own comment distinguishes
// an "unbounded... ~1.5GB" worst case from the "realistic worst case of a handful (say 4)" it
// actually budgets against: of the (recomputeDays x siteCount + healDays) jobs one cycle builds,
// only a job whose day has enough ROWS to need more than a few MB of work_mem can spill at all —
// today that is exactly the ONE site this audit is about (§0), and the rest are the
// 233-583-pageviews-a-day-PLATFORM-WIDE sites §0 measured before it started sending, which the
// 4MB server default already holds without spilling. Sizing for "every one of 20 concurrent
// slots is the busiest site" is sizing for a platform shape that does not exist; sizing for
// "up to replica-count (2) of those slots can be, at once, if a Redis outage runs both
// replicas' cycles uncoordinated" is what is actually true today, and is the bound this budget
// protects.
//
// 🔴 CORRECTED (post-review, same day): legacyWorkMem was first set to 48MB and "verified" against
// a fixture that understated the dominant sort's real cost THREE ways at once, and all three
// mattered. (1) It was shaped one-row-per-visit rather than real clustered pageviews (a session is
// several pageviews 10-90s apart, not one row), which changes the sort's row COUNT for a given
// visitor volume. (2) duration/scroll_depth/visible_duration/engaged_duration were left NULL —
// Postgres's sort-tuple format stores a NULL as a single null-bitmap bit, so a NULL-heavy row is
// cheaper to sort than a real one with these columns actually populated; this alone understated the
// per-row cost by ~28% in side-by-side measurement (see below). (3) It loaded only the ONE target
// day into the test partition. A fixture with nothing else in the partition makes
// `idx_events_session_time` (site_id, session_id, timestamp, path) look attractive to the planner —
// it can satisfy the whole query as a presorted index scan with a trivial incremental sort (tens of
// KB), never touching the dominant Sort at all — which is an artifact of the fixture, not of
// production: audit §2.5 found production's own per-day scan uses `events_y2026m10_ts_var_range`
// (a bare `timestamp` btree, PULSE-228), NOT the session_id-ordered index, specifically BECAUSE one
// site holds ~all of a multi-day partition's rows, so that index can no longer answer "one day, in
// session order" without effectively scanning the site's whole history first. Reproducing a
// REALISTIC multi-day partition (two days of this site's traffic, not one) makes the planner choose
// that same timestamp-index + explicit Sort plan unforced, with zero special planner flags —
// matching audit §2.5's own EXPLAIN exactly — and that Sort is what spills.
//
// Re-measured against a fixture correcting all three, at the audit §0 busiest-site volume
// (~431-433k rows/day; the audit measured 429,660-434,023): the Sort on
// `events.session_id, timestamp, id` needs ~60-61.5MB to avoid spilling (quicksort at 64MB,
// confirmed by EXPLAIN (ANALYZE, BUFFERS) in TestLegacyAggregatorDominantSortFitsAt430kRowsPerDay,
// retired with that statement in D2).
// 48MB SPILLS at this exact volume — `external merge`, ~44.9MB written to temp, mutation-confirmed
// by the same test (matches the 17-43MB/backend the audit §2.2 measured directly on production, and
// the server default's own ~44.8MB spill measured alongside it) — so the original comment's claim of
// "headroom before it would need raising again" did not hold even at the volume it was written
// against. legacyWorkMem is raised to 64MB, matching the rollup writer's own rollupWorkMem: quicksort,
// ~60-61.5MB, roughly 6% headroom at today's measured volume.
//
// 🔴 64MB is NOT comfortable future headroom, and the growth this paragraph warned about has
// ALREADY HAPPENED. By the ~146 B/row cost measured above, 64MB fits the dominant sort up to
// roughly 460,000 rows/day (64MB ÷ ~146 B/row ≈ 459,650) — not "today's measured volume" in the
// abstract, a concrete ceiling. RE-MEASURED 04-10-2026, the same day this value was raised: the
// busiest site's daily pageviews over 01–04-10-2026 were 182,518 / 384,817 / 429,660 / 485,538,
// growing ~13%/day, and 485,538 already needs ~71MB to sort without spilling — past the ~460,000
// row ceiling and past 64MB. Its daily sort SPILLS again, the exact failure this value exists to
// prevent, for the same site, days after the fix shipped.
//
// DECISION (same day, approved): KEEP 64MB rather than raise it again. A work_mem ceiling chasing
// one site's ~13%/day growth never converges — the next raise buys a few days at most — and every
// MB here is additive on top of an already over-budget worst case (see the arithmetic below), so
// raising it spends more of postgres-main's tightest resource on a fix with a shrinking half-life.
// The honest fix is structural, not a bigger constant: retire the legacy aggregator (L7) or
// reformulate dailyStatsUpsertQuery so its ordering is satisfied by an index in session order
// rather than a work_mem sort at all — see L11 in the budget note below for why "more memory" is
// not that fix either. (D2 took the first option.) TestLegacyAggregatorDominantSortFitsAt430kRowsPerDay was named for exactly
// this: it proves 64MB fits AT ~430,000 rows/day, the volume it is sized against — never read a
// pass as proof the CURRENT busiest site fits, because today it does not.
//
// Budgeted against 2 concurrent "busy" slots (the replica-count worst case — only an actual
// Redis outage runs two uncoordinated cycles at once, and only one site is busy enough to
// matter) x 2 spill-capable nodes per statement (the LAG/LEAD window's Sort feeding
// ordered_events, and the GROUP BY's HashAggregate building session_stats — the same "handful"
// reasoning rollupWorkMem's comment uses) x 64MB = 256MB on top of shared_buffers (512MB).
//
// 🔴 THIS DOES NOT CLAIM THE COMBINED WORST CASE IS COMFORTABLE — it is additive on top of an
// ALREADY-TIGHT one. rollupWorkMem's own comment accepts ~1GiB of transient work_mem headroom
// under the SAME Redis-outage shape (rollupMaxConcurrentWriters x replica count x 4 nodes x
// 64MB); the 01-10 OOM that forced that arithmetic also measured ~660MB of baseline private
// memory across 21 ordinary connections BEFORE any of this. 512 (shared_buffers) + 1024 (rollup
// worst case) + 256 (this package's worst case, was 192MB at 48MB) + ~660 (connection baseline) is
// over the 2GiB pod limit by a wider margin than the 48MB figure was — a TOTAL, SIMULTANEOUS Redis
// outage across every lock-coordinated writer in this process was already a risk this estate
// carries, and this change adds ~64MB more to an already-over-budget number rather than
// introducing the overage. L7 (retire this aggregator entirely) and L11 (more memory — audit §6
// "do not treat as the fix") are the honest answers to that number, not a smaller work_mem here: a
// smaller value spills at the one site this audit is about, which is the problem being fixed.
const (
	legacyWorkMem            = "64MB"
	legacyHashMemMultiplier  = "1"
	legacyMaxParallelWorkers = "0"
)

// setLegacyWriterMemoryBounds applies the legacy aggregator's memory ceiling to tx — SET LOCAL,
// so it reverts at COMMIT/ROLLBACK and never reaches the connection pool's other callers.
// Mirrors setWriterMemoryBounds (rollups.go) in mechanism; kept as its own function and its own
// constants rather than calling that one directly because the arithmetic that justifies the
// chosen VALUE differs (see the comment above) and the two writers' budgets should be able to
// move independently.
func setLegacyWriterMemoryBounds(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range []string{
		`SET LOCAL work_mem = '` + legacyWorkMem + `'`,
		`SET LOCAL hash_mem_multiplier = ` + legacyHashMemMultiplier,
		`SET LOCAL max_parallel_workers_per_gather = ` + legacyMaxParallelWorkers,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// * aggregationJob represents a single site's aggregation job
type aggregationJob struct {
	siteID    string
	dayStart  time.Time
	dayEnd    time.Time
	dayString string

	// isToday is true when dayStart is this job's site's CURRENT local day (back==0 in
	// buildJobs' rolling-window loop). PR-3 (L4): today is unconditionally due every cycle,
	// unchanged from before this field existed — only a CLOSED day (isToday==false) is ever
	// subject to the 30-minute throttle in legacyAggregatorDuePolicy (legacy_cadence.go).
	isToday bool

	// isHeal is true when THIS cycle's self-heal (convictionChangedSpans) flagged this
	// site-day — set in buildJobs, OR'd onto an already-deduplicated job if the rolling
	// window added it first (see the add closure).
	//
	// 🔴 PR-3, L4 (margin fix): a heal-flagged day is no longer UNCONDITIONALLY due on every
	// cycle — see legacyAggregatorDuePolicy (legacy_cadence.go) and healDecidedAt below. It
	// remains true that a conviction correction is never PERMANENTLY delayed by the closed-day
	// throttle (audit §5 L4, §6 D3): it is due again the moment its last write no longer
	// comfortably postdates the conviction, which legacyHealCommitMargin sizes.
	isHeal bool

	// healDecidedAt is the LATEST cerberus_decisions.decided_at over every conviction-changed
	// span (selfheal.go's convictionSpan) that covers THIS site-day — zero time.Time when
	// isHeal is false. buildJobs takes the max across every span touching the day, so a day
	// implicated by two different sessions' convictions carries the NEWER of the two: the one
	// legacyAggregatorDuePolicy must compare the last write against.
	//
	// PR-3, L4: this is what replaced the old "isHeal ⇒ always due" rule. Without a conviction's
	// OWN timestamp to compare against, there was no way to tell "this write already reflects
	// the conviction" apart from "a conviction happened within the last 48h", and every site-day
	// a conviction had ever touched stayed due on EVERY cycle until it aged out of
	// selfHealLookback — measured in production 04-10-2026 at 166 of 193 site-day rewrites per
	// cycle (86%, selfheal.go's own comment has the full figure).
	healDecidedAt time.Time
}

// * aggregationResult represents the result of a single aggregation job
type aggregationResult struct {
	siteID string
	date   string
	err    error
}

// * NewAggregator creates a new aggregator
func NewAggregator(db *database.Client, interval time.Duration) *Aggregator {
	return &Aggregator{
		db:       db,
		interval: interval,
		config:   DefaultWorkerPoolConfig(),
		lock:     nil, // * No distributed lock by default (single instance)
	}
}

// * NewAggregatorWithConfig creates a new aggregator with custom worker pool config
func NewAggregatorWithConfig(db *database.Client, interval time.Duration, config WorkerPoolConfig) *Aggregator {
	return &Aggregator{
		db:       db,
		interval: interval,
		config:   config,
		lock:     nil, // * No distributed lock by default (single instance)
	}
}

// * NewAggregatorWithLock creates a new aggregator with distributed locking
// * Use this when running multiple backend instances for horizontal scaling (Fix 8.1)
func NewAggregatorWithLock(db *database.Client, interval time.Duration, lock *distributed.Lock) *Aggregator {
	return &Aggregator{
		db:       db,
		interval: interval,
		config:   DefaultWorkerPoolConfig(),
		lock:     lock,
	}
}

// * NewAggregatorWithConfigAndLock creates a new aggregator with custom config and distributed locking
// * Use this when running multiple backend instances for horizontal scaling (Fix 8.1)
func NewAggregatorWithConfigAndLock(db *database.Client, interval time.Duration, config WorkerPoolConfig, lock *distributed.Lock) *Aggregator {
	return &Aggregator{
		db:       db,
		interval: interval,
		config:   config,
		lock:     lock,
	}
}

// * Start starts the aggregation worker
// * When running multiple instances, only one will hold the lock and perform aggregation
// Start runs the aggregator until ctx is cancelled.
//
// * 🔑 This loop is the WHOLE reason runWithLock's lockOwner field (above) needs no mutex: every
// * call to a.runWithLock below happens on THIS goroutine, one at a time, in sequence — the
// * initial call, then exactly one more per ticker.C receive, never two calls overlapping and
// * never a second goroutine calling it for this *Aggregator. Confirmed by reading this function:
// * there is no `go a.runWithLock(...)` anywhere, here or elsewhere in the package, and
// * NewAggregator*/Start give every Aggregator its own ticker rather than sharing one across
// * goroutines.
func (a *Aggregator) Start(ctx context.Context) {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()

	// * Run immediately on start
	a.runWithLock(ctx)

	// * Then run on interval
	for {
		select {
		case <-ctx.Done():
			// * A shutdown usually lands BETWEEN ticks (a cycle takes seconds, the interval a
			// * minute), where runWithLock's own release-on-ctx.Err never runs. Hand the lease over
			// * here too, or every rolling deploy that stops the holder leaves the fleet without a
			// * cycle until the lease lapses (interval + margin). Release detaches from the
			// * cancelled ctx itself and is owner-checked, so this cannot free another pod's key.
			if a.lock != nil && a.lockOwner != "" {
				if err := a.lock.Release(ctx, AggregatorDailyLockName, a.lockOwner); err != nil {
					slog.Error("failed to release the aggregator lease on shutdown", "error", err)
				}
				a.lockOwner = ""
			}
			return
		case <-ticker.C:
			a.runWithLock(ctx)
		}
	}
}

// * runWithLock runs the aggregation with distributed locking if configured
// * This ensures only one instance runs aggregation when horizontally scaled (Fix 8.1)
//
// PULSE-213 step 1b — A RENEWABLE LEASE, NOT A TIMESTAMP MARGIN RACE. The #929 fix (held the key
// until cycleStart+interval instead of releasing immediately) was still broken, measured in
// production for 10 minutes across 2 pods AFTER it shipped: 8 cycles instead of 10, gaps
// alternating 82s/98s instead of a steady ~60s
// (an internal note §3.2). The cause: cycleStart was
// taken AFTER Acquire returned, so the hold computed from it (cycleStart+interval) always ran
// slightly PAST the holder's own next tick (which the fleet's ticker fires at a fixed offset from
// THIS call's start, before any Acquire latency). Every call — including the holder's own next
// one — always went through Acquire, a fresh SET NX with a brand-new random token: Acquire cannot
// succeed while ANY token still occupies the key, including the holder's own previous one. So the
// holder's own tick always found its own key still set, skipped itself via the owner=="" branch
// below, and ownership passed to whichever pod's unaligned tick happened to land first after the
// key actually expired — a ping-pong between pods, not a steady one-pod-at-a-time cadence.
//
// The fix: an Aggregator now REMEMBERS the token of a lease it believes it holds (a.lockOwner).
// Every tick that still holds one tries Extend FIRST — proving it is still the owner without
// contending for a fresh token — and only falls back to Acquire when that fails. The end-of-cycle
// hold is sized to interval+margin (aggregatorLockMarginFraction), not bare interval, so the
// holder's own next tick lands comfortably inside the window it just set for itself and keeps
// renewing indefinitely, while another pod's tick — which never holds a token for this lock name
// — always falls through to Acquire and fails safely as long as the lease is live.
func (a *Aggregator) runWithLock(ctx context.Context) {
	cycle := a.aggregate
	if a.cycleForTest != nil {
		cycle = a.cycleForTest
	}

	// * If no distributed lock configured, run directly (single instance mode)
	if a.lock == nil {
		cycle(ctx)
		return
	}

	lockName := AggregatorDailyLockName

	// * tick anchors EVERY duration this function computes to when THIS call started — before any
	// * Redis round trip, before the cycle itself, before the renewal goroutine's join. This is
	// * what step 1b changes from the #929 fix's `cycleStart` (taken after Acquire/Extend
	// * returned): anchoring after that latency is exactly what let the holder's own hold drift
	// * past its own next tick (see the function doc comment above). Anchoring to the tick itself
	// * means the end-of-cycle hold below lands at tick+interval+margin regardless of how long
	// * Acquire, Extend or the cycle itself took (short of overrunning the margin — see the
	// * overrun branch below).
	tick := time.Now()

	var owner string
	renewed := false
	if a.lockOwner != "" {
		if err := a.lock.Extend(ctx, lockName, a.lockOwner, aggregatorLockTTL); err != nil {
			if !errors.Is(err, distributed.ErrLockNotHeld) {
				// * 🔴 A TRANSPORT error (a Redis timeout, a reset) is not an answer about who holds
				// * the lease, so it must not change what this pod believes. Running the cycle could
				// * double-run beside a genuine holder, so this tick is skipped; but the token is
				// * KEPT. Clearing it and falling back to Acquire looks safe and is not: Acquire is a
				// * SET NX, which cannot succeed while the key holds THIS pod's own (forgotten) token,
				// * so a healthy sole holder would skip every tick until its own lease expired (up
				// * to aggregatorLockTTL) — reproduced by both PULSE-213 1b reviews with one injected
				// * error. Keeping the token, the next tick's Extend either renews (the usual case:
				// * nothing changed server-side) or returns the authoritative ErrLockNotHeld, which
				// * is the only answer that clears it below.
				slog.Warn("could not confirm the aggregator lease (transport error); skipping this tick, keeping the lease token", "error", err)
				return
			}
			// * ErrLockNotHeld: the key expired or another pod holds it. A clean loss.
			a.lockOwner = ""
		} else {
			owner = a.lockOwner
			renewed = true
		}
	}

	if !renewed {
		var err error
		owner, err = a.lock.Acquire(ctx, lockName, aggregatorLockTTL)
		if err != nil {
			slog.Error("failed to acquire aggregator lock", "error", err)
			return
		}

		if owner == "" {
			// * PULSE-213: expected on every pod but the current holder, roughly once an
			// * interval. A pod that HOLDS the lease never reaches this branch any more (its own
			// * tick renews via the Extend above, which is why `renewed` short-circuits past
			// * Acquire entirely) — this now fires only on a pod that has never held the lease, or
			// * that just lost it, landing a tick while someone else's lease is still live. The
			// * fleet's health signal is the holder's Info "aggregation cycle completed": exactly
			// * one per interval across all pods.
			slog.Debug("another instance holds the aggregator lock for this interval, skipping this cycle")
			return
		}
	}

	a.lockOwner = owner

	// * Start lock renewal goroutine to prevent TTL expiry during long aggregation runs
	renewCtx, cancelRenew := context.WithCancel(ctx)
	renewalStopped := make(chan struct{})

	go func() {
		defer close(renewalStopped)
		renewInterval := aggregatorLockTTL / 3
		ticker := time.NewTicker(renewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if err := a.lock.Extend(renewCtx, lockName, owner, aggregatorLockTTL); err != nil {
					slog.Error("failed to extend aggregator lock", "error", err)
					return
				}
				slog.Debug("aggregator lock renewed", "lockName", lockName)
			}
		}
	}()

	// * Execute aggregation
	cycle(ctx)

	// * Stop the renewal goroutine and WAIT for it to actually exit before this
	// * function sets the lock's final TTL below.
	// *
	// * 🔴 Without the <-renewalStopped wait, a renewal tick already in flight
	// * when cancelRenew() is called can land its full 10-minute Extend AFTER
	// * the short, interval-sized one below and silently undo it — handing
	// * back the old "held for up to 10 minutes regardless of the interval"
	// * shape this fix removes. renewalStopped is closed only once the goroutine
	// * has actually returned (by defer, exactly once), so this is a real join,
	// * not a best-effort cancel.
	cancelRenew()
	<-renewalStopped

	if ctx.Err() != nil {
		// * Graceful shutdown hands over AT ONCE rather than holding out the rest of a lease
		// * nobody is left to renew: the server is stopping, so there is no "this pod's next
		// * tick" to protect, and whatever pod survives (or the next deploy's pod) should be able
		// * to pick the work straight up rather than wait out a stale hold.
		if err := a.lock.Release(ctx, lockName, owner); err != nil {
			slog.Error("failed to release aggregator lock", "error", err)
		}
		a.lockOwner = ""
		return
	}

	// * ONE CYCLE PER INTERVAL, FLEET-WIDE (PULSE-213 step 1b). Hold the lease until
	// * tick+interval+margin: comfortably past THIS pod's own next tick (at tick+interval on the
	// * fleet's own unaligned tickers), so that tick renews via the Extend at the top of this
	// * function instead of skipping itself — see the function doc comment for the production
	// * ping-pong this replaces. A margin of zero reproduces exactly that bug: the holder's own
	// * next tick would again race the latency between "tick" and this Extend actually landing.
	margin := a.interval / aggregatorLockMarginFraction
	hold := (a.interval + margin) - time.Since(tick)
	if hold < aggregatorLockOverrunFloor {
		// * The cycle (plus whatever Acquire/Extend/goroutine-join latency came with it) already
		// * ran past interval+margin. Setting hold as computed here would be zero or negative —
		// * and PEXPIRE with a non-positive value deletes the key immediately, which hands the
		// * lease to whichever pod's tick lands next. That is the release-and-race this design
		// * replaces, and in the overrun case it is worse than usual: the Go ticker already has
		// * THIS pod's own next tick queued (ticker.C drops ticks that arrive while the receiver
		// * is busy, but always keeps the most recently dropped one) and fires it on the very next
		// * loop iteration — releasing right now would lose the lease to a competitor microseconds
		// * before this pod's own renewal would have reclaimed it.
		// *
		// * Instead, extend to a short floor: just long enough to survive until that next tick,
		// * where the Extend at the top of this function renews it properly. If this pod is
		// * unresponsive rather than merely slow, the short floor is also how fast another pod can
		// * take over — a feature, since a holder that cannot keep up with its own interval is
		// * exactly the case where failover should be fast, not the case to protect with a long
		// * hold.
		hold = aggregatorLockOverrunFloor
	}

	if err := a.lock.Extend(ctx, lockName, owner, hold); err != nil {
		// * Not fatal to the cycle that just ran — worst case is this pod's own next tick finds
		// * the key gone, falls back to Acquire (a.lockOwner was left set, but the Extend at the
		// * top of the NEXT call will fail with ErrLockNotHeld and clear it before trying), and
		// * either re-acquires or yields to whichever pod got there first.
		slog.Error("failed to extend aggregator lock to the interval remainder", "error", err, "hold", hold)
	}
}

// * aggregate performs the aggregation using a worker pool for parallel processing
func (a *Aggregator) aggregate(ctx context.Context) {
	a.aggregateAt(ctx, time.Now().UTC())
}

// aggregateAt is aggregate with the cycle's own notion of "now" taken as a parameter rather than
// read from the wall clock — see RunOnceAt (recompute.go) for why: PR-1's conviction-scan
// throttle needs a test to simulate convictionScanInterval elapsing between two passes without a
// real sleep, and every value this cycle derives from "now" (the discovery window, the
// self-heal's gate, which local day is "today") has to move together for that to mean anything.
func (a *Aggregator) aggregateAt(ctx context.Context, utcNow time.Time) {
	ctx, span := otel.Tracer("pulse").Start(ctx, "aggregator.Cycle")
	defer span.End()

	startTime := time.Now()
	slog.Info("starting aggregation")

	// * Use a wide UTC window to discover sites with recent events, then compute
	// * per-site day boundaries using each site's local timezone.
	// * Wide window: covers every day the cycle will rewrite, plus one day either
	// * side for timezone offsets (UTC-12 to UTC+14). It MUST reach at least as far
	// * back as recomputeDays — a site whose only recent traffic falls outside this
	// * window is never selected, so its older days would never be rewritten no
	// * matter how wide the recompute window is.
	discoveryStart := utcNow.AddDate(0, 0, -(recomputeDays + 1))
	discoveryEnd := utcNow.AddDate(0, 0, 1)

	// * Deliberately NOT filtered on `excluded`. This selects which SITES to
	// * process, not which events to count — the count itself is filtered in
	// * aggregateSite. Adding the filter here would drop a site whose only recent
	// * traffic is excluded, so its daily_stats row would never be rewritten down
	// * to zero and would keep a stale earlier value forever. Completing "the
	// * sweep" here turns a correct query into a bug.
	siteIDs, err := activeSiteIDsInWindow(ctx, a.db, discoveryStart, discoveryEnd)
	if err != nil {
		slog.Error("failed to query sites for aggregation", "error", err)
		return
	}

	// * The site-days whose CONVICTION STATE changed, however far back they are. The rolling
	// * recomputeDays window cannot reach them: convictions are retroactive across 90 days while
	// * the window is 3 local days, so every sweep that convicts an older day leaves permanent
	// * drift. See selfheal.go for the measurements.
	// *
	// * A failure here degrades the cycle to its pre-existing behaviour rather than skipping it:
	// * the rolling window is still correct on its own terms, and the drift CronJob is the
	// * backstop for what this misses. It is logged at ERROR because a self-heal that has stopped
	// * running looks exactly like one that is working.
	healSpans, err := a.convictionChangedSpans(ctx, utcNow)
	if err != nil {
		slog.Error("failed to derive conviction-changed site-days, self-heal skipped this cycle", "error", err)
		healSpans = nil
	}

	// * Load each site's timezone for correct day boundary computation.
	// * 🔴 Over the UNION of both job sources: a site whose only affected traffic is older than
	// * the discovery window is absent from siteIDs, and a missing entry here silently means UTC.
	siteTimezones, err := a.db.GetSiteTimezones(ctx, timezoneSiteIDs(siteIDs, healSpans))
	if err != nil {
		slog.Warn("failed to load site timezones, falling back to UTC", "error", err)
		siteTimezones = make(map[string]string)
	}

	// * Generate site-day jobs using each site's local timezone for day boundaries.
	// * Go's time.LoadLocation + AddDate correctly handles DST (23/25-hour days).
	jobList, healDays := buildJobs(utcNow, siteIDs, healSpans, siteTimezones)

	// * PR-3 (L4, audit §5/§6, D3 approved): a CLOSED day is rewritten at most every
	// * legacyClosedDayInterval, unless this cycle's self-heal flagged it (job.isHeal) — see
	// * legacy_cadence.go. Loading legacy_aggregator_state can fail exactly like loading
	// * healSpans above: degrade to the PRE-EXISTING behaviour (every job runs) rather than
	// * drop work, since a throttle that cannot read its own state has no due-ness to assert.
	lastWrite, err := loadLegacyAggregatorStates(ctx, a.db, timezoneSiteIDs(siteIDs, healSpans))
	if err != nil {
		slog.Warn("failed to load legacy aggregator state, closed-day throttle skipped this cycle (every job runs)", "error", err)
		lastWrite = nil
	}
	dueJobs, skippedClosedDays := filterDueJobs(utcNow, jobList, lastWrite)

	// * Dynamically scale workers based on site count (Fix 10)
	// * Scale up to MaxWorkers but never exceed it or 30 (DB connection safety net)
	workers := min(max(len(siteIDs)/2, 1), a.config.MaxWorkers)
	workers = min(workers, 30) // * Cap at 30 to not exhaust DB connections
	slog.Info("scaling aggregation workers", "workers", workers, "sites", len(siteIDs), "jobs", len(dueJobs), "selfHealDays", healDays, "closedDaysSkippedByThrottle", skippedClosedDays)

	// * Buffered to the exact job count, so the queue can be filled before the workers start and
	// * no worker can ever block on a result send.
	jobs := make(chan aggregationJob, len(dueJobs))
	results := make(chan aggregationResult, len(dueJobs))
	for _, job := range dueJobs {
		jobs <- job
	}
	close(jobs)

	// * Start worker pool
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go a.worker(ctx, &wg, jobs, results)
	}

	// * Close results channel when all workers are done
	go func() {
		wg.Wait()
		close(results)
	}()

	// * Collect results with timeout protection
	successCount := 0
	errorCount := 0

	for result := range results {
		if result.err != nil {
			errorCount++
			slog.Error("failed to aggregate site", "siteID", result.siteID, "date", result.date, "error", result.err)
		} else {
			successCount++
		}
	}

	slog.Info("aggregation cycle completed", "duration", time.Since(startTime).Round(time.Millisecond), "sites", len(siteIDs), "selfHealDays", healDays, "closedDaysSkippedByThrottle", skippedClosedDays, "succeeded", successCount, "failed", errorCount)

	// * PUL-17 Phase 2: deleted sites' rows out of ClickHouse's pulse.page_daily, hourly (and the
	// * next cycle again after a failure). After the day writes, so a row this cycle wrote for a
	// * site deleted mid-cycle is found by this very sweep.
	a.sweepPageDailyCHOrphans(ctx, utcNow)
	// * PUL-17 Phase 2: deleted funnels' (and deleted sites') rows out of ClickHouse's
	// * pulse.funnel_daily, on the same cadence.
	a.sweepFunnelDailyCHOrphans(ctx, utcNow)
}

// activeSiteIDsInWindowProbeSQL is the per-site probe activeSiteIDsInWindow runs once per row of
// `sites` — named and package-level (rather than a local const inside the function) so the
// plan-shape test (discovery_plan_shape_test.go) can EXPLAIN the EXACT text production runs,
// never a hand-copied duplicate of it that could silently drift from what is actually executed.
const activeSiteIDsInWindowProbeSQL = `
	-- cerberus-visibility-exempt: picks which SITES to process, not which events to count.
	-- Filtering here would skip a site whose only recent traffic is convicted, so its
	-- daily_stats row would never be rewritten down and would keep a stale value forever.
	SELECT EXISTS (SELECT 1 FROM events WHERE site_id = $1 AND timestamp >= $2 AND timestamp < $3)`

// activeSiteIDsInWindow returns the ids of every site with at least one event timestamped in
// [start, end) — PR-1, L1 (an internal note §5).
//
// It used to be one query: `SELECT DISTINCT site_id FROM events WHERE timestamp >= $1 AND
// timestamp < $2`, scanning the whole discovery window across every partition on every cycle.
//
// 🔴 MEASURED TRAP. The obvious one-statement replacement —
//
//	SELECT s.id FROM sites s
//	 WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id AND <window>)
//
// is FLATTENED by the Postgres planner into a semijoin: the EXISTS becomes a HashAggregate over
// every site_id in `events`, which still forces a full Seq Scan of the current month's
// partition — measured cost ~141,759 on the production standby, 04-10-2026, worse than the
// original DISTINCT query (~109,670). An inner `LIMIT 1` on the EXISTS subquery does not change
// this: Postgres strips LIMIT from EXISTS before planning, and the flattened plan is identical
// with or without one (measured — both forms produce the same Hash Join/Seq Scan plan).
//
// The form below sidesteps EXISTS entirely: `sites` is read once (15 rows, trivial), and each
// site is then probed with ITS OWN statement, the site id bound as a plain parameter rather than
// correlated against another table in the same query. With nothing to flatten, the planner picks
// the per-partition index on (site_id, timestamp, ...) — measured cost ~8.6 per site on the
// standby, Index Only Scan, no Seq Scan anywhere. See this package's test file for the DB-backed
// test that pins the plan shape, and the audit for the full EXPLAIN output of both forms.
//
// The returned set is identical to the old DISTINCT query's for every database state:
// events.site_id references sites(id) ON DELETE CASCADE (migrations/001_initial_schema.sql), so
// every events row's site_id names a real sites row, including a SOFT-DELETED one (deleted_at
// set) whose events have not been purged. This deliberately probes every row of `sites`,
// unfiltered by deleted_at or anything else — the same reasoning the caller's own comment gives
// for not filtering on `excluded`: this selects which SITES to process, not which events to
// count, and a site invisible here would never have its stale aggregate rewritten down.
//
// 🔑 Routed under CH_READ_PAGE_DAILY, the surface of this producer's own day read
// (database.DiscoverSites): Postgres `events` receives nothing after the ingest cut, so this probe
// would find no site in any window after it and page_daily would stop being written. With the surface
// on the same set comes from ClickHouse; after the cut the Postgres probe is refused (the cycle logs
// the error and retries).
func activeSiteIDsInWindow(ctx context.Context, db *database.Client, start, end time.Time) ([]string, error) {
	return db.DiscoverSites(ctx, database.CHPageDailySurface, start, end,
		func(ctx context.Context) ([]string, error) { return activeSiteIDsInWindowPG(ctx, db, start, end) })
}

// activeSiteIDsInWindowPG is the Postgres leaf: one bound-parameter probe per row of `sites`.
func activeSiteIDsInWindowPG(ctx context.Context, db *database.Client, start, end time.Time) ([]string, error) {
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

	var active []string
	for _, id := range allSites {
		var hit bool
		if err := db.GetDB().QueryRowContext(ctx, activeSiteIDsInWindowProbeSQL, id, start, end).Scan(&hit); err != nil {
			return nil, err
		}
		if hit {
			active = append(active, id)
		}
	}
	return active, nil
}

// * worker processes aggregation jobs from the jobs channel
func (a *Aggregator) worker(ctx context.Context, wg *sync.WaitGroup, jobs <-chan aggregationJob, results chan<- aggregationResult) {
	defer wg.Done()

	for job := range jobs {
		// * Create a timeout context for each job
		jobCtx, cancel := context.WithTimeout(ctx, a.config.WorkerTimeout)

		err := a.aggregateSite(jobCtx, job.siteID, job.dayStart, job.dayEnd)

		results <- aggregationResult{
			siteID: job.siteID,
			date:   job.dayString,
			err:    err,
		}

		cancel() // * Clean up timeout context
	}
}

// * aggregateSite rewrites one site-local day of page_daily and records the write in
// * legacy_aggregator_state. It wrote the day's daily_stats row first until that table's last
// * reader moved (D2, PULSE-236): the day series and the site list's Postgres leaf compute live,
// * capture due-ness reads sites.last_event_at, and that upsert (a window sort over the whole day,
// * the cycle's most expensive statement) is gone.
func (a *Aggregator) aggregateSite(ctx context.Context, siteID string, startDate, endDate time.Time) error {
	date := startDate.Format("2006-01-02")

	// * page_daily rides this cycle rather than having a job of its own, so it inherits the
	// * site-local day boundary, the 3-day rolling recompute and the conviction self-heal that
	// * already exist here (pagedaily.go). Its error IS returned rather than logged-and-swallowed:
	// * a rollup that has quietly stopped being written looks exactly like a product with no
	// * traffic, which is this estate's recorded failure shape.
	readStart, err := a.aggregatePageDaily(ctx, siteID, startDate, endDate)
	if err != nil {
		return err
	}

	// * PR-3 (L4): mark THIS site-day as freshly written only once the write fully succeeded — a
	// * failure must not look like a fresh write, or the next cycle's closed-day throttle would
	// * wait legacyClosedDayInterval to retry a day that never finished (legacy_cadence.go's
	// * filterDueJobs reads this table). Every caller of aggregateSite updates it, including
	// * RecomputeRange/RunOnce. readStart is the write's READ start (aggregatePageDaily).
	if err := markLegacyAggregatorWritten(ctx, a.db, siteID, date, readStart); err != nil {
		slog.Error("failed to record legacy aggregator state (closed-day throttle will treat this day as never-written)", "site", siteID, "date", date, "error", err)
	}

	return nil
}
