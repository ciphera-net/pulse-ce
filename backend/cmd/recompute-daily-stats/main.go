// Command recompute-daily-stats reconciles the legacy cycle's per-day aggregate against
// the raw events it is derived from.
//
// 🔑 SINCE D2 (PULSE-236, 06-10-2026) THAT AGGREGATE IS page_daily. daily_stats was retired: no
// product read uses it and the cycle no longer writes it. The comparison is now each day's
// page_daily pageviews against a live count of the same events (aggregator.PreviewRange), and
// -apply rewrites page_daily.
//
// 🔑 page_daily is a ClickHouse table only (pulse.page_daily) since the Postgres table was retired
// (PUL-17 Phase 2). The comparison reads it with the read-only dashboard identity
// (CLICKHOUSE_ADDR, CLICKHOUSE_DATABASE, CLICKHOUSE_USERNAME, CLICKHOUSE_PASSWORD — the scheduled
// check carries them) and fails without it; -apply writes it with the write identity
// (CLICKHOUSE_WRITER_USERNAME/PASSWORD — the pulse-backend pod carries them) and is refused
// without it, because it would otherwise rewrite nothing and report success. -apply reads each
// day's rows where the live writer in cmd/server reads them: from ClickHouse when CH_READS is not
// "off" and CH_READ_PAGE_DAILY=on (the pod carries both), from Postgres otherwise
// (installPageDailyClickHouse). The command keeps its name, flags and exit codes because the
// scheduled drift check (deploy/daily-stats-drift-cronjob.yaml) and the cerberus runbook call it
// by them; the history below describes daily_stats, where it applied.
//
// The scheduled aggregator writes yesterday and today only, so every other row is
// frozen at the moment it was written. Any change to ingestion, exclusion, the
// aggregation query — or, as found on 07-08-2026, to a site's TIMEZONE — fixes the
// future and leaves the past permanently disagreeing with `events`.
//
// It reports by default and only writes when told to, because recomputing rewrites
// historical figures a customer may already have exported.
//
//	# report only — safe, read-only, run this first
//	./recompute-daily-stats -from 2026-05-01 -to 2026-08-06
//
//	# one site
//	./recompute-daily-stats -from 2026-05-01 -to 2026-08-06 -site <uuid>
//
//	# actually rewrite the rows
//	./recompute-daily-stats -from 2026-05-01 -to 2026-08-06 -apply
//
//	# rewrite even when the pageview comparison finds nothing (see -force below)
//	./recompute-daily-stats -from 2026-03-12 -to 2026-08-26 -apply -force
//
// Exit codes: 0 = ran, no discrepancies. 2 = ran, discrepancies reported (dry run).
// 1 = failed. The distinct code for "found differences" makes it usable as a
// scheduled drift check.
//
// ═══ WHY -force EXISTS (26-08-2026) ═══
// The comparison this tool runs is PAGEVIEWS ONLY: PreviewRange counts pageview
// events against daily_stats.pageviews, and DayDiff carries nothing else. But a
// daily_stats row also stores bounce_rate, avg_duration, avg_scroll_depth,
// avg_visible_duration, visitors and visits — and a change to how any of THOSE is
// DEFINED rewrites their meaning while leaving pageviews byte-identical.
//
// That is exactly what the visits split did on 26-08-2026: bounce and duration
// became per-VISIT rather than per-day, and a new `visits` column appeared. Running
// this tool with -apply over the retained window printed "nothing to do" and wrote
// nothing, because its change-detector is structurally incapable of seeing the
// change it was being asked to apply. A tool whose detector is narrower than the
// operation it gates reports success while doing nothing.
//
// -force says "I know the comparison cannot see this; rewrite the range anyway".
// It is deliberately NOT the default and deliberately requires -apply: the whole
// reason this command defaults to read-only is that a recompute rewrites numbers
// customers may already have exported, and -force removes the one guard that would
// otherwise stop a no-op run from becoming a full rewrite by accident.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	_ "github.com/lib/pq"
)

const dateLayout = "2006-01-02"

// previewBlindSpot is printed on the "nothing to do" path, which is precisely where
// a reader is most likely to conclude — wrongly — that there is nothing to repair.
// Naming the limit in the tool's own output is what stops the next definition change
// from costing another round of "the tool says it is clean".
const previewBlindSpot = `NOTE: that comparison is PAGEVIEWS ONLY. A page_daily row also stores the path's
visitors; a change to how visitors are DEFINED leaves pageviews identical and cannot
appear above. If you are repairing history after such a change, re-run with -apply -force.`

