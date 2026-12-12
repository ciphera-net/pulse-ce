package database

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	regexCompileTimeout     = 100 * time.Millisecond
	funnelStatsQueryTimeout = 15 * time.Second
)

// * funnelScanLookahead bounds how far past the requested range (and past a
// * session's entry) the funnel scan looks for later steps. session_id is
// * salted with the SITE-LOCAL date (since the 26-08-2026 identity rebuild —
// * it was the UTC date before) and rotates at the site's own midnight, so no
// * conversion can span more than one site-local day — a conversion completes
// * within one SESSION.
// *
// * 🔑 "Session", not "visit", and the distinction became real on 26-08-2026.
// * The visits split made a VISIT a 30-minute-inactivity run, which is strictly
// * NARROWER than a session. Funnels deliberately did not follow: they still
// * join on session_id, so stepping away for forty minutes and coming back
// * starts a new visit but does NOT break a funnel. Re-keying funnels to visits
// * would silently shorten every funnel in the product, and journeys have no
// * recompute path to repair the mixed regime it would leave behind. A site-local day is 25 wall-clock hours on a DST
// * fall-back date, so '1 day' would silently drop a legitimate late
// * completion once a year per fall-back zone; 26 hours is the honest maximum
// * plus margin. The per-funnel "conversion window" this replaces widened
// * every scan by up to 90 days for a setting that could structurally never
// * fire (measured on prod: a 30-day and a 1-hour window returned
// * byte-identical counts).
const funnelScanLookahead = "'26 hours'"

// FunnelScanLookahead is funnelScanLookahead as a duration: how long after a session's entry a later
// step still counts, so how far past a day's end that day's funnel reads rows. A change to stored rows
// at instant r can therefore change the funnel of every site-local day that meets [r - 26 h, r]
// (aggregator.MarkRollupsDirtyForChangedRows). TestFunnelScanLookaheadDurationMatchesTheSQL keeps the
// two equal.
const FunnelScanLookahead = 26 * time.Hour

// * ExitPage represents a page where visitors exited after dropping off a funnel step
type ExitPage struct {
	Path     string `json:"path"`
	Visitors int    `json:"visitors"`
}

// * FunnelStepStats represents statistics for a single step
type FunnelStepStats struct {
	Step     FunnelStep `json:"step"`
	Visitors int        `json:"visitors"`
	// * Dropoff and Conversion are rates and therefore nullable: a rate over an
	// * empty population is undefined, not 0 and not 100. Dropoff is nil when
	// * the previous step had no visitors; Conversion is nil when nobody
	// * entered the funnel. The medians below already follow this rule — a
	// * fabricated "0% conversion / 100% dropoff" for a funnel nobody entered
	// * shipped for months because these two fields did not.
	Dropoff           *float64   `json:"dropoff"`    // Percentage 0-100 relative to previous step
	Conversion        *float64   `json:"conversion"` // Percentage 0-100 relative to first step
	ExitPages         []ExitPage `json:"exit_pages"`
	MedianStepSeconds *float64   `json:"median_step_seconds,omitempty"`
}

// * FunnelStats represents the full funnel report
type FunnelStats struct {
	FunnelID             string            `json:"funnel_id"`
	Steps                []FunnelStepStats `json:"steps"`
	MedianConvertSeconds *float64          `json:"median_convert_seconds,omitempty"`
	// * ConvertTimes is set by GetFunnelStats only (one funnel's page), from the same samples as the median; the list
	// * and the preview leave it out. Absent under two completions, and on the Postgres fallback (no samples there).
	ConvertTimes *ConvertTimes `json:"convert_times,omitempty"`
}

// * GetFunnelStats calculates the funnel stats for a given date range
func (c *Client) GetFunnelStats(ctx context.Context, funnelID, siteID string, from, to time.Time, pf PageFilters) (*FunnelStats, error) {
	ctx = withFunnelQuerySlots(c.withFunnelDataFloor(ctx, siteID), siteID)
	// 1. Get the funnel definition
	funnel, err := c.GetFunnelByID(ctx, funnelID, siteID)
	if err != nil {
		return nil, fmt.Errorf("get funnel stats: %w", err)
	}

	if len(funnel.Steps) == 0 {
		return &FunnelStats{FunnelID: funnelID, Steps: []FunnelStepStats{}}, nil
	}

	// * Validate step count limit (defense in depth)
	if len(funnel.Steps) > MaxFunnelSteps {
		return nil, fmt.Errorf("funnel has too many steps (max %d)", MaxFunnelSteps)
	}
	// The funnel's own visits (migration 291) hold for every count of it, on top of the page's filters: the live
	// reads and the exit pages take them here, the stored days were counted on them (writeOneFunnelDay).
	pf.FunnelVisits = funnel.VisitFilters()

	// * ReDoS mitigation: validate regex with timeout before passing to PostgreSQL ~ operator
	// * Only page-category steps can have regex type
	compileCtx, cancel := context.WithTimeout(ctx, regexCompileTimeout)
	defer cancel()
	for _, step := range funnel.Steps {
		if step.GetCategory() == "page" && step.Type == "regex" {
			if err := compileRegexWithTimeout(compileCtx, step.Value); err != nil {
				return nil, fmt.Errorf("invalid or unsafe regex in funnel step: %w", err)
			}
		}
	}

	// * PULSE-182 (ruling D8): an UNFILTERED, DAY-ALIGNED saved-funnel
	// * read goes through the rollup+live merge (funnel_daily for confirmed
	// * closed days, a live day-scoped fan-out for today and anything
	// * unconfirmed) instead of one chained whole-range scan — this is what
	// * removes the 7/30-day timeout the load test measured (PULSE-162) for
	// * the common case. Everything else — a filtered view (funnel_daily is
	// * built unfiltered by design, D3's own scope boundary — filtered long
	// * ranges are phase 2, same as every other filtered dashboard card) OR
	// * a range that isn't exactly whole site-local days (period=1h/24h, any
	// * other sub-day or rolling window) — keeps the single whole-range query
	// * unchanged: funnelRangeIsRollupEligible is the ONE gate (shared with
	// * GetAllFunnelStats and PreviewFunnelStats below) that decides which.
	// * Fixed 01-10-2026: this used to dispatch on `len(filters) == 0` alone,
	// * so a non-day-aligned unfiltered range (period=1h/24h) was silently
	// * decomposed into whole days and answered wider than requested.
	var optimized *funnelStatsResult
	if funnelRangeIsRollupEligible(from, to, pf) {
		optimized, err = c.readFunnelStatsMerged(ctx, siteID, funnel, from, to)
	} else {
		optimized, err = c.funnelStatsOptimizedRouted(ctx, siteID, funnel.Steps, from, to, pf)
	}
	if err != nil {
		return nil, fmt.Errorf("get funnel stats: %w", err)
	}
	counts := optimized.counts
	stats := assembleFunnelStats(funnelID, funnel.Steps, optimized)
	stats.ConvertTimes = convertTimesOf(optimized.convertSamples)

	// * Get exit pages for steps with dropoff
	exitPages, err := c.getFunnelExitPages(ctx, siteID, funnel.Steps, from, to, pf, counts)
	if err != nil {
		// * Non-fatal by design — exit pages are supplementary — but never
		// * silent: this is the heaviest funnel SQL (an anti-join per dropping
		// * step under a 15s timeout), so the failures swallowed here are
		// * exactly the interesting ones (statement timeouts, regex blowups).
		// * The response still ships with empty exit_pages.
		slog.Error("funnel exit pages failed", "error", err, "siteID", siteID, "funnelID", funnelID)
	} else {
		for stepIdx, pages := range exitPages {
			if stepIdx < len(stats.Steps) {
				stats.Steps[stepIdx].ExitPages = pages
			}
		}
	}

	return stats, nil
}

