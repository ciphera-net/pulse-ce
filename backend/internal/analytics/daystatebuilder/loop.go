package daystatebuilder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// ReadinessState is the daemon's own liveness record — in-process, read by /readyz —
// mirroring internal/cdc.ReadinessState's shape (a lag-gated boolean) with "lag" replaced
// by "how long since this process last completed a sweep". A heartbeat row in Postgres
// (migration 226's daystate_builder_heartbeat) carries the SAME two numbers so an operator
// or a probe can ask without needing this process's own /readyz to be reachable — see
// writeHeartbeat below.
type ReadinessState struct {
	lastTick atomic.Pointer[time.Time]
}

func NewReadinessState() *ReadinessState { return &ReadinessState{} }

func (r *ReadinessState) touch(t time.Time) { r.lastTick.Store(&t) }

// Ready reports whether this process ticked within maxAge, and how long ago.
func (r *ReadinessState) Ready(maxAge time.Duration) (bool, time.Duration) {
	p := r.lastTick.Load()
	if p == nil {
		return false, 0
	}
	age := time.Since(*p)
	return age <= maxAge, age
}

// Loop is the daemon's whole run: take the builder lock, then alternate scheduling
// sweeps (cfg.TickInterval when idle; immediately again after a build, so a busy backlog
// drains at full speed rather than waiting out the idle poll interval) with a retention
// pass every cfg.RetentionInterval. It returns when ctx is cancelled (graceful shutdown:
// the in-flight BuildChunk/retention call, if any, finishes — database/sql calls already
// carry ctx and return promptly once it is done — then the lock is released via its own
// deferred release and Loop returns nil).
type Loop struct {
	Cfg *Config
	CH  *sql.DB
	PG  *sql.DB
	// PGFunc, when set, is read for the Postgres pool at each use instead of PG: the Community Edition's server
	// (Start) swaps its pool when its credentials rotate, so the builder inside it must never keep one pool.
	PGFunc  func() *sql.DB
	Builder *daystate.Builder
	Ready   *ReadinessState
	// Now, when set, replaces time.Now() as the clock sweepOnce resolves site-local "today"/
	// open-day/tier classification from (LoadSiteSchedulingInputs' `now` and BuildPlan's
	// Deps.Now). nil (the production default) means time.Now — this exists only so a
	// long-running integration test can pin the scheduler's notion of "today" to the same
	// instant its own fixtures are built from, for the test's whole duration, rather than
	// letting it advance (possibly across a real site-local midnight, reclassifying which
	// priority tier a fixture's days fall into) while the test is still running (PULSE-340).
	Now func() time.Time
	// PreCutWatermark is for TEST FIXTURES loaded the pre-cut way (WAL-LSN versions and markers,
	// Config.IngestCut false), and nothing else: the reader of their stamp (internal/cdc/precut). In
	// production it is nil and IngestCut is set (cmd/pulse-daystate refuses to start without it), so
	// every build reads the ingest writer's watermark.
	PreCutWatermark func(ctx context.Context, ch *sql.DB) (lsn uint64, commitTime time.Time, err error)

	// census is the latest completed census (census.go), which the heartbeat row reports; nil until
	// the first one.
	census atomic.Pointer[CensusSummary]
}

// errNoWatermarkBeforeTheCut: without the cut there is no production watermark to build at. pulse-cdc,
// which kept one before the cut, is retired (Phase 4 §4A.15), so nothing moves it.
var errNoWatermarkBeforeTheCut = errors.New("daystatebuilder: no watermark without INGEST_TARGET=clickhouse: pulse-cdc is retired, so only the ingest writer's watermark moves")

// watermark is the (lsn, commit time) every build records and builds against: the ingest writer's
// (Config.IngestCut, daystate.IngestWatermark), or a pre-cut test fixture's stamp (PreCutWatermark).
// Read immediately before each build, as BuildChunkInput requires.
func (l *Loop) watermark(ctx context.Context) (uint64, time.Time, error) {
	if l.Cfg != nil && l.Cfg.IngestCut {
		return daystate.IngestWatermark(ctx, l.CH)
	}
	if l.PreCutWatermark != nil {
		return l.PreCutWatermark(ctx, l.CH)
	}
	return 0, time.Time{}, errNoWatermarkBeforeTheCut
}

