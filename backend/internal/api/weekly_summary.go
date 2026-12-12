package api

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// weeklySummaryTopN is how many pages the weekly summary lists per site.
const weeklySummaryTopN = 3

// weeklySummarySourceRows is how many stored referrer rows the weekly summary reads per site: the dashboard's own
// fan-out (ten), which its Sources card merges by name before ranking, as jobs.WeeklySourcesFor does. A platform
// stored under two spellings (the "DuckDuckGo" a utm_source stores, the duckduckgo.com a browser referrer stores)
// adds up before the top three are taken, so a source the card ranks third is never cut by its halves ranking
// fourth and fifth.
const weeklySummarySourceRows = 10

// WeeklySiteNumbers reads one site's week (Monday 00:00 to Monday 00:00 in the site's own timezone) and the week
// before, for the weekly summary (jobs.WeeklySummaryJob): it satisfies jobs.WeeklySummaryReader. The dashboard's own
// reads, under the growth reports' surface (CH_READ_REPORTS): visitors as one range read, never a sum of days.
func (s *SummaryReader) WeeklySiteNumbers(ctx context.Context, site *database.Site, week time.Time) (jobs.WeeklySiteNumbers, error) {
	return weeklySiteNumbers(ctx, s.db, site, week)
}

// weeklySiteNumbers is WeeklySiteNumbers over any store (a test's is never routed): the week Monday to Sunday and the
// week before, as periodSiteNumbers reads them.
func weeklySiteNumbers(ctx context.Context, db ReportPayloadStore, site *database.Site, week time.Time) (jobs.WeeklySiteNumbers, error) {
	return periodSiteNumbers(ctx, db, site, week, week.AddDate(0, 0, 6), week.AddDate(0, 0, -7), week.AddDate(0, 0, -1), "weekly summary")
}

// periodSiteNumbers reads one site's civil days first to last (inclusive, in the site's own timezone) and the period
// it is compared with, prevFirst to prevLast: its visitors and pageviews for both, its top pages and its stored
// referrer rows. The weekly summary reads a week against the week before, the daily summary a day against the same
// weekday a week before (jobs.DailySummaryJob). what names the reader in its errors. 🔑 Both periods' totals are
// routed together or not at all, as the growth report's: the change on the period before divides one by the other,
// and an exact number divided by a rollup estimate is not a measurement.
func periodSiteNumbers(ctx context.Context, db ReportPayloadStore, site *database.Site, first, last, prevFirst, prevLast time.Time, what string) (jobs.WeeklySiteNumbers, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()

	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	start, end := reportInstants(first, last, loc)
	prevStart, prevEnd := reportInstants(prevFirst, prevLast, loc)

	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return jobs.WeeklySiteNumbers{}, fmt.Errorf("load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)
	_, statsRouted := chConsumerStatsCtx(ctx, site.ID, start, end, nil, scope, loc)
	if statsRouted {
		_, statsRouted = chConsumerStatsCtx(ctx, site.ID, prevStart, prevEnd, nil, scope, loc)
	}
	readStats := func(c context.Context, from, to time.Time) (*database.Stats, error) {
		leaf := func(c context.Context) (*database.Stats, error) {
			return db.GetStatsForDateRange(c, site.ID, from, to, tz)
		}
		if !statsRouted {
			return pgOnlyRead(analytics.WithIneligible(c, CHReportsSurface), leaf)
		}
		return routedStats(c, site, from, to, nil, scope, leaf)
	}

	var (
		cur, prev *database.Stats
		pages     []*database.TopPage
		referrers []*database.TopReferrer
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(exportQueryConcurrency)
	run := func(name string, fn func(context.Context) error) {
		g.Go(func() error {
			release, err := acquireExportQuerySlot(gctx, site.ID)
			if err != nil {
				return err
			}
			defer release()
			if err := fn(gctx); err != nil {
				return fmt.Errorf("%s %s: %w", what, name, err)
			}
			return nil
		})
	}
	run("stats", func(c context.Context) (err error) { cur, err = readStats(c, start, end); return })
	run("previous stats", func(c context.Context) (err error) { prev, err = readStats(c, prevStart, prevEnd); return })
	run("pages", func(c context.Context) (err error) {
		pages, err = routedList(c, db, site, start, end, nil, weeklySummaryTopN, func(c context.Context) ([]*database.TopPage, error) {
			return db.GetTopPages(c, site.ID, start, end, weeklySummaryTopN, nil)
		}, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
		return
	})
	run("referrers", func(c context.Context) (err error) {
		referrers, err = routedList(c, db, site, start, end, nil, weeklySummarySourceRows, func(c context.Context) ([]*database.TopReferrer, error) {
			return db.GetTopReferrers(c, site.ID, start, end, weeklySummarySourceRows, nil)
		}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
		return
	})
	if err := g.Wait(); err != nil {
		return jobs.WeeklySiteNumbers{}, err
	}

	out := jobs.WeeklySiteNumbers{TopPages: []string{}, TopSources: []jobs.WeeklySource{}}
	if cur != nil {
		out.Visitors, out.Pageviews = int64(cur.Visitors), int64(cur.Pageviews)
	}
	if prev != nil {
		out.VisitorsPrevious, out.PageviewsPrevious = int64(prev.Visitors), int64(prev.Pageviews)
	}
	for _, p := range pages {
		if p != nil && len(out.TopPages) < weeklySummaryTopN {
			out.TopPages = append(out.TopPages, p.Path)
		}
	}
	for _, r := range referrers {
		if r != nil && len(out.TopSources) < weeklySummarySourceRows {
			out.TopSources = append(out.TopSources, jobs.WeeklySource{Referrer: r.Referrer, Visitors: int64(r.Visitors)})
		}
	}
	return out, nil
}