// * assembleFunnelStats turns raw chained counts + medians into the wire
// * shape. Shared by the single-funnel and batched list paths so the
// * rate-nullability rules (nil over an empty population, never 0 or 100)
// * live in one place.
func assembleFunnelStats(funnelID string, steps []FunnelStep, optimized *funnelStatsResult) *FunnelStats {
	counts := optimized.counts
	stats := &FunnelStats{
		FunnelID:             funnelID,
		Steps:                make([]FunnelStepStats, len(steps)),
		MedianConvertSeconds: optimized.medianConvert,
	}

	for i, step := range steps {
		count := counts[i]
		stats.Steps[i] = FunnelStepStats{
			Step:      step,
			Visitors:  count,
			ExitPages: []ExitPage{},
		}

		if i > 0 {
			prevCount := counts[i-1]
			if prevCount > 0 {
				d := 100.0 - (float64(count)/float64(prevCount))*100.0
				stats.Steps[i].Dropoff = &d
			}
			if len(optimized.stepMedians) >= i {
				stats.Steps[i].MedianStepSeconds = optimized.stepMedians[i-1]
			}
		}

		if counts[0] > 0 {
			cv := (float64(count) / float64(counts[0])) * 100.0
			stats.Steps[i].Conversion = &cv
		}
	}

	return stats
}

// * GetAllFunnelStats computes chained counts + medians for EVERY funnel on a
// * site in one call — the list surface used to make one stats request per
// * funnel per poll. Exit pages are deliberately skipped: the list never
// * renders them, and they are the most expensive part of a full
// * GetFunnelStats (one anti-join query per dropping step).
func (c *Client) GetAllFunnelStats(ctx context.Context, siteID string, from, to time.Time, pf PageFilters) (map[string]*FunnelStats, error) {
	// * One slot pool and one data floor for every funnel of the request (funnels_request_bounds.go).
	ctx = withFunnelQuerySlots(c.withFunnelDataFloor(ctx, siteID), siteID)
	funnels, err := c.GetFunnelsBySiteID(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("get all funnel stats: %w", err)
	}
	return c.statsOfEachFunnel(ctx, siteID, funnels, from, to, pf)
}

