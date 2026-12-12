// daystate_read.go is the ClickHouse day-state READ PATH (PULSE-260, design
// an internal note §4.1 "Read path", §4.6
// freshness, §4.9 Phase 3/4). It answers a multi-day (or Yesterday) dashboard build by merging
// internal/analytics/daystate's per-day state instead of re-sessionising raw rows for every
// request (GetDashboardCH's own job, kept unchanged as the fallback for anything this cannot
// answer).
//
// Division of labour, exactly like GetDashboardCH's own doc comment: this file owns the SQL
// round trips, parameter binding and row-to-struct mapping; internal/api owns the decision
// (which mode, which sites, shadow vs live, and the fallback chain to the raw path then
// Postgres). The merge SQL itself is internal/analytics/daystate's (merge.go) — this file never
// writes a card's statement text, only runs the ones that package exports and assembles their
// rows into database.TodayDashboard, the SAME shape GetDashboardCH already produces.
package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/edition"
)

// ─── Freshness bounds (§4.6, design ruling Q1: "bounded, including Today") ─────────────────────

const (
	// DaystateClosedFreshnessBound is how old a CLOSED day's last build may be while it still has
	// a newer ds_dirty marker and is served anyway — 5 minutes, matching the closed-range
	// response-cache TTL this never exceeds (design §4.6).
	DaystateClosedFreshnessBound = 5 * time.Minute
	// DaystateOpenFreshnessBound is the same bound for the OPEN (still-accumulating) day — 60
	// seconds, matching the open-range cache's own floor.
	DaystateOpenFreshnessBound = 60 * time.Second
)

// ErrDaystateIneligible signals the caller (internal/api) that this request cannot be answered
// from day-state at all — fall through to the existing raw ClickHouse path (row-guarded, #960)
// and from there to Postgres, exactly as if the day-state engine did not exist. Never returned
// for a transient ClickHouse failure (those are plain wrapped errors) — only for a genuine
// shape/eligibility miss: no requested day, the watermark has never advanced, more than one day
// needs an on-demand build, or the one day that does exceeds the row budget.
var ErrDaystateIneligible = errors.New("chdash: daystate: request is not eligible for the day-state read path")

// DaystateIneligibleError is ErrDaystateIneligible with what the read found: every requested day state could not
// serve, with its verdict (DayVerdict.Reason says why), or NoWatermark when there was no ingest watermark to judge any
// day against. errors.Is(err, ErrDaystateIneligible) holds for it, so a caller that only asks whether state could
// answer reads it as before. internal/api reads Days to tell a range the day-state builder has still to build (a new
// site, days not built yet) from one it never will, which is the difference between "try again in a moment" and a
// refusal (daystateRangePreparing).
type DaystateIneligibleError struct {
	// NoWatermark: no live ingest writer, so no day was judged and Days is empty.
	NoWatermark bool
	// Days are the requested days state could not serve, in day order, each with its reason (never "before_data",
	// which is served).
	Days []DayVerdict
}

func (e *DaystateIneligibleError) Error() string {
	if e.NoWatermark {
		return ErrDaystateIneligible.Error() + ": no ingest watermark"
	}
	return fmt.Sprintf("%s: %d requested day(s) not servable from state", ErrDaystateIneligible.Error(), len(e.Days))
}

func (e *DaystateIneligibleError) Unwrap() error { return ErrDaystateIneligible }

// ─── Day enumeration ────────────────────────────────────────────────────────────────────────────

// DaystateDays returns every site-local day (its own midnight in loc) whose start lies in
// [start, end) — the AddDate-based walk daystate.Builder's own dayBounds uses, never a bare
// +24h, so a DST day contributes exactly one entry regardless of being 23 or 25 real hours long.
//
// 🔴 start is an INSTANT; its calendar date is read in loc. Taking Y/M/D in start's own zone made
// a UTC instant (the live window's now-5m) name the UTC date, one site-local day early for a site
// east of UTC between its midnight and UTC midnight (PULSE-339) — the scheduler's identical bug,
// candidateDaysForTier, pulse-backend#1029.
func DaystateDays(start, end time.Time, loc *time.Location) []time.Time {
	if loc == nil {
		loc = time.UTC
	}
	ls := start.In(loc)
	cur := time.Date(ls.Year(), ls.Month(), ls.Day(), 0, 0, 0, 0, loc)
	var days []time.Time
	for cur.Before(end) {
		days = append(days, cur)
		cur = cur.AddDate(0, 0, 1)
	}
	return days
}

// ─── ds_meta + ds_dirty, one query (§4.1 read-path step 1) ─────────────────────────────────────

// DayMeta is one requested day's ds_meta row (if any) plus the max ds_dirty.lsn observed for its
// buckets — DayStateMeta's own per-day result.
type DayMeta struct {
	Day   time.Time
	Found bool // false = no ds_meta row for this day in EITHER tier — never built

	Generation                 uint64
	BuiltLSN                   uint64
	BuiltCommitTime            time.Time
	TZ                         string
	DefHash                    string
	CrossingPrev, CrossingNext uint32 // diagnostic only — see evaluateDay's own doc comment on Q2
	RowCount                   uint64
	// BuiltAt is the builder's clock when this generation was built — at or after the day's end
	// means the build ran on a CLOSED day and so wrote its Visitors rows (ds_visit,
	// daystate.BuildChunk); VisitorStatePin reads it.
	BuiltAt time.Time

	// DirtyLSN is max(ds_dirty.lsn) across every 15-minute bucket that falls, in TZ, on this
	// calendar day — 0 when no marker exists for this day at all.
	DirtyLSN uint64
}

// daystateWatermark reads the watermark as the (lsn, commit time) pair per-day state is judged in:
// the ingest writer's (Phase 4 step 7), in the domain the builder builds in since the cut — lsn =
// acked_through in nanoseconds, the commit time = acked_through (daystate.IngestWatermark, the same
// pair the builder records as built_lsn / built_commit_time). The zero time when no ingest pod is
// live, which the callers read as "nothing trustworthy".
//
// A test fixture loaded the pre-cut way (Config.PreCutWatermark) reads its own stamp instead, in the
// WAL-LSN domain its rows and markers are in; nothing stamped yet is an error, as it always was.
func (c *Client) daystateWatermark(ctx context.Context) (lsn uint64, commitTime time.Time, err error) {
	if c.preCutWatermark != nil {
		driverCtx, cancel := clampedExecutionCtx(ctx)
		defer cancel()
		return c.preCutWatermark(driverCtx, c.db)
	}
	w, err := c.IngestWatermark(ctx)
	if err != nil || w.IsZero() {
		return 0, time.Time{}, err
	}
	return uint64(w.UnixNano()), w, nil
}

// ApplyDaystateSchema runs daystate.ApplySchema against this Client's own pool — idempotent
// (every statement is CREATE ... IF NOT EXISTS), the one way a caller outside this package
// (cmd/server's boot sequence) ensures the ds_* tables exist before GetDashboardDaystate's own
// on-demand build ever tries to INSERT into one, without this package exposing its private
// *sql.DB pool for any other purpose. cmd/pulse-daystate (the eventual background builder) would
// call this too on its own pool — the two are not meant to race, since both calls are idempotent
// CREATE statements with no data dependency on each other's timing.
func (c *Client) ApplyDaystateSchema(ctx context.Context) error {
	return daystate.ApplySchema(ctx, c.db)
}

// DayStateMeta reads ds_meta (both tiers) and the max ds_dirty.lsn per requested day, in ONE
// query, exactly as design §4.1 step 1 specifies. Callers MUST have already read the CDC
// watermark (daystateWatermark) BEFORE calling this: pulse-cdc writes a flush's markers before
// advancing the watermark (§4.2's soundness argument), so reading the watermark first and this
// query second guarantees that every marker for a change committed at or before that watermark is
// already visible here — reading them in the other order could race a flush that has written its
// watermark but not yet its markers.
//
// A day with no ds_meta row in either tier is simply ABSENT from the returned slice — the caller
// distinguishes "never built" from "built but stale" by checking which requested days came back.
//
// The ds_dirty join converts each 15-minute UTC bucket to the site's local calendar day with
// `toDate(toTimeZone(bucket, tz))` rather than passing explicit per-day UTC bounds: every current
// IANA offset is a multiple of 15 minutes (design §4.1), so this is exact for any timezone and
// needs no per-day boundary arithmetic at the call site.
func (c *Client) DayStateMeta(ctx context.Context, siteID string, days []time.Time, tz string) ([]DayMeta, error) {
	if len(days) == 0 {
		return nil, nil
	}
	dayStrings := daystate.DateStrings(days)
	// 🔑 A day can have a ds_meta row in BOTH tiers: a settling day rebuilt after the settling
	// horizon lands in the settled tier while its older settling row stays until the settling GC
	// drops that partition. Generations are one monotonic counter across both tiers, so the
	// NEWEST generation per day is the current one — `LIMIT 1 BY day` keeps exactly that row,
	// and the builder's GC treats the same row as the only live one (PULSE-296). Without it the
	// pin below took whichever row arrived last.
	query := fmt.Sprintf(`
		WITH meta AS (
			SELECT * FROM (
				SELECT site_id, day, generation, built_lsn, built_commit_time, tz, def_hash,
				       crossing_prev, crossing_next, row_count, built_at
				FROM %s FINAL WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
				UNION ALL
				SELECT site_id, day, generation, built_lsn, built_commit_time, tz, def_hash,
				       crossing_prev, crossing_next, row_count, built_at
				FROM %s FINAL WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
			)
			ORDER BY day, generation DESC
			LIMIT 1 BY day
		),
		dirty AS (
			SELECT toDate(toTimeZone(bucket, {tz:String})) AS day, max(lsn) AS dirty_lsn
			FROM ds_dirty
			WHERE site_id = {site_id:UUID} AND toDate(toTimeZone(bucket, {tz:String})) IN {days:Array(Date)}
			GROUP BY day
		)
		SELECT m.day, m.generation, m.built_lsn, m.built_commit_time, m.tz, m.def_hash,
		       m.crossing_prev, m.crossing_next, m.row_count, coalesce(d.dirty_lsn, 0) AS dirty_lsn, m.built_at
		FROM meta m
		LEFT JOIN dirty d ON d.day = m.day
		ORDER BY m.day`,
		daystate.TableName("ds_meta", daystate.Settled), daystate.TableName("ds_meta", daystate.Settling))

	settingsCtx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	rows, err := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID), clickhouse.Named("days", dayStrings), clickhouse.Named("tz", tz))
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: meta query: %w", err)
	}
	defer rows.Close()

	var out []DayMeta
	for rows.Next() {
		var m DayMeta
		m.Found = true
		if err := rows.Scan(&m.Day, &m.Generation, &m.BuiltLSN, &m.BuiltCommitTime, &m.TZ, &m.DefHash,
			&m.CrossingPrev, &m.CrossingNext, &m.RowCount, &m.DirtyLSN, &m.BuiltAt); err != nil {
			return nil, fmt.Errorf("chdash: daystate: meta scan: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chdash: daystate: meta rows: %w", err)
	}
	return out, nil
}

