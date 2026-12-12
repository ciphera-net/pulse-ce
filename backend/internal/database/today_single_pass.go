package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── The Today single-pass build (PULSE-224) ─────────────────────────────────────────────────
//
// Spec: an internal note GetTodayDashboard is the
// ONE call internal/api.buildDashboard makes in place of the 20 per-card goroutines, for an
// eligible build (§1.1): unfiltered, period=today, interval hour/day, no imported day in range.
// Eligibility condition 6 — "the request is exactly the site's own today, no closed day in it"
// (todayOnlyRange) — is checked HERE, inside the database method: the caller decides the request
// SHAPE is eligible, this method decides the RANGE is.

// ErrTodaySinglePassIneligible is returned when the request shape is eligible (internal/api's
// own checks already passed) but the range is not exactly the site's own today
// (todayOnlyRange): a start that is not today's site-local midnight, or an end before it. The
// caller falls back to the per-card path silently (spec §1.2); this is not logged as an error.
var ErrTodaySinglePassIneligible = errors.New("today single pass: request is not eligible for the single-statement build")

// timeNow is the ONLY clock todayOnlyRange reads for deciding where site-local "today" is. It
// defaults to time.Now; export_test.go's SetClockForTest is the ONLY thing that ever assigns it
// something else, and only for the life of one test (PULSE-340: a test straddling a real
// site-local midnight must not see this package decide "today" is the next day partway through).
var timeNow = time.Now

// todayOnlyRange reports whether [start, end] is exactly the site's own today: start is today's
// midnight in start's own location (the site's — every caller builds its instants there) and end
// reaches into today. That is the range the single statement answers in full from raw events.
func todayOnlyRange(start, end time.Time) bool {
	loc := start.Location()
	if loc == nil {
		loc = time.UTC
	}
	now := timeNow().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	// End-of-day bounds are built as day + 24h - 1µs (internal/api/period.go): adding the
	// microsecond back makes end the EXCLUSIVE upper bound of the days asked for.
	return start.In(loc).Equal(today) && end.In(loc).Add(time.Microsecond).After(today)
}

// TodaySinglePassConfig is the runtime tuning the single statement executes with — installed
// once at boot (SetTodaySinglePassConfig, called from NewClient with the TODAY_SINGLE_PASS_*
// config fields) so every DB-backed test that constructs a *Client without going through
// config.Load (dbtesting.OpenDB, NewClientFromDB) still runs the statement with sane defaults
// rather than a zero-valued, degenerate one (WorkMem "", Concurrency 0 → a semaphore of size
// zero that deadlocks every caller forever).
type TodaySinglePassConfig struct {
	// Mode is "on", "off" or "shadow" — internal/api's buildDashboard reads this (TodaySinglePassMode)
	// to decide whether to call GetTodayDashboard at all; GetTodayDashboard itself does not
	// consult it, so a direct test call always attempts the statement regardless of Mode.
	Mode string
	// WorkMem is the literal passed to `SET LOCAL work_mem` inside the read-only transaction —
	// validated against ^[0-9]+(kB|MB)$ by config.Load, never request input.
	WorkMem string
	// Timeout bounds the statement with context.WithTimeout (never withTimeout's relaxed floor —
	// spec §1.3: it must stay under max_standby_streaming_delay regardless of any relaxed
	// deadline a caller's context carries). 25s by default — config.Load FATALs on anything <= 0
	// or >= 30s (max_standby_streaming_delay).
	Timeout time.Duration
	// Concurrency sizes the pod-wide semaphore every call acquires before doing anything else
	// (spec §6.3) — never zero; see SetTodaySinglePassConfig.
	Concurrency int
	// Statements selects Plan B (spec §6.5) when 2; only 1 is implemented today — see
	// SetTodaySinglePassConfig's doc comment on why 2 is refused rather than silently ignored.
	Statements int
	// ShadowSample is the fraction of eligible builds that, in shadow mode, additionally run the
	// single pass off the response path for comparison (spec §1.2).
	ShadowSample float64
}