// * statsOfEachFunnel is GetAllFunnelStats' read of every funnel, four at once. A funnel whose read
// * fails is left out of the map and logged, and the others are answered: one funnel's error (a
// * stored pattern ClickHouse refuses, a query over its limits) used to fail the whole list. The wire
// * has no per-funnel error, and the list draws a funnel with no entry as one with no numbers. The
// * read still fails when its own context ends, and when every funnel failed: there is nothing to show,
// * and the first error says why (an unavailable ClickHouse is a 503, the scan guard a 422).
func (c *Client) statsOfEachFunnel(ctx context.Context, siteID string, funnels []*Funnel, from, to time.Time, pf PageFilters) (map[string]*FunnelStats, error) {
	result := make(map[string]*FunnelStats, len(funnels))
	failed := make(map[string]error)
	var mu sync.Mutex
	// * No errgroup context: a funnel's failure must not cancel its neighbours' reads.
	var g errgroup.Group
	g.SetLimit(4)

	for _, funnel := range funnels {
		g.Go(func() error {
			fail := func(err error) error {
				mu.Lock()
				failed[funnel.ID] = err
				mu.Unlock()
				return nil
			}
			if len(funnel.Steps) == 0 {
				mu.Lock()
				result[funnel.ID] = &FunnelStats{FunnelID: funnel.ID, Steps: []FunnelStepStats{}}
				mu.Unlock()
				return nil
			}
			if len(funnel.Steps) > MaxFunnelSteps {
				return fail(fmt.Errorf("funnel %s has too many steps (max %d)", funnel.ID, MaxFunnelSteps))
			}

			compileCtx, cancel := context.WithTimeout(ctx, regexCompileTimeout)
			defer cancel()
			for _, step := range funnel.Steps {
				if step.GetCategory() == "page" && step.Type == "regex" {
					if err := compileRegexWithTimeout(compileCtx, step.Value); err != nil {
						return fail(fmt.Errorf("funnel %s: invalid or unsafe regex in step: %w", funnel.ID, err))
					}
				}
			}

			// * Same rollup+live dispatch as GetFunnelStats — see its comment
			// * and funnelRangeIsRollupEligible's own doc — with this funnel's own visits on top of the page's.
			fpf := pf
			fpf.FunnelVisits = funnel.VisitFilters()
			var optimized *funnelStatsResult
			var err error
			if funnelRangeIsRollupEligible(from, to, fpf) {
				optimized, err = c.readFunnelStatsMerged(ctx, siteID, funnel, from, to)
			} else {
				optimized, err = c.funnelStatsOptimizedRouted(ctx, siteID, funnel.Steps, from, to, fpf)
			}
			if err != nil {
				return fail(fmt.Errorf("funnel %s: %w", funnel.ID, err))
			}

			mu.Lock()
			result[funnel.ID] = assembleFunnelStats(funnel.ID, funnel.Steps, optimized)
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("get all funnel stats: %w", err)
	}
	// * In the list's own order, so the error a failed list answers with is the same on every run.
	for _, funnel := range funnels {
		err, ok := failed[funnel.ID]
		if !ok {
			continue
		}
		if len(result) == 0 {
			return nil, fmt.Errorf("get all funnel stats: %w", err)
		}
		slog.Error("funnel stats failed; the list answers without this funnel", "error", err, "siteID", siteID, "funnelID", funnel.ID)
	}
	return result, nil
}

// * PreviewFunnelStats computes chained stats for an UNSAVED funnel
// * definition — the modal's live preview. No exit pages, nothing persisted.
// *
// * 🔑 PULSE-182 (ruling D8: every view, in the most robust, secure and
// * stable long-term way, with no caps): a DAY-ALIGNED
// * preview range is fanned out as a day-scoped primitive (getFunnelDayStats,
// * one call per site-local day in [from, to], funnelDayFanoutLimit-way
// * concurrent) and merged EXACTLY (mergeFunnelDayStats) rather than run as
// * one chained scan over the whole window — the mechanism the live load
// * test measured timing out at 7/30 days (PULSE-162). A preview is never
// * filtered (the modal has no filter bar), so eligibility here reduces to
// * funnelRangeIsRollupEligible's day-alignment check alone — but that check
// * still applies: a sub-day or rolling range (period=1h/24h) is NOT itself
// * whole site-local days, and funnelDayWindows can only ever answer in
// * whole days, so such a range must keep the original whole-range query
// * (getFunnelStatsOptimized) or the preview comes back as the containing
// * day's stats instead of what was asked for — the same bug GetFunnelStats
// * and GetAllFunnelStats share this gate to avoid. Fixed 01-10-2026: this
// * used to fan out unconditionally, for "every range the preview UI can
// * request" — true of every range the UI's own date pickers build, but not
// * of period=1h/24h, which only the API itself can request.
// *
// * The range is not capped, All time included (D8: "no caps"): an unsaved funnel has no stored
// * days, so a preview costs one live day query per day, and what bounds that cost is the site's
// * funnel query slots (a preview draws from the same pool as the saved funnels) and its request:
// * its queries run on ctx, the request's, so a closed connection cancels them.
func (c *Client) PreviewFunnelStats(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time) (*FunnelStats, error) {
	return c.PreviewFunnelStatsWithVisits(ctx, siteID, steps, nil, from, to)
}

// PreviewFunnelStatsWithVisits is PreviewFunnelStats for an unsaved funnel that counts only some visits (the editor's
// counts line while its Visits card is filled in): visits apply as they would once saved (nil: every visit).
func (c *Client) PreviewFunnelStatsWithVisits(ctx context.Context, siteID string, steps []FunnelStep, visits []DimensionFilter, from, to time.Time) (*FunnelStats, error) {
	if len(steps) == 0 {
		return &FunnelStats{Steps: []FunnelStepStats{}}, nil
	}
	if len(steps) > MaxFunnelSteps {
		return nil, fmt.Errorf("funnel has too many steps (max %d)", MaxFunnelSteps)
	}
	// PUL-93: the preview draws from the site's funnel query slots like a saved funnel (funnels_request_bounds.go). Every
	// day of a preview is live, and the builder sends one per edit, so it was the funnel path's one unpooled fan-out.
	ctx = withFunnelQuerySlots(ctx, siteID)

	compileCtx, cancel := context.WithTimeout(ctx, regexCompileTimeout)
	defer cancel()
	for _, step := range steps {
		if step.GetCategory() == "page" && step.Type == "regex" {
			if err := compileRegexWithTimeout(compileCtx, step.Value); err != nil {
				return nil, fmt.Errorf("invalid or unsafe regex in funnel step: %w", err)
			}
		}
	}

	pf := PageFilters{FunnelVisits: visits}
	var optimized *funnelStatsResult
	var err error
	if funnelRangeIsRollupEligible(from, to, pf) {
		optimized, err = c.fanOutFunnelDays(ctx, siteID, steps, from, to, pf)
	} else {
		optimized, err = c.funnelStatsOptimizedRouted(ctx, siteID, steps, from, to, pf)
	}
	if err != nil {
		return nil, fmt.Errorf("preview funnel stats: %w", err)
	}
	return assembleFunnelStats("", steps, optimized), nil
}

// * likePatternEscaper escapes LIKE/ILIKE metacharacters so a user-typed
// * "50%_off" matches those literal characters instead of acting as wildcards.
// * The backslash is Postgres's default ESCAPE character.
var likePatternEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// * buildStepCondition builds the SQL condition for a single funnel step, handling both page and event categories.
// * Returns the condition string, args slice, and the next available arg offset.
func buildStepCondition(step FunnelStep, argOffset int) (string, []interface{}, int) {
	var args []interface{}
	category := step.GetCategory()
	nextOffset := argOffset

	if category == "event" {
		// Match event_name
		cond := fmt.Sprintf("event_name = $%d", nextOffset+1)
		args = append(args, step.Value)
		nextOffset++

		// Add property filters with AND logic
		for _, pf := range step.PropertyFilters {
			switch pf.Operator {
			case "is":
				cond += fmt.Sprintf(" AND properties->>$%d = $%d", nextOffset+1, nextOffset+2)
				args = append(args, pf.Key, pf.Value)
				nextOffset += 2
			case "contains":
				cond += fmt.Sprintf(" AND properties->>$%d ILIKE $%d", nextOffset+1, nextOffset+2)
				args = append(args, pf.Key, "%"+likePatternEscaper.Replace(pf.Value)+"%")
				nextOffset += 2
			case "is_not":
				cond += fmt.Sprintf(" AND (properties->>$%d IS NULL OR properties->>$%d != $%d)", nextOffset+1, nextOffset+1, nextOffset+2)
				args = append(args, pf.Key, pf.Value)
				nextOffset += 2
			case "not_contains":
				cond += fmt.Sprintf(" AND (properties->>$%d IS NULL OR properties->>$%d NOT ILIKE $%d)", nextOffset+1, nextOffset+1, nextOffset+2)
				args = append(args, pf.Key, "%"+likePatternEscaper.Replace(pf.Value)+"%")
				nextOffset += 2
			}
		}
		return "(" + cond + ")", args, nextOffset
	}

	// Page category — explicitly include event_name = 'pageview'
	switch step.Type {
	case "contains":
		// * ILIKE with escaped metacharacters (31-08-2026): this was a
		// * case-sensitive unescaped LIKE, while the filter bar and property
		// * filters used escaped ILIKE — the only case-sensitive "contains" in
		// * the product, and a literal % or _ in the value acted as a wildcard.
		// * Case-insensitivity slightly widens what a contains-step matches;
		// * disclosed in the changelog.
		args = append(args, "%"+likePatternEscaper.Replace(step.Value)+"%")
		return fmt.Sprintf("(event_name = 'pageview' AND path ILIKE $%d)", nextOffset+1), args, nextOffset + 1
	case "regex":
		args = append(args, step.Value)
		return fmt.Sprintf("(event_name = 'pageview' AND path ~ $%d)", nextOffset+1), args, nextOffset + 1
	default: // exact
		args = append(args, step.Value)
		return fmt.Sprintf("(event_name = 'pageview' AND path = $%d)", nextOffset+1), args, nextOffset + 1
	}
}

// * buildFunnelStepParts runs buildStepCondition over every step, producing one
// * BOOLEAN column per step (m1..mN — an event can match several steps) and the
// * OR-able union of all step conditions. Args start as [siteID, from, to]
// * (offset 3). Shared by the stats, breakdown and exit-page queries so step
// * matching cannot diverge.
// *
// * 🔑 Per-step booleans, not a first-match-wins CASE (changed 31-08-2026,
// * reversing the August OPEN-1 deferral by decision): a CASE assigns
// * each event to exactly ONE step, so a revisit funnel (/ → /pricing → /)
// * could structurally never complete its later duplicate step — create-time
// * validation rejected duplicates to keep that honest. With booleans, a later
// * event matching an earlier step's condition can complete the later step,
// * so revisit funnels work and the duplicate-step rejection is gone. Funnels
// * whose step conditions are pairwise DISJOINT measure identically under
// * both schemes (an event matches at most one step either way); funnels with
// * OVERLAPPING conditions (e.g. a 'contains' step subsuming an 'exact' one)
// * can now count sequences the CASE silently missed — that is the fix, not a
// * regression, and it is disclosed in the changelog.
func buildFunnelStepParts(siteID string, steps []FunnelStep, from, to time.Time) (stepBoolCols, allStepConditions []string, args []interface{}, argOffset int) {
	args = append(args, siteID, from, to)
	argOffset = 3
	for i, step := range steps {
		cond, stepArgs, newOffset := buildStepCondition(step, argOffset)
		stepBoolCols = append(stepBoolCols, fmt.Sprintf("%s AS m%d", cond, i+1))
		allStepConditions = append(allStepConditions, cond)
		args = append(args, stepArgs...)
		argOffset = newOffset
	}
	return stepBoolCols, allStepConditions, args, argOffset
}

// * funnelVisitFilterPG is funnelVisitFilterCH's Postgres twin (funnels_ch_sql.go has the reasoning):
// * filterClause (BuildFilterClause's " AND …") keeps every event of each session with at least one
// * event in the statement's scan window that fits it, never single rows. window is that scan window
// * over the statement's $2 and $3, and $1 is its site, as buildFunnelStepParts binds them. "" for no
// * filter, so an unfiltered statement keeps its text byte for byte.
func funnelVisitFilterPG(filterClause, window string) string {
	if filterClause == "" {
		return ""
	}
	return ` AND session_id IN (SELECT fv.session_id FROM events fv
				WHERE fv.site_id = $1 AND fv.excluded = false AND fv.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("fv.") + `
				  AND ` + window + filterClause + `)`
}

// * The Postgres statements' scan windows for funnelVisitFilterPG, as their matching_events CTEs
// * write them: a whole range's (the stats, the breakdown, the trends), a day's, and the exit pages'.
const (
	funnelRangeWindowPG = `timestamp >= $2 AND timestamp <= $3::timestamptz + INTERVAL ` + funnelScanLookahead
	funnelDayWindowPG   = `timestamp >= $2 AND timestamp < $3::timestamptz + INTERVAL ` + funnelScanLookahead
	funnelExitWindowPG  = `timestamp >= $2 AND timestamp <= $3`
)

// * buildChainedStepCTEs returns the step2..N CTEs that enforce SEQUENTIAL step
// * completion: step N joins step N-1 on session_id, requires a strictly later
// * timestamp, and must land within one visit of the step-1 entry (the
// * funnelScanLookahead bound — see its comment; the session model itself
// * already forbids anything longer). The caller must define
// * matching_events(session_id, timestamp, m1..mN booleans) and
// * step1_completed(session_id, step_time, ...). This is THE definition of
// * funnel chaining — the stats and breakdown queries both build on it, so the
// * two surfaces cannot disagree about what "reached step N" means (they did
// * once: the breakdown counted step-skippers, and prod showed step 3 = 0 on
// * the summary and 9 on the breakdown for the same funnel). Step matching is
// * per-step booleans, so a step may repeat an earlier step's condition — a
// * strictly-later matching event completes it (revisit funnels; see
// * buildFunnelStepParts).
func buildChainedStepCTEs(numSteps int) []string {
	var ctes []string
	for i := 1; i < numSteps; i++ {
		prevCTE := fmt.Sprintf("step%d_completed", i)
		currCTE := fmt.Sprintf("step%d_completed", i+1)
		ctes = append(ctes, fmt.Sprintf(`
			%s AS (
				SELECT me.session_id, MIN(me.timestamp) as step_time
				FROM matching_events me
				JOIN %s prev ON me.session_id = prev.session_id
				JOIN step1_completed s1 ON me.session_id = s1.session_id
				WHERE me.m%d
				  AND me.timestamp > prev.step_time
				  AND me.timestamp <= s1.step_time + INTERVAL %s
				GROUP BY me.session_id
			)`, currCTE, prevCTE, i+1, funnelScanLookahead))
	}
	return ctes
}

// * funnelStatsResult holds the counts and median timing values returned by getFunnelStatsOptimized.
type funnelStatsResult struct {
	counts        []int
	medianConvert *float64
	stepMedians   []*float64
	// * convertSamples: every completion's seconds from its first step to its last, when the read kept the raw
	// * samples (the day-shaped paths, funnelStatsResultFromDay); nil from the Postgres whole-range query.
	convertSamples []float64
}

// * getFunnelStatsOptimized uses chained CTEs to enforce sequential step completion.
// * Each step N requires that the session completed step N-1 first (timestamp ordering),
// * and that all steps occur within the same visit as step 1.
// * When len(steps) >= 2, it also computes PERCENTILE_CONT(0.5) median time-to-convert
// * values (overall and per-step) using the preserved step_time timestamps.
func (c *Client) getFunnelStatsOptimized(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, filters []DimensionFilter) (*funnelStatsResult, error) {
	stepBoolCols, allStepConditions, args, argOffset := buildFunnelStepParts(siteID, steps, from, to)

	filterClause, filterArgs := BuildFilterClause(filters, argOffset+1)
	args = append(args, filterArgs...)

	// Build chained step CTEs: each step requires the previous step was completed first
	var stepCTEs []string

	// Step 1: find earliest entry per session. Entries are restricted to the
	// * [from, to] window ($2..$3); later steps may fall after $3 (up to the
	// * scan look-ahead) — see the widened matching_events upper bound below.
	stepCTEs = append(stepCTEs, `
		step1_completed AS (
			SELECT session_id, MIN(timestamp) as step_time
			FROM matching_events
			WHERE m1 AND timestamp <= $3
			GROUP BY session_id
		)`)

	stepCTEs = append(stepCTEs, buildChainedStepCTEs(len(steps))...)

	// Build SELECT columns: counts for each step, then median subqueries when >= 2 steps
	var selectCols []string
	for i := range steps {
		selectCols = append(selectCols, fmt.Sprintf(
			"(SELECT COUNT(*) FROM step%d_completed) as count%d", i+1, i))
	}

	if len(steps) >= 2 {
		lastStep := len(steps)
		// Overall median: step 1 → last step
		selectCols = append(selectCols, fmt.Sprintf(
			"(SELECT PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (sN.step_time - s1.step_time))) FROM step%d_completed sN JOIN step1_completed s1 ON sN.session_id = s1.session_id) as median_convert",
			lastStep))

		// Per-step medians: each step relative to its predecessor
		for i := 1; i < len(steps); i++ {
			curr := i + 1
			prev := i
			selectCols = append(selectCols, fmt.Sprintf(
				"(SELECT PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (sc.step_time - sp.step_time))) FROM step%d_completed sc JOIN step%d_completed sp ON sc.session_id = sp.session_id) as median_step%d",
				curr, prev, curr))
		}
	}

	// * The event scan runs one day past $3, not to $3, so a later step that a
	// * visitor completes shortly AFTER the range end — but within the same
	// * visit — is visible and counted. step1_completed restricts entries to
	// * <= $3, so this only widens the look-ahead for subsequent steps; it
	// * does not let later entrants leak in. Without it, conversions
	// * straddling the range/bucket boundary were silently dropped, which
	// * made the daily trend systematically undercount vs the headline.
	query := fmt.Sprintf(`
		WITH matching_events AS (
			SELECT
				session_id,
				timestamp,
				%s
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			  AND timestamp >= $2 AND timestamp <= $3::timestamptz + INTERVAL %s
			  AND (%s)
			  %s
		),
		%s
		SELECT %s
	`,
		strings.Join(stepBoolCols, ", "),
		funnelScanLookahead,
		strings.Join(allStepConditions, " OR "),
		funnelVisitFilterPG(filterClause, funnelRangeWindowPG),
		strings.Join(stepCTEs, ","),
		strings.Join(selectCols, ", "))

	// Execute query with timeout
	queryCtx, cancel := context.WithTimeout(ctx, funnelStatsQueryTimeout)
	defer cancel()

	counts := make([]int, len(steps))
	scanArgs := make([]interface{}, len(steps))
	for i := range counts {
		scanArgs[i] = &counts[i]
	}

	var medianConvert *float64
	var stepMedians []*float64

	if len(steps) >= 2 {
		scanArgs = append(scanArgs, &medianConvert)
		stepMedians = make([]*float64, len(steps)-1)
		for i := range stepMedians {
			scanArgs = append(scanArgs, &stepMedians[i])
		}
	}

	err := c.getDB().QueryRowContext(queryCtx, query, args...).Scan(scanArgs...)
	if err != nil {
		return nil, fmt.Errorf("optimized funnel query failed: %w", err)
	}

	return &funnelStatsResult{
		counts:        counts,
		medianConvert: medianConvert,
		stepMedians:   stepMedians,
	}, nil
}

// * getFunnelExitPages finds the top exit pages for each funnel step where visitors dropped off.
// * Only queries steps that have dropoff (i.e., where the next step has fewer visitors).
func (c *Client) getFunnelExitPages(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, pf PageFilters, counts []int) (map[int][]ExitPage, error) {
	result := make(map[int][]ExitPage)

	if len(steps) < 2 {
		return result, nil
	}

	// * Only query exit pages for steps that have dropoff (not the last step)
	for stepIdx := 0; stepIdx < len(steps)-1; stepIdx++ {
		dropoff := counts[stepIdx] - counts[stepIdx+1]
		if dropoff <= 0 {
			continue
		}

		pages, err := c.exitPagesForStepRouted(ctx, siteID, steps, from, to, pf, stepIdx)
		if err != nil {
			return nil, fmt.Errorf("exit pages for step %d: %w", stepIdx, err)
		}
		if len(pages) > 0 {
			result[stepIdx] = pages
		}
	}

	return result, nil
}

// * getExitPagesForStep finds the top 10 exit pages for sessions that completed stepIdx but not stepIdx+1.
// * NOTE: "completed stepIdx" here is the same per-step boolean the chained
// * CTEs use, but this query deliberately keeps its looser
// * matched-the-condition semantics (it does not re-chain steps 1..stepIdx)
// * — it feeds a best-effort supplementary panel and predates the boolean
// * refactor with identical behaviour for disjoint-step funnels.
func (c *Client) getExitPagesForStep(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, filters []DimensionFilter, stepIdx int) ([]ExitPage, error) {
	stepBoolCols, allStepConditions, args, argOffset := buildFunnelStepParts(siteID, steps, from, to)

	// Dimension filters
	filterClause, filterArgs := BuildFilterClause(filters, argOffset+1)
	args = append(args, filterArgs...)

	currentStep := stepIdx + 1 // 1-based
	nextStep := stepIdx + 2    // 1-based

	query := fmt.Sprintf(`
		WITH matching_events AS (
			SELECT
				session_id,
				timestamp,
				%s
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			  AND timestamp >= $2 AND timestamp <= $3
			  AND (%s)
			  %s
		),
		step1_entries AS (
			SELECT session_id, MIN(timestamp) as entry_time
			FROM matching_events
			WHERE m1
			GROUP BY session_id
		),
		windowed_events AS (
			SELECT me.*
			FROM matching_events me
			JOIN step1_entries s1 ON me.session_id = s1.session_id
			WHERE me.timestamp >= s1.entry_time
			  AND me.timestamp <= s1.entry_time + INTERVAL %s
		),
		dropped_sessions AS (
			SELECT DISTINCT we.session_id, MAX(we.timestamp) as drop_time
			FROM windowed_events we
			WHERE we.m%d
			  AND we.session_id NOT IN (
				SELECT DISTINCT session_id FROM windowed_events WHERE m%d
			  )
			GROUP BY we.session_id
		),
		exit_pages AS (
			SELECT e.path, COUNT(DISTINCT ds.session_id) as visitors
			FROM dropped_sessions ds
			JOIN events e ON e.session_id = ds.session_id
				AND e.site_id = $1
				AND e.excluded = false AND e.cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("e.")+`
				AND e.event_name = 'pageview'
				AND e.timestamp > ds.drop_time
				AND e.timestamp <= ds.drop_time + INTERVAL '1 hour'
			GROUP BY e.path
			ORDER BY visitors DESC
			LIMIT 10
		)
		SELECT path, visitors FROM exit_pages
	`,
		strings.Join(stepBoolCols, ", "),
		strings.Join(allStepConditions, " OR "),
		funnelVisitFilterPG(filterClause, funnelExitWindowPG),
		funnelScanLookahead,
		currentStep,
		nextStep,
	)

	queryCtx, cancel := context.WithTimeout(ctx, funnelStatsQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(queryCtx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("exit pages query failed: %w", err)
	}
	defer rows.Close()

	var pages []ExitPage
	for rows.Next() {
		var ep ExitPage
		if err := rows.Scan(&ep.Path, &ep.Visitors); err != nil {
			return nil, fmt.Errorf("exit pages scan failed: %w", err)
		}
		pages = append(pages, ep)
	}

	return pages, rows.Err()
}

// FunnelTrends represents conversion rate trends over time.
// * Rates are nullable per bucket: a day with zero entrants has no conversion
// * rate — emitting 0.0 made an empty day indistinguishable from a day where
// * every entrant dropped. Entered carries the per-bucket denominator so the
// * frontend can gate small-n buckets instead of plotting 1-visitor artifacts.
// * (The per-step Steps series was dropped 31-08-2026 — computed and shipped
// * since birth, read by nothing, and keyed by step NAME so duplicate names
// * silently collapsed.)
// * Completed (added 01-12-2026) is the per-bucket numerator: the sessions that
// * entered in that bucket and reached the last step. A chart of completions
// * reads it directly; rebuilding it as entered x overall / 100 came back off by
// * one wherever the rate had been rounded.
type FunnelTrends struct {
	Dates     []string   `json:"dates"`
	Overall   []*float64 `json:"overall"`
	Entered   []int      `json:"entered"`
	Completed []int      `json:"completed"`
}

// * GetFunnelTrends calculates conversion rate trends over time.
// *
// * 🔑 PULSE-182 (01-10-2026 fix-round): an UNFILTERED, DAY-ALIGNED range now
// * goes through readFunnelTrendsMerged — funnel_daily for confirmed closed
// * days, a live day-scoped fan-out for today and anything unconfirmed —
// * instead of unconditionally running the single whole-range chained scan
// * below. That scan was itself a 31-08-2026 fix (it used to run the full
// * funnel query once per bucket, sequentially: a 30-day day-granular request
// * was 30 heavy scans per poll) and is CORRECT and still used for everything
// * the merged reader cannot answer — a filtered view (funnel_daily is built
// * UNFILTERED by design, D3's own scope boundary) or a range that is not
// * exactly whole site-local days (period=1h/24h; funnelRangeIsRollupEligible
// * is the SAME gate GetFunnelStats/PreviewFunnelStats already sit behind) —
// * but on the measured 10M-pageview/30-day fixture it was also the single
// * slowest funnel read in the product: one chained scan over the WHOLE
// * range timed out past 60s where the equivalent single-day query (the same
// * primitive the merged reader and the rollup writer both already share)
// * runs in low hundreds of milliseconds. The missing piece was never the
// * per-day decomposition this file's own history already describes below —
// * it was that funnel_daily (migration 209) did not exist yet when that
// * decomposition was reverted FOR THIS SURFACE SPECIFICALLY on 31-08-2026;
// * GetFunnelStats and PreviewFunnelStats already gained their own rollup/
// * day-fan-out readers once it landed (readFunnelStatsMerged, fanOutFunnelDays)
// * — this was the one saved-funnel surface that dispatch never reached.
// *
// * How one scan can bucket honestly (unchanged, for the raw path): a
// * session's entry day is well-defined (MIN step-1 time), and session_id
// * rotates at the site's own midnight, so a session cannot straddle two
// * site-local days — grouping entries by their site-tz day is exactly
// * equivalent to scanning each day separately, which is exactly what the
// * merged reader does explicitly. Week buckets are Go-side sums of their
// * member days either way, preserving the historical [from, from+7d) bucket
// * boundaries (NOT Postgres's date_trunc('week') Mondays).
func (c *Client) GetFunnelTrends(ctx context.Context, funnelID, siteID string, from, to time.Time, interval string, pf PageFilters) (*FunnelTrends, error) {
	ctx = withFunnelQuerySlots(c.withFunnelDataFloor(ctx, siteID), siteID)
	// 1. Load the funnel definition
	funnel, err := c.GetFunnelByID(ctx, funnelID, siteID)
	if err != nil {
		return nil, fmt.Errorf("get funnel trends: %w", err)
	}

	if len(funnel.Steps) == 0 {
		return &FunnelTrends{Dates: []string{}, Overall: []*float64{}, Entered: []int{}, Completed: []int{}}, nil
	}
	// The funnel's own visits (migration 291) hold for every day of it, on top of the page's filters.
	pf.FunnelVisits = funnel.VisitFilters()

	// ReDoS mitigation: bound regex compile time before querying
	compileCtx, cancel := context.WithTimeout(ctx, regexCompileTimeout)
	defer cancel()
	for _, step := range funnel.Steps {
		if step.GetCategory() == "page" && step.Type == "regex" {
			if err := compileRegexWithTimeout(compileCtx, step.Value); err != nil {
				return nil, fmt.Errorf("invalid or unsafe regex in funnel step: %w", err)
			}
		}
	}

	// 2. Generate date buckets — calendar-aware walk in the range's own
	// * location (parseDateRange anchors from/to to the site timezone), so a
	// * DST fall-back day's 25th hour stays inside its own bucket.
	var buckets []time.Time
	current := from
	for !current.After(to) {
		buckets = append(buckets, current)
		if interval == "week" {
			current = current.AddDate(0, 0, 7)
		} else {
			current = current.AddDate(0, 0, 1)
		}
	}

	trends := &FunnelTrends{
		Dates:     make([]string, len(buckets)),
		Overall:   make([]*float64, len(buckets)),
		Entered:   make([]int, len(buckets)),
		Completed: make([]int, len(buckets)),
	}
	for i, bucketStart := range buckets {
		trends.Dates[i] = bucketStart.Format("2006-01-02")
	}

	// 3. Per-day entered/completed counts, grouped by the SITE-TZ day of each
	// * session's entry — either from the rollup+live merged reader (the fast
	// * path, when the range qualifies) or from the single whole-range
	// * chained scan (unchanged, for everything that doesn't: a filtered view
	// * or a non-day-aligned range). See this function's own doc for why both
	// * paths agree exactly.
	type dayRow struct {
		day       time.Time
		entered   int
		completed int
	}
	var dayRows []dayRow

	if funnelRangeIsRollupEligible(from, to, pf) {
		merged, err := c.readFunnelTrendsMerged(ctx, siteID, funnel, from, to)
		if err != nil {
			return nil, fmt.Errorf("get funnel trends: %w", err)
		}
		dayRows = make([]dayRow, 0, len(merged))
		for dateStr, counts := range merged {
			day, err := time.ParseInLocation("2006-01-02", dateStr, from.Location())
			if err != nil {
				return nil, fmt.Errorf("get funnel trends: parse merged date %q: %w", dateStr, err)
			}
			dayRows = append(dayRows, dayRow{day: day, entered: counts.entered, completed: counts.completed})
		}
	} else {
		rows, err := c.funnelTrendRowsRouted(ctx, siteID, funnel.Steps, from, to, pf)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			dayRows = append(dayRows, dayRow{day: r.Day, entered: r.Entered, completed: r.Completed})
		}
	}

	// 4. Fold per-day rows into the Go-defined buckets. Days are walked
	// * independently of source order (the merged-reader path above returns
	// * them in Go map iteration order, not sorted) — a day with no entrants
	// * simply has no row, so its bucket keeps entered=0 / overall=nil.
	for _, r := range dayRows {
		dayStr := r.day.Format("2006-01-02")
		// * Find the bucket that owns this day: the last bucket whose start
		// * date-string is <= the day. Buckets are sorted; a linear pointer
		// * would do, but len(buckets) <= ~370 so a scan per row is fine.
		idx := -1
		for i := range buckets {
			if buckets[i].Format("2006-01-02") <= dayStr {
				idx = i
			} else {
				break
			}
		}
		if idx < 0 {
			// * An entry day before the first bucket cannot happen (entries are
			// * bounded to [from, to]); skip defensively rather than panic.
			continue
		}
		trends.Entered[idx] += r.entered
		trends.Completed[idx] += r.completed
	}
	for i := range buckets {
		if trends.Entered[i] > 0 {
			overall := (float64(trends.Completed[i]) / float64(trends.Entered[i])) * 100.0
			trends.Overall[i] = &overall
		}
	}

	return trends, nil
}

// FunnelTrendDay is one site-local date of GetFunnelTrends' raw path: sessions that entered the
// funnel that day and sessions that went on to reach its last step.
type FunnelTrendDay struct {
	Day       time.Time
	Entered   int
	Completed int
}

// getFunnelTrendRows is GetFunnelTrends' raw Postgres statement (the filtered / sub-day path):
// per site-local date of each session's step-1 entry, entered and completed counts. The routed
// leaf of funnelTrendRowsRouted.
func (c *Client) getFunnelTrendRows(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, filters []DimensionFilter) ([]FunnelTrendDay, error) {
	var out []FunnelTrendDay
	stepBoolCols, allStepConditions, args, argOffset := buildFunnelStepParts(siteID, steps, from, to)
	filterClause, filterArgs := BuildFilterClause(filters, argOffset+1)
	args = append(args, filterArgs...)
	tzParam := argOffset + len(filterArgs) + 1
	// * from carries the site location (parseDateRange); its name is a valid
	// * Postgres timezone ("Europe/Brussels", "UTC", ...).
	args = append(args, from.Location().String())

	stepCTEs := []string{`
		step1_completed AS (
			SELECT session_id, MIN(timestamp) as step_time
			FROM matching_events
			WHERE m1 AND timestamp <= $3
			GROUP BY session_id
		)`}
	stepCTEs = append(stepCTEs, buildChainedStepCTEs(len(steps))...)

	query := fmt.Sprintf(`
		WITH matching_events AS (
			SELECT
				session_id,
				timestamp,
				%s
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			  AND timestamp >= $2 AND timestamp <= $3::timestamptz + INTERVAL %s
			  AND (%s)
			  %s
		),
		%s
		SELECT (s1.step_time AT TIME ZONE $%d)::date AS day,
		       COUNT(*) AS entered,
		       COUNT(l.session_id) AS completed
		FROM step1_completed s1
		LEFT JOIN step%d_completed l ON l.session_id = s1.session_id
		GROUP BY 1
		ORDER BY 1
	`,
		strings.Join(stepBoolCols, ", "),
		funnelScanLookahead,
		strings.Join(allStepConditions, " OR "),
		funnelVisitFilterPG(filterClause, funnelRangeWindowPG),
		strings.Join(stepCTEs, ","),
		tzParam,
		len(steps))

	queryCtx, qcancel := context.WithTimeout(ctx, funnelStatsQueryTimeout)
	defer qcancel()

	rows, err := c.getDB().QueryContext(queryCtx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("funnel trends query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var r FunnelTrendDay
		if err := rows.Scan(&r.Day, &r.Entered, &r.Completed); err != nil {
			return nil, fmt.Errorf("funnel trends scan failed: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("funnel trends rows error: %w", err)
	}
	return out, nil
}

// * compileRegexWithTimeout runs regexp.Compile with a context deadline; returns on timeout or cancel.
// * Uses context (no time.After) so the caller can abort and request cancellation is respected.
// * regexp.Compile cannot be cancelled; the compile goroutine runs to completion then sends to the
// * buffered channel (size 1) and exits, so the goroutine does not leak. Acceptable because the
// * number of such goroutines is bounded by in-flight stats requests and we reject the request on timeout.
// *
// * ⚠️ The compile ERROR is discarded DELIBERATELY: this is a read-path
// * ReDoS-time guard, not a validity check. Validity is checked when a funnel
// * is saved or previewed (funnelspec.Validate, with Go's regexp: RE2 syntax,
// * the engine family of ClickHouse's match(), which runs the reads), and a
// * pattern stored before that check which match() refuses fails in its own
// * query, which reports it.
func compileRegexWithTimeout(ctx context.Context, pattern string) error {
	done := make(chan error, 1)
	go func() {
		_, err := regexp.Compile(pattern)
		done <- err
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("regex compilation timeout (possible ReDoS): %w", ctx.Err())
	}
}
