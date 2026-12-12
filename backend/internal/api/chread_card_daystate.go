package api

import (
	"context"
	"errors"
	"log/slog"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── PULSE-338 (pulse-backend#1067): /stats and /daily read only their own card from day-state ──
//
// chStatsArm keeps only a shared build's headline and chSeriesArm only one series grain, but a
// shared build answered from per-day state (sharedBuildFromDaystate → GetSharedBuildDaystate)
// merges EVERY card group: measured 06-10-2026 on the largest site, a closed single day's /stats
// miss ran 23 ClickHouse statements in 2.9 s (up to 6.6 s under load), of which the headline it
// returned took 64 ms; the hourly series it needed for /daily took 17 ms. A previous-period /stats
// range is never the dashboard's own range, so it was almost always that fresh full build.
//
// narrowCardRead answers those two arms first, before sharedBuildOrDirect:
//
//  1. a live shared build already cached for the same key answers for free (Peek: no build, no
//     singleflight join), so a card read beside a dashboard view still shares its numbers;
//  2. otherwise the headline or the one series grain is read from per-day state alone, under the
//     same pod-wide CLICKHOUSE_LIVE_CONCURRENCY slot the dashboard's own day-state read takes
//     (buildDashboardViaDaystate), with the same eligibility (DASHBOARD_CH_DAYSTATE "on", the
//     client available, daystateRangeShapeOK) and the same pinned generations;
//  3. anything else — filtered, shadow, ineligible day, busy gate, any error — reports false and
//     the arm runs sharedBuildOrDirect exactly as before, so this can only remove work.
//
// No watermark pre-wait, as on the dashboard route's day-state path: state's freshness is the
// per-day verdict (chdash.evaluateDay) against the watermark the read itself takes.

// statsDaystate and seriesDaystate are the narrow day-state reads, swappable only by a test in
// this package so the routing can be proven without a live ClickHouse.
var statsDaystate = func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, openDayMode string) (*database.Stats, error) {
	return cc.GetStatsDaystate(ctx, in, openDayMode)
}

var seriesDaystate = func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, interval, openDayMode string) ([]*database.DailyStat, error) {
	return cc.GetSeriesDaystate(ctx, in, interval, openDayMode)
}

// narrowCardRead is steps 1–3 above for one card. card labels pulse_daystate_card_read_total
// ("stats" | "series"); shapeInterval is the interval daystateRangeShapeOK checks ("day" for the
// headline, which has no grain; the request's own for a series). fromBuild extracts the card
// from a cached shared build, fromState reads it from per-day state. ok=false means "run the
// shared build"; it never carries an error, because every failure here has that same answer.
func narrowCardRead[T any](ctx context.Context, cfg DashboardEngineConfig, cc *chdash.Client, card, siteID string, in database.TodaySinglePassInput,
	shapeInterval string, pf database.PageFilters,
	fromBuild func(*chdash.SharedBuild) T, fromState func(context.Context, database.TodaySinglePassInput, string) (T, error)) (T, bool) {
	var zero T
	// A shadow comparison keeps the path it was designed to compare (sharedBuildOrDirect's own
	// shadow gate and skew metadata). Filtered reads have no per-day state (design ruling Q5):
	// daystateRangeShapeOK below refuses them.
	if analytics.IsShadowRead(ctx) {
		return zero, false
	}
	// * PUL-17: a read that merges imported history takes the shared build, which merges it and
	// * is keyed by it (SharedBuildKey.Imported); the narrow reads and the Peek below know neither.
	if importedMergeFrom(ctx) != nil || in.Imported != nil || importedErrFrom(ctx) != nil {
		return zero, false
	}
	dsCfg := daystateEngineConfig()
	if daystateMode(dsCfg) != "on" || !sharedBuildDaystateAvailable(dsCfg.Client) {
		return zero, false
	}
	if !daystateCardRangeShapeOK(pf, shapeInterval, in.StartDate, in.EndDate, in.Loc, daystateOpenDayMode(dsCfg)) {
		return zero, false
	}

	if cfg.SharedBuilds != nil {
		key := chdash.NewSharedBuildKey(siteID, in.StartDate, in.EndDate, cache.PageFilterHash(pf), false)
		if sb, ok := cfg.SharedBuilds.Peek(key, 0); ok {
			metrics.DaystateCardReadTotal.WithLabelValues(card, "cached_build").Inc()
			return fromBuild(sb), true
		}
	}

	release, err := acquireDashboardCHLiveSlot(ctx)
	if err != nil {
		// The shared build takes its own turn on the same gate; a gate that stays full there
		// classifies as "busy" and serves Postgres, exactly as before this read existed.
		metrics.DaystateCardReadTotal.WithLabelValues(card, "fallback_busy").Inc()
		return zero, false
	}
	v, err := fromState(ctx, in, daystateOpenDayMode(dsCfg))
	release()
	if err == nil {
		metrics.DaystateCardReadTotal.WithLabelValues(card, "served_state").Inc()
		return v, true
	}
	if errors.Is(err, chdash.ErrDaystateIneligible) {
		metrics.DaystateCardReadTotal.WithLabelValues(card, "fallback_ineligible").Inc()
		return zero, false
	}
	metrics.DaystateCardReadTotal.WithLabelValues(card, "fallback_error").Inc()
	slog.Warn("card read: day-state read failed; running the shared build", "siteID", siteID, "card", card, "error", err)
	return zero, false
}