// defaultTodaySinglePassConfig matches the spec's own stated defaults (§1.3's table) except
// Mode, which PULSE-236 (03-10-2026) flipped to "off" — see config.TodaySinglePass's doc
// comment. A package that never calls SetTodaySinglePassConfig still gets every OTHER default
// production ships with; only the kill switch itself defaults closed now.
var defaultTodaySinglePassConfig = TodaySinglePassConfig{
	Mode: "off", WorkMem: "16MB", Timeout: 25 * time.Second, Concurrency: 2, Statements: 1, ShadowSample: 0.1,
}

var (
	todaySinglePassCfgMu sync.Mutex
	todaySinglePassCfg   = defaultTodaySinglePassConfig
	// todaySinglePassSem is the pod-wide pool a USER (foreground) single-pass build takes —
	// sized by TodaySinglePassConfig.Concurrency (default 2). See todaySinglePassBackgroundSem.
	todaySinglePassSem = make(chan struct{}, defaultTodaySinglePassConfig.Concurrency)
	// todaySinglePassBackgroundSem is the SEPARATE, size-1 pod-wide pool a BACKGROUND
	// (warmer) single-pass build takes instead of todaySinglePassSem (spec §6.3; PULSE-224
	// review major 1). Before this, the warmer's background builds and a person's own request
	// shared one pool sized 2 — with warmer concurrency also 2, two warmer builds could fill it
	// entirely and make a person's request queue behind background work nobody was waiting on.
	// The two pools are DISJOINT by construction (two different channels, never the same one
	// under two names), and fixed at 1 rather than tied to TodaySinglePassConfig.Concurrency:
	// the warmer already caps itself at dashboardWarmerConcurrency (2) full builds and
	// dashboardWarmerQuerySlots (4) queries pod-wide, so its single-pass slice of that budget
	// does not need to scale with the foreground pool.
	todaySinglePassBackgroundSem = make(chan struct{}, 1)
)

// SetTodaySinglePassConfig installs the runtime config, called once at boot (NewClient) with
// the TODAY_SINGLE_PASS_* fields config.Load already validated. Concurrency <= 0 is floored to
// 1 — never unbounded, which is the whole point of the setting. Statements other than 1 is
// refused (falls back to 1) and logged: Plan B (spec §6.5, two statements run concurrently) is
// NOT implemented in this change — see the spec's §9 artefact list and this PR's own commit
// message for the stated deviation. A FATAL here would stop the process over a setting whose
// only effect, unimplemented, is "use the one statement anyway."
func SetTodaySinglePassConfig(cfg TodaySinglePassConfig) {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	if cfg.Statements != 1 {
		slog.Warn("today single pass: TODAY_SINGLE_PASS_STATEMENTS=2 (Plan B) is not implemented; running one statement",
			"requested", cfg.Statements)
		cfg.Statements = 1
	}
	todaySinglePassCfgMu.Lock()
	todaySinglePassCfg = cfg
	todaySinglePassSem = make(chan struct{}, cfg.Concurrency)
	todaySinglePassCfgMu.Unlock()
}

// todaySinglePassConfig returns the installed config (defaultTodaySinglePassConfig until
// SetTodaySinglePassConfig runs).
func todaySinglePassConfig() TodaySinglePassConfig {
	todaySinglePassCfgMu.Lock()
	defer todaySinglePassCfgMu.Unlock()
	return todaySinglePassCfg
}

// TodaySinglePassMode is the mode internal/api's buildDashboard gates eligibility condition 1
// on, and that its shadow-mode sampling reads.
func TodaySinglePassMode() string {
	return todaySinglePassConfig().Mode
}

// TodaySinglePassShadowSample is the sampled share of eligible builds shadow mode additionally
// runs the single pass for (spec §1.2).
func TodaySinglePassShadowSample() float64 {
	return todaySinglePassConfig().ShadowSample
}

