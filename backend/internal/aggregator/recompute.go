package aggregator

import (
	"context"
	"fmt"
	"time"
)

// Recomputing historical page_daily (daily_stats until D2, PULSE-236)
//
// The scheduled cycle only ever writes the last few days (see run). Every other
// row is written once and then frozen, so any change to ingestion, exclusion or the
// aggregation query fixes the future and leaves the past permanently inconsistent
// with `events`, which is always read live.
//
// That is not a hypothetical. On 07-08-2026 a 98-day production sweep found 45
// mismatching days on ciphera.net. The cause was NOT the missing `excluded` filter
// — it was that a daily_stats row is bucketed by whatever timezone the site had at
// the moment it was written. sites.timezone changed on 2026-07-12 (Europe/Brussels
// to the empty-string sentinel, which falls back to UTC), so every older row is a
// Brussels-day bucket being read back as a UTC day. The two-hour shift moves events
// between adjacent days, which is why the drift ran in BOTH directions and netted
// out to roughly zero.
//
// (daily_stats was the table that sweep measured; page_daily, the one this cycle still writes,
// is bucketed the same way.) So a recompute path is not a convenience. Without one, the estate has no way to
// make history agree with the source of truth after any such change.
//
// PreviewRange is deliberately separate from RecomputeRange: recomputing rewrites
// numbers customers may already have exported, so the default has to be to look
// first.

// DayDiff reports one site-day where the stored aggregate disagrees with a live
// count over the same window.
type DayDiff struct {
	SiteID   string
	Timezone string
	Date     string // YYYY-MM-DD, the local calendar day
	Stored   int    // the day's page_daily pageviews summed over its paths (pulse.page_daily), or -1 when the day has no row
	Live     int    // recomputed from events over the site-local day
}

// Delta is Live-Stored. Positive means the stored row under-reports.
func (d DayDiff) Delta() int {
	if d.Stored < 0 {
		return d.Live
	}
	return d.Live - d.Stored
}

// dayBounds returns the [start, end) instants of one local calendar day, matching
// exactly how run() builds the windows it hands to aggregateSite. An empty or
// unparseable timezone falls back to UTC, which is what the rest of the aggregator
// does — the fallback is preserved here on purpose so a preview reports what the
// aggregator would ACTUALLY write, not what it ideally should.
func dayBounds(day time.Time, tz string) (time.Time, time.Time) {
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	return start, start.AddDate(0, 0, 1)
}

// siteDays expands a date range into per-site local calendar days.
func (a *Aggregator) siteDays(ctx context.Context, siteID string, from, to time.Time) (map[string]string, error) {
	timezones := map[string]string{}

	if siteID != "" {
		tzs, err := a.db.GetSiteTimezones(ctx, []string{siteID})
		if err != nil {
			return nil, fmt.Errorf("load site timezone: %w", err)
		}
		timezones[siteID] = tzs[siteID]
		return timezones, nil
	}

	rows, err := a.db.GetDB().QueryContext(ctx, `SELECT id, COALESCE(timezone, '') FROM sites`)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, tz string
		if err := rows.Scan(&id, &tz); err != nil {
			return nil, fmt.Errorf("scan site: %w", err)
		}
		timezones[id] = tz
	}
	return timezones, rows.Err()
}

// PreviewRange reports, without writing anything, every site-day in [from, to]
// where the day's stored page_daily pageviews (summed over its paths) disagree
// with a live count of `events` over the same site-local window — the identity
// aggregatePageDaily maintains. It compared daily_stats.pageviews until that
// table was retired (D2, PULSE-236).
//
// Pass an empty siteID for every site.
func (a *Aggregator) PreviewRange(ctx context.Context, siteID string, from, to time.Time) ([]DayDiff, error) {
	timezones, err := a.siteDays(ctx, siteID, from, to)
	if err != nil {
		return nil, err
	}

	var diffs []DayDiff
	for id, tz := range timezones {
		for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
			start, end := dayBounds(day, tz)

			// The live side runs on the read replica with a batch-sized timeout
			// (database.CountVisiblePageviews): on the primary under the API's 15 s default the
			// largest site's day timed out and failed the whole nightly check (08-10-2026).
			live, err := a.db.CountVisiblePageviews(ctx, id, start, end)
			if err != nil {
				return nil, fmt.Errorf("count events for %s on %s: %w", id, day.Format("2006-01-02"), err)
			}

			// The stored side is pulse.page_daily on ClickHouse, page_daily's only store since the
			// Postgres table was retired: the two sides stay independent (a ClickHouse row written by
			// the aggregator against a Postgres count of events), so a CDC or writer fault still shows
			// up as disagreement.
			stored := -1
			pv, ok, err := a.db.PageDailyStoredPageviews(ctx, id, day)
			if err != nil {
				return nil, fmt.Errorf("stored page_daily for %s on %s: %w", id, day.Format("2006-01-02"), err)
			}
			if ok {
				stored = int(pv)
			}

			// A day with no row and no traffic is not a discrepancy.
			if stored == -1 && live == 0 {
				continue
			}
			if stored == live {
				continue
			}
			diffs = append(diffs, DayDiff{
				SiteID: id, Timezone: tz, Date: day.Format("2006-01-02"),
				Stored: stored, Live: live,
			})
		}
	}
	return diffs, nil
}

// RecomputeRange rewrites page_daily for every site-day in [from, to] using the
// current aggregation query and the site's CURRENT timezone (it rewrote daily_stats
// too until D2, PULSE-236).
//
// This rewrites historical figures that customers may already have exported. Run
// PreviewRange first and read the output.
func (a *Aggregator) RecomputeRange(ctx context.Context, siteID string, from, to time.Time) (int, error) {
	timezones, err := a.siteDays(ctx, siteID, from, to)
	if err != nil {
		return 0, err
	}

	written := 0
	for id, tz := range timezones {
		for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
			start, end := dayBounds(day, tz)
			if err := a.aggregateSite(ctx, id, start, end); err != nil {
				return written, fmt.Errorf("recompute %s on %s: %w", id, day.Format("2006-01-02"), err)
			}
			written++
		}
	}
	return written, nil
}

// RunOnce executes exactly one aggregation cycle, synchronously, without the
// ticker or the distributed lock.
//
// It exists so the recompute WINDOW is testable. The window is the whole reason
// stale rows do or do not heal, and it is built inside the cycle — so a test that
// only calls aggregateSite directly proves nothing about which days get rewritten.
func (a *Aggregator) RunOnce(ctx context.Context) { a.aggregate(ctx) }

// RunOnceAt is RunOnce with an injected clock — a test seam for PR-1's conviction-scan throttle
// (convictionSpanCache, selfheal.go). A real sleep across convictionScanInterval (5 minutes) in
// a test suite that runs in milliseconds is not viable, so tests that need to prove a conviction
// recorded INSIDE the gate window is still picked up by a LATER pass drive the cycle's own clock
// directly instead. Every production call goes through RunOnce/Start, never this.
func (a *Aggregator) RunOnceAt(ctx context.Context, now time.Time) { a.aggregateAt(ctx, now.UTC()) }