// ─── Per-day eligibility (§2.1 C1-C3, §4.6 bounded freshness) ─────────────────────────────────

// DayVerdict is evaluateDay's outcome for one requested day.
type DayVerdict struct {
	Day      time.Time
	Eligible bool
	// Reason is empty when Eligible, else one of "no_meta" | "tz_mismatch" | "def_hash_mismatch" |
	// "stale_closed" | "stale_open" | "open_day_build" (the open day forced to an on-demand
	// build because DAYSTATE_OPEN_DAY is off — never a real ineligibility, see
	// resolveOpenDayVerdict's own doc comment).
	Reason string
	// EffectiveAt is the instant THROUGH WHICH this day's served data is known complete, when
	// Eligible: the CDC watermark for a clean day, or the day's own BuiltCommitTime when served
	// stale-but-bounded. Zero when not Eligible.
	EffectiveAt time.Time
}

// judgeDayDomain makes a day built in the other lsn domain than the reader's watermark stale (see the
// call site): reading a WAL-LSN watermark (lsnDomain: a pre-cut test fixture's), a day built at a
// nanosecond ingest watermark is above every WAL-LSN marker, so its DirtyLSN is raised to the top.
// Reading the ingest watermark (production) nothing changes. Phase 4 step 7, design §4A.14.
func judgeDayDomain(m DayMeta, lsnDomain bool) DayMeta {
	if m.Found && lsnDomain && daystate.BuiltInNanosecondDomain(m.BuiltLSN) {
		m.DirtyLSN = math.MaxUint64
	}
	return m
}

// evaluateDay decides whether m (one requested day's ds_meta/ds_dirty read) may be served from
// state, applying C3 (tz, def_hash — §2.1) and the Q1 bounded-freshness rule (§4.6). now and
// watermark are the SAME two instants for every day in one read-path call, so every eligible
// day's EffectiveAt is directly comparable.
//
// 🔴 DELIBERATELY NO CROSSING-FLAG GATE. The design's §2.1 argument (C1, "no internal crossing")
// predates binding design ruling Q2 (design §7): "split visits at the site-local midnight…
// C1 then holds by definition; the crossing flags become a check on the BUILDER, rather than a
// fallback trigger" — i.e. every per-day build already treats a session straddling midnight as
// two visits, by construction, so C1 is unconditionally true of the stored state regardless of
// whether crossing_prev/crossing_next are nonzero (proven directly by this package's own merged-
// in equivalence suite, TestQ2MidnightSplitUsesPerDayMergeOracle: the per-day MERGE is the
// correct answer precisely BECAUSE of the split, not despite it). Gating eligibility on
// crossing==0 would therefore force a needless raw-path fallback on every ordinary multi-day
// range containing an identity-boundary-timing race (§1.4c) or a timezone change for no
// correctness reason — crossing_prev/crossing_next are read back only as a diagnostic (callers
// may log them; DayMeta carries them for exactly that).
func evaluateDay(m DayMeta, tz, defHash string, isOpenDay bool, now, watermark time.Time) DayVerdict {
	v := DayVerdict{Day: m.Day}
	if !m.Found {
		v.Reason = "no_meta"
		return v
	}
	if m.TZ != tz {
		v.Reason = "tz_mismatch"
		return v
	}
	if m.DefHash != defHash {
		v.Reason = VerdictDefHashMismatch
		return v
	}
	if m.DirtyLSN <= m.BuiltLSN {
		// Clean: no marker has landed since this generation was built, so it is current through
		// the watermark itself, exactly as if it had just been rebuilt at L — no bound to check.
		v.Eligible = true
		v.EffectiveAt = watermark
		return v
	}
	bound := DaystateClosedFreshnessBound
	reason := "stale_closed"
	if isOpenDay {
		bound = DaystateOpenFreshnessBound
		reason = "stale_open"
	}
	if !now.After(m.BuiltCommitTime.Add(bound)) {
		v.Eligible = true
		v.EffectiveAt = m.BuiltCommitTime
		return v
	}
	v.Reason = reason
	return v
}

// resolveOpenDayVerdict overrides evaluateDay's own verdict for the open day when the builder's
// background state is not trusted (openDayMode != "on"): the read path ALWAYS does its own
// per-request build for the open day in that mode, regardless of whether an existing row happens
// to read as fresh — correctness never depends on trusting the builder (an on-demand build is
// exact either way), only DAYSTATE_OPEN_DAY's own meaning does: "on" means "the builder keeps
// this warm, read it when fresh"; off (the default, and the only possibility until a scheduler
// actually exists) means "there is no warm state to trust, build it every time". See design §4.9
// Phase 3 ("open day by per-request single-day build that emits its sets") vs Phase 4 ("open-day
// state", gated on this same flag).
func resolveOpenDayVerdict(v DayVerdict, openDayMode string) DayVerdict {
	if openDayMode == "on" {
		return v
	}
	return DayVerdict{Day: v.Day, Reason: VerdictOpenDayBuild}
}

// VerdictOpenDayBuild is the open day's verdict when DAYSTATE_OPEN_DAY is off on the reading server: state is never
// read for it, however fresh, so a range that includes today has no per-day-state answer there at all
// (resolveOpenDayVerdict). Exported for internal/api, which must never answer such a range "try again in a moment".
const VerdictOpenDayBuild = "open_day_build"

// VerdictDefHashMismatch is a day whose state was built under another definition (daystate.DefHash) than the reading
// server's (evaluateDay). Exported for internal/api: only a builder running this same binary rebuilds such a day.
const VerdictDefHashMismatch = "def_hash_mismatch"

// ─── Orchestration ──────────────────────────────────────────────────────────────────────────────

// DaystateResult is GetDashboardDaystate's outcome.
type DaystateResult struct {
	Dash *database.TodayDashboard
	// SnapshotAt is the instant through which the response is known complete — min(watermark,
	// every served-stale day's own BuiltCommitTime), §4.6.
	SnapshotAt time.Time
	// BuiltOnDemand is ALWAYS empty (PULSE-293, 05-10-2026): the read path no longer builds a day
	// on demand at all — see GetDashboardDaystate's own doc comment. Kept, rather than removed, so
	// every existing caller's "len(BuiltOnDemand) == 0" check (internal/api's served_state/
	// served_with_build metric split, the logged field, internal/cdc's e2e assertions) stays
	// meaningful without a signature change: it is now unconditionally true by construction.
	BuiltOnDemand []time.Time
	// Verdicts is every requested day's eligibility outcome, kept for logging/metrics — never
	// part of the merged numbers themselves.
	Verdicts []DayVerdict
}

// GetDashboardDaystate answers in for a multi-day (or single-day, e.g. Yesterday) unfiltered
// range by merging internal/analytics/daystate's per-day state (design §4.1 "Read path").
//
// Algorithm:
//  1. Read the CDC watermark (daystateWatermark) — THEN, in one query, every requested day's
//     ds_meta + ds_dirty state (DayStateMeta) — the order §4.2's soundness argument requires.
//  2. Evaluate every day (evaluateDay); the open day (if any) is additionally overridden by
//     resolveOpenDayVerdict per openDayMode.
//  3. Zero ineligible days: merge directly. Any ineligible day at all (one or more):
//     ErrDaystateIneligible — the caller falls through to the existing raw path, then Postgres.
//     🔴 This read path NEVER builds a day on demand any more (PULSE-293, measured 05-10-2026):
//     `pulse_dashboard`'s own ClickHouse profile is `readonly=2`, so the INSERT an on-demand build
//     used to attempt always refused with code 497 — every such request already fell through to
//     the raw path, just mislabelled as "fallback_error" instead of the routine, expected
//     "fallback_ineligible" outcome it actually is, and after paying for a build it could never
//     use. A day's state is maintained ONLY by the background builder (cmd/pulse-daystate); the
//     read path is read-only, full stop.
//  4. Merge every card group — headline, series, each of the 12 dims, pages/entry/exit,
//     campaigns, goals — bounded-concurrently (daystateMergeConcurrency; review finding: this
//     used to be one round trip at a time, a latency cost every request paid regardless of
//     site size). Safe to run concurrently specifically BECAUSE every one of them is bound to
//     the SAME pinned (day, generation) array computed once, above, before any of them starts —
//     see mergeDaystateDashboard's own doc comment.
//
// in.Loc must be non-nil (buildTodaySinglePassInputForCH's own contract — every real caller
// already guarantees this). Filtered requests are out of scope (§4.7, design ruling Q5, a later
// phase) — callers must not reach this function with any filter applied.
func (c *Client) GetDashboardDaystate(ctx context.Context, in database.TodaySinglePassInput, openDayMode string) (*DaystateResult, error) {
	if in.Loc == nil {
		return nil, fmt.Errorf("chdash: daystate: input has no Loc")
	}
	pin, err := c.pinDaystateDays(ctx, in.SiteID, in.Timezone, in.Loc, in.StartDate, in.EndDate, openDayMode, in.DataFloor)
	if err != nil {
		return nil, err
	}

	dash, err := c.mergeDaystateDashboard(ctx, in, pin)
	if err != nil {
		return nil, err
	}
	if err := c.applyImported(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads), dash, in); err != nil {
		return nil, fmt.Errorf("chdash: daystate: %w", err)
	}

	return &DaystateResult{Dash: dash, SnapshotAt: pin.snapshotAt, Verdicts: pin.verdicts}, nil
}

// GetSharedBuildDaystate answers a SharedBuild (the one build every card reader of a (site,
// range) shares through SharedBuildStore.GetOrBuild: the stats, series, list and goals arms) from
// per-day state, so a multi-day card read stops running the raw multi-stage build over the whole
// range (PULSE-331, pulse-backend#1056). On the largest site the raw build of a 7-day range is
// refused by the row guard (an estimated 2.38M rows against the 750,000 cap, ~3.3 GB at the
// measured ~1.4 KB/row) and the read fell back to Postgres, which timed out; on a small site it
// cost ~0.85 s of ClickHouse across ~10 sequential statements for one headline.
//
// It differs from GetDashboardDaystate in one way: a SharedBuild must carry BOTH series grains
// (SeriesHour and SeriesDay, today_single_pass.go's own "filled UNCONDITIONALLY" contract),
// because any reader joining this build may ask SeriesForInterval for either, while
// mergeDaystateDashboard merges only in.Interval's grain into DailyStats. So the whole build is
// merged at the day grain and the hour grain is merged as well, BOTH against the same pinned
// (day, generation) array: two separate pins could read two different generations of a day that
// was rebuilt in between, and the two grains of one build would then disagree.
//
// Same eligibility and errors as GetDashboardDaystate (ErrDaystateIneligible when any requested
// day is not servable from state; the caller falls through to the raw build), same read-only
// guarantee, unfiltered ranges only.
func (c *Client) GetSharedBuildDaystate(ctx context.Context, in database.TodaySinglePassInput, openDayMode string) (*database.TodayDashboard, error) {
	res, err := c.GetSharedBuildDaystateResult(ctx, in, openDayMode)
	if err != nil {
		return nil, err
	}
	return res.Dash, nil
}

