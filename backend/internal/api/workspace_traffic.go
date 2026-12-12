//go:build !community

package api

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// SiteTraffic reads one site's last `days` whole days in its own timezone (the day before now's back), for the
// workspace traffic pass (jobs.WorkspaceTrafficJob, the segment facts "size" and "custom events in use"): it satisfies
// jobs.WorkspaceTrafficReader. The dashboard's own reads under the growth reports' surface (CH_READ_REPORTS), as the
// weekly summary's: pageviews from the range's stats, custom events summed over the goals card's rows (every event
// name but a pageview, up to the report's 1,000 names). Custom events count only what Pulse measured (NativeCount):
// "custom events in use" asks whether the workspace sends them to Pulse, and an imported history says nothing about
// that. Pageviews keep an imported part, since "size" is the site's traffic whoever counted it.
func (s *SummaryReader) SiteTraffic(ctx context.Context, site *database.Site, days int, now time.Time) (jobs.SiteTraffic, error) {
	return siteTraffic(ctx, s.db, site, days, now)
}

// siteTraffic is SiteTraffic over any store (a test's is never routed). One read at a time, each under the site's
// export query slot: a daily background pass never competes with a person's export for the same site.
func siteTraffic(ctx context.Context, db ReportPayloadStore, site *database.Site, days int, now time.Time) (jobs.SiteTraffic, error) {
	if days < 1 {
		return jobs.SiteTraffic{}, fmt.Errorf("site traffic: %d days", days)
	}
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()

	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	start, end := reportInstants(today.AddDate(0, 0, -days), today.AddDate(0, 0, -1), loc)

	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return jobs.SiteTraffic{}, fmt.Errorf("load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)

	read := func(name string, fn func(context.Context) error) error {
		release, err := acquireExportQuerySlot(ctx, site.ID)
		if err != nil {
			return err
		}
		defer release()
		if err := fn(ctx); err != nil {
			return fmt.Errorf("site traffic %s: %w", name, err)
		}
		return nil
	}
	var stats *database.Stats
	if err := read("stats", func(c context.Context) (err error) {
		stats, err = routedStats(c, site, start, end, nil, scope, func(c context.Context) (*database.Stats, error) {
			return db.GetStatsForDateRange(c, site.ID, start, end, tz)
		})
		return
	}); err != nil {
		return jobs.SiteTraffic{}, err
	}
	var goals []*database.GoalCountStat
	if err := read("custom events", func(c context.Context) (err error) {
		goals, err = routedGoals(c, db, site, start, end, nil, reportGoalRankRows, func(c context.Context) ([]*database.GoalCountStat, error) {
			return db.GetGoalCounts(c, site.ID, start, end, reportGoalRankRows, nil)
		})
		return
	}); err != nil {
		return jobs.SiteTraffic{}, err
	}

	var out jobs.SiteTraffic
	if stats != nil {
		out.Pageviews = int64(stats.Pageviews)
	}
	for _, g := range goals {
		if g != nil {
			out.CustomEvents += int64(g.NativeCount)
		}
	}
	return out, nil
}
