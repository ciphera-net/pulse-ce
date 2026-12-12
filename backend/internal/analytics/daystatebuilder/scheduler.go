package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// PriorityTier is one of the four scheduling priority classes, in the exact order design
// doc §4.1 states them: "the open day of recently viewed sites, then yesterday, recent
// closed days, and the backfill".
type PriorityTier int

const (
	TierOpenDay PriorityTier = iota
	TierYesterday
	TierRecentClosed
	TierBackfill
)

func (t PriorityTier) String() string {
	switch t {
	case TierOpenDay:
		return "open_day"
	case TierYesterday:
		return "yesterday"
	case TierRecentClosed:
		return "recent_closed"
	case TierBackfill:
		return "backfill"
	default:
		return "unknown"
	}
}

// Tiers is every PriorityTier in scheduling order — range over this, never hand-roll the
// sequence, so a reordering only has to happen once.
var Tiers = []PriorityTier{TierOpenDay, TierYesterday, TierRecentClosed, TierBackfill}

// SchedulingParams is the pure, environment-derived input candidateDaysForTier needs —
// everything a test can supply directly with no database at all.
type SchedulingParams struct {
	// RecentClosedDays is how many days TierRecentClosed covers, immediately after
	// yesterday: site-local days [2 .. 1+RecentClosedDays] ago.
	RecentClosedDays int
	// BackfillDays is TierBackfill's total horizon in site-local days ago (design doc's
	// scheduling bullet: "backfill (90 days, newest first)") — the STARTING point for
	// Phase 2; Q4's full-retention ruling is Phase 5 (design §4.9). Capped per-site by
	// RetentionCutoff when that site has a finite retention.
	BackfillDays int
	// RetentionCutoff is the OLDEST site-local day this site's state may exist for — the
	// read path "never offers days before that cutoff" (§4.5), so the builder has no
	// reason to build them either. Zero value (time.Time{}) means no cutoff (the site's
	// data_retention_months is 0 — keep forever).
	RetentionCutoff time.Time
}

// candidateDaysForTier returns tier's site-local midnight candidates for one site at
// instant now, newest first — pure, no I/O, so every tier's day-math is independently
// unit-testable (see scheduler_test.go) without a database.
//
// 🔴 now is an INSTANT in whatever zone the caller's clock uses (time.Now() is UTC in every
// pod), so its calendar date is read only after converting it to loc. Taking Y/M/D from the
// caller's zone made "today" the UTC date at a site-local midnight: between a site's local
// midnight and UTC midnight (22:00–24:00 UTC for Europe/Brussels in summer, 20:00–24:00 for
// Asia/Tbilisi) the scheduler offered the just-closed day as the open day and never offered
// the real local today, while the read path (chdash.daystateDayPins, which converts) wanted
// both — every multi-day dashboard read fell back as ineligible for those hours
// (pulse-backend#1029, PULSE-310).
func candidateDaysForTier(tier PriorityTier, now time.Time, loc *time.Location, p SchedulingParams) []time.Time {
	now = now.In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	dayAgo := func(n int) time.Time { return today.AddDate(0, 0, -n) }

	var days []time.Time
	switch tier {
	case TierOpenDay:
		days = []time.Time{today}
	case TierYesterday:
		days = []time.Time{dayAgo(1)}
	case TierRecentClosed:
		for n := 2; n <= 1+p.RecentClosedDays; n++ {
			days = append(days, dayAgo(n))
		}
	case TierBackfill:
		for n := 2 + p.RecentClosedDays; n <= p.BackfillDays; n++ {
			days = append(days, dayAgo(n))
		}
	}
	if !p.RetentionCutoff.IsZero() {
		// The same instant-to-local-date rule as today above: BuildPlan derives the cutoff from
		// the caller's clock (now minus the site's retention months).
		rc := p.RetentionCutoff.In(loc)
		cutoff := time.Date(rc.Year(), rc.Month(), rc.Day(), 0, 0, 0, 0, loc)
		kept := days[:0:0]
		for _, d := range days {
			if !d.Before(cutoff) {
				kept = append(kept, d)
			}
		}
		days = kept
	}
	return days
}

// SiteSchedulingInput is everything the scheduler needs about one site, resolved from
// Postgres by the caller (BuildPlan) — kept as a struct so BuildPlan's own DB-reading
// half and the priority-walking half below it stay separable.
type SiteSchedulingInput struct {
	SiteID          string
	TZ              string
	RecentlyViewed  bool
	RetentionMonths int // 0 = keep forever
}