// GetSharedBuildDaystateResult is GetSharedBuildDaystate with the pinned snapshot and the per-day
// verdicts kept (DaystateResult): a shared build records the instant its merge is known complete
// as its SnapshotAt, the value the dashboard's Redis compare-and-set reads (PULSE-338), instead of
// the instant the merge returned, which overstates freshness by up to DaystateOpenFreshnessBound
// when the open day is served from state.
func (c *Client) GetSharedBuildDaystateResult(ctx context.Context, in database.TodaySinglePassInput, openDayMode string) (*DaystateResult, error) {
	if in.Loc == nil {
		return nil, fmt.Errorf("chdash: daystate: input has no Loc")
	}
	pin, err := c.pinDaystateDays(ctx, in.SiteID, in.Timezone, in.Loc, in.StartDate, in.EndDate, openDayMode, in.DataFloor)
	if err != nil {
		return nil, err
	}

	dayIn := in
	dayIn.Interval = "day"
	dash, err := c.mergeDaystateDashboard(ctx, dayIn, pin)
	if err != nil {
		return nil, err
	}
	hour, err := c.mergeSeriesHour(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads),
		in.SiteID, daystate.DateStrings(pin.days), pin.gens, in.Loc, in.SeriesEnd)
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: series hour: %w", err)
	}

	// A separate *DailyStat per slice, never one row shared by pointer between DailyStats and a
	// Series slice: the raw build allocates them separately for the same reason (a caller that
	// mutates one response's rows must never reach another reader's copy).
	dash.SeriesDay = copyDailyStats(dash.DailyStats)
	dash.SeriesHour = hour

	// PUL-17: a range past the day grain's cap ("All time" on a site holding more than a year)
	// is drawn in weeks or months (database.IntervalForSpan), and the dashboard route reads that
	// chart from THIS build, beside its cards. It is merged here, against the same pin, for the
	// reason both other grains are: a second pin could read a day rebuilt in between, and the
	// chart would then disagree with the headline above it. Exactly one grain, the one
	// database.LongRangeInterval names for the range, so every reader of this key (the dashboard
	// and the card readers of the same range alike) gets the same build. Measured read-only on
	// production 09-10-2026 (403 pinned days; the largest site's 187 days, 3.6 million events):
	// 0.21-0.35 s, 140-218 MiB, 0.30-0.47 CPU-s, against 12-13 s of wall time for the build.
	switch iv := database.LongRangeInterval(in.StartDate, in.EndDate); iv {
	case "week", "month":
		long, err := c.mergeSeriesWeekMonth(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads),
			in.SiteID, daystate.DateStrings(pin.days), pin.gens, iv, in.StartDate, in.EndDate, in.Loc)
		if err != nil {
			return nil, fmt.Errorf("chdash: daystate: series %s: %w", iv, err)
		}
		if iv == "week" {
			dash.SeriesWeek = long
		} else {
			dash.SeriesMonth = long
		}
	}
	// PUL-17: the headline and the day, week and month series merge their imported buckets here,
	// after every grain is built (the hour series never merges); dayIn, because DailyStats is the
	// day grain in this build whatever the caller's own interval.
	if err := c.applyImported(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads), dash, dayIn); err != nil {
		return nil, fmt.Errorf("chdash: daystate: %w", err)
	}
	return &DaystateResult{Dash: dash, SnapshotAt: pin.snapshotAt, Verdicts: pin.verdicts}, nil
}

// GetStatsDaystate answers the headline card ALONE from per-day state: the same pinned days and
// the same headline merge GetSharedBuildDaystate runs, without the 20 other card groups that
// build also merges (PULSE-338, pulse-backend#1067). A /stats read keeps only the headline of a
// shared build, and a previous-period range is never the dashboard's own range, so it was almost
// always a fresh full build: measured 06-10-2026 on the largest site, 23 statements and 2.9-6.6 s
// for a closed single day, of which the headline itself was 64 ms.
//
// Same eligibility and errors as GetSharedBuildDaystate (ErrDaystateIneligible when any requested
// day is not servable from state), read-only, unfiltered ranges only. The Stats are assembled by
// statsFromHeadline, the one mapping the full merge uses too, so the two reads cannot disagree.
func (c *Client) GetStatsDaystate(ctx context.Context, in database.TodaySinglePassInput, openDayMode string) (*database.Stats, error) {
	if in.Loc == nil {
		return nil, fmt.Errorf("chdash: daystate: input has no Loc")
	}
	pin, err := c.pinDaystateDays(ctx, in.SiteID, in.Timezone, in.Loc, in.StartDate, in.EndDate, openDayMode, in.DataFloor)
	if err != nil {
		return nil, err
	}
	h, err := c.mergeHeadlineRow(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads),
		in.SiteID, daystate.DateStrings(pin.days), pin.gens)
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: headline: %w", err)
	}
	dash := &database.TodayDashboard{Stats: statsFromHeadline(h)}
	if err := c.applyImported(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads), dash, database.TodaySinglePassInput{
		SiteID: in.SiteID, Imported: in.Imported}); err != nil {
		return nil, fmt.Errorf("chdash: daystate: %w", err)
	}
	return dash.Stats, nil
}

// GetSeriesDaystate answers ONE series grain alone from per-day state ("hour" or "day"), the
// /daily twin of GetStatsDaystate: the same pinned days and the same mergeSeriesHour /
// mergeSeriesDay call GetSharedBuildDaystate makes for SeriesHour / SeriesDay, without the rest of
// the dashboard. Any other interval is an error, never an empty series (an empty series reads as
// "no traffic").
func (c *Client) GetSeriesDaystate(ctx context.Context, in database.TodaySinglePassInput, interval, openDayMode string) ([]*database.DailyStat, error) {
	if in.Loc == nil {
		return nil, fmt.Errorf("chdash: daystate: input has no Loc")
	}
	if interval != "hour" && interval != "day" {
		return nil, fmt.Errorf("chdash: daystate: series interval %q is neither \"hour\" nor \"day\"", interval)
	}
	pin, err := c.pinDaystateDays(ctx, in.SiteID, in.Timezone, in.Loc, in.StartDate, in.EndDate, openDayMode, in.DataFloor)
	if err != nil {
		return nil, err
	}
	qctx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	days := daystate.DateStrings(pin.days)
	var series []*database.DailyStat
	if interval == "hour" {
		series, err = c.mergeSeriesHour(qctx, in.SiteID, days, pin.gens, in.Loc, in.SeriesEnd)
	} else {
		series, err = c.mergeSeriesDay(qctx, in.SiteID, days, pin.gens, in.Loc)
	}
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: series %s: %w", interval, err)
	}
	if err := c.applyImportedSeries(qctx, series, in, interval); err != nil {
		return nil, fmt.Errorf("chdash: daystate: %w", err)
	}
	return series, nil
}

// GetSeriesWeekMonthDaystate answers the week/month series grains from per-day state — handover
// 35 §1.5's own instruction: visitors are not additive across days, so a bucket's visitors is
// uniqExactMerge'd across every pinned day it spans (daystate.MergeSeriesWeekSQL /
// MergeSeriesMonthSQL), never a sum of each day's already-finalized integer. The raw single-pass
// statement has no week/month card at all (chread_series.go's own doc comment: "minute and
// week/month are structurally absent from today_single_pass_ch_sql.go"), so this is the ONLY
// ClickHouse path for these two grains — any ineligible day (ErrDaystateIneligible) or other
// failure returns straight to the caller, which falls back to the Postgres leaf
// (rollupWeekMonthNative / the raw week/month branch, internal/database/stats.go) through the
// existing router, with no raw ClickHouse arm of its own to try first.
func (c *Client) GetSeriesWeekMonthDaystate(ctx context.Context, in database.TodaySinglePassInput, interval, openDayMode string) ([]*database.DailyStat, error) {
	if in.Loc == nil {
		return nil, fmt.Errorf("chdash: daystate: input has no Loc")
	}
	if interval != "week" && interval != "month" {
		return nil, fmt.Errorf("chdash: daystate: series interval %q is neither \"week\" nor \"month\"", interval)
	}
	pin, err := c.pinDaystateDays(ctx, in.SiteID, in.Timezone, in.Loc, in.StartDate, in.EndDate, openDayMode, in.DataFloor)
	if err != nil {
		return nil, err
	}
	qctx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	series, err := c.mergeSeriesWeekMonth(qctx, in.SiteID, daystate.DateStrings(pin.days), pin.gens, interval, in.StartDate, in.EndDate, in.Loc)
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: series %s: %w", interval, err)
	}
	if err := c.applyImportedSeries(qctx, series, in, interval); err != nil {
		return nil, fmt.Errorf("chdash: daystate: %w", err)
	}
	return series, nil
}

// copyDailyStats returns a new slice of deep-copied rows (the pointer fields too, as the raw
// build allocates them per slice), nil for nil (the shared build's accessors preserve nilness,
// shared_build.go truncate).
func copyDailyStats(rows []*database.DailyStat) []*database.DailyStat {
	if rows == nil {
		return nil
	}
	out := make([]*database.DailyStat, len(rows))
	for i, r := range rows {
		cp := *r
		cp.Visits = copyPtr(r.Visits)
		cp.BounceRate = copyPtr(r.BounceRate)
		cp.AvgDuration = copyPtr(r.AvgDuration)
		cp.AvgScrollDepth = copyPtr(r.AvgScrollDepth)
		cp.AvgVisibleDuration = copyPtr(r.AvgVisibleDuration)
		out[i] = &cp
	}
	return out
}

func copyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// daystatePin is pinDaystateDays' answer: every requested site-local day, each one eligible from
// state, with its generation fixed ONCE (gens[i] belongs to days[i]) before any merge runs.
type daystatePin struct {
	days       []time.Time
	gens       []uint64
	snapshotAt time.Time
	verdicts   []DayVerdict
	// rows is the summed ds_meta.row_count (the events each day was built from) of the eligible
	// pinned days: the size estimate mergeDaystateDashboard chooses its dimension merge by
	// (daystateOnePassMaxRows), read with the pin at no extra cost.
	rows uint64
}

// pinDaystateDays is steps 1-3 of GetDashboardDaystate's algorithm, shared by every surface that
// answers a whole range from per-day state (the dashboard, and the Pages table since PULSE-236
// B1) so they cannot disagree about which days are servable or which generation a day is read
// at. It returns a *DaystateIneligibleError (ErrDaystateIneligible) naming every requested day
// that is not servable from state; the caller falls through to its raw path.
func (c *Client) pinDaystateDays(ctx context.Context, siteID, tz string, loc *time.Location, start, end time.Time, openDayMode string, floor time.Time) (*daystatePin, error) {
	if loc == nil {
		return nil, fmt.Errorf("chdash: daystate: no location")
	}
	_, wCommit, err := c.daystateWatermark(ctx)
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: watermark: %w", err)
	}
	if wCommit.IsZero() {
		// CDC has never flushed anything for this slot — nothing trustworthy to compare any
		// built_lsn against. Not an error: an idle/fresh slot is a normal boot state.
		return nil, &DaystateIneligibleError{NoWatermark: true}
	}
	pin, err := c.daystateDayPins(ctx, wCommit, siteID, tz, loc, start, end, openDayMode, floor)
	if err != nil {
		return nil, err
	}
	// 🔴 NO ON-DEMAND BUILD: any day that is not already eligible from state falls straight
	// through to ErrDaystateIneligible (PULSE-293, 05-10-2026: the read path's ClickHouse user is
	// readonly=2, so an on-demand build could never write; a day's state is maintained only by
	// the background builder).
	if unservable := unservableDays(pin.verdicts); len(unservable) > 0 {
		return nil, &DaystateIneligibleError{Days: unservable}
	}
	return pin, nil
}