// judgeDomains makes a day built in the other lsn domain stale. Without the cut (a pre-cut test
// fixture's WAL-LSN rows) a day built at a nanosecond ingest watermark is above every WAL-LSN marker,
// so it would never be rebuilt while WAL-LSN rows land on it: its marker is raised to the top so
// IsStale rebuilds it at an LSN. After the cut a day built at a WAL LSN compares correctly with both
// kinds of marker (a nanosecond marker is always above it), so nothing is changed there. The read
// path applies the same rule (chdash daystateDayPins).
func (l *Loop) judgeDomains(st []DayStatus) []DayStatus {
	if l.Cfg != nil && l.Cfg.IngestCut {
		return st
	}
	for i := range st {
		if st[i].Meta.Exists && daystate.BuiltInNanosecondDomain(st[i].Meta.BuiltLSN) {
			st[i].MarkerLSN = math.MaxUint64
		}
	}
	return st
}

// now returns l.Now() when set, else the real time.Now() — see Loop.Now's own doc comment.
// pg is the Postgres pool to use now: PGFunc's when set, else PG.
func (l *Loop) pg() *sql.DB {
	if l.PGFunc != nil {
		return l.PGFunc()
	}
	return l.PG
}

func (l *Loop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Run holds the lock for as long as the connection it was taken on stays alive, and
// REACQUIRES it (looping back into runWithLock) the instant a liveness check notices that
// connection has died — rather than holding one *sql.Conn for the whole process lifetime
// with nothing ever querying it again, which is what previously let a silently-severed
// connection (a postgres-main primary switchover, a pgbouncer idle-disconnect, a network
// blip) go unnoticed: Postgres frees the advisory lock server-side the instant the
// connection drops, but this process kept building, believing it was still exclusive,
// until TryBuilderLock's own checkAlive existed to ask. A fresh TryBuilderLock call after
// a detected death is exactly the self-healing re-acquire TrySweepLock already gets for
// free from its own short-hold-every-tick shape (sweeplock.go) — this loop cannot adopt
// that shape outright (the point of ONE long-held lock is "one active builder", not one
// per sweep), so it gets the same self-healing property by checking the SAME connection's
// pulse on a bounded cadence instead.
func (l *Loop) Run(ctx context.Context) error {
	// The staleness census runs beside the build loop, not inside it: a build that hangs, or a
	// builder that waits for the lock, still reports how stale the fleet is (census.go).
	if l.Cfg.CensusInterval > 0 {
		go l.censusLoop(ctx)
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		lost, err := l.runWithLock(ctx)
		if err != nil {
			return err
		}
		if !lost {
			return nil // clean shutdown (ctx cancelled) inside runWithLock
		}
		slog.Error("daystate: builder lock connection died mid-run, reacquiring")
	}
}

// runWithLock acquires the builder lock (retrying every TickInterval until it succeeds or
// ctx is done), then runs sweeps/retention until EITHER ctx is cancelled (clean shutdown:
// returns lost=false, err=nil) OR a periodic liveness check on the lock's own connection
// fails (returns lost=true, err=nil — Run's job to reacquire, not this function's).
func (l *Loop) runWithLock(ctx context.Context) (lost bool, err error) {
	var release func()
	var checkAlive func(context.Context) error
	for {
		if ctx.Err() != nil {
			return false, nil
		}
		var acquired bool
		release, checkAlive, acquired, err = TryBuilderLock(ctx, l.pg())
		if err != nil {
			return false, fmt.Errorf("daystatebuilder: loop: %w", err)
		}
		if acquired {
			slog.Info("daystate: builder lock acquired")
			break
		}
		slog.Info("daystate: builder lock held elsewhere, waiting")
		select {
		case <-ctx.Done():
			return false, nil
		case <-time.After(l.Cfg.TickInterval):
		}
	}
	defer release()

	lastRetention := time.Time{}
	lastLivenessCheck := time.Now()
	// The superseded-generation collector (gc.go) runs on its own interval whatever
	// RetentionEnabled says. Its zero value makes the first tick run a pass, which only records
	// a snapshot (the grace rule drops nothing without a previous one).
	lastGC := time.Time{}
	var gcPrev *SettlingSnapshot
	for {
		if ctx.Err() != nil {
			return false, nil
		}

		// Bounded-cadence liveness check (see this function's and Run's own doc comments):
		// at most TickInterval stale before a severed connection is noticed, matching the
		// "detected within one tick" bar the review finding set.
		if time.Since(lastLivenessCheck) >= l.Cfg.TickInterval {
			if err := checkAlive(ctx); err != nil {
				slog.Error("daystate: builder lock liveness check failed", "error", err)
				return true, nil
			}
			lastLivenessCheck = time.Now()
		}

		// DAYSTATE_RETENTION_ENABLED gates the WHOLE branch, including lastRetention's own
		// bookkeeping — off (the default) is a complete no-op every tick, forever, the same
		// "off means zero extra round trips, byte-identical to not having this code" contract
		// CDC_DIRTY_MARKERS/DAYSTATE_OPEN_DAY already promise. Review finding: lastRetention's
		// zero value makes the very first tick after boot always qualify (time.Since a zero
		// time always exceeds any real RetentionInterval), so an ungated branch ran a real,
		// synchronous DELETE against the shared pulse.events CDC mirror within seconds of this
		// process starting at all — this flag is what makes a first (backfill-only) deploy
		// actually inert on that front.
		if l.Cfg.RetentionEnabled && time.Since(lastRetention) >= l.Cfg.RetentionInterval {
			slog.Info("daystate: retention pass starting")
			if err := RunRetention(ctx, l.CH, l.pg(), time.Now(), func(siteID string, err error) {
				slog.Error("daystate: retention failed for site", "site_id", siteID, "error", err)
			}); err != nil {
				slog.Error("daystate: retention pass failed", "error", err)
			} else {
				slog.Info("daystate: retention pass complete")
			}
			lastRetention = time.Now()
		}

		if l.Cfg.GCInterval > 0 && time.Since(lastGC) >= l.Cfg.GCInterval {
			gcPrev = l.GCPass(ctx, gcPrev)
			lastGC = time.Now()
		}

		built, stage, err := l.sweepOnce(ctx)
		if err != nil {
			if ctx.Err() == nil {
				countFailure(stage, err)
			}
			slog.Error("daystate: sweep failed", "stage", stage, "code", failureCode(err), "error", err)
			built = false
		}
		l.Ready.touch(time.Now())

		if ctx.Err() != nil {
			return false, nil
		}
		if built {
			// Drain the backlog at full speed: re-sweep immediately rather than waiting
			// out TickInterval while stale work is known to still exist.
			continue
		}
		select {
		case <-ctx.Done():
			return false, nil
		case <-time.After(l.Cfg.TickInterval):
		}
	}
}

// sweepOnce runs one BuildPlan + (if it found anything) one or more BuildChunk calls, in
// the order BuildPlan returned them (settled before settling, scheduler.go's own loop
// order) — never concurrently, so "one build at a time" holds even when a sweep yields
// two chunks (a site whose stale days split across both physical tiers). On error, stage
// says where it failed (stageSites, stagePlan or stageBuild) for pulse_daystate_failures_total.
//
// It no longer sets the staleness gauges: a plan is one site, so a gauge set from it followed
// whichever site the sweep picked (census.go explains the 14-10 episode this hid). The census sets them.
func (l *Loop) sweepOnce(ctx context.Context) (built bool, stage string, err error) {
	sites, err := LoadSiteSchedulingInputs(ctx, l.pg(), l.now(), l.Cfg.OpenDayEnabled, l.Cfg.OpenDayWindow)
	if err != nil {
		return false, stageSites, err
	}

	plan, err := BuildPlan(ctx, l.deps(sites))
	if err != nil {
		return false, stagePlan, err
	}
	l.writeHeartbeat(ctx)
	if plan == nil {
		return false, "", nil
	}
	for _, reason := range plan.Reasons {
		IneligibleTotal.WithLabelValues(string(reason)).Inc()
	}

	for _, chunk := range plan.Chunks {
		// A chunk ClickHouse refuses for memory is built in halves (fit.go).
		err := buildFitting(ctx, chunk, l.buildChunk, func(part daystate.BuildChunkInput, res daystate.BuildChunkResult, start time.Time, elapsed time.Duration) {
			built = true
			slog.Info("daystate: built chunk", "site_id", plan.SiteID, "tier", part.Tier.String(),
				"days", len(res.Days), "generation", res.Generation, "elapsed", elapsed.String())

			if plan.Tier == TierOpenDay {
				for _, d := range res.Days {
					// The age the open day's state had reached when it was rebuilt: the time since its
					// previous build. A first build of the day has no previous build to measure.
					if prev, ok := plan.LastBuiltAt[d.Day.Format("2006-01-02")]; ok {
						OpenDayAgeSeconds.Observe(start.Sub(prev).Seconds())
					}
				}
			}
		})
		if err != nil {
			return built, stageBuild, fmt.Errorf("daystatebuilder: build chunk for %s: %w", plan.SiteID, err)
		}
	}
	return built, "", nil
}

// deps is BuildPlan's and Census's view of this loop's configuration and readers over sites.
func (l *Loop) deps(sites []SiteSchedulingInput) Deps {
	SortSiteIDsStable(sites)
	return Deps{
		Sites:          sites,
		Now:            l.now,
		OpenDayEnabled: l.Cfg.OpenDayEnabled,
		Params: SchedulingParams{
			RecentClosedDays: l.Cfg.RecentClosedDays,
			BackfillDays:     l.Cfg.BackfillDays,
		},
		RowBudget: l.Cfg.RowBudget,
		StatusFn: func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
			st, err := FetchDayStatuses(ctx, l.CH, siteID, days, loc, now)
			if err != nil {
				return nil, err
			}
			return l.judgeDomains(st), nil
		},
		EstimateFn: func(ctx context.Context, siteID string, dayStart, dayEnd time.Time) (uint64, error) {
			return daystate.EstimateRowCount(ctx, l.CH, siteID, dayStart, dayEnd)
		},
		WatermarkFn: l.watermark,
	}
}

