package database

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// * readFunnelStatsMerged is the saved-funnel (GetFunnelStats/GetAllFunnelStats)
// * rollup+live reader (PULSE-182 lane F, judge.md's Design C, §3.2 caller 3:
// * "sum funnel_daily for closed, rollup_state-confirmed days + live fan-out
// * for any day not yet confirmed (including today, always)"). Only called
// * for the UNFILTERED case — a filtered saved-funnel view keeps today's
// * whole-range getFunnelStatsOptimized call unchanged (design-C-free.md
// * §3.5: funnel_daily is built unfiltered, per D3's own framing; a filtered
// * long range is phase 2, same as every other filtered-long-range case).
// *
// * Every CLOSED day (strictly before the site-local "today" this from's
// * location resolves) that has a WRITER-CONFIRMED funnel_daily row is summed
// * from storage; every other day — today itself, always, plus any closed day
// * the writer has not yet confirmed (a brand-new funnel's unbackfilled
// * history, or a day mid-rewrite after a conviction/restore dirtied it) —
// * is computed live via the same day-scoped primitive the fan-out uses. The
// * two populations are combined with sumFunnelDayStats BEFORE the one final
// * median is taken, exactly like the pure live fan-out (mergeFunnelDayStats)
// * — concatenating raw samples first and interpolating once is what makes
// * the multi-source merge exact, not an approximation.
// *
// * 🔴 The caller (GetFunnelStats/GetAllFunnelStats, via
// * funnelRangeIsRollupEligible) guarantees [from, to] is exactly whole
// * site-local days before this is ever reached — this function, like
// * funnelDayWindows underneath it, has no way to notice a sub-day or
// * otherwise non-day-aligned range on its own, and would silently answer
// * for the containing day(s) instead (fixed 01-10-2026 at the call sites,
// * not here — see funnelRangeIsRollupEligible's doc).
func (c *Client) readFunnelStatsMerged(ctx context.Context, siteID string, funnel *Funnel, from, to time.Time) (*funnelStatsResult, error) {
	funnelID, steps := funnel.ID, funnel.Steps
	numSteps := len(steps)
	loc := from.Location()
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	windows := funnelDayWindows(from, to)

	var closedDates []string
	liveWindows := make([]struct{ start, end time.Time }, 0, len(windows))
	for _, w := range windows {
		// * A window is CLOSED iff its start is strictly before today's
		// * site-local midnight — "today" itself (start == today) is always
		// * live, matching every other rollup reader in this design (reader
		// * spec §3.2: "today is always computed live, never served from its
		// * own possibly-throttled rollup row").
		if w.start.Before(today) {
			closedDates = append(closedDates, w.start.Format("2006-01-02"))
		} else {
			liveWindows = append(liveWindows, w)
		}
	}

	// * Of the closed days, only the WRITER-CONFIRMED ones are safe to read from storage — see
	// * rollupConfirmedDays' own doc comment (rollup_confirmed.go) for what "confirmed" means,
	// * shared with R's dashboard dispatch and V's visitor-rollup reader (PULSE-182 lane
	// * contract, integration). Replaces this lane's own pre-integration
	// * funnelRollupConfirmedDates, which additionally required dirty_since IS NULL — the
	// * shared gate deliberately does NOT: a merely-dirty day still has a complete, computed
	// * aggregate, and refusing it would push a whole site's funnel history onto the slow live
	// * fan-out the instant one page-rule edit marks every historical day dirty at once.
	// * Per FUNNEL (migration 239): a stored day computed before this funnel's steps were created or
	// * last changed is not confirmed for it, so it is computed live below instead of read as 0 or
	// * as the old steps' numbers (funnelRollupConfirmedDays).
	confirmed, confirmErr := c.funnelRollupConfirmedDays(ctx, siteID, funnel, closedDates, loc)
	if confirmErr != nil {
		// * Fail OPEN to the slower-but-always-correct path, never serve a
		// * row this lane cannot prove is fresh. Logged once per call rather
		// * than silently — the engineering rule "no silent failures" — but not
		// * returned as an error: a reader that 500s because a FRESHNESS
		// * CHECK failed, when the live fallback is perfectly able to answer
		// * the request, is its own correctness bug.
		slog.Warn("funnel rollup confirmation check failed; falling back to live for every closed day", "error", confirmErr, "siteID", siteID, "funnelID", funnelID)
		confirmed = map[string]bool{}
	}

	floor := c.funnelFloorFrom(ctx, siteID)
	var rollupDates []string
	for _, date := range closedDates {
		if confirmed[date] {
			rollupDates = append(rollupDates, date)
		} else {
			d, err := time.ParseInLocation("2006-01-02", date, loc)
			if err != nil {
				return nil, fmt.Errorf("readFunnelStatsMerged: parse date %q: %w", date, err)
			}
			// * A day before the site's first counted pageview counts nothing: no query (funnels_request_bounds.go).
			if floor.beforeData(ctx, d, siteID) {
				continue
			}
			liveWindows = append(liveWindows, struct{ start, end time.Time }{d, d.AddDate(0, 0, 1)})
		}
	}

	rollupSum, err := c.readFunnelDailyDays(ctx, siteID, funnelID, numSteps, rollupDates)
	if err != nil {
		return nil, fmt.Errorf("readFunnelStatsMerged: read funnel_daily: %w", err)
	}

	liveDays, err := c.fanOutFunnelDayWindows(ctx, siteID, steps, funnel.VisitFilters(), liveWindows)
	if err != nil {
		return nil, fmt.Errorf("readFunnelStatsMerged: live fan-out: %w", err)
	}

	combined := sumFunnelDayStats(append([]*funnelDayStats{rollupSum}, liveDays...), numSteps)
	return funnelStatsResultFromDay(combined, numSteps), nil
}