// unservableDays is every verdict state cannot serve, in the order given.
func unservableDays(verdicts []DayVerdict) []DayVerdict {
	var out []DayVerdict
	for _, v := range verdicts {
		if !v.Eligible {
			out = append(out, v)
		}
	}
	return out
}

// daystateDayPins evaluates every requested site-local day against per-day state, given the CDC
// watermark commit time the caller has ALREADY read (design §4.2: the watermark is read before
// any day's meta, so every marker for a change committed at or before it is visible here — one
// watermark read may serve several sites' calls, as long as it precedes all of them). Unlike
// pinDaystateDays it does not fail on an ineligible day: verdicts[i].Eligible says which days
// state can serve, gens[i] is the pinned generation of each eligible day (0 for the others), and
// snapshotAt is the oldest eligible day's effective instant (the watermark when none is stale).
// The site list (PULSE-236 B5) reads the eligible days from state and counts the rest raw.
func (c *Client) daystateDayPins(ctx context.Context, wCommit time.Time, siteID, tz string, loc *time.Location, start, end time.Time, openDayMode string, floor time.Time) (*daystatePin, error) {
	if loc == nil {
		return nil, fmt.Errorf("chdash: daystate: no location")
	}
	now := time.Now()

	days := DaystateDays(start, end, loc)
	if len(days) == 0 {
		return nil, ErrDaystateIneligible
	}

	metas, err := c.DayStateMeta(ctx, siteID, days, tz)
	if err != nil {
		return nil, fmt.Errorf("chdash: daystate: meta: %w", err)
	}
	byDay := make(map[string]DayMeta, len(metas))
	for _, m := range metas {
		byDay[m.Day.Format("2006-01-02")] = m
	}

	nowLocal := now.In(loc)
	todayLocal := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)
	defHash := daystate.DefHash()

	// The site's first event, looked up only if some day has no state: a day before it holds no data. Read from
	// pulse.events, sorted by (site_id, timestamp), so it touches one granule per partition.
	var (
		firstLooked bool
		firstDay    time.Time
		anyEvent    bool
	)
	emptyDay := func(ctx context.Context, d, retentionFloor time.Time) (bool, error) {
		if beforeDataFloor(d, retentionFloor) {
			return true, nil
		}
		if !firstLooked {
			first, ok, err := c.siteFirstEvent(ctx, siteID)
			if err != nil {
				return false, fmt.Errorf("chdash: daystate: first event: %w", err)
			}
			firstLooked, anyEvent = true, ok
			if ok {
				l := first.In(loc)
				firstDay = time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
			}
		}
		return !anyEvent || d.Before(firstDay), nil
	}

	verdicts := make([]DayVerdict, len(days))
	for i, d := range days {
		isOpen := d.Equal(todayLocal)
		m, found := byDay[d.Format("2006-01-02")]
		m.Day = d
		m.Found = found
		// 🔴 A day built in the OTHER lsn domain than this reader's watermark cannot be judged by its
		// markers. Reading a WAL-LSN watermark (a pre-cut test fixture's), a day the builder built at a
		// nanosecond ingest watermark (1.7e18) is above every WAL-LSN marker, so it would read "clean"
		// forever while WAL-LSN rows land on it: it is stale instead (served within its freshness
		// bound, then raw). Reading the ingest watermark (production), a day built at a WAL LSN
		// compares correctly with both kinds of marker, so nothing changes there.
		m = judgeDayDomain(m, c.preCutWatermark != nil)
		v := evaluateDay(m, tz, defHash, isOpen, now, wCommit)
		if isOpen {
			v = resolveOpenDayVerdict(v, openDayMode)
		}
		// A closed day state cannot serve (no state, or state built under an older definition, a different timezone,
		// or stale) that holds no data anywhere (before the site's first event, or past its retention, where events
		// and state are purged together) is served as empty, pinned at generation 0, which no state row carries
		// (generations are build timestamps), so every merge reads nothing for it. Without this a long range or its
		// comparison reaching such a day was refused as a whole (17-11-2026,
		// an internal note). An unservable day on or after the first
		// event, inside retention, still refuses: that is a gap in state, never assumed empty. The open day is never
		// "before the data", and it is the day most often without state: it is skipped, so the first-event lookup runs
		// only when a CLOSED day cannot be served (the long-range case, rare otherwise).
		if !v.Eligible && !isOpen {
			empty, err := emptyDay(ctx, d, floor)
			if err != nil {
				return nil, err
			}
			if empty {
				v = DayVerdict{Day: d, Eligible: true, EffectiveAt: wCommit, Reason: "before_data"}
			}
		}
		verdicts[i] = v
	}

	// generations pins every eligible day's generation ONCE, here, before any merge statement
	// runs — the generation-atomicity fix: merge statements used to re-resolve "current" from
	// `ds_meta FINAL` each on its own, so a concurrent builder write could mix two generations of
	// one day across card groups in one response. Every merge binds these same (day, generation)
	// pairs (pinnedGenerations, merge.go), taken from the one DayStateMeta read above.
	snapshotAt := wCommit
	gens := make([]uint64, len(days))
	var rows uint64
	for i, v := range verdicts {
		if !v.Eligible {
			continue
		}
		if v.EffectiveAt.Before(snapshotAt) {
			snapshotAt = v.EffectiveAt
		}
		if v.Reason == "before_data" {
			continue // generation 0: nothing is read for a day without data, whatever state it may hold
		}
		if m, ok := byDay[days[i].Format("2006-01-02")]; ok {
			gens[i] = m.Generation
			rows += m.RowCount
		}
	}

	return &daystatePin{days: days, gens: gens, snapshotAt: snapshotAt, verdicts: verdicts, rows: rows}, nil
}

// boolToUint8 renders a Go bool as the UInt8 ClickHouse's {hide_unknown:UInt8} parameter expects
// — 0/1, never true/false text.
func boolToUint8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// rebindDaystateWallClock is rebindWallClock's twin (internal/database/stats.go, private to that
// package), for the day series' own `day` column ONLY — a bare ClickHouse `Date` (ds_total.day),
// which carries no time-of-day and so has no DST ambiguity: it is the site's wall-clock calendar
// day, stored as midnight UTC digits, by construction (build_sql.go's own `toDate(toStartOfDay(
// toTimeZone(timestamp, tz)))` — the exact convention stats.go's doc comment describes for
// Postgres's `timestamp WITHOUT TIME ZONE` columns). Reattaching loc without shifting those
// digits is the correct and only transform here. 🔴 Do NOT reach for this on ds_bucket.hour —
// that column carries the REAL zoned instant (build_sql.go's own doc comment on `raw`'s `hour`),
// and reinterpreting its UTC digits as local digits would shift every hour by the site's offset;
// mergeSeriesHour converts it with a plain `.In(loc)` instead. A second, local copy rather than
// exporting the private one, the same small-duplication call build_sql.go's own doc comments
// already make elsewhere in this codebase for the identical reason (no cross-package edge just
// to share three lines).
func rebindDaystateWallClock(t time.Time, loc *time.Location) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
}

// ─── Card-group merges (§4.1 read-path step 4) ─────────────────────────────────────────────────

// daystateMergeConcurrency bounds how many of mergeDaystateDashboard's ~19 independent card-group
// queries may be in flight at once (review finding: the shipped read path ran every one of them
// IN SEQUENCE, a cost every site pays on every request, not just the busiest). None of these
// statements share a connection or a TEMPORARY TABLE (unlike GetDashboardCH's own setup-stage
// sequence), so they need no pinning and are safe to fan out — bounded, rather than unbounded,
// because `pulse_dashboard`'s own `max_concurrent_queries_for_user` ceiling (16,
// Infra/Kubernetes/workloads/clickhouse/clickhouse.yaml) is shared across every concurrent
// dashboard request this client serves, not just one.
//
// 🔴 LOWERED 4 -> 2 (PULSE-293, 05-10-2026), re-measured after fixing MergeDimSQL's own join-
// direction regression (merge.go's doc comment): even the FIXED statement can still cost real
// memory on the estate's busiest site. Against a 350,000-value, Pareto-skewed (exponent 2.2)
// referrer fixture sized to this site's own measured 485k pageviews/day x 30 days
// (system.query_log.memory_usage, clickhouse/clickhouse-server:25.8.33.6): the FIXED statement
// used 682 MB for that one dimension's merge (down from the un-pruned statement's own 1,182 MB —
// a genuine ~42% reduction, not merely a smaller result set) — still over this comment's own
// 600 MB per-merge planning figure, so 4-way fan-out (4 x 682 MB ~= 2.73 GB) sits right at
// `pulse_dashboard`'s per-user cap (2.79 GiB, OvercommitTracker — the SAME cap the original,
// un-pruned statement hit in production at 4-way fan-out, PULSE-293's own motivating incident)
// with zero headroom for any OTHER concurrent request sharing that cap. 2-way fan-out
// (2 x 682 MB ~= 1.36 GB) leaves real headroom under it. Smaller fixtures stay comfortably
// cheap either way (a realistic 300k-value/~2.4M-pageview 5-day shape: 192 MB fixed vs 293 MB
// un-pruned; a 310-value long-tail fixture: both under 1 MB) — 2 costs this request a smaller
// critical-path win than 4 would, but the original 4-way choice was sized before this
// statement's own real cost was ever measured against a realistic long tail, and headroom under
// the cap that caused the incident this package exists to fix matters more than shaving the
// remaining difference off one request's wall-clock time.
//
// 🔑 THE COMMUNITY EDITION MERGES ONE CARD GROUP AT A TIME. Measured 11-12-2026 on its test server (2 CPUs, 4 GB,
// ClickHouse at half of it), a site with a year of 10,000 pageviews a day: a 12-month view's sixteen dimension merges
// used 740 MiB each on average and 930 MiB at most. Two at once, on top of ClickHouse's own baseline, crossed that
// server's memory limit: one statement failed with code 241, its partner was cancelled, and five of six such views
// answered 500. The same statements one at a time all succeeded, in the same 35 s, since each already runs on both of
// that server's CPUs (max_threads 2).
var daystateMergeConcurrency = mergeConcurrencyForEdition()

func mergeConcurrencyForEdition() int {
	if edition.IsCommunity() {
		return 1
	}
	return 2
}