// Deps is every external dependency BuildPlan needs, injected so the scheduling walk
// itself (which site/tier gets picked, in what order) is testable against a fake
// statusFn without ds966-clickhouse — see scheduler_test.go's TestBuildPlanPicksFirstStaleSite
// and friends. cmd/pulse-daystate wires the real functions (FetchDayStatuses,
// daystate.EstimateRowCount, daystate.IngestWatermark).
type Deps struct {
	Sites          []SiteSchedulingInput
	Now            func() time.Time
	OpenDayEnabled bool
	Params         SchedulingParams
	RowBudget      uint64

	StatusFn    func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error)
	EstimateFn  func(ctx context.Context, siteID string, dayStart, dayEnd time.Time) (uint64, error)
	WatermarkFn func(ctx context.Context) (lsn uint64, commitTime time.Time, err error)
}

// PlannedSite is one site's worth of staleness found during a BuildPlan walk — Reasons is
// diagnostic (logged, and used to bump pulse_daystate_ineligible_total).
type PlannedSite struct {
	SiteID  string
	TZ      string
	Loc     *time.Location
	Tier    PriorityTier
	Reasons map[string]StaleReason // day (YYYY-MM-DD) -> why it is stale
	// LastBuiltAt is each listed day's previous build instant (ds_meta.built_at), absent for a
	// day that was never built. The loop measures staleness and the open day's age from it.
	LastBuiltAt map[string]time.Time
	Chunks      []daystate.BuildChunkInput
}

// BuildPlan walks Tiers in priority order; within a tier, sites in deps.Sites' own order
// (the caller's job to make that order meaningful — e.g. deterministic, or randomised per
// sweep to avoid one unlucky site starving at the back of a long list). The FIRST site
// found with any non-debounced stale day in a tier wins the whole sweep: its stale days
// (split by physical tier, since one BuildChunk call cannot mix Settled and Settling rows
// — see daystate.Builder.BuildChunk's own Tier field) become one or two planned chunks,
// and the walk stops there. "One build at a time to start" (design §4.1): a sweep finds
// at most one site's work; the caller runs its chunks, one BuildChunk call at a time,
// before calling BuildPlan again.
func BuildPlan(ctx context.Context, deps Deps) (*PlannedSite, error) {
	now := deps.Now()
	for _, tier := range Tiers {
		for _, site := range deps.Sites {
			loc, days, ok := siteCandidateDays(tier, site, now, deps)
			if !ok {
				continue
			}
			statuses, err := deps.StatusFn(ctx, site.SiteID, days, loc, now)
			if err != nil {
				return nil, fmt.Errorf("daystatebuilder: fetch day statuses for %s: %w", site.SiteID, err)
			}

			var settledCandidates, settlingCandidates []daystate.DayCandidate
			reasons := map[string]StaleReason{}
			lastBuiltAt := map[string]time.Time{}
			for _, st := range statuses {
				stale, reason := classifyDay(st, tier, site, loc, deps.OpenDayEnabled, now)
				reasons[st.Day.Format("2006-01-02")] = reason
				if st.Meta.Exists && !st.Meta.BuiltAt.IsZero() {
					lastBuiltAt[st.Day.Format("2006-01-02")] = st.Meta.BuiltAt
				}
				if !stale {
					continue
				}
				dStart, dEnd := localDayBounds(st.Day, loc)
				rows, err := deps.EstimateFn(ctx, site.SiteID, dStart, dEnd)
				if err != nil {
					return nil, fmt.Errorf("daystatebuilder: estimate rows for %s %s: %w", site.SiteID, st.Day.Format("2006-01-02"), err)
				}
				cand := daystate.DayCandidate{Day: st.Day, RowEstimate: rows}
				if st.Settling {
					settlingCandidates = append(settlingCandidates, cand)
				} else {
					settledCandidates = append(settledCandidates, cand)
				}
			}
			if len(settledCandidates) == 0 && len(settlingCandidates) == 0 {
				continue
			}

			lsn, commitTime, err := deps.WatermarkFn(ctx)
			if err != nil {
				return nil, fmt.Errorf("daystatebuilder: watermark: %w", err)
			}

			var chunks []daystate.BuildChunkInput
			for _, pair := range []struct {
				cands []daystate.DayCandidate
				tier  daystate.Tier
			}{{settledCandidates, daystate.Settled}, {settlingCandidates, daystate.Settling}} {
				for _, chunk := range daystate.PlanChunks(pair.cands, deps.RowBudget) {
					chunks = append(chunks, daystate.BuildChunkInput{
						SiteID: site.SiteID, TZ: site.TZ, Loc: loc, Days: chunk.Days,
						Tier: pair.tier, BuiltLSN: lsn, BuiltCommitTime: commitTime,
					})
				}
			}
			return &PlannedSite{SiteID: site.SiteID, TZ: site.TZ, Loc: loc, Tier: tier, Reasons: reasons, LastBuiltAt: lastBuiltAt, Chunks: chunks}, nil
		}
	}
	return nil, nil
}