// options is the parsed command line. Splitting it out is what makes run() — which
// holds the decision about whether anything gets written — exercisable without a
// process, so the -force behaviour can be pinned by a test.
type options struct {
	from, to     time.Time
	siteID       string
	apply        bool
	force        bool
	saveBaseline string
	baselineFile string

	// rollups (PULSE-182 fix-round decision 4): write every registered rollup kind's tables for the
	// range instead of the ordinary page_daily pageviews-comparison flow. Requires -apply (same
	// contract as -force), and bypasses the diff/preview machinery entirely — rollups have no
	// pageviews-only comparison to run first.
	rollups bool

	// kinds (PULSE-182 lane contract, integration): which registered rollup kind(s) -rollups
	// backfills. Empty means every kind aggregator.RegisteredRollupKinds() returns at the moment
	// this runs — 'funnels' today ('visits' until visit_rollup was retired, 09/10-10-2026, and
	// 'dashboard' until dashboard_daily was, PUL-17 Phase 2), and anything registered after it, with NO list here to fall out of date as
	// kinds come and go. A non-empty list restricts the backfill to exactly those kinds (e.g. a
	// targeted re-backfill of one kind after fixing its writer, without re-running the others).
	kinds []aggregator.RollupKind
}

// recomputer is the slice of *aggregator.Aggregator this command drives. It is an
// interface so a test can observe whether RecomputeRange was reached at all — the
// defect -force fixes was never a wrong number, it was a call that never happened.
//
// WriteRollupRangeForKind (PULSE-182 fix-round decision 4's -rollups flag, made kind-aware at
// integration per the lane contract's "cmd/recompute-daily-stats -rollups must backfill ALL
// registered kinds") is on the same interface for the same reason: a test observes whether it was
// reached, with which kind, independently of the pageviews-only diff/force machinery the rest of
// this command is built around — -rollups deliberately bypasses all of that (see the -rollups
// branch in run()).
type recomputer interface {
	PreviewRange(ctx context.Context, siteID string, from, to time.Time) ([]aggregator.DayDiff, error)
	RecomputeRange(ctx context.Context, siteID string, from, to time.Time) (int, error)
	WriteRollupRangeForKind(ctx context.Context, siteID string, from, to time.Time, kind aggregator.RollupKind) (int, error)

	// MarkRollupsDirtyForRange is A4 (PULSE-182 fix-round w3): the PLAIN -apply path (below, the
	// pageviews-comparison-driven RecomputeRange call — NOT the -rollups backfill path, which
	// already writes each kind's tables directly through
	// WriteKindRollupRange) rewrites page_daily (and daily_stats until D2) but, before this, left every rollup kind's
	// rows for that window untouched — so a drift repair here silently left the dashboard showing
	// the OLD, now-known-wrong numbers until something else (a conviction, a reprocess) happened
	// to mark the same window dirty again. Marking the window dirty for every registered kind is
	// what makes the RollupWriter pick it back up on its own schedule.
	MarkRollupsDirtyForRange(ctx context.Context, siteID string, from, to time.Time) error
}

// main's only job is to turn realMain's exit code into a process exit (round-3 review finding
// (3), 02-10-2026). os.Exit does not run deferred functions, so nothing that must always run —
// releasing the writer lock, closing the database — can live behind an os.Exit anywhere else:
// realMain returns an int on every path, including a panic unwinding through it, which still runs
// every defer it registered before the runtime reports the panic and exits non-zero.
func main() {
	os.Exit(realMain())
}