// mergeDaystateDashboard runs every card group's merge statement — bounded-concurrently, see
// daystateMergeConcurrency — over days (already confirmed eligible by the caller) and assembles
// the result into the SAME *database.TodayDashboard shape GetDashboardCH produces —
// fillFromTodayDashboard (internal/api) copies either one onto a response identically. gens is
// GetDashboardDaystate's own pinned (day, generation) array, same length and order as days —
// every merge call below binds the SAME array, so no two card groups in one response can ever
// read two different generations of the same day REGARDLESS of how many run at once (see
// GetDashboardDaystate's own doc comment on `generations`: the pin happens once, before any of
// these goroutines starts, which is what makes concurrency here safe rather than merely fast).
// Every goroutine below writes to its OWN pre-declared variable or its OWN slot of a
// pre-sized slice/map — never a shared mutable field of `dash` itself — so nothing is assembled
// onto `dash` until AFTER g.Wait() returns with every result already resolved.
func (c *Client) mergeDaystateDashboard(ctx context.Context, in database.TodaySinglePassInput, pin *daystatePin) (*database.TodayDashboard, error) {
	gens := pin.gens
	dayStrings := daystate.DateStrings(pin.days)
	siteID := in.SiteID
	settings := func(c2 context.Context) context.Context {
		return withQuerySettings(c2, c.maxQueryMemoryBytes, c.maxQueryThreads)
	}

	dash := &database.TodayDashboard{}

	type dimResult struct {
		dim  database.DaystateDim
		rows []daystateDimRow
	}
	allDims := database.DaystateDims()
	dimResults := make([]dimResult, 0, len(allDims))
	for _, d := range allDims {
		if d.Key == "language" || d.Key == "language_group" {
			continue // assembled together, from their own two dedicated goroutines below
		}
		dimResults = append(dimResults, dimResult{dim: d})
	}

	var (
		h                       daystateHeadlineRow
		series                  []*database.DailyStat
		langRows, langGroupRows []daystateDimRow
		campaigns               []*database.CampaignStat
		goals                   []*database.GoalCountStat
		pathMu                  sync.Mutex
		pathRows                = make(map[string][]daystatePathRow, 3)
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(daystateMergeConcurrency)

	g.Go(func() error {
		var err error
		h, err = c.mergeHeadlineRow(settings(gctx), siteID, dayStrings, gens)
		if err != nil {
			return fmt.Errorf("headline: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		var err error
		switch in.Interval {
		case "hour":
			series, err = c.mergeSeriesHour(settings(gctx), siteID, dayStrings, gens, in.Loc, in.SeriesEnd)
		case "week", "month":
			// "All time" past a year (PUL-17): the chart's buckets merged from the SAME pinned
			// days as every card, never a day series labelled as weeks.
			series, err = c.mergeSeriesWeekMonth(settings(gctx), siteID, dayStrings, gens, in.Interval, in.StartDate, in.EndDate, in.Loc)
		default:
			series, err = c.mergeSeriesDay(settings(gctx), siteID, dayStrings, gens, in.Loc)
		}
		if err != nil {
			return fmt.Errorf("series: %w", err)
		}
		return nil
	})
	if daystateOnePass(pin) {
		// PULSE-335: every dimension in one statement (MergeAllDimsSQL's own doc comment).
		g.Go(func() error {
			byDim, err := c.mergeAllDims(gctx, siteID, dayStrings, gens, allDims, in.HideUnknownLocations, in.Limit, in.CountryLimit, in.Imported)
			if err != nil {
				return fmt.Errorf("dims: %w", err)
			}
			for i := range dimResults {
				dimResults[i].rows = byDim[dimResults[i].dim.Key]
			}
			langRows, langGroupRows = byDim["language"], byDim["language_group"]
			return nil
		})
	} else {
		for i := range dimResults {
			i, d := i, dimResults[i].dim
			g.Go(func() error {
				// mergeDim builds its own (possibly elevated, see daystateDimMergeMaxMemoryBytes)
				// settings context internally — gctx is passed raw, never pre-wrapped by `settings`.
				rows, err := c.mergeDim(gctx, siteID, dayStrings, gens, d.Key, d.Hide, in.HideUnknownLocations,
					daystateDimLimit(d.LimitParam, in.Limit, in.CountryLimit), mergeFor(in.Imported, d.Key))
				if err != nil {
					return fmt.Errorf("dim %s: %w", d.Key, err)
				}
				dimResults[i].rows = rows
				return nil
			})
		}
		g.Go(func() error {
			// "language" is merged WHOLE (dim_limit 0, no pruning), then truncated to in.Limit for
			// its own card like every other "$6" dim (truncateDimRows below). Its rows are also
			// every language group's members (assembleLanguageGroupsFromRows: Members and
			// LocaleCount), which the raw build fills from every language (today_single_pass.go's
			// "language_all" rows): a pruned set dropped a group's tail locales whenever pruning
			// cut them (PULSE-335). Languages are a few hundred values at most, so pruning saved
			// nothing worth that.
			rows, err := c.mergeDim(gctx, siteID, dayStrings, gens, "language", false, false, 0, mergeFor(in.Imported, "language"))
			if err != nil {
				return fmt.Errorf("dim language: %w", err)
			}
			langRows = rows
			return nil
		})
		g.Go(func() error {
			// "language_group" carries no limitParam at all (todaySinglePassDims' own entry) — every
			// group is always needed (assembleLanguageGroupsFromRows' own headline input, never
			// truncated by truncateDimRows either), so daystateDimLimit("", …) resolves to 0 and
			// MergeDimSQL's own doc comment explains why dim_limit=0 is the correct "merge everyone"
			// bind, not a special case this call site has to arrange.
			rows, err := c.mergeDim(gctx, siteID, dayStrings, gens, "language_group", false, false, daystateDimLimit("", in.Limit, in.CountryLimit), nil)
			if err != nil {
				return fmt.Errorf("dim language_group: %w", err)
			}
			langGroupRows = rows
			return nil
		})
	}
	for _, kind := range []string{"page", "entry", "exit"} {
		kind := kind
		g.Go(func() error {
			rows, err := c.mergePath(settings(gctx), siteID, dayStrings, gens, kind, uint32(in.Limit), mergeFor(in.Imported, daystate.ImportedPathFamily(kind)))
			if err != nil {
				return fmt.Errorf("path %s: %w", kind, err)
			}
			pathMu.Lock()
			pathRows[kind] = rows
			pathMu.Unlock()
			return nil
		})
	}
	g.Go(func() error {
		rows, err := c.mergeCampaigns(settings(gctx), siteID, dayStrings, gens, uint32(in.Limit), mergeFor(in.Imported, "campaign"))
		if err != nil {
			return fmt.Errorf("campaigns: %w", err)
		}
		campaigns = rows
		return nil
	})
	g.Go(func() error {
		rows, err := c.mergeGoals(settings(gctx), siteID, dayStrings, gens, uint32(in.GoalsLimit), mergeFor(in.Imported, database.ImportedEventsFamily))
		if err != nil {
			return fmt.Errorf("goals: %w", err)
		}
		goals = rows
		return nil
	})

	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("chdash: daystate: %w", err)
	}

	// ─── Assembly: every value above is already fully resolved — no concurrency needed, and
	// nothing here issues a ClickHouse call, so there is no benefit to doing it any other way.
	dash.Stats = statsFromHeadline(h)
	dash.ScrollDepth = &database.ScrollDepthDistribution{
		Scroll25: int(h.Scroll25), Scroll50: int(h.Scroll50), Scroll75: int(h.Scroll75),
		Scroll100: int(h.Scroll100), TotalSessions: int(h.ScrollSessions),
	}
	dash.DailyStats = series

	for i := range dimResults {
		rows := truncateDimRows(dimResults[i].rows, dimResults[i].dim.LimitParam, in.Limit, in.CountryLimit)
		assignDimRows(dash, dimResults[i].dim.Key, rows)
	}
	assignDimRows(dash, "language", truncateDimRows(langRows, "$6", in.Limit, in.CountryLimit))
	dash.LanguageGroups = assembleLanguageGroupsFromRows(langGroupRows, langRows, in.Limit)

	for _, kind := range []string{"page", "entry", "exit"} {
		assignPathRows(dash, kind, pathRows[kind], in.Limit)
	}

	dash.Campaigns = campaigns
	dash.GoalCounts = goals

	return dash, nil
}

// ─── Headline ───────────────────────────────────────────────────────────────────────────────────

type daystateHeadlineRow struct {
	Pageviews, Visitors, BounceVisits, Visits, DurationMeasured int64
	BounceRate, AvgDuration, AvgScrollDepth, AvgVisibleDuration sql.NullFloat64
	Scroll25, Scroll50, Scroll75, Scroll100, ScrollSessions     int64
}

// statsFromHeadline maps one merged headline row onto the headline card: the single mapping both
// the full merge (mergeDaystateDashboard) and the headline-only read (GetStatsDaystate) use.
// Visits and MeasuredVisits are both the merged visit count, as the raw build's own headline
// fills them.
func statsFromHeadline(h daystateHeadlineRow) *database.Stats {
	return &database.Stats{
		Pageviews: int(h.Pageviews), Visitors: int(h.Visitors),
		BounceRate: nullFloatToPtr(h.BounceRate), AvgDuration: nullFloatToPtr(h.AvgDuration),
		AvgScrollDepth: nullFloatToPtr(h.AvgScrollDepth), AvgVisibleDuration: nullFloatToPtr(h.AvgVisibleDuration),
		BounceVisits: int(h.BounceVisits), DurationMeasuredVisits: int(h.DurationMeasured),
		Visits: int(h.Visits), MeasuredVisits: int(h.Visits),
	}
}

func (c *Client) mergeHeadlineRow(ctx context.Context, siteID string, days []string, gens []uint64) (daystateHeadlineRow, error) {
	var r daystateHeadlineRow
	row := c.db.QueryRowContext(ctx, daystate.MergeHeadlineSQL(),
		clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens))
	if err := row.Scan(&r.Pageviews, &r.Visitors, &r.BounceVisits, &r.Visits, &r.BounceRate,
		&r.AvgDuration, &r.DurationMeasured, &r.AvgScrollDepth, &r.AvgVisibleDuration,
		&r.Scroll25, &r.Scroll50, &r.Scroll75, &r.Scroll100, &r.ScrollSessions); err != nil {
		return daystateHeadlineRow{}, err
	}
	return r, nil
}

// ─── Series ─────────────────────────────────────────────────────────────────────────────────────

// mergeSeriesDay runs MergeSeriesDaySQL and then ZERO-FILLS any requested day the query
// returned no row for. A calendar day with genuinely zero qualifying events never gets an
// INSERT at build time — MergeSeriesDaySQL's own `agg` CTE is a GROUP BY over `cur` with no
// calendar grid to LEFT JOIN against (unlike the live single-pass engine's day_grid/s_day_out
// CTEs, today_single_pass_ch_sql.go), so such a day is simply ABSENT from the rows, not present
// with zeros. Backfilling it here, in Go, against the caller-supplied `days` list — rather than
// adding a grid to the SQL — needs no new CTE and cannot itself disagree with the oracle on
// which days exist (the `days` list IS the oracle's own day_grid input). The zero-filled row
// uses the exact shape the live engine already gives a zero-traffic day:
// Pageviews/Visitors 0, every ratio left nil (CLAUDE.md's "no disappearing charts" rule).
func (c *Client) mergeSeriesDay(ctx context.Context, siteID string, days []string, gens []uint64, loc *time.Location) ([]*database.DailyStat, error) {
	rows, err := c.db.QueryContext(ctx, daystate.MergeSeriesDaySQL(),
		clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byDay := make(map[string]*database.DailyStat, len(days))
	for rows.Next() {
		var d time.Time
		var pageviews, visitors int64
		var visits sql.NullInt64
		var bounceRate, avgDuration, avgScroll, avgVisible sql.NullFloat64
		if err := rows.Scan(&d, &pageviews, &visitors, &visits, &bounceRate, &avgDuration, &avgScroll, &avgVisible); err != nil {
			return nil, err
		}
		stat := &database.DailyStat{
			Date: rebindDaystateWallClock(d, loc), Pageviews: int(pageviews), Visitors: int(visitors),
			Visits: nullInt64ToIntPtr(visits), BounceRate: nullFloatToPtr(bounceRate), AvgDuration: nullFloatToPtr(avgDuration),
			AvgScrollDepth: nullFloatToPtr(avgScroll), AvgVisibleDuration: nullFloatToPtr(avgVisible),
		}
		byDay[d.Format("2006-01-02")] = stat
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*database.DailyStat, 0, len(days))
	for _, ds := range days {
		if stat, ok := byDay[ds]; ok {
			out = append(out, stat)
			continue
		}
		day, perr := time.ParseInLocation("2006-01-02", ds, loc)
		if perr != nil {
			return nil, fmt.Errorf("chdash: daystate: parse day %q: %w", ds, perr)
		}
		out = append(out, &database.DailyStat{Date: day})
	}
	return out, nil
}

// weekMonthBucketStart returns t's own bucket boundary in loc: the ISO (Monday-anchored) week
// start for "week" — the same convention Postgres's DATE_TRUNC('week', ...) uses, rollup_
// timeseries.go's own doc comment — or the first of the month for "month". Always a site-local
// midnight, matching ds_total.day's own Date semantics (a calendar date, not an instant).
func weekMonthBucketStart(t time.Time, interval string, loc *time.Location) time.Time {
	t = t.In(loc)
	if interval == "month" {
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc)
	}
	// time.Weekday: Sunday=0 .. Saturday=6. ISO's Monday-first ordinal is (weekday+6)%7.
	daysSinceMonday := (int(t.Weekday()) + 6) % 7
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -daysSinceMonday)
}