// writeHeartbeat is best-effort: a failure here must never take the builder down (the
// advisory lock already IS the correctness mechanism; this is a convenience surface for
// humans and probes, not a dependency the build loop needs to keep running). It is written
// every sweep (updated_at is the liveness half) with the latest census's numbers: the
// fleet's stale (site, day)s and the longest any of them has stayed stale.
func (l *Loop) writeHeartbeat(ctx context.Context) {
	staleDays, oldest := 0, 0.0
	if c := l.census.Load(); c != nil {
		staleDays, oldest = c.StaleDays, c.OldestAge.Seconds()
	}
	_, err := l.pg().ExecContext(ctx, `
		INSERT INTO daystate_builder_heartbeat (id, updated_at, stale_days, oldest_stale_seconds)
		VALUES (1, now(), $1, $2)
		ON CONFLICT (id) DO UPDATE SET updated_at = EXCLUDED.updated_at,
			stale_days = EXCLUDED.stale_days, oldest_stale_seconds = EXCLUDED.oldest_stale_seconds`,
		staleDays, oldest)
	if err != nil {
		slog.Warn("daystate: heartbeat write failed", "error", err)
	}
}

// staleAge is how long a stale day has gone without a current build. A day built before is
// measured from its previous build (an open day rebuilt every OpenDayDebounce stays near that,
// a settling day near SettlingDebounce). A day never built is measured from when it could
// first have been built in full: its close for a past day, its start for today. Measuring
// from the day's own midnight instead (the previous behaviour) reported the open day as
// stale for the whole time since midnight on every rebuild.
func staleAge(lastBuiltAt time.Time, built bool, day time.Time, loc *time.Location, now time.Time) time.Duration {
	if built {
		if age := now.Sub(lastBuiltAt); age > 0 {
			return age
		}
		return 0
	}
	start, end := localDayBounds(day, loc)
	from := end
	if now.Before(end) {
		from = start
	}
	if age := now.Sub(from); age > 0 {
		return age
	}
	return 0
}