func realMain() int {
	var (
		fromStr = flag.String("from", "", "first local calendar day to check (YYYY-MM-DD, required)")
		toStr   = flag.String("to", "", "last local calendar day to check, inclusive (YYYY-MM-DD, required)")
		siteID  = flag.String("site", "", "restrict to one site UUID (default: every site)")
		apply   = flag.Bool("apply", false, "rewrite page_daily rows; without this the run is read-only")

		// * The change-detector gate. See the -force block in the package comment: the
		// * comparison is pageviews-only, so a definition change to bounce/duration/visits
		// * is invisible to it and -apply alone silently does nothing.
		force = flag.Bool("force", false, "with -apply, recompute the range even when the pageview comparison finds no difference (required after a DEFINITION change, which is invisible to that comparison)")

		// * The storage-inversion gate. Turning on cerberus.MarkDontDelete puts a conviction
		// * filter on every aggregate read, and a MISSED filter does not fail — it silently
		// * inflates a customer's numbers. The only mechanical way to see that is to capture the
		// * set of disagreeing site-days BEFORE the flip and check that it does not grow.
		// *
		// * It is a saved file rather than a remembered number because the check happens at +1h,
		// * +24h and +48h, by whoever is on, and "the same as it was yesterday" is not something a
		// * person can hold accurately across a day. Exit 2 on a NEW site-day is what makes it
		// * usable from a cron or a deploy gate.
		saveBaseline = flag.String("save-baseline", "", "write the diff set to this file as the pre-flip baseline")
		baselineFile = flag.String("baseline", "", "compare against a saved baseline; a NEW site-day means an aggregate is missing the conviction filter")

		// * PULSE-182 fix-round decision 4: the dashboard-rollups backfill path. Entirely separate
		// * from the page_daily pageviews-comparison flow above — see the -rollups branch in run().
		rollups = flag.Bool("rollups", false, "with -apply, write every registered rollup kind (funnel_daily) for the range through the same locked writer the live RollupWriter uses, instead of the page_daily pageviews comparison")

		// * PULSE-182 lane contract, integration: -rollups backfills every REGISTERED kind by
		// * default (funnels, and anything registered after it — see
		// * aggregator.RegisteredRollupKinds). -kinds narrows that to
		// * a comma-separated subset, e.g. after fixing one kind's writer and wanting to re-backfill
		// * only it.
		kindsStr = flag.String("kinds", "", "with -apply -rollups, comma-separated rollup kinds to backfill (default: every registered kind)")

		// * Round-3 review PS-1 (02-10-2026): -rollups -apply holds the live RollupWriter's own
		// * distributed lock for the whole run, so the writer pauses instead of writing beside the
		// * backfill. Only a database with no live writer (a local fixture with no Redis) may skip it,
		// * and only by saying so.
		noWriterLock = flag.Bool("no-writer-lock", false, "with -apply -rollups, do not take the live rollup writer's lock; only for a database no live writer serves")
	)
	flag.Parse()

	if *fromStr == "" || *toStr == "" {
		fmt.Fprintln(os.Stderr, "both -from and -to are required (YYYY-MM-DD)")
		flag.Usage()
		return 1
	}

	from, err := time.Parse(dateLayout, *fromStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -from: %v\n", err)
		return 1
	}
	to, err := time.Parse(dateLayout, *toStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -to: %v\n", err)
		return 1
	}
	if to.Before(from) {
		fmt.Fprintln(os.Stderr, "-to must not be before -from")
		return 1
	}

	// Rejected rather than quietly ignored. Without -apply the run is read-only, so a
	// -force that "worked" would have forced nothing — and the operator would have no
	// way to tell that from a range that genuinely had nothing to rewrite.
	if *force && !*apply {
		fmt.Fprintln(os.Stderr, "-force has no meaning without -apply: without -apply the run is read-only.")
		fmt.Fprintln(os.Stderr, "Use -apply -force to rewrite the range regardless of the pageview comparison.")
		return 1
	}
	// Same contract as -force: -rollups is a write-only backfill path, so it is refused without
	// -apply rather than silently doing nothing (the same trap -force itself exists to avoid).
	if *rollups && !*apply {
		fmt.Fprintln(os.Stderr, "-rollups has no meaning without -apply: without -apply the run is read-only.")
		fmt.Fprintln(os.Stderr, "Use -apply -rollups to write the rollup kinds' tables for the range.")
		return 1
	}
	// Same contract as -force/-rollups above: -kinds only means something alongside -rollups.
	if *kindsStr != "" && !*rollups {
		fmt.Fprintln(os.Stderr, "-kinds has no meaning without -rollups.")
		return 1
	}

	// PULSE-182 lane contract, integration: validate every named kind against the registry NOW,
	// at startup, rather than discovering a typo mid-run (or worse, silently backfilling zero
	// kinds because every name in the list failed to match and the loop below ranged over an
	// empty slice without complaint).
	var kinds []aggregator.RollupKind
	if *kindsStr != "" {
		registered := aggregator.RegisteredRollupKinds()
		valid := make(map[aggregator.RollupKind]bool, len(registered))
		for _, k := range registered {
			valid[k] = true
		}
		for _, part := range strings.Split(*kindsStr, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k := aggregator.RollupKind(part)
			if !valid[k] {
				fmt.Fprintf(os.Stderr, "-kinds: unknown rollup kind %q (registered: %s)\n", part, joinKinds(registered))
				return 1
			}
			kinds = append(kinds, k)
		}
		if len(kinds) == 0 {
			fmt.Fprintln(os.Stderr, "-kinds was given but named no kind (check for a stray comma or empty value)")
			return 1
		}
	}

	cfg, err := config.LoadDatabase()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return 1
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	db, err := database.NewClient(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		return 1
	}
	// Deferred now that every exit from this function is a plain `return` (round-3 review finding
	// (3)) rather than an os.Exit, which never ran deferred calls — this used to be an explicit
	// call right before the single os.Exit(code) at the bottom.
	defer db.Close()
	ch, err := installPageDailyClickHouse(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "clickhouse: %v\n", err)
		return 1
	}
	defer ch.Close()
	if err := ch.awaitLiveRead(pageDailyLiveReadyTimeout); err != nil {
		fmt.Fprintf(os.Stderr, "clickhouse: %v\n", err)
		return 1
	}
	if *apply && !*rollups && !database.PageDailyCHWriterInstalled() {
		fmt.Fprintln(os.Stderr, "-apply rewrites page_daily, which lives in ClickHouse only: set CLICKHOUSE_WRITER_USERNAME/PASSWORD (run it in the pulse-backend pod).")
		return 1
	}
	agg := aggregator.NewAggregator(db, time.Hour)

	// Round-3 review finding (3), MEDIUM: an operator's `kubectl exec` dying (SIGINT) or the pod
	// being stopped (SIGTERM) used to leave nothing to cancel the run or release the writer lock —
	// the lock then sat held for up to its full 10-minute TTL, freezing the live writer meanwhile.
	// The root context now comes from the signal, not context.Background(), and every path below
	// that acquires the writer lock derives from IT, so a signal reaches the write loop too.
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	runCtx := ctx
	releaseWriterLock := func() {}
	if *rollups && *apply && !*noWriterLock {
		holdCtx, release, err := resolveWriterLock(ctx, cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "could not take the live rollup writer's lock: %v\n", err)
			fmt.Fprintln(os.Stderr, "Not writing: a backfill beside the live writer breaks its memory budget. Use -no-writer-lock only where no live writer runs.")
			return 1
		}
		releaseWriterLock = release
		runCtx = holdCtx
	}
	// Deferred, not called explicitly at the bottom: release must run on EVERY exit path,
	// including a panic unwinding through this function (round-3 review finding (3)) — that is
	// exactly what the realMain()/os.Exit(realMain()) split in main() above exists to allow.
	defer releaseWriterLock()

	return run(runCtx, agg, os.Stdout, os.Stderr, options{
		from:         from,
		to:           to,
		siteID:       *siteID,
		apply:        *apply,
		force:        *force,
		saveBaseline: *saveBaseline,
		baselineFile: *baselineFile,
		rollups:      *rollups,
		kinds:        kinds,
	})
}