// weekMonthBucketNext steps one bucket forward from bucketStart (itself a bucket boundary,
// weekMonthBucketStart's own return shape) — a calendar step (AddDate), never a fixed duration,
// so it crosses a DST transition correctly (a "+1 week" that spans a spring-forward/fall-back
// still lands on the following Monday's real local midnight, not 7×24h of absolute time later).
func weekMonthBucketNext(bucketStart time.Time, interval string) time.Time {
	if interval == "month" {
		return bucketStart.AddDate(0, 1, 0)
	}
	return bucketStart.AddDate(0, 0, 7)
}

// mergeSeriesWeekMonth runs MergeSeriesWeekSQL/MergeSeriesMonthSQL and ZERO-FILLS every bucket
// the query returned no row for — mergeSeriesDay's own doc comment's reasoning, one level up: a
// bucket every one of whose pinned days had genuinely zero qualifying events is simply ABSENT
// from agg's rows (no calendar grid in the SQL), not present with zeros. The expected bucket set
// is generated here in Go from [start, end] itself (weekMonthBucketStart/Next), the same
// bucket_series a raw Postgres branch would generate with generate_series — capped at
// min(end, now()), rollupWeekMonthNative's own "LEAST($3, NOW())" rule, so a range reaching into
// the future never manufactures a bucket for a week/month that has not started yet.
func (c *Client) mergeSeriesWeekMonth(ctx context.Context, siteID string, days []string, gens []uint64, interval string, start, end time.Time, loc *time.Location) ([]*database.DailyStat, error) {
	stmt := daystate.MergeSeriesWeekSQL()
	if interval == "month" {
		stmt = daystate.MergeSeriesMonthSQL()
	}
	rows, err := c.db.QueryContext(ctx, stmt,
		clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byBucket := make(map[string]*database.DailyStat, len(days))
	for rows.Next() {
		var b time.Time
		var pageviews, visitors int64
		var visits sql.NullInt64
		var bounceRate, avgDuration, avgScroll, avgVisible sql.NullFloat64
		if err := rows.Scan(&b, &pageviews, &visitors, &visits, &bounceRate, &avgDuration, &avgScroll, &avgVisible); err != nil {
			return nil, err
		}
		stat := &database.DailyStat{
			Date: rebindDaystateWallClock(b, loc), Pageviews: int(pageviews), Visitors: int(visitors),
			Visits: nullInt64ToIntPtr(visits), BounceRate: nullFloatToPtr(bounceRate), AvgDuration: nullFloatToPtr(avgDuration),
			AvgScrollDepth: nullFloatToPtr(avgScroll), AvgVisibleDuration: nullFloatToPtr(avgVisible),
		}
		byBucket[b.Format("2006-01-02")] = stat
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	effectiveEnd := end
	if now := time.Now(); now.Before(effectiveEnd) {
		effectiveEnd = now
	}
	last := weekMonthBucketStart(effectiveEnd, interval, loc)
	out := []*database.DailyStat{}
	for bucket := weekMonthBucketStart(start, interval, loc); !bucket.After(last); bucket = weekMonthBucketNext(bucket, interval) {
		if stat, ok := byBucket[bucket.Format("2006-01-02")]; ok {
			out = append(out, stat)
			continue
		}
		out = append(out, &database.DailyStat{Date: bucket})
	}
	return out, nil
}

// mergeSeriesHour is mergeSeriesDay's hourly twin, same zero-fill reasoning (ds_bucket's own
// InsertBucketSQL is also a bare GROUP BY day, bucket with no hour grid — insert_sql.go).
// ds_bucket.hour carries the REAL zoned instant (build_sql.go's own doc comment — NOT the
// wall-clock-digits-reparsed-as-UTC trick this function used to assume), so the grid here walks
// REAL one-hour steps of absolute time from one local midnight to the next, in Go, rather than
// enumerating wall-clock hours 0-23: a short (spring-forward) day's local midnights are 23 real
// hours apart and a long (fall-back) day's are 25, so the loop below naturally produces exactly
// that many slots with no DST special-casing, the same way today_single_pass_ch_sql.go's own
// `hour_grid` CTE gets its row count from `dateDiff('hour', ...)` between two local midnights.
// Matching key is the real absolute instant (UTC, nanosecond-exact) — NEVER a formatted
// wall-clock string, which would incorrectly collapse a fall-back day's two real, 1-hour-apart
// instants that share one local hour label into a single slot.
func (c *Client) mergeSeriesHour(ctx context.Context, siteID string, days []string, gens []uint64, loc *time.Location, seriesEnd time.Time) ([]*database.DailyStat, error) {
	rows, err := c.db.QueryContext(ctx, daystate.MergeSeriesHourSQL(),
		clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byHour := make(map[int64]*database.DailyStat)
	for rows.Next() {
		var hour time.Time
		var pageviews, visitors int64
		var visits sql.NullInt64
		var bounceRate, avgDuration, avgScroll, avgVisible sql.NullFloat64
		if err := rows.Scan(&hour, &pageviews, &visitors, &visits, &bounceRate, &avgDuration, &avgScroll, &avgVisible); err != nil {
			return nil, err
		}
		stat := &database.DailyStat{
			Date: hour.In(loc), Pageviews: int(pageviews), Visitors: int(visitors),
			Visits: nullInt64ToIntPtr(visits), BounceRate: nullFloatToPtr(bounceRate), AvgDuration: nullFloatToPtr(avgDuration),
			AvgScrollDepth: nullFloatToPtr(avgScroll), AvgVisibleDuration: nullFloatToPtr(avgVisible),
		}
		byHour[hour.UTC().UnixNano()] = stat
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The grid stops at seriesEnd's own hour, as the raw build's hour_grid does
	// (toStartOfHour(least(end_date, series_end)), today_single_pass_ch_sql.go): an hour that has
	// not started yet is not a zero-traffic hour, and a chart of today must not fall to zero for
	// the rest of the day. A zero seriesEnd (no caller bound) keeps every hour of every day.
	// The bound is seriesEnd's LOCAL hour start (toStartOfHour in the site's zone, as the raw
	// build computes it), taken by subtracting the local minutes and seconds from the instant
	// itself: never time.Truncate, which truncates absolute time and would cut a half-hour-offset
	// zone's current hour (Asia/Kolkata at 10:15 local truncates to 09:30 local), and never
	// time.Date(…, hour, …), which resolves a DST fall-back night's repeated hour to its first.
	var lastHour time.Time
	if !seriesEnd.IsZero() {
		le := seriesEnd.In(loc)
		lastHour = seriesEnd.Add(-(time.Duration(le.Minute())*time.Minute + time.Duration(le.Second())*time.Second + time.Duration(le.Nanosecond())))
	}
	out := make([]*database.DailyStat, 0, len(days)*24)
	for _, ds := range days {
		day, perr := time.ParseInLocation("2006-01-02", ds, loc)
		if perr != nil {
			return nil, fmt.Errorf("chdash: daystate: parse day %q: %w", ds, perr)
		}
		// dayStart/dayEnd are this day's own local midnight and the NEXT one — real absolute
		// instants that are 23h apart on a spring-forward day, 25h on a fall-back day, 24h
		// otherwise. Stepping by a real hour of absolute time from one to the other (never by
		// enumerating wall-clock hour-of-day digits) produces exactly that many slots with no
		// DST special-casing, and each slot's instant is itself the matching key into byHour —
		// so two slots that happen to display the same local hour on a fall-back day (distinct
		// instants, one hour apart) still appear as two separate, independently zero-filled rows.
		dayStart := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
		dayEnd := dayStart.AddDate(0, 0, 1)
		for t := dayStart; t.Before(dayEnd); t = t.Add(time.Hour) {
			if !lastHour.IsZero() && t.After(lastHour) {
				break
			}
			if stat, ok := byHour[t.UTC().UnixNano()]; ok {
				out = append(out, stat)
				continue
			}
			out = append(out, &database.DailyStat{Date: t})
		}
	}
	return out, nil
}

func nullInt64ToIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func nullFloatToPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

// ─── Standard dimensions ────────────────────────────────────────────────────────────────────────

type daystateDimRow struct {
	Value, Parent           string
	Pageviews, Visitors     int64
	BounceRate, AvgDuration *float64
	// Sources is the row's presence flags on a merged read (PUL-17), the zero value otherwise.
	Sources database.RowSources
}

// daystateDimLimit resolves a DaystateDim's LimitParam to the bound {dim_limit:UInt32} MergeDimSQL
// prunes against — the SAME resolution truncateDimRows already does read-side (limitParam "$6" ->
// the dashboard's own Limit, "$7" -> CountryLimit, "" -> 0, MergeDimSQL's own doc comment on why
// 0 is "prune nothing" rather than a special case). A negative or zero limit/countryLimit (should
// never happen — both are always-positive dashboard inputs, defensive only) also resolves to 0:
// ClickHouse's LIMIT 0 against the cheap candidate list then empties `topk`, `thresh` falls back
// to its own coalesce(…, 0), and the final filter admits everyone — exactly today's unpruned
// behaviour, never a request that returns fewer rows than it would have before this change.
func daystateDimLimit(limitParam string, limit, countryLimit int) uint32 {
	var n int
	switch limitParam {
	case "$6":
		n = limit
	case "$7":
		n = countryLimit
	default:
		n = 0
	}
	if n < 0 {
		n = 0
	}
	return uint32(n)
}

func (c *Client) mergeDim(ctx context.Context, siteID string, days []string, gens []uint64, dimKey string, hide, hideUnknownFlag bool, dimLimit uint32, imp *database.ImportedMerge) ([]daystateDimRow, error) {
	settingsCtx := withQuerySettings(ctx, c.daystateDimMergeMaxMemoryBytes(), c.maxQueryThreads)
	query := daystate.MergeDimSQL(dimKey, hide)
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens),
		clickhouse.Named("hide_unknown", boolToUint8(hideUnknownFlag)), clickhouse.Named("dim_limit", dimLimit)}
	if imp != nil {
		// * PUL-17: the dimension merges the request's imported rows (daystate.MergeDimImportedSQL).
		query = daystate.MergeDimImportedSQL(dimKey, hide)
		args = append(args, importedMergeParams(imp)...)
	}
	rows, err := c.db.QueryContext(settingsCtx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []daystateDimRow
	for rows.Next() {
		var r daystateDimRow
		var pageviews, visitors int64
		var bounceRate, avgDuration sql.NullFloat64
		dest := []any{&r.Value, &r.Parent, &pageviews, &visitors, &bounceRate, &avgDuration}
		var noNative, hasImported uint8
		if imp != nil {
			dest = append(dest, &noNative, &hasImported)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		r.Sources = database.RowSources{NoNative: noNative == 1, Imported: hasImported == 1}
		r.Pageviews, r.Visitors = pageviews, visitors
		r.BounceRate, r.AvgDuration = nullFloatToPtr(bounceRate), nullFloatToPtr(avgDuration)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// §4.1/§2.2: MergeDimSQL's own ORDER BY ("visitors DESC, pageviews DESC") has no tie-break —
	// the live single-pass engine's identical card additionally orders by `value` (and `parent`
	// for city/region: today_single_pass_ch_sql.go's own `keys` variable), via `row_number() OVER
	// (ORDER BY visitors DESC, pageviews DESC, <keys>)`. A stable sort here reproduces that
	// deterministically rather than leaving a tie's order to whatever ClickHouse's own
	// unspecified tie order happens to be today.
	sortDimRows(out)
	return out, nil
}

// sortDimRows is mergeDim's re-sort: visitors DESC, pageviews DESC, value, parent.
func sortDimRows(out []daystateDimRow) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Visitors != out[j].Visitors {
			return out[i].Visitors > out[j].Visitors
		}
		if out[i].Pageviews != out[j].Pageviews {
			return out[i].Pageviews > out[j].Pageviews
		}
		if out[i].Value != out[j].Value {
			return out[i].Value < out[j].Value
		}
		return out[i].Parent < out[j].Parent
	})
}

// daystateOnePassMaxRows is the largest range, in the pinned days' summed ds_meta.row_count (the
// events each day was built from), mergeDaystateDashboard answers with the one-pass dimension
// merge (MergeAllDimsSQL); a larger range keeps the per-dimension pruned merge (MergeDimSQL), whose
// memory does not grow with every value's state at once. Measured on production 07-10-2026 (the
// largest site): one closed day, ~425,000 events, 171 MiB; seven days, ~2.4 million events,
// 893 MiB, both ~0.37-0.41 KiB per event. One million events is ~400 MiB, inside the 600 MB
// per-merge planning figure daystateMergeConcurrency's own doc comment sizes against, and under
// max_bytes_before_external_group_by (half of daystateDimMergeMaxMemoryBytes), so an
// underestimate spills to disk rather than failing. A variable only so a test can force either
// path.
//
// 3,500,000 since PULSE-350 (pulse-backend#1086): a week of the largest site is ~2.75-2.95 million
// events, so at 1,000,000 its 7-day view ran twelve per-dimension statements (~2.3 CPU-s each,
// ~27 CPU-s, 12.95 s measured for the dashboard at 14:41 UTC 07-10-2026). Measured read-only on
// production the same afternoon, the one-pass statement over that exact week (2.75 million events,
// 521,275 state rows) under pulse_dashboard's own limits: 4.4-5.8 s, 566-580 MiB, 6.2 CPU-s, no
// GROUP BY spill at 2 threads (3.3 s, 565-687 MiB at 4). The 893 MiB above was the same shape
// under the default user's settings. At 3.5 million events the projection is ~720-880 MiB, inside
// daystateDimMergeMaxMemoryCeilingBytes (1.45 GB), and past half of it the GROUP BY spills rather
// than fails; a 30-day range of the largest site (~12 million) keeps the per-dimension merge.
var daystateOnePassMaxRows uint64 = 3_500_000

// SetDaystateOnePassMaxRows replaces daystateOnePassMaxRows and returns a function restoring the
// previous value — test-only (the equivalence suites in internal/analytics/daystate force each
// dimension path over the same fixture); no production caller.
func SetDaystateOnePassMaxRows(n uint64) (restore func()) {
	prev := daystateOnePassMaxRows
	daystateOnePassMaxRows = n
	return func() { daystateOnePassMaxRows = prev }
}

// daystateOnePass reports whether pin's range is small enough for the one-pass dimension merge.
func daystateOnePass(pin *daystatePin) bool {
	return pin.rows <= daystateOnePassMaxRows
}

// mergeAllDims runs MergeAllDimsSQL for every dimension in dims (database.DaystateDims) and
// returns each dimension's rows keyed by dimension, in mergeDim's order (the same stable re-sort),
// so the caller's truncateDimRows / assignDimRows / assembleLanguageGroupsFromRows see exactly
// what the per-dimension merge gives them. "$6" dimensions are cut at limit and "$7" at
// countryLimit in SQL; "language" is NOT cut although its LimitParam is "$6", because its rows
// are every language group's members too (the per-dimension path merges it whole for the same
// reason); "channel" and "language_group" carry no LimitParam and are never cut.
func (c *Client) mergeAllDims(ctx context.Context, siteID string, days []string, gens []uint64, dims []database.DaystateDim, hideUnknownFlag bool, limit, countryLimit int, imp *database.ImportedMerge) (map[string][]daystateDimRow, error) {
	limitDims, countryDims, hideDims, parentHideDims := []string{}, []string{}, []string{}, []string{}
	for _, d := range dims {
		switch {
		case d.Key == "language":
		case d.LimitParam == "$6":
			limitDims = append(limitDims, d.Key)
		case d.LimitParam == "$7":
			countryDims = append(countryDims, d.Key)
		}
		if d.Hide {
			hideDims = append(hideDims, d.Key)
			if d.ParentCol != "" {
				parentHideDims = append(parentHideDims, d.Key)
			}
		}
	}
	settingsCtx := withQuerySettings(ctx, c.daystateDimMergeMaxMemoryBytes(), c.maxQueryThreads)
	query := daystate.MergeAllDimsSQL()
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens),
		clickhouse.Named("hide_unknown", boolToUint8(hideUnknownFlag)),
		clickhouse.Named("hide_dims", hideDims), clickhouse.Named("parent_hide_dims", parentHideDims),
		clickhouse.Named("limit_dims", limitDims), clickhouse.Named("dim_limit", daystateDimLimit("$6", limit, countryLimit)),
		clickhouse.Named("country_dims", countryDims), clickhouse.Named("country_limit", daystateDimLimit("$7", limit, countryLimit))}
	if imp != nil {
		// * PUL-17: every merging dimension's imported rows join the one pass
		// * (daystate.MergeAllDimsImportedSQL); the others read exactly MergeAllDimsSQL's numbers.
		query = daystate.MergeAllDimsImportedSQL()
		args = append(args, importedMergeParams(imp)...)
	}
	rows, err := c.db.QueryContext(settingsCtx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]daystateDimRow, len(dims))
	for rows.Next() {
		var dim string
		var r daystateDimRow
		var bounceRate, avgDuration sql.NullFloat64
		dest := []any{&dim, &r.Value, &r.Parent, &r.Pageviews, &r.Visitors, &bounceRate, &avgDuration}
		var noNative, hasImported uint8
		if imp != nil {
			dest = append(dest, &noNative, &hasImported)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		r.Sources = database.RowSources{NoNative: noNative == 1, Imported: hasImported == 1}
		r.BounceRate, r.AvgDuration = nullFloatToPtr(bounceRate), nullFloatToPtr(avgDuration)
		out[dim] = append(out[dim], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for dim := range out {
		sortDimRows(out[dim])
	}
	return out, nil
}

// truncateDimRows applies the SAME per-dim display limit the live single-pass engine's own
// `WHERE rn <= {limit_n|country_limit}` clause does, read-side (MergeDimSQL itself returns every
// value, unlimited — design §2.2's own "merge all values… then hide_unknown and limits"):
// limitParam "$6" -> limit (the dashboard's ordinary Limit), "$7" -> countryLimit (always 250 in
// production), "" -> no truncation at all (channel, language_group — exactly the two keys
// todaySinglePassDims gives no limitParam, so the live engine never truncates them either).
func truncateDimRows(rows []daystateDimRow, limitParam string, limit, countryLimit int) []daystateDimRow {
	var n int
	switch limitParam {
	case "$6":
		n = limit
	case "$7":
		n = countryLimit
	default:
		return rows
	}
	if n <= 0 || len(rows) <= n {
		return rows
	}
	return rows[:n]
}

// assignDimRows copies rows onto dash's field for dimKey — the read-path's twin of
// scanTodaySinglePass's own `switch r.card` (today_single_pass.go), one case per standard
// dimension, same field names, same (value, parent)->(Field, Country) mapping for city/region.
func assignDimRows(dash *database.TodayDashboard, dimKey string, rows []daystateDimRow) {
	switch dimKey {
	case "referrer":
		for _, r := range rows {
			dash.TopReferrers = append(dash.TopReferrers, &database.TopReferrer{
				Referrer: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "channel":
		for _, r := range rows {
			dash.Channels = append(dash.Channels, &database.ChannelStat{
				Channel: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "country":
		for _, r := range rows {
			dash.Countries = append(dash.Countries, &database.CountryStat{
				Country: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "city":
		for _, r := range rows {
			dash.Cities = append(dash.Cities, &database.CityStat{
				City: r.Value, Country: r.Parent, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "region":
		for _, r := range rows {
			dash.Regions = append(dash.Regions, &database.RegionStat{
				Region: r.Value, Country: r.Parent, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "language":
		for _, r := range rows {
			dash.Languages = append(dash.Languages, &database.LanguageStat{
				Language: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "timezone":
		for _, r := range rows {
			dash.Timezones = append(dash.Timezones, &database.TimezoneStat{
				Timezone: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration,
			})
		}
	case "browser":
		for _, r := range rows {
			dash.Browsers = append(dash.Browsers, &database.BrowserStat{
				Browser: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "os":
		for _, r := range rows {
			dash.OS = append(dash.OS, &database.OSStat{
				OS: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "device":
		for _, r := range rows {
			dash.Devices = append(dash.Devices, &database.DeviceStat{
				Device: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	case "screen_resolution":
		for _, r := range rows {
			dash.ScreenResolutions = append(dash.ScreenResolutions, &database.ScreenResolutionStat{
				ScreenResolution: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate: r.BounceRate, AvgDuration: r.AvgDuration, Sources: r.Sources,
			})
		}
	}
}

// assembleLanguageGroupsFromRows adapts daystateDimRow slices onto database.AssembleLanguageGroups'
// own typed inputs — groupRows is the UNTRUNCATED dim='language_group' merge, memberRows the
// UNTRUNCATED dim='language' merge (reused for Members/FlagRegion only, never a group's own
// numbers — see daystate_language_groups_export.go's own doc comment).
func assembleLanguageGroupsFromRows(groupRows, memberRows []daystateDimRow, limit int) []*database.LanguageGroupStat {
	headline := make([]database.LanguageGroupHeadlineRow, 0, len(groupRows))
	for _, r := range groupRows {
		headline = append(headline, database.LanguageGroupHeadlineRow{
			Key: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
			BounceRate: r.BounceRate, AvgDuration: r.AvgDuration,
		})
	}
	members := make([]database.LanguageGroupMemberRow, 0, len(memberRows))
	for _, r := range memberRows {
		members = append(members, database.LanguageGroupMemberRow{
			Tag: r.Value, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
		})
	}
	return database.AssembleLanguageGroups(headline, members, limit)
}

// ─── Pages / entry / exit ───────────────────────────────────────────────────────────────────────

type daystatePathRow struct {
	Path                            string
	Pageviews, Visits, BounceVisits int64
	DurationSum                     float64
	DurationMeasured, Visitors      int64
	// NativeVisits is the native visit count a page's bounce rate divides by: Visits on a native
	// read, Visits minus the imported sessions on a merged one (imported visits never enter a
	// rate, D2). Sources is the row's presence flags on a merged read (PUL-17).
	NativeVisits int64
	Sources      database.RowSources
}

func (c *Client) mergePath(ctx context.Context, siteID string, days []string, gens []uint64, kind string, limitN uint32, imp *database.ImportedMerge) ([]daystatePathRow, error) {
	query := daystate.MergePathSQL(kind)
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens), clickhouse.Named("limit_n", limitN)}
	if imp != nil {
		query = daystate.MergePathImportedSQL(kind)
		args = append(args, importedMergeParams(imp)...)
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []daystatePathRow
	for rows.Next() {
		var r daystatePathRow
		if imp == nil {
			if err := rows.Scan(&r.Path, &r.Pageviews, &r.Visits, &r.BounceVisits, &r.DurationSum, &r.DurationMeasured, &r.Visitors); err != nil {
				return nil, err
			}
			r.NativeVisits = r.Visits
		} else {
			var noNative, hasImported uint8
			if err := rows.Scan(&r.Path, &r.Pageviews, &r.Visits, &r.BounceVisits, &r.DurationSum, &r.DurationMeasured, &r.NativeVisits,
				&r.Visitors, &noNative, &hasImported); err != nil {
				return nil, err
			}
			r.Sources = database.RowSources{NoNative: noNative == 1, Imported: hasImported == 1}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// assignPathRows reproduces today_single_pass_ch_sql.go's own final tie-break and truncation for
// the three path cards. "page" ranks by pageviews, with visitors as the live engine's OWN second
// tie-break before path (`ORDER BY pageviews DESC, visitors DESC, path`) — one key MergePathSQL's
// own ORDER BY (`pageviews DESC, path`) does not carry, so it is re-applied here; MergePathSQL's
// candidate-selection phase already guarantees every row that COULD outrank a kept one under this
// fuller order is present in rows (every tie on the ranking column at the cutoff is included,
// never just N of them — see MergePathSQL's own doc comment), so re-sorting the returned superset
// and truncating here is exact, not an approximation. "entry"/"exit" rank by visits only
// (`visits DESC, path`), which MergePathSQL's own ORDER BY already matches exactly — no
// additional key needed, only the final truncation to limit.
//
// 🔴 Field-naming trap, inherited unchanged from today_single_pass.go's own scan (and therefore
// from the frontend contract both engines already ship): for "entry"/"exit", TopPage.Pageviews
// holds the VISITS count, never pageviews, and BounceRate/AvgDuration are left nil — entry/exit
// carry no pageview or duration signal at all (design §2.2 row 4-5, "per path: visits" only).
func assignPathRows(dash *database.TodayDashboard, kind string, rows []daystatePathRow, limit int) {
	switch kind {
	case "page":
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Pageviews != rows[j].Pageviews {
				return rows[i].Pageviews > rows[j].Pageviews
			}
			if rows[i].Visitors != rows[j].Visitors {
				return rows[i].Visitors > rows[j].Visitors
			}
			return rows[i].Path < rows[j].Path
		})
		if limit > 0 && len(rows) > limit {
			rows = rows[:limit]
		}
		for _, r := range rows {
			dash.TopPages = append(dash.TopPages, &database.TopPage{
				Path: r.Path, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors),
				BounceRate:  ratioPtr(r.BounceVisits, r.NativeVisits, 100),
				AvgDuration: divPtr(r.DurationSum, r.DurationMeasured),
				Sources:     r.Sources,
			})
		}
	case "entry", "exit":
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Visits != rows[j].Visits {
				return rows[i].Visits > rows[j].Visits
			}
			return rows[i].Path < rows[j].Path
		})
		if limit > 0 && len(rows) > limit {
			rows = rows[:limit]
		}
		dest := &dash.EntryPages
		if kind == "exit" {
			dest = &dash.ExitPages
		}
		for _, r := range rows {
			*dest = append(*dest, &database.TopPage{Path: r.Path, Pageviews: int(r.Visits), Visitors: int(r.Visitors), Sources: r.Sources})
		}
	}
}

// ratioPtr/divPtr compute the SAME nullIf-style ratios the merge SQL computes server-side
// (MergeHeadlineSQL/MergeDimSQL), client-side — MergePathSQL returns only the raw additive
// components (bounce_visits, visits, duration_sum, duration_measured_visits) for "page", because
// a per-path bounce_rate/avg_duration is meaningful only AFTER the candidate-only visitor merge
// this function's caller has already performed; a zero denominator reads as NULL, never a
// fabricated rate.
func ratioPtr(numerator, denominator int64, scale float64) *float64 {
	if denominator == 0 {
		return nil
	}
	v := float64(numerator) / float64(denominator) * scale
	return &v
}

func divPtr(numerator float64, denominator int64) *float64 {
	if denominator == 0 {
		return nil
	}
	v := numerator / float64(denominator)
	return &v
}

// ─── Campaigns ──────────────────────────────────────────────────────────────────────────────────

func (c *Client) mergeCampaigns(ctx context.Context, siteID string, days []string, gens []uint64, limitN uint32, imp *database.ImportedMerge) ([]*database.CampaignStat, error) {
	query := daystate.MergeCampaignsSQL()
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens), clickhouse.Named("limit_n", limitN)}
	if imp != nil {
		query = daystate.MergeCampaignsImportedSQL()
		args = append(args, importedMergeParams(imp)...)
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*database.CampaignStat
	for rows.Next() {
		var source, medium, campaign, term, content string
		var visitors, pageviews int64
		var bounceRate, avgDuration sql.NullFloat64
		dest := []any{&source, &medium, &campaign, &term, &content, &visitors, &pageviews, &bounceRate, &avgDuration}
		var noNative, hasImported uint8
		if imp != nil {
			dest = append(dest, &noNative, &hasImported)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, &database.CampaignStat{
			Source: source, Medium: medium, Campaign: campaign, Term: term, Content: content,
			Visitors: int(visitors), Pageviews: int(pageviews),
			BounceRate: nullFloatToPtr(bounceRate), AvgDuration: nullFloatToPtr(avgDuration),
			Sources: database.RowSources{NoNative: noNative == 1, Imported: hasImported == 1},
		})
	}
	return out, rows.Err()
}

// ─── Goals ──────────────────────────────────────────────────────────────────────────────────────

func (c *Client) mergeGoals(ctx context.Context, siteID string, days []string, gens []uint64, goalsLimit uint32, imp *database.ImportedMerge) ([]*database.GoalCountStat, error) {
	query := daystate.MergeGoalsSQL()
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("days", days), clickhouse.Named("generations", gens), clickhouse.Named("goals_limit", goalsLimit)}
	if imp != nil {
		query = daystate.MergeGoalsImportedSQL()
		args = append(args, importedMergeParams(imp)...)
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*database.GoalCountStat
	for rows.Next() {
		var eventName string
		var count, visitors int64
		if imp == nil {
			if err := rows.Scan(&eventName, &count, &visitors); err != nil {
				return nil, err
			}
			s := &database.GoalCountStat{EventName: eventName, Count: int(count), Visitors: int(visitors)}
			s.NativeCount, s.NativeVisitors = s.Count, s.Visitors
			s.Instrument = s.Sources.Instrument()
			out = append(out, s)
			continue
		}
		var nativeCount, nativeVisitors int64
		var noNative, hasImported uint8
		if err := rows.Scan(&eventName, &count, &visitors, &nativeCount, &nativeVisitors, &noNative, &hasImported); err != nil {
			return nil, err
		}
		s := &database.GoalCountStat{EventName: eventName, Count: int(count), Visitors: int(visitors),
			NativeCount: int(nativeCount), NativeVisitors: int(nativeVisitors),
			Sources: database.RowSources{NoNative: noNative == 1, Imported: hasImported == 1}}
		s.Instrument = s.Sources.Instrument()
		out = append(out, s)
	}
	return out, rows.Err()
}

// beforeDataFloor reports whether site-local day d ends before floor, the site-local midnight of the first day the
// site's retention keeps. A zero floor means none.
func beforeDataFloor(d, floor time.Time) bool {
	return !floor.IsZero() && d.Before(floor)
}

// siteFirstEvent is the timestamp of the site's earliest stored event, and false when it has none.
func (c *Client) siteFirstEvent(ctx context.Context, siteID string) (time.Time, bool, error) {
	var first *time.Time
	if err := c.db.QueryRowContext(ctx,
		`SELECT minOrNull(timestamp) FROM pulse.events WHERE site_id = {site_id:UUID}`,
		clickhouse.Named("site_id", siteID)).Scan(&first); err != nil {
		return time.Time{}, false, err
	}
	if first == nil {
		return time.Time{}, false, nil
	}
	return *first, true, nil
}
