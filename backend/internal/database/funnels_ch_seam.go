package database

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ─── Funnels: the ClickHouse seam (PULSE-236 Track D, plan §9.3) ────────────────────────────────
//
// The funnel reads route their LIVE scans — the per-day primitive and the whole-range chained
// query — through routeRead under surface CHFunnelsSurface. This package cannot import the
// ClickHouse client (chdash imports database), so the ClickHouse arm is installed at boot
// (SetFunnelCHArms, the SetCHReadModeResolver pattern); with no arm installed, or a ctx the api
// layer did not tag, every call is the unchanged Postgres leaf. `funnel_daily` (pulse.funnel_daily,
// CH_READ_FUNNEL_ROLLUP, funnel_daily_ch.go) stays the source of confirmed closed days either way:
// what moves here is every scan of raw events.

// CHFunnelsSurface is the CH_READ_<SURFACE> name the funnel routes register — CH_READ_FUNNELS.
const CHFunnelsSurface = "funnels"

// FunnelCHArms is the ClickHouse side of the seam.
type FunnelCHArms struct {
	// DayStats answers queryFunnelDayStats for [dayStart, dayEnd) (entries in the window, later
	// steps up to 26 h past dayEnd): reach per step and raw transition samples.
	DayStats func(ctx context.Context, siteID string, steps []FunnelStep, dayStart, dayEnd time.Time, pf PageFilters) (*FunnelDayRollup, error)
	// ExitPages answers getExitPagesForStep: the top 10 exit pages of sessions that matched step
	// stepIdx+1 but not stepIdx+2 in [from, to].
	ExitPages func(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, pf PageFilters, stepIdx int) ([]ExitPage, error)
	// Breakdown answers GetFunnelBreakdown's statement: per entry-dimension value, entrants and the
	// sessions reaching targetStep (1-based), top 20, for entries in [from, to].
	Breakdown func(ctx context.Context, siteID string, steps []FunnelStep, targetStep int, dimension string, from, to time.Time, pf PageFilters) ([]FunnelBreakdownEntry, error)
	// Trends answers getFunnelTrendRows: per site-local entry date (in tz), entered and completed
	// counts for entries in [from, to].
	Trends func(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, tz string, pf PageFilters) ([]FunnelTrendDay, error)
}

var (
	funnelCHArmsMu sync.RWMutex
	funnelCHArms   *FunnelCHArms
)

// SetFunnelCHArms installs the ClickHouse arms (cmd/server at boot). nil uninstalls.
func SetFunnelCHArms(a *FunnelCHArms) {
	funnelCHArmsMu.Lock()
	funnelCHArms = a
	funnelCHArmsMu.Unlock()
}

func currentFunnelCHArms() *FunnelCHArms {
	funnelCHArmsMu.RLock()
	defer funnelCHArmsMu.RUnlock()
	return funnelCHArms
}

var errFunnelCHUnconfigured = errors.New("funnels: no ClickHouse arm installed")

// 🔑 A page REGEX step routes like every other step (PUL-17, 09-10-2026): its semantics are RE2's,
// ClickHouse's `match`. They used to read Postgres only, because ARE (Postgres `~`) and RE2 differ
// beyond syntax — ARE's `\b` is a backspace where RE2's is a word boundary, `\w`/`\d`/`\s` follow the
// locale in ARE and ASCII in RE2. Measured on production 09-10-2026, the one stored regex step
// uses none of those escapes and matched the same 14 of 80 distinct paths over 30 days on both
// engines. A pattern saved from now on means what RE2 says, and save checks it as RE2 too
// (funnelspec.Validate, Go's regexp): the Postgres check it replaced stored patterns match()
// refuses, such as a back-reference.

// funnelDayStatsRouted is getFunnelDayStats behind the read router.
func (c *Client) funnelDayStatsRouted(ctx context.Context, siteID string, steps []FunnelStep, dayStart, dayEnd time.Time, pf PageFilters) (*funnelDayStats, error) {
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return routeRead(ctx,
		pgLeafForPage(pf, func(ctx context.Context) (*funnelDayStats, error) {
			return c.getFunnelDayStats(ctx, siteID, steps, dayStart, dayEnd, pf.Dimensions)
		}),
		func(ctx context.Context) (*funnelDayStats, error) {
			a := currentFunnelCHArms()
			if a == nil || a.DayStats == nil {
				return nil, errFunnelCHUnconfigured
			}
			r, err := a.DayStats(ctx, siteID, steps, dayStart, dayEnd, pf)
			if err != nil {
				return nil, err
			}
			return &funnelDayStats{reached: r.Reached, fromPrevTimes: r.FromPrevTimes, fromEntryTimes: r.FromEntryTimes}, nil
		})
}

