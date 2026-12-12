package journeys

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
)

// RebuildRange recomputes a site's Journeys (the ClickHouse Journeys store, PUL-17) from its
// CURRENT events, replacing each site-local day as a new generation (chjourneys.Store) together
// with its journey_day_state completion row (database.ReplaceFlowDay), so a page-rule or
// learned-grouping change that rewrote stored paths reaches Journeys too (PULSE-131). The forward
// FlowAggregator cannot do this: it processes each site-local day exactly once and never revisits
// it. With no journeys writer installed (a deployment that stores Journeys nowhere) there is
// nothing to rebuild, and it returns 0 days.
//
// The window is bounded on both sides, and each bound protects something:
//
//   - Lower: from is the earliest instant whose raw events still exist (the reprocess window's
//     retention cutoff, or the site's first event for a keep-forever site). A day before it has
//     no events left to recompute from, so replacing it would DELETE Journeys history that can
//     never be rebuilt. When fromIsMidDay is true (a retention cutoff, which falls at an arbitrary
//     instant), the site-local day containing from is only partly backed by events and is skipped
//     unless from is exactly that day's midnight. When it is false (a site's first event: nothing
//     precedes it), that day is complete and included.
//
//   - Upper: the last day the forward aggregator has FINISHED (GetLastCompletedFlowDate —
//     PULSE-284, pulse-backend#992).
//     Writing a later day would move that watermark past days the forward aggregator has not
//     finished yet, and it would then skip them forever; it would also mean this function and the
//     forward aggregator racing to write the SAME day, which journey_day_state exists precisely to
//     make never happen. Days after the watermark need nothing from here: the forward
//     aggregator will process them from the already-rewritten events.
//
// The forward aggregator writes days AFTER the watermark and this writes days at or before it, but
// a reset or the retention purge can run at any time, and a forward day computed just before the
// watermark moved can still be in flight. Every day write therefore holds the site's Journeys lock
// (database/journeys_lock.go). Returns the number of days replaced.
func RebuildRange(ctx context.Context, db *database.Client, siteID string, from time.Time, fromIsMidDay bool) (int, error) {
	if chjourneys.CurrentWriter() == nil {
		slog.Info("journeys rebuild skipped: no journeys writer installed, Journeys are stored nowhere", "siteID", siteID)
		return 0, nil
	}
	last, err := db.GetLastCompletedFlowDate(ctx, siteID)
	if err != nil {
		return 0, fmt.Errorf("journeys rebuild: last completed flow date: %w", err)
	}
	if last.IsZero() {
		return 0, nil // * nothing completed yet: the forward aggregator will build every day from the rewritten events.
	}

	loc := time.UTC
	tzs, err := db.GetSiteTimezones(ctx, []string{siteID})
	if err != nil {
		return 0, fmt.Errorf("journeys rebuild: site timezone: %w", err)
	}
	if tz := tzs[siteID]; tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}

	fromLocal := from.In(loc)
	start := time.Date(fromLocal.Year(), fromLocal.Month(), fromLocal.Day(), 0, 0, 0, 0, loc)
	if fromIsMidDay && !fromLocal.Equal(start) {
		start = start.AddDate(0, 0, 1)
	}
	// * flow_date is a DATE: read its calendar day back in the site's own zone, the zone the
	// * forward aggregator used to write it.
	end := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, loc)

	days := 0
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if err := ctx.Err(); err != nil {
			return days, err
		}
		if err := rebuildDay(ctx, db, siteID, d); err != nil {
			return days, err
		}
		days++
	}
	slog.Info("journeys rebuilt for regrouped paths", "siteID", siteID, "days", days,
		"from", start.Format("2006-01-02"), "to", end.Format("2006-01-02"))
	return days, nil
}

// RebuildDays is RebuildRange for named days: each civil date in dates (its year, month and day; the clock and zone are
// ignored) is recomputed as the site-local day it names and replaced, as RebuildRange replaces one. The page-rule
// rewrite once ClickHouse is the system of record calls it for the days its rewritten rows reach (reprocess.Trigger),
// instead of every day of the window. The caller passes only days whose raw events are all still there (from its
// rewrite window's start on). The upper bound is RebuildRange's: a day after the last one the forward aggregator
// FINISHED is left to it, since it builds that day from the rewritten rows anyway. Returns the number of days replaced.
func RebuildDays(ctx context.Context, db *database.Client, siteID string, dates []time.Time) (int, error) {
	if len(dates) == 0 {
		return 0, nil
	}
	if chjourneys.CurrentWriter() == nil {
		slog.Info("journeys rebuild skipped: no journeys writer installed, Journeys are stored nowhere", "siteID", siteID)
		return 0, nil
	}
	last, err := db.GetLastCompletedFlowDate(ctx, siteID)
	if err != nil {
		return 0, fmt.Errorf("journeys rebuild: last completed flow date: %w", err)
	}
	if last.IsZero() {
		return 0, nil
	}
	loc := time.UTC
	tzs, err := db.GetSiteTimezones(ctx, []string{siteID})
	if err != nil {
		return 0, fmt.Errorf("journeys rebuild: site timezone: %w", err)
	}
	if tz := tzs[siteID]; tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	end := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, loc)
	days := 0
	for _, date := range dates {
		if err := ctx.Err(); err != nil {
			return days, err
		}
		d := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, loc)
		if d.After(end) {
			continue
		}
		if err := rebuildDay(ctx, db, siteID, d); err != nil {
			return days, err
		}
		days++
	}
	return days, nil
}

// rebuildDay recomputes one site-local day d (its midnight in the site's zone) from the stored events and replaces it.
func rebuildDay(ctx context.Context, db *database.Client, siteID string, d time.Time) error {
	flows, transitions, err := computeDay(ctx, db, siteID, d, d.AddDate(0, 0, 1))
	if err != nil {
		return fmt.Errorf("journeys rebuild: compute %s: %w", d.Format("2006-01-02"), err)
	}
	// * PUL-17: under the site's Journeys lock, the store write first, as processDay does
	// * (writeDayCH). An empty day is written as a tombstone, and ReplaceFlowDay clears its
	// * completion row.
	if err := db.ReplaceFlowDay(ctx, siteID, d, len(flows), chWriteFor(siteID, d, flows, transitions)); err != nil {
		return fmt.Errorf("journeys rebuild: replace %s: %w", d.Format("2006-01-02"), err)
	}
	return nil
}