// TodaySinglePassInput is the resolved request state GetTodayDashboard needs — every value the
// per-card fan-out it replaces would otherwise resolve once per card.
type TodaySinglePassInput struct {
	SiteID    string
	StartDate time.Time // today's site-local midnight; == d.todayStart once eligible
	EndDate   time.Time // today's end-of-day-minus-1µs; == d.todayEnd once eligible
	// Timezone is resolved EXACTLY as GetTimeSeriesStats resolves it (stats.go): SafeTimezoneLiteral
	// and time.LoadLocation must both pass, else "UTC" — the caller does this resolution (it
	// already needs the *time.Location for DailyStat.Date's rebindWallClock), and hands both
	// the string and the location here.
	Timezone string
	Loc      *time.Location
	// DataFloor is the site-local midnight of the first day the site's retention keeps, or zero when it keeps
	// everything. The ClickHouse day-state read serves a day before it that has no state as empty instead of refusing
	// the range (chdash beforeDataFloor); days before the site's first event are its own check. Set by internal/api
	// siteDataFloor.
	DataFloor time.Time
	// SiteTimezone and RetentionMonths are the site's stored timezone and data_retention_months: what the day-state
	// builder schedules the site's days by (daystatebuilder.LoadSiteSchedulingInputs). Timezone and DataFloor above are
	// what the read uses; these two are read only when per-day state could not answer, to tell days the builder has
	// still to build from days it never will (internal/api daystateRangePreparing). Set by internal/api
	// buildTodaySinglePassInputForCH.
	SiteTimezone    string
	RetentionMonths int
	// SeriesEnd is min(EndDate, time.Now()) — the hourly series' own upper bound (stats.go).
	SeriesEnd time.Time
	// Interval is "hour" or "day" — which of the statement's two series arms (spec §3.4 rows
	// 3a/3b) becomes the response's DailyStats — or, on the ClickHouse statement only, "minute"
	// (its minute arm, which the Postgres single pass does not have).
	Interval string
	// MinuteSeries asks the ClickHouse statement to also compute the minute series
	// (TodayDashboard.SeriesMinute) — set for every live (?minutes=N) build, whichever reader
	// triggers it, so the live view's dashboard and its cards share one build. Interval "minute"
	// implies it (WantsMinuteSeries). Every other build leaves it false and pays nothing for it.
	MinuteSeries bool
	Limit        int
	// CountryLimit is ALWAYS 250 in production (the dashboard fan-out's own hardcoded value,
	// api/stats.go) — never the dashboard's own Limit.
	CountryLimit int
	// GoalsLimit is ALWAYS 100 in production (api/stats.go), independent of Limit.
	GoalsLimit           int
	HideUnknownLocations bool

	// Background marks a single-pass build nobody is waiting for — the dashboard warmer's own
	// build (dashboardBuildInput.background, mirrored here by the caller). It selects the
	// SEPARATE, size-1 todaySinglePassBackgroundSem pool instead of the user pool
	// todaySinglePassSem (spec §6.3; PULSE-224 review major 1), so background warming can never
	// hold a slot a person's request is waiting on, and the reverse.
	Background bool
	// SiteSem and PoolSem are the SAME per-site/global (or warmerQuerySem) semaphores
	// internal/api's runQuery uses for the per-card fan-out — "then one per-site and one global
	// query slot" for a user build (spec §6.3), or warmerQuerySem alone for a background build.
	// This package does not own or know about internal/api's semaphores, so the caller plumbs
	// them in; either may be nil, in which case that layer is simply not acquired (every
	// existing direct test of GetTodayDashboard leaves both nil and gets no second-layer
	// gating, which is correct for a test that is not exercising buildDashboardOnce's own
	// concurrency control). SiteSem is nil for a background build — the warmer's build takes no
	// per-site slot, exactly like runQuery's own `case in.background: siteSem, globalSem = nil,
	// warmerQuerySem`.
	SiteSem chan struct{}
	PoolSem chan struct{}

	// Imported (PUL-17, imported_ch.go) asks a ClickHouse build to merge imported history from a
	// ready copy: nil — every Postgres build, and every ClickHouse build of a request whose range
	// merges nothing — runs exactly the statements it ran before imported history reached
	// ClickHouse. Only an unfiltered build without the minute series ever carries one.
	Imported *ImportedMerge

	// Events are the request's event conditions (PageFilters.Events): only a FILTERED ClickHouse build
	// (chdash.Client.GetDashboardCHFiltered) honours them, by keeping or dropping whole visitor-days in
	// its row source (EventConditionsCH). Every other build refuses an input that carries one
	// (ErrEventConditionsNeedFilteredBuild), so no build answers with a condition left out. nil for
	// every request without one, which renders every statement byte for byte as before.
	Events []EventCondition
}