// funnelStatsOptimizedRouted is getFunnelStatsOptimized behind the read router. The ClickHouse
// arm is the per-day primitive over the whole range — entries in [from, to] (to + 1 µs as the
// exclusive bound, equal at the product's microsecond timestamp resolution, funnelDayStats' own
// boundary note), later steps up to 26 h past it — with medians taken from its raw samples by
// funnelStatsResultFromDay, the same interpolation the per-day path already proves equal to
// PERCENTILE_CONT.
func (c *Client) funnelStatsOptimizedRouted(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, pf PageFilters) (*funnelStatsResult, error) {
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return routeRead(ctx,
		pgLeafForPage(pf, func(ctx context.Context) (*funnelStatsResult, error) {
			return c.getFunnelStatsOptimized(ctx, siteID, steps, from, to, pf.Dimensions)
		}),
		func(ctx context.Context) (*funnelStatsResult, error) {
			a := currentFunnelCHArms()
			if a == nil || a.DayStats == nil {
				return nil, errFunnelCHUnconfigured
			}
			r, err := a.DayStats(ctx, siteID, steps, from, to.Add(time.Microsecond), pf)
			if err != nil {
				return nil, err
			}
			d := &funnelDayStats{reached: r.Reached, fromPrevTimes: r.FromPrevTimes, fromEntryTimes: r.FromEntryTimes}
			return funnelStatsResultFromDay(d, len(steps)), nil
		})
}

// exitPagesForStepRouted is getExitPagesForStep behind the read router. It takes one of the site's funnel query slots
// like every other read on the saved-funnel path (PUL-93), so the site's bound counts it too.
func (c *Client) exitPagesForStepRouted(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, pf PageFilters, stepIdx int) ([]ExitPage, error) {
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return routeRead(ctx,
		pgLeafForPage(pf, func(ctx context.Context) ([]ExitPage, error) {
			return c.getExitPagesForStep(ctx, siteID, steps, from, to, pf.Dimensions, stepIdx)
		}),
		func(ctx context.Context) ([]ExitPage, error) {
			a := currentFunnelCHArms()
			if a == nil || a.ExitPages == nil {
				return nil, errFunnelCHUnconfigured
			}
			return a.ExitPages(ctx, siteID, steps, from, to, pf, stepIdx)
		})
}

// funnelTrendRowsRouted is getFunnelTrendRows behind the read router. The entry date is computed in
// from's location (parseDateRange anchors the range to the site's timezone), on both engines. It takes
// one of the site's funnel query slots like every other read on the saved-funnel path: it is a whole
// range's scan, and it ran outside the site's bound.
func (c *Client) funnelTrendRowsRouted(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, pf PageFilters) ([]FunnelTrendDay, error) {
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return routeRead(ctx,
		pgLeafForPage(pf, func(ctx context.Context) ([]FunnelTrendDay, error) {
			return c.getFunnelTrendRows(ctx, siteID, steps, from, to, pf.Dimensions)
		}),
		func(ctx context.Context) ([]FunnelTrendDay, error) {
			a := currentFunnelCHArms()
			if a == nil || a.Trends == nil {
				return nil, errFunnelCHUnconfigured
			}
			return a.Trends(ctx, siteID, steps, from, to, from.Location().String(), pf)
		})
}

// funnelBreakdownRouted is GetFunnelBreakdown's statement behind the read router, pgLeaf its Postgres
// leaf. It takes one of the site's funnel query slots like every other read on the saved-funnel path: it
// is a whole range's scan, and it ran outside the site's bound.
func funnelBreakdownRouted(ctx context.Context, siteID string, steps []FunnelStep, targetStep int, dimension string, from, to time.Time, pf PageFilters, pgLeaf func(context.Context) ([]FunnelBreakdownEntry, error)) ([]FunnelBreakdownEntry, error) {
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return routeRead(ctx, pgLeafForPage(pf, pgLeaf), func(ctx context.Context) ([]FunnelBreakdownEntry, error) {
		a := currentFunnelCHArms()
		if a == nil || a.Breakdown == nil {
			return nil, errFunnelCHUnconfigured
		}
		return a.Breakdown(ctx, siteID, steps, targetStep, dimension, from, to, pf)
	})
}