// * readFunnelDailyDays sums funnel_daily across the given dates for one
// * (site, funnel) into ONE combined day-shaped value, in the same shape
// * sumFunnelDayStats produces from live day queries — so the caller can
// * combine a rollup sum and a live sum with the identical function. A
// * step_no the current funnel definition no longer has (a stale row from
// * before a step-count edit, not yet pruned by the next writer pass for
// * that day) is skipped defensively rather than indexed out of range —
// * writeFunnelsDay's own DELETE-before-INSERT keeps this from persisting
// * past the next write, but a reader must not assume that write has
// * happened yet for every date it is about to read.
func (c *Client) readFunnelDailyDays(ctx context.Context, siteID, funnelID string, numSteps int, dates []string) (*funnelDayStats, error) {
	empty := &funnelDayStats{
		reached:        make([]int, numSteps),
		fromPrevTimes:  make([][]float64, numSteps),
		fromEntryTimes: make([][]float64, numSteps),
	}
	if len(dates) == 0 {
		return empty, nil
	}
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	// * PUL-17 Phase 2: the stored days come from funnelDailyRowsRouted — ClickHouse's
	// * pulse.funnel_daily with CH_READ_FUNNEL_ROLLUP on, its only store (funnel_daily_ch.go).
	rows, err := c.funnelDailyRowsRouted(ctx, siteID, funnelID, dates, true)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		idx := r.StepNo - 1
		if idx < 0 || idx >= numSteps {
			continue
		}
		empty.reached[idx] += int(r.Reached)
		empty.fromPrevTimes[idx] = append(empty.fromPrevTimes[idx], r.FromPrev...)
		empty.fromEntryTimes[idx] = append(empty.fromEntryTimes[idx], r.FromEntry...)
	}
	return empty, nil
}