// ErrEventConditionsNeedFilteredBuild is returned by a build that cannot honour event conditions (the
// unfiltered ClickHouse build, per-day state, any Postgres build) when its input carries one. It is a
// wiring fault, never a user's: a request with an event condition is routed to the filtered build.
var ErrEventConditionsNeedFilteredBuild = errors.New("event conditions need the filtered ClickHouse build")

// TodayDashboard is every card GetTodayDashboard answers — internal/api's fillFromTodayDashboard
// copies these straight onto DashboardResponse's matching fields. Realtime is NOT here: it keeps
// running as its own concurrent query (spec §1.2, §3.4 row 2) and is filled in separately.
type TodayDashboard struct {
	Stats             *Stats
	DailyStats        []*DailyStat
	TopPages          []*TopPage
	EntryPages        []*TopPage
	ExitPages         []*TopPage
	TopReferrers      []*TopReferrer
	Channels          []*ChannelStat
	Languages         []*LanguageStat
	LanguageGroups    []*LanguageGroupStat
	Timezones         []*TimezoneStat
	Countries         []*CountryStat
	Cities            []*CityStat
	Regions           []*RegionStat
	Browsers          []*BrowserStat
	OS                []*OSStat
	Devices           []*DeviceStat
	ScreenResolutions []*ScreenResolutionStat
	Campaigns         []*CampaignStat
	GoalCounts        []*GoalCountStat
	ScrollDepth       *ScrollDepthDistribution
	// SeriesHour/SeriesDay (PULSE-282 Track A F4) are BOTH series grains the statement always
	// computes internally (today_single_pass_ch_sql.go's own doc comment: "one statement covers
	// both series granularities"), populated unconditionally alongside DailyStats above — which
	// stays exactly what it always was, the ONE grain matching TodaySinglePassInput.Interval, so
	// every existing caller of GetTodayDashboard/GetDashboardCH/GetDashboardCHFiltered sees zero
	// behaviour change. These two exist purely so a caller that needs BOTH grains from a single
	// statement execution (F4's shared dashboard build: the Peak Hours hour series alongside the
	// day-interval dashboard response) does not have to run the statement twice. SeriesHour is
	// the "series" card ("hour" grain); SeriesDay is "series_day" (site-local day grain) — same
	// rows DailyStats would hold had Interval been "hour"/"day" respectively.
	SeriesHour []*DailyStat
	SeriesDay  []*DailyStat
	// SeriesMinute is the ClickHouse statement's minute card ("series_minute"), present only when
	// the build was asked for it (TodaySinglePassInput.WantsMinuteSeries); nil otherwise, which a
	// reader must treat as "not built", never as an empty chart.
	SeriesMinute []*DailyStat
	// SeriesWeek/SeriesMonth are the long-range grains (LongRangeInterval) of a per-day-state
	// shared build whose range is past the day grain's cap — "All time" on a site holding more
	// than a year (chdash.Client.GetSharedBuildDaystateResult merges whichever one the range
	// resolves to, under the same pinned days as every card). The raw statement has no week or
	// month card, so neither is ever set by it. nil means "not built", never an empty chart.
	SeriesWeek  []*DailyStat
	SeriesMonth []*DailyStat
}