// pageDailyStoredTimeout bounds one site-day's read of pulse.page_daily. The pulse_dashboard profile
// refuses a max_execution_time above 60 s, and the driver sends the remaining deadline plus 5 s,
// so it stays well inside that (chdash clamps it as well).
const pageDailyStoredTimeout = 30 * time.Second

// pageDailyLiveReadyTimeout bounds the wait for ClickHouse's first availability probe when the day
// read routes there (awaitLiveRead). The probe itself gives up after
// chdash.DefaultAvailabilityProbeTimeout, so this only has to outlast one probe.
const pageDailyLiveReadyTimeout = 5 * time.Second

// pageDailyClickHouse is what installPageDailyClickHouse wired. Close uninstalls all of it.
type pageDailyClickHouse struct {
	close func()
	// liveRead is the client page_daily's day read (database.ComputePageDailyDay) routes to, when it
	// routes to ClickHouse; nil when it reads Postgres.
	liveRead interface{ Available() bool }
	addr     string
}

// Close closes every client and uninstalls every arm, writer and resolver the install put in place.
func (p *pageDailyClickHouse) Close() { p.close() }

// installPageDailyClickHouse installs page_daily's ClickHouse wiring from the environment:
//
//   - the stored read (the drift comparison), with the read-only dashboard identity
//     (CLICKHOUSE_ADDR, CLICKHOUSE_USERNAME);
//   - the writer (-apply), with the write identity (CLICKHOUSE_WRITER_USERNAME);
//   - the LIVE day read, exactly as cmd/server wires it for the live writer, when the router would
//     send it to ClickHouse there: CH_READS not "off" and CH_READ_PAGE_DAILY=on, parsed by the same
//     functions the server's boot uses (config.ParseCHReads, config.ParseCHReadMode). The arm gets
//     the server's budgets (chdash.PageDailyDayTimeout, PageDailyDayWatermarkBudget) and a router
//     with the page_daily surface on, so -apply's per-day rows come from ClickHouse, not from a
//     Postgres aggregate of the whole day.
//
// 🔴 WHY THE LIVE READ (11-10-2026): only the stored arm and the writer were installed here, so with
// no router the day read always took the Postgres leaf: a whole-day aggregate over `events` with
// the held-session anti-join. On production it ran into the pool connection's 15 s statement_timeout
// on the largest site's days ("page_daily rows: pq: canceling statement due to statement timeout",
// 5 of 6 site-days), while the live writer in the server read the same days from ClickHouse in
// well under a second. With CH_READ_PAGE_DAILY off or shadow the live writer serves Postgres, and so
// does this tool: Postgres stays the path wherever the server's is.
//
// With no CLICKHOUSE_ADDR it installs nothing: the comparison then fails with
// database.ErrPageDailyStoredUnconfigured, and -apply is refused. A CH_READS or CH_READ_PAGE_DAILY
// value the server would refuse at boot is refused here too.
func installPageDailyClickHouse(getenv func(string) string) (*pageDailyClickHouse, error) {
	chReadsEnabled, err := config.ParseCHReads(getenv("CH_READS"))
	if err != nil {
		return nil, err
	}
	liveEnvVar := chread.SurfaceEnvVar(database.CHPageDailySurface)
	liveMode, err := config.ParseCHReadMode(getenv(liveEnvVar))
	if err != nil {
		return nil, fmt.Errorf("%s %w", liveEnvVar, err)
	}
	// * Cut gate 9c (Phase 4 design §4A.14): under INGEST_TARGET=clickhouse Postgres `events` holds
	// * nothing written since the cut, so the drift check's live side counts ClickHouse pulse.events
	// * (database.CountVisiblePageviews), the readers wait on the ingest watermark, and no read of this
	// * run may answer from Postgres `events` (database.PostgresEventsRetired).
	ingestTarget, err := config.ParseIngestTarget(getenv("INGEST_TARGET"))
	if err != nil {
		return nil, err
	}
	ingestCut := ingestTarget == config.IngestTargetClickHouse
	addr := getenv("CLICKHOUSE_ADDR")
	if ingestCut && (addr == "" || getenv("CLICKHOUSE_USERNAME") == "") {
		return nil, fmt.Errorf("INGEST_TARGET=clickhouse: the drift check counts ClickHouse pulse.events after the cut; " +
			"CLICKHOUSE_ADDR and the read-only CLICKHOUSE_USERNAME/PASSWORD are required")
	}
	wired := &pageDailyClickHouse{close: func() {}, addr: addr}
	if addr == "" {
		return wired, nil
	}
	chDatabase := getenv("CLICKHOUSE_DATABASE")
	if chDatabase == "" {
		chDatabase = "pulse"
	}
	var closers []func()
	wired.close = func() {
		database.SetCHReadModeResolver(nil)
		database.SetPageDailyCHArm(nil)
		database.SetVisiblePageviewsCHArm(nil)
		if ingestCut {
			database.SetPostgresEventsRetired(false)
		}
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
		database.SetPageDailyStoredCHArm(nil)
		database.SetPageDailyCHWriter(nil)
	}
	if user := getenv("CLICKHOUSE_USERNAME"); user != "" {
		reader := chdash.Open(chdash.Config{
			Addr:            strings.Split(addr, ","),
			Database:        chDatabase,
			Username:        user,
			Password:        getenv("CLICKHOUSE_PASSWORD"),
			MaxOpenConns:    2,
			MaxIdleConns:    2,
			ConnMaxLifetime: 5 * time.Minute,
			DialTimeout:     10 * time.Second,
			MaxQueryThreads: 2,
			// No PreCutWatermark: like the server, every wait reads the ingest writer's watermark,
			// chdash's only production freshness signal since pulse-cdc's retirement (§4A.15).
		})
		closers = append(closers, func() { _ = reader.Close() })
		database.SetPageDailyStoredCHArm(reader.PageDailyStoredCHArm(pageDailyStoredTimeout))
		if ingestCut {
			database.SetPostgresEventsRetired(true)
			database.SetVisiblePageviewsCHArm(reader.VisiblePageviewsCHArm(pageDailyStoredTimeout, chdash.PageDailyDayWatermarkBudget))
		}
		if chReadsEnabled && liveMode == config.CHReadOn {
			// * The router refuses an "on" read while the client is not known reachable
			// * (database.ErrClickHouseUnavailable), and a client is not known reachable until a probe
			// * or a query succeeds: the server keeps that signal current with the same probe.
			reader.StartAvailabilityProbe(chdash.DefaultAvailabilityProbeInterval, chdash.DefaultAvailabilityProbeTimeout)
			database.SetPageDailyCHArm(reader.PageDailyCHArm(chdash.PageDailyDayTimeout, chdash.PageDailyDayWatermarkBudget))
			database.SetCHReadModeResolver(chread.NewClient(chread.Config{
				Client:   reader,
				Surfaces: map[string]config.CHReadMode{database.CHPageDailySurface: config.CHReadOn},
			}))
			wired.liveRead = reader
		}
	}
	if user := getenv("CLICKHOUSE_WRITER_USERNAME"); user != "" {
		w, err := chwriter.Open(chwriter.Config{
			Addr:        strings.Split(addr, ","),
			Database:    chDatabase,
			Username:    user,
			Password:    getenv("CLICKHOUSE_WRITER_PASSWORD"),
			DialTimeout: 10 * time.Second,
		})
		if err != nil {
			wired.close()
			return nil, fmt.Errorf("open the page_daily writer: %w", err)
		}
		closers = append(closers, func() { _ = w.Close() })
		database.SetPageDailyCHWriter(w)
	}
	return wired, nil
}

