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

// The monthly summary lists what the weekly summary lists per site, so a site ranks the same way in both emails: the
// weekly's top pages, and the weekly's stored referrer rows (merged by name, then ranked, by jobs.MonthlySourcesFor).
const (
	monthlySummaryTopN       = weeklySummaryTopN
	monthlySummarySourceRows = weeklySummarySourceRows
)

// MonthlySiteNumbers reads one site's calendar month (the 1st 00:00 to the next 1st 00:00 in the site's own timezone)
// and the month before, for the monthly summary (jobs.MonthlySummaryJob): it satisfies jobs.MonthlySummaryReader. The
// dashboard's own reads, under the growth reports' surface (CH_READ_REPORTS), as WeeklySiteNumbers reads a week:
// visitors as one range read, never a sum of days.
func (s *SummaryReader) MonthlySiteNumbers(ctx context.Context, site *database.Site, month time.Time) (jobs.MonthlySiteNumbers, error) {
	return monthlySiteNumbers(ctx, s.db, site, month)
}

// monthlySiteNumbers is MonthlySiteNumbers over any store (a test's is never routed). month is the month's first day,
// a civil date at UTC midnight. 🔑 Both months' totals are routed together or not at all, as the weekly's and the
// growth report's: the change on the month before divides one by the other, and an exact number divided by a rollup
// estimate is not a measurement.
func monthlySiteNumbers(ctx context.Context, db ReportPayloadStore, site *database.Site, month time.Time) (jobs.MonthlySiteNumbers, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()

	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	start, end := reportInstants(month, monthEnd(month), loc)
	prevMonth := month.AddDate(0, -1, 0)
	prevStart, prevEnd := reportInstants(prevMonth, monthEnd(prevMonth), loc)

	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return jobs.MonthlySiteNumbers{}, fmt.Errorf("load imported history: %w", err)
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
				return fmt.Errorf("monthly summary %s: %w", name, err)
			}
			return nil
		})
	}
	run("stats", func(c context.Context) (err error) { cur, err = readStats(c, start, end); return })
	run("previous stats", func(c context.Context) (err error) { prev, err = readStats(c, prevStart, prevEnd); return })
	run("pages", func(c context.Context) (err error) {
		pages, err = routedList(c, db, site, start, end, nil, monthlySummaryTopN, func(c context.Context) ([]*database.TopPage, error) {
			return db.GetTopPages(c, site.ID, start, end, monthlySummaryTopN, nil)
		}, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
		return
	})
	run("referrers", func(c context.Context) (err error) {
		referrers, err = routedList(c, db, site, start, end, nil, monthlySummarySourceRows, func(c context.Context) ([]*database.TopReferrer, error) {
			return db.GetTopReferrers(c, site.ID, start, end, monthlySummarySourceRows, nil)
		}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
		return
	})
	if err := g.Wait(); err != nil {
		return jobs.MonthlySiteNumbers{}, err
	}

	out := jobs.MonthlySiteNumbers{TopPages: []string{}, TopSources: []jobs.MonthlySource{}}
	if cur != nil {
		out.Visitors, out.Pageviews = int64(cur.Visitors), int64(cur.Pageviews)
	}
	if prev != nil {
		out.VisitorsPrevious, out.PageviewsPrevious = int64(prev.Visitors), int64(prev.Pageviews)
	}
	for _, p := range pages {
		if p != nil && len(out.TopPages) < monthlySummaryTopN {
			out.TopPages = append(out.TopPages, p.Path)
		}
	}
	for _, r := range referrers {
		if r != nil && len(out.TopSources) < monthlySummarySourceRows {
			out.TopSources = append(out.TopSources, jobs.MonthlySource{Referrer: r.Referrer, Visitors: int64(r.Visitors)})
		}
	}
	return out, nil
}