// siteCandidateDays is tier's candidate days for site at now, under BuildPlan's gating: the open
// day only for a recently viewed site with DAYSTATE_OPEN_DAY on, and nothing before the site's
// retention cutoff. ok is false when the site has no day in this tier, or when its stored timezone
// does not parse (a site-data problem, not a scheduler crash: the site is skipped this sweep rather
// than aborting every other site's chance to be scheduled). Census walks the same days.
func siteCandidateDays(tier PriorityTier, site SiteSchedulingInput, now time.Time, deps Deps) (*time.Location, []time.Time, bool) {
	if tier == TierOpenDay && (!deps.OpenDayEnabled || !site.RecentlyViewed) {
		return nil, nil, false
	}
	loc, err := time.LoadLocation(site.TZ)
	if err != nil {
		return nil, nil, false
	}
	params := deps.Params
	if site.RetentionMonths > 0 {
		params.RetentionCutoff = now.AddDate(0, -site.RetentionMonths, 0)
	} else {
		params.RetentionCutoff = time.Time{}
	}
	days := candidateDaysForTier(tier, now, loc, params)
	if len(days) == 0 {
		return nil, nil, false
	}
	return loc, days, true
}

// classifyDay is the scheduler's whole staleness decision for one day of tier: IsStale, then the
// built-open rule (a closed day last built while it was open carries no Visitors rows, ds_visit, so
// it is rebuilt once, debounce or not; see BuiltBeforeClose). BuildPlan and Census both decide
// through it, so the gauges describe exactly the days the builder would build.
func classifyDay(st DayStatus, tier PriorityTier, site SiteSchedulingInput, loc *time.Location, openDayEnabled bool, now time.Time) (bool, StaleReason) {
	isOpenDay := tier == TierOpenDay
	stale, reason := IsStale(st.Meta, st.MarkerLSN, site.TZ, daystate.DefHash(), st.Settling, isOpenDay, openDayEnabled, now)
	if _, dayEnd := localDayBounds(st.Day, loc); !stale && !isOpenDay && BuiltBeforeClose(st.Meta, dayEnd) {
		return true, StaleReasonBuiltOpen
	}
	return stale, reason
}

// SortSiteIDsStable orders siteIDs ascending — BuildPlan's own doc comment says ordering
// within a tier is "the caller's job"; cmd/pulse-daystate uses this for a deterministic
// sweep (never starves a site, since every site's relative position is fixed and a site
// at the back is only ever behind others with equally-or-more-urgent, found-first work).
func SortSiteIDsStable(sites []SiteSchedulingInput) {
	sort.Slice(sites, func(i, j int) bool { return sites[i].SiteID < sites[j].SiteID })
}

// LoadSiteSchedulingInputs resolves BuildPlan's deps.Sites from Postgres: every active
// site's timezone and retention (data_retention_months, the server's mirror of the team's
// plan: ListSiteRetentions), plus (when openDayEnabled) which of them were viewed
// since openDayWindow ago.
func LoadSiteSchedulingInputs(ctx context.Context, pg *sql.DB, now time.Time, openDayEnabled bool, openDayWindow time.Duration) ([]SiteSchedulingInput, error) {
	rows, err := pg.QueryContext(ctx, `
		SELECT id, COALESCE(timezone, 'UTC'), data_retention_months
		FROM sites WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("daystatebuilder: load sites: %w", err)
	}
	defer rows.Close()
	var out []SiteSchedulingInput
	for rows.Next() {
		var s SiteSchedulingInput
		if err := rows.Scan(&s.SiteID, &s.TZ, &s.RetentionMonths); err != nil {
			return nil, fmt.Errorf("daystatebuilder: load sites: scan: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("daystatebuilder: load sites: rows: %w", err)
	}

	if openDayEnabled {
		viewed, err := RecentlyViewedSiteIDs(ctx, pg, now.Add(-openDayWindow))
		if err != nil {
			return nil, fmt.Errorf("daystatebuilder: load recently viewed: %w", err)
		}
		viewedSet := make(map[string]bool, len(viewed))
		for _, id := range viewed {
			viewedSet[id] = true
		}
		for i := range out {
			out[i].RecentlyViewed = viewedSet[out[i].SiteID]
		}
	}
	return out, nil
}