// awaitLiveRead waits, up to timeout, until the live day read's ClickHouse client is known
// reachable, and fails when it is not: an "on" surface has no Postgres fallback, so every day of
// the run would fail one by one. Nothing to wait for when the day read is on Postgres.
func (p *pageDailyClickHouse) awaitLiveRead(timeout time.Duration) error {
	if p.liveRead == nil {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for !p.liveRead.Available() {
		if time.Now().After(deadline) {
			return fmt.Errorf("%s=on routes every page_daily day read to ClickHouse at %s, which did not answer within %v",
				chread.SurfaceEnvVar(database.CHPageDailySurface), p.addr, timeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// resolveWriterLock is the "config -> holdWriterLock" handoff, split into its own function so a
// test can pin it directly against a REAL config.LoadDatabase() call (see writer_lock_test.go).
//
// 🔴 Round-3 review finding (1), CRITICAL: this exact handoff is where the production defect
// lived. config.LoadDatabase() never read REDIS_URL at all, so cfg.RedisURL was always "" —
// holdWriterLock(cfg.RedisURL) therefore always received "", and every production run of
// "-rollups -apply" exited 1 with "parse REDIS_URL: redis: invalid URL scheme", which reads like
// a malformed URL rather than "nothing was ever read from the environment". Neither
// LoadDatabase tested alone (it has no opinion on what holdWriterLock does with its result) nor
// holdWriterLock tested alone (it has no opinion on where its argument came from) could have
// caught this — only a test of the wiring between them can.
func resolveWriterLock(ctx context.Context, cfg *config.Config) (context.Context, func(), error) {
	return holdWriterLock(ctx, cfg.RedisURL)
}

// joinKinds formats the registry for an error message — a small helper rather than inlining a
// loop at the one call site above, so the -kinds validation block above reads as "validate, then
// report" without a nested conversion loop in the middle of it.
func joinKinds(kinds []aggregator.RollupKind) string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = string(k)
	}
	return strings.Join(names, ", ")
}

// run performs one reconciliation and returns the process exit code.
// previewSnapshot gives one comparison pass (PreviewRange) ONE read snapshot: the instant the pass
// starts. The live side's ClickHouse arm (VisiblePageviewsCH) waits until the freshness watermark
// reaches its read's snapshot, and this command's client has no tolerance, so with a snapshot per
// read every one of the pass's site-days waited for the watermark to pass its own time.Now(). The
// ingest watermark trails by 0.2-1.2 s (measured 12-10-2026), so the nightly 90-day check spent
// ~1 s polling per site-day: 18,643 of its 20,713 ClickHouse statements were watermark reads, and
// it outran the CronJob's 15-minute deadline. With one instant the first read waits once and the
// client's watermark memo covers every later one. The guarantee is unchanged in kind ("every row
// accepted before the pass began"), and every day the check compares closed at least two days
// earlier. Each pass takes its own instant, so the post-recompute check reads after the rewrite.
func previewSnapshot(ctx context.Context) context.Context {
	return database.WithReadSnapshot(ctx, time.Now())
}

func run(ctx context.Context, agg recomputer, out, errOut io.Writer, opts options) int {
	fromStr := opts.from.Format(dateLayout)
	toStr := opts.to.Format(dateLayout)

	// * PULSE-182 fix-round decision 4: -rollups is a completely separate path from everything
	// * below — rollups have no pageviews-only comparison to preview first, so there is nothing
	// * for the diff/force machinery to do for them. opts.apply is already asserted above (main),
	// * but checked again here so a direct call to run() (as the tests make) cannot skip it.
	if opts.rollups {
		if !opts.apply {
			fmt.Fprintln(errOut, "-rollups has no meaning without -apply: without -apply the run is read-only.")
			return 1
		}
		// PULSE-182 lane contract, integration: backfill ALL registered kinds by default — opts.kinds
		// is resolved (and validated) once in main() from -kinds, but a direct call to run() (as the
		// tests make) can leave it nil, so it is re-resolved here too, from the SAME
		// aggregator.RegisteredRollupKinds() the writer loop and MarkRollupsDirtyForRange both range
		// over — one source of truth for "every kind", never a list that could go stale here.
		kinds := opts.kinds
		if len(kinds) == 0 {
			kinds = aggregator.RegisteredRollupKinds()
		}
		total := 0
		for _, kind := range kinds {
			written, err := agg.WriteRollupRangeForKind(ctx, opts.siteID, opts.from, opts.to, kind)
			total += written
			if err != nil {
				// Round-3 review finding (2): ctx here is the writer lock's holdCtx (main wires it
				// through, not the plain root ctx — see resolveWriterLock/holdWriterLock), so its
				// Cause is populated the moment the hold is confirmed lost. That is a materially
				// different situation from an ordinary write failure — the in-flight site-day's
				// transaction already rolled back on its own (WriteKindRollupForDay's ctx-scoped
				// queries fail and its deferred Rollback runs), but the operator needs to know the
				// run stopped because the lock is gone, and exactly how far it got before that.
				if cause := context.Cause(ctx); cause != nil && errors.Is(cause, aggregator.ErrRollupWriterLockLost) {
					fmt.Fprintf(errOut, "rollups[%s]: %v — stopped after %d site-day write(s) this kind (%d total across completed kinds)\n",
						kind, cause, written, total)
					fmt.Fprintln(errOut, "The in-flight site-day's write rolled back; everything already committed for earlier kinds/days stands. Re-run once the lock is clear.")
					return 1
				}
				fmt.Fprintf(errOut, "rollups[%s]: failed after %d site-days: %v\n", kind, written, err)
				return 1
			}
			fmt.Fprintf(out, "rollups[%s]: wrote %d site-days (%s..%s)\n", kind, written, fromStr, toStr)
		}
		fmt.Fprintf(out, "rollups: wrote %d total site-day write(s) across %d kind(s) (%s..%s)\n", total, len(kinds), fromStr, toStr)
		return 0
	}

	diffs, err := agg.PreviewRange(previewSnapshot(ctx), opts.siteID, opts.from, opts.to)
	if err != nil {
		fmt.Fprintf(errOut, "preview: %v\n", err)
		return 1
	}

	sort.Slice(diffs, func(i, j int) bool {
		if diffs[i].SiteID != diffs[j].SiteID {
			return diffs[i].SiteID < diffs[j].SiteID
		}
		return diffs[i].Date < diffs[j].Date
	})

	if opts.saveBaseline != "" {
		if err := writeBaseline(opts.saveBaseline, diffs); err != nil {
			fmt.Fprintf(errOut, "write baseline: %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "baseline written to %s: %d site-days\n", opts.saveBaseline, len(diffs))
	}

	if opts.baselineFile != "" {
		base, err := readBaseline(opts.baselineFile)
		if err != nil {
			fmt.Fprintf(errOut, "read baseline: %v\n", err)
			return 1
		}
		added, removed := compareToBaseline(base, diffs)
		fmt.Fprintf(out, "baseline %s: %d site-days\n", opts.baselineFile, len(base))
		fmt.Fprintf(out, "now:      %d site-days (%d new, %d resolved)\n", len(diffs), len(added), len(removed))
		for _, k := range removed {
			fmt.Fprintf(out, "  resolved  %s\n", k)
		}
		if len(added) > 0 {
			fmt.Fprintf(errOut, "\n🔴 %d site-day(s) newly disagree with events:\n", len(added))
			for _, k := range added {
				fmt.Fprintf(errOut, "  NEW  %s\n", k)
			}
			fmt.Fprintln(errOut, "\nEach one is an aggregate that is NOT filtering on cerberus_verdict_id.")
			fmt.Fprintln(errOut, "Set CERBERUS_MARK_DONT_DELETE back to false before anything else: that stops")
			fmt.Fprintln(errOut, "further mis-aggregation, but it does NOT un-freeze page_daily rows already")
			fmt.Fprintln(errOut, "written. -apply is the only reversal and it rewrites history customers may")
			fmt.Fprintln(errOut, "already have exported.")
			return 2
		}
		fmt.Fprintln(out, "\nno new disagreement: every aggregate that counts events is honouring the conviction filter")
		if !opts.apply {
			return 0
		}
	}

	if len(diffs) == 0 {
		// The defect -force fixes lived here: this returned before RecomputeRange even
		// under -apply, so a definition change — invisible to a pageviews-only
		// comparison — could never be applied to history at all.
		if !(opts.apply && opts.force) {
			fmt.Fprintf(out, "page_daily agrees with events for %s..%s — nothing to do\n", fromStr, toStr)
			fmt.Fprintln(out, previewBlindSpot)
			return 0
		}
		fmt.Fprintf(out, "page_daily agrees with events for %s..%s on pageviews.\n", fromStr, toStr)
		fmt.Fprintf(out, "-force: recomputing %s..%s anyway.\n", fromStr, toStr)
		fmt.Fprintln(out, "NOTE: recomputing rewrites historical figures customers may already have exported.")
	} else {
		fmt.Fprintf(out, "%-38s %-16s %-12s %8s %8s %8s\n", "SITE", "TIMEZONE", "DATE", "STORED", "LIVE", "DELTA")
		net := 0
		for _, d := range diffs {
			stored := fmt.Sprint(d.Stored)
			if d.Stored < 0 {
				stored = "(none)"
			}
			tz := d.Timezone
			if tz == "" {
				tz = "(empty->UTC)"
			}
			fmt.Fprintf(out, "%-38s %-16s %-12s %8s %8d %+8d\n", d.SiteID, tz, d.Date, stored, d.Live, d.Delta())
			net += d.Delta()
		}
		fmt.Fprintf(out, "\n%d site-days disagree; net %+d pageviews\n", len(diffs), net)

		if !opts.apply {
			fmt.Fprintln(out, "\nread-only run. Re-run with -apply to rewrite these rows.")
			fmt.Fprintln(out, "NOTE: recomputing rewrites historical figures customers may already have exported.")
			return 2
		}
	}

	written, err := agg.RecomputeRange(ctx, opts.siteID, opts.from, opts.to)
	if err != nil {
		fmt.Fprintf(errOut, "recompute failed after %d rows: %v\n", written, err)
		return 1
	}
	fmt.Fprintf(out, "\nrecomputed %d site-days\n", written)

	// * A4 (PULSE-182 fix-round w3): page_daily now reflects the repaired numbers, but
	// * the rollup kinds' tables (funnel_daily) for this exact
	// * window do not yet — nothing here rewrites them directly (that is the SEPARATE -rollups
	// * path above). Mark the window dirty for every registered kind so the RollupWriter picks it
	// * back up on its own schedule, the same reprocess.Trigger already does for a page-rule edit.
	// * Best-effort: a failure here does not fail this command's primary page_daily
	// * repair, which already succeeded — it costs staleness until the next conviction-driven pass
	// * or a manual -rollups backfill, not incorrect data.
	if err := agg.MarkRollupsDirtyForRange(ctx, opts.siteID, opts.from, opts.to); err != nil {
		fmt.Fprintf(errOut, "warning: failed to mark the rollups dirty for %s..%s: %v\n", fromStr, toStr, err)
	}

	remaining, err := agg.PreviewRange(previewSnapshot(ctx), opts.siteID, opts.from, opts.to)
	if err != nil {
		fmt.Fprintf(errOut, "post-check: %v\n", err)
		return 1
	}
	if len(remaining) > 0 {
		fmt.Fprintf(errOut, "\n%d site-days STILL disagree after recompute — investigate before trusting this data\n", len(remaining))
		return 2
	}
	// Scoped honestly: this post-check runs the same pageviews-only comparison, so it
	// says the recompute did not break the count. It cannot attest to the columns
	// -force exists to repair — verify those in the database.
	fmt.Fprintln(out, "post-check clean: page_daily now agrees with events on pageviews across the range")
	return 0
}

// baselineKey identifies one site-day. Deliberately NOT including the counts: the gate asks
// "did a NEW site-day start disagreeing", not "did an existing disagreement change size". The
// known daily_stats drift on dates <= 2026-07-10 moves as retention drops partitions, and a gate
// that fired on that would be ignored within a week.
func baselineKey(d aggregator.DayDiff) string { return d.SiteID + " " + d.Date }

func writeBaseline(path string, diffs []aggregator.DayDiff) error {
	keys := make([]string, 0, len(diffs))
	for _, d := range diffs {
		keys = append(keys, baselineKey(d))
	}
	sort.Strings(keys)
	return os.WriteFile(path, []byte(strings.Join(keys, "\n")+"\n"), 0o644)
}

func readBaseline(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// compareToBaseline returns the site-days that are newly disagreeing, and those that stopped.
func compareToBaseline(base []string, diffs []aggregator.DayDiff) (added, removed []string) {
	inBase := map[string]bool{}
	for _, k := range base {
		inBase[k] = true
	}
	now := map[string]bool{}
	for _, d := range diffs {
		k := baselineKey(d)
		now[k] = true
		if !inBase[k] {
			added = append(added, k)
		}
	}
	for _, k := range base {
		if !now[k] {
			removed = append(removed, k)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}