// WantsMinuteSeries reports whether a build for in must carry the minute series: asked for
// explicitly (MinuteSeries) or implied by a minute-interval request.
func (in TodaySinglePassInput) WantsMinuteSeries() bool {
	return in.MinuteSeries || in.Interval == "minute"
}

// isStandbyRecoveryConflict reports whether err is Postgres SQLSTATE 40001 (serialization
// failure) — the shape a hot standby's "canceling statement due to conflict with recovery"
// surfaces as (spec §1.2, §8). GetTodayDashboard retries exactly once on this, never on any
// other error.
func isStandbyRecoveryConflict(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "40001"
	}
	return false
}

// acquireSem takes one slot of sem, or returns ctx.Err() if ctx is done first. A nil sem is
// never passed here — callers check for nil before calling (acquireTodaySinglePassSlots' own
// SiteSem/PoolSem handling).
func acquireSem(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// acquireTodaySinglePassSlots takes the two-layer pod-wide budget a single-pass build needs
// (spec §6.3), in order, and returns a release func that undoes exactly what was actually
// acquired (so a failure partway through never leaks an earlier slot):
//
//  1. This package's OWN pool: todaySinglePassSem for a user (foreground) build,
//     todaySinglePassBackgroundSem for a background (warmer) build (in.Background) — two
//     disjoint channels, never the same one under two names, so background warming can never
//     hold a slot a person's request is waiting on, and the reverse (PULSE-224 review major 1).
//  2. internal/api's OWN per-site+global (or warmerQuerySem) slots — "the same semaphores
//     runQuery uses" — plumbed in via in.SiteSem/in.PoolSem, since this package does not import
//     internal/api and cannot reference those channels directly. Either may be nil (every
//     existing direct test of GetTodayDashboard leaves both nil), in which case that layer is
//     skipped entirely rather than blocking forever on an unbuffered nil channel.
func acquireTodaySinglePassSlots(ctx context.Context, in TodaySinglePassInput) (func(), error) {
	primary := todaySinglePassSem
	if in.Background {
		primary = todaySinglePassBackgroundSem
	}
	if err := acquireSem(ctx, primary); err != nil {
		return nil, err
	}
	release := func() { <-primary }

	if in.SiteSem != nil {
		if err := acquireSem(ctx, in.SiteSem); err != nil {
			release()
			return nil, err
		}
		prevRelease := release
		release = func() { <-in.SiteSem; prevRelease() }
	}
	if in.PoolSem != nil {
		if err := acquireSem(ctx, in.PoolSem); err != nil {
			release()
			return nil, err
		}
		prevRelease := release
		release = func() { <-in.PoolSem; prevRelease() }
	}
	return release, nil
}

// GetTodayDashboard builds the whole unfiltered Today dashboard in one read-only statement
// (spec §0). It takes the pod-wide semaphore FIRST (spec §6.3), then runs under
// TODAY_SINGLE_PASS_TIMEOUT (context.WithTimeout, never the relaxed-deadline floor), retrying
// exactly once on a standby recovery conflict. Every other failure — including the eligibility
// check below, a context cancellation, or ErrReplicaUnavailable under WithReplicaOnly — is
// returned as-is; the caller decides what each one means (spec §1.2).
func (c *Client) GetTodayDashboard(ctx context.Context, in TodaySinglePassInput) (*TodayDashboard, error) {
	if !todayOnlyRange(in.StartDate, in.EndDate) {
		return nil, ErrTodaySinglePassIneligible
	}

	cfg := todaySinglePassConfig()

	waitStart := time.Now()
	release, err := acquireTodaySinglePassSlots(ctx, in)
	if err != nil {
		return nil, err
	}
	defer release()
	metrics.DashboardTodaySinglePassWaitSeconds.Observe(time.Since(waitStart).Seconds())

	loc := in.Loc
	if loc == nil {
		loc = time.UTC
	}

	attemptStart := time.Now()
	var dash *TodayDashboard
	for attempt := 0; attempt < 2; attempt++ {
		runCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		dash, err = c.runTodaySinglePass(runCtx, in, cfg.WorkMem, loc)
		cancel()
		if err == nil || !isStandbyRecoveryConflict(err) || attempt == 1 {
			break
		}
		slog.Warn("today single pass: standby recovery conflict, retrying once", "siteID", in.SiteID)
	}
	metrics.DashboardTodaySinglePassSeconds.Observe(time.Since(attemptStart).Seconds())
	return dash, err
}

// runTodaySinglePass is the one attempt: a READ ONLY transaction (routed like a plain read —
// readOnlyTx, replica.go — so this never lands on the primary when the request carries
// WithReadReplica/WithReplicaOnly, exactly like every other dashboard query), work_mem and jit
// set with set_config(..., true) (SET LOCAL, scoped to the transaction), the statement, then
// commit. It creates no temp table and writes nothing — a standby allows the temp FILES the
// statement's sorts and hashes spill to (spec §0).
func (c *Client) runTodaySinglePass(ctx context.Context, in TodaySinglePassInput, workMem string, loc *time.Location) (*TodayDashboard, error) {
	tx, err := c.readOnlyTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("today single pass: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('work_mem', $1, true), set_config('jit', 'off', true)`, workMem); err != nil {
		return nil, fmt.Errorf("today single pass: set_config: %w", err)
	}

	args := []any{
		in.SiteID, in.StartDate, in.EndDate, in.Timezone, in.SeriesEnd,
		in.Limit, in.CountryLimit, in.GoalsLimit, in.HideUnknownLocations,
	}
	rows, err := tx.QueryContext(ctx, todaySinglePassSQL(), args...)
	if err != nil {
		return nil, fmt.Errorf("today single pass: query: %w", err)
	}
	dash, err := scanTodaySinglePass(rows, in, loc, false)
	closeErr := rows.Close()
	if err != nil {
		return nil, fmt.Errorf("today single pass: scan: %w", err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("today single pass: rows: %w", closeErr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("today single pass: rows: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("today single pass: commit: %w", err)
	}
	committed = true
	return dash, nil
}

// todaySPRow is one row of the tagged result set (spec §3.5): (card, ord, k1..k5, ts, n1..n5,
// f1..f4). Every column's nullability matches what the SQL actually produces — see the field
// comments where a column can genuinely be SQL NULL for a given card.
type todaySPRow struct {
	card               string
	ord                int64
	k1, k2, k3, k4, k5 sql.NullString
	ts                 sql.NullTime
	n1, n2, n3, n4, n5 sql.NullInt64
	f1, f2, f3, f4     sql.NullFloat64
}

func spFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func spStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func spIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func spInt(v sql.NullInt64) int { return int(v.Int64) }

// spSources reads a breakdown row's presence flags from the slot the merged ClickHouse statement
// carries them in (imported_ch.go): NULL — every Postgres single-pass row and every unmerged
// ClickHouse row — is the zero RowSources, "measured".
func spSources(v sql.NullInt64) RowSources {
	if !v.Valid {
		return RowSources{}
	}
	return sourcesFromFlags(v.Int64)
}

// scanTodaySinglePass reads every tagged row and splits it into the typed TodayDashboard shape
// — the Go-side half of spec §4. Rows arrive ordered by (card, ord), already ASC within each
// card (ROW_NUMBER()), so every slice below is appended in final order with no further sort.
//
// seriesInstants says how the statement renders a series bucket's `ts`. The Postgres statement
// sends the site's WALL-CLOCK digits tagged UTC (its `::timestamp` cast), which rebindWallClock
// reattaches to the zone. The ClickHouse statement (ScanTodaySinglePassRows) sends the bucket's REAL
// INSTANT in UTC, placed in the zone with In(loc) — the only rendering that keeps a fall-back
// night's two 02:00 hours apart (today_single_pass_ch_sql.go's s_out comment). The minute card is
// ClickHouse-only and always an instant.
func scanTodaySinglePass(rows *sql.Rows, in TodaySinglePassInput, loc *time.Location, seriesInstants bool) (*TodayDashboard, error) {
	dash := &TodayDashboard{}
	seriesDate := func(t time.Time) time.Time {
		if seriesInstants {
			return t.In(loc)
		}
		return rebindWallClock(t, loc)
	}

	langGroups := map[string]*LanguageGroupStat{}
	langMembers := map[string][]languageGroupMember{}
	var langOrder []string

	for rows.Next() {
		var r todaySPRow
		if err := rows.Scan(&r.card, &r.ord, &r.k1, &r.k2, &r.k3, &r.k4, &r.k5, &r.ts,
			&r.n1, &r.n2, &r.n3, &r.n4, &r.n5, &r.f1, &r.f2, &r.f3, &r.f4); err != nil {
			return nil, err
		}

		switch r.card {
		case "headline":
			n5 := spInt(r.n5)
			dash.Stats = &Stats{
				Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
				AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
				BounceVisits: spInt(r.n3), DurationMeasuredVisits: spInt(r.n4),
				Visits: n5, MeasuredVisits: n5,
			}

		case "series":
			// PULSE-282 Track A F4: SeriesHour is filled UNCONDITIONALLY (every row this card
			// emits, regardless of in.Interval) — DailyStats below is untouched, still gated on
			// in.Interval == "hour" exactly as before this change, so no existing caller's result
			// shape changes. A SEPARATE *DailyStat allocation per slice (never one row shared by
			// pointer between DailyStats and SeriesHour) — a future caller mutating one response's
			// DailyStats in place must never be able to corrupt the other slice's own copy.
			dash.SeriesHour = append(dash.SeriesHour, &DailyStat{
				Date: seriesDate(r.ts.Time), Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				Visits: spIntPtr(r.n3), BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
				AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
			})
			if in.Interval == "hour" {
				dash.DailyStats = append(dash.DailyStats, &DailyStat{
					Date: seriesDate(r.ts.Time), Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
					Visits: spIntPtr(r.n3), BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
					AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
				})
			}

		case "series_minute":
			// The ClickHouse statement's minute arm (only built on request). Same separate-copy
			// shape as "series" above. Its `ts` is the bucket's real instant in UTC (the arm's own
			// comment), so it is placed in the site's zone with In(loc) — rebindWallClock would
			// re-read UTC digits as wall-clock ones.
			dash.SeriesMinute = append(dash.SeriesMinute, &DailyStat{
				Date: r.ts.Time.In(loc), Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				Visits: spIntPtr(r.n3), BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
				AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
			})
			if in.Interval == "minute" {
				dash.DailyStats = append(dash.DailyStats, &DailyStat{
					Date: r.ts.Time.In(loc), Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
					Visits: spIntPtr(r.n3), BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
					AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
				})
			}

		case "series_day":
			// Same unconditional-capture shape as "series" above, for the day grain.
			dash.SeriesDay = append(dash.SeriesDay, &DailyStat{
				Date: seriesDate(r.ts.Time), Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				Visits: spIntPtr(r.n3), BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
				AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
			})
			if in.Interval == "day" {
				dash.DailyStats = append(dash.DailyStats, &DailyStat{
					Date: seriesDate(r.ts.Time), Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
					Visits: spIntPtr(r.n3), BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
					AvgScrollDepth: spFloatPtr(r.f3), AvgVisibleDuration: spFloatPtr(r.f4),
				})
			}

		case "referrer":
			dash.TopReferrers = append(dash.TopReferrers, &TopReferrer{
				Referrer: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "channel":
			dash.Channels = append(dash.Channels, &ChannelStat{
				Channel: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "country":
			dash.Countries = append(dash.Countries, &CountryStat{
				Country: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "city":
			dash.Cities = append(dash.Cities, &CityStat{
				City: r.k1.String, Country: r.k2.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "region":
			dash.Regions = append(dash.Regions, &RegionStat{
				Region: r.k1.String, Country: r.k2.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "language":
			dash.Languages = append(dash.Languages, &LanguageStat{
				Language: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "language_group":
			key := r.k1.String
			langGroups[key] = &LanguageGroupStat{
				Language: key, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
			}
			langOrder = append(langOrder, key)
		case "language_all":
			tag := r.k1.String
			groupKey := languageTagGroupKey(tag)
			langMembers[groupKey] = append(langMembers[groupKey], languageGroupMember{
				tag: tag, pageviews: spInt(r.n1), visitors: spInt(r.n2),
			})
		case "timezone":
			dash.Timezones = append(dash.Timezones, &TimezoneStat{
				Timezone: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2),
			})
		case "browser":
			dash.Browsers = append(dash.Browsers, &BrowserStat{
				Browser: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "os":
			dash.OS = append(dash.OS, &OSStat{
				OS: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "device":
			dash.Devices = append(dash.Devices, &DeviceStat{
				Device: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "screen_resolution":
			dash.ScreenResolutions = append(dash.ScreenResolutions, &ScreenResolutionStat{
				ScreenResolution: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "page":
			dash.TopPages = append(dash.TopPages, &TopPage{
				Path: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "entry":
			dash.EntryPages = append(dash.EntryPages, &TopPage{
				Path: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2), Sources: spSources(r.n3),
			})
		case "exit":
			dash.ExitPages = append(dash.ExitPages, &TopPage{
				Path: r.k1.String, Pageviews: spInt(r.n1), Visitors: spInt(r.n2), Sources: spSources(r.n3),
			})
		case "campaign":
			dash.Campaigns = append(dash.Campaigns, &CampaignStat{
				Source: r.k1.String, Medium: r.k2.String, Campaign: r.k3.String, Term: r.k4.String, Content: r.k5.String,
				Visitors: spInt(r.n1), Pageviews: spInt(r.n2),
				BounceRate: spFloatPtr(r.f1), AvgDuration: spFloatPtr(r.f2), Sources: spSources(r.n3),
			})
		case "goal":
			s := &GoalCountStat{
				EventName: r.k1.String, DisplayName: spStrPtr(r.k2),
				Count: spInt(r.n1), Visitors: spInt(r.n2),
			}
			s.NativeCount, s.NativeVisitors = s.Count, s.Visitors
			if r.n5.Valid {
				// * A merged build (imported_ch.go): n3/n4 are the native parts, n5 the flags.
				s.NativeCount, s.NativeVisitors = spInt(r.n3), spInt(r.n4)
				s.Sources = spSources(r.n5)
			}
			s.Instrument = s.Sources.Instrument()
			dash.GoalCounts = append(dash.GoalCounts, s)
		case "scroll":
			dash.ScrollDepth = &ScrollDepthDistribution{
				Scroll25: spInt(r.n1), Scroll50: spInt(r.n2), Scroll75: spInt(r.n3),
				Scroll100: spInt(r.n4), TotalSessions: spInt(r.n5),
			}
		}
	}

	dash.LanguageGroups = assembleLanguageGroups(langGroups, langMembers, langOrder, in.Limit)
	return dash, nil
}

// ScanTodaySinglePassRows exposes scanTodaySinglePass to other packages (internal/analytics/chdash,
// PULSE-236) so the ClickHouse dashboard engine reuses the EXACT SAME tagged-row-to-TodayDashboard
// mapping the Postgres single pass uses, rather than a second copy that could drift from it. Both
// engines produce the identical t(card, ord, k1..k5, ts, n1..n5, f1..f4) shape
// (today_single_pass_ch_sql.go's doc comment), so this is a direct call with no engine-specific
// branch — the only things that differ between the two callers are the driver that produced rows
// and the statement that produced the data.
func ScanTodaySinglePassRows(rows *sql.Rows, in TodaySinglePassInput, loc *time.Location) (*TodayDashboard, error) {
	return scanTodaySinglePass(rows, in, loc, true)
}