// * fanOutFunnelDayWindows is fanOutFunnelDays' concurrency body, factored out
// * so the saved-funnel reader can fan out an ARBITRARY, non-contiguous set
// * of windows (today, plus whichever closed days turned out unconfirmed) —
// * fanOutFunnelDays itself always walks a contiguous [from,to], which the
// * saved-funnel reader's live set is generally not. Returns the per-window
// * results unmerged so the caller can sum them alongside a separately
// * fetched rollup sum before taking one final median (see
// * readFunnelStatsMerged's doc for why that ordering matters). visits are the funnel's own
// * (Funnel.VisitFilters): a live day counts the same visits as the stored days beside it.
func (c *Client) fanOutFunnelDayWindows(ctx context.Context, siteID string, steps []FunnelStep, visits []DimensionFilter, windows []struct{ start, end time.Time }) ([]*funnelDayStats, error) {
	if len(windows) == 0 {
		return nil, nil
	}
	days := make([]*funnelDayStats, len(windows))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(funnelDayFanoutLimit)
	for i, w := range windows {
		g.Go(func() error {
			d, err := c.funnelDayStatsRouted(gctx, siteID, steps, w.start, w.end, PageFilters{FunnelVisits: visits})
			if err != nil {
				return err
			}
			days[i] = d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return days, nil
}

// * funnelTrendDayCounts holds ONE site-local day's entered (step 1 reached)
// * and completed (final step reached) counts for the trend reader — a
// * slimmed sibling of funnelDayStats that drops the raw per-transition
// * timing-sample arrays GetFunnelTrends never consumes (it only ever plots
// * entered counts and an overall conversion rate, never step timing).
type funnelTrendDayCounts struct {
	entered   int
	completed int
}

// * readFunnelTrendsMerged is GetFunnelTrends' rollup+live reader —
// * readFunnelStatsMerged's sibling for the trend chart (PULSE-182 lane F,
// * 01-10-2026 fix-round: GetFunnelTrends was the one saved-funnel surface
// * still running its original one-chained-whole-range scan uncondition
// * -ally, timing out at 30d on the fixture — see that function's own doc).
// * It needs one (entered, completed) pair PER SITE-LOCAL DAY in the range
// * rather than one summed range total, so GetFunnelTrends can fold whatever
// * this returns into its day/week buckets exactly as it already does for the
// * raw query's per-day rows — only where the per-day counts come from
// * changes, never the bucket-folding arithmetic itself.
// *
// * Same CLOSED-day/CONFIRMED-day split as readFunnelStatsMerged (see its
// * doc): a closed day with a writer-confirmed funnel_daily row is read from
// * storage, "today" is always live, and any closed day funnel_daily has not
// * yet confirmed (an unbackfilled history, or a day mid-rewrite) is computed
// * live via the identical day-scoped primitive (getFunnelDayStats) that
// * underlies the writer's own row for every OTHER day — so a day's count is
// * byte-identical whichever source answers it, never an approximation.
// *
// * 🔴 The caller (GetFunnelTrends) guarantees [from, to] is exactly whole
// * site-local days before this is ever reached, via the SAME
// * funnelRangeIsRollupEligible gate the saved-funnel reader sits behind —
// * see that function's doc for why a sub-day/rolling range must never reach
// * here (funnelDayWindows can only ever answer in whole days).
func (c *Client) readFunnelTrendsMerged(ctx context.Context, siteID string, funnel *Funnel, from, to time.Time) (map[string]*funnelTrendDayCounts, error) {
	funnelID, steps := funnel.ID, funnel.Steps
	numSteps := len(steps)
	loc := from.Location()
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	windows := funnelDayWindows(from, to)
	out := make(map[string]*funnelTrendDayCounts, len(windows))

	type dateWindow struct {
		date       string
		start, end time.Time
	}

	var closedDates []string
	var liveWindows []dateWindow
	for _, w := range windows {
		date := w.start.Format("2006-01-02")
		if w.start.Before(today) {
			closedDates = append(closedDates, date)
		} else {
			liveWindows = append(liveWindows, dateWindow{date, w.start, w.end})
		}
	}

	// * Per funnel, like readFunnelStatsMerged (funnelRollupConfirmedDays).
	confirmed, confirmErr := c.funnelRollupConfirmedDays(ctx, siteID, funnel, closedDates, loc)
	if confirmErr != nil {
		// * Fail OPEN to the slower-but-always-correct live path — same
		// * reasoning as readFunnelStatsMerged's identical guard.
		slog.Warn("funnel trend rollup confirmation check failed; falling back to live for every closed day", "error", confirmErr, "siteID", siteID, "funnelID", funnelID)
		confirmed = map[string]bool{}
	}

	floor := c.funnelFloorFrom(ctx, siteID)
	var rollupDates []string
	for _, date := range closedDates {
		if confirmed[date] {
			rollupDates = append(rollupDates, date)
		} else {
			d, err := time.ParseInLocation("2006-01-02", date, loc)
			if err != nil {
				return nil, fmt.Errorf("readFunnelTrendsMerged: parse date %q: %w", date, err)
			}
			// * Before the site's first counted pageview: a zero day, no query (funnels_request_bounds.go).
			if floor.beforeData(ctx, d, siteID) {
				out[date] = &funnelTrendDayCounts{}
				continue
			}
			liveWindows = append(liveWindows, dateWindow{date, d, d.AddDate(0, 0, 1)})
		}
	}

	if len(rollupDates) > 0 {
		rollupCounts, err := c.readFunnelDailyDayCounts(ctx, siteID, funnelID, numSteps, rollupDates)
		if err != nil {
			return nil, fmt.Errorf("readFunnelTrendsMerged: read funnel_daily: %w", err)
		}
		for date, counts := range rollupCounts {
			out[date] = counts
		}
	}

	if len(liveWindows) > 0 {
		var mu sync.Mutex
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(funnelDayFanoutLimit)
		for _, w := range liveWindows {
			w := w
			g.Go(func() error {
				d, err := c.funnelDayStatsRouted(gctx, siteID, steps, w.start, w.end, PageFilters{FunnelVisits: funnel.VisitFilters()})
				if err != nil {
					return err
				}
				var counts funnelTrendDayCounts
				if numSteps > 0 && len(d.reached) >= numSteps {
					counts.entered = d.reached[0]
					counts.completed = d.reached[numSteps-1]
				}
				mu.Lock()
				out[w.date] = &counts
				mu.Unlock()
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, fmt.Errorf("readFunnelTrendsMerged: live fan-out: %w", err)
		}
	}

	return out, nil
}

// * readFunnelDailyDayCounts is readFunnelDailyDays' PER-DATE sibling: instead
// * of summing every date's row into one combined range total, it keeps each
// * date's own (entered, completed) pair — the shape the trend chart's
// * per-day/per-week buckets need, as opposed to readFunnelStatsMerged's
// * one-range-total callers (GetFunnelStats/GetAllFunnelStats). Only step 1
// * (entered) and the funnel's current last step (completed) are read out —
// * the trend chart has never plotted intermediate steps (the per-step Steps
// * series was dropped 31-08-2026, FunnelTrends' own doc) — but every step's
// * row is still scanned so a date with ONLY an intermediate step_no row
// * (defensive; the writer always writes every step together) cannot be
// * mistaken for a date with no row at all.
func (c *Client) readFunnelDailyDayCounts(ctx context.Context, siteID, funnelID string, numSteps int, dates []string) (map[string]*funnelTrendDayCounts, error) {
	out := make(map[string]*funnelTrendDayCounts, len(dates))
	if len(dates) == 0 || numSteps == 0 {
		return out, nil
	}
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	// * PUL-17 Phase 2: routed like readFunnelDailyDays (counts only: the trend never reads the
	// * samples, so neither engine ships them).
	rows, err := c.funnelDailyRowsRouted(ctx, siteID, funnelID, dates, false)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		// * A step_no the current funnel definition no longer has (a stale
		// * row from before a step-count edit, not yet pruned for this date)
		// * is skipped defensively — same reasoning as readFunnelDailyDays.
		if r.StepNo < 1 || r.StepNo > numSteps {
			continue
		}
		counts := out[r.Date]
		if counts == nil {
			counts = &funnelTrendDayCounts{}
			out[r.Date] = counts
		}
		// * Summed, not assigned: a (date, step) is one row in a correct read (ClickHouse's
		// * FINAL), so this equals assignment for every correct read,
		// * and a read that ever returned a superseded version beside the live one would double
		// * the day visibly instead of keeping whichever row came last (the same fold as
		// * readFunnelDailyDays').
		if r.StepNo == 1 {
			counts.entered += int(r.Reached)
		}
		if r.StepNo == numSteps {
			counts.completed += int(r.Reached)
		}
	}
	return out, nil
}
