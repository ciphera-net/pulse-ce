package api

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// The yearly summary lists what the weekly and monthly summaries list per site, so a site ranks the same way in all
// three emails: the weekly's top pages, and the weekly's stored referrer rows (merged by name, then ranked, by
// jobs.YearlySourcesFor).
const (
	yearlySummaryTopN       = weeklySummaryTopN
	yearlySummarySourceRows = weeklySummarySourceRows
)

// YearlySiteNumbers reads one site's calendar year (1 January 00:00 to the next 1 January 00:00 in the site's own
// timezone) for the yearly summary (jobs.YearlySummaryJob): it satisfies jobs.YearlySummaryReader. The dashboard's own
// reads, under the growth reports' surface (CH_READ_REPORTS), as MonthlySiteNumbers reads a month: visitors as one
// range read, never a sum of days.
func (s *SummaryReader) YearlySiteNumbers(ctx context.Context, site *database.Site, year time.Time) (jobs.YearlySiteNumbers, error) {
	return yearlySiteNumbers(ctx, s.db, site, year, time.Now())
}

// yearlySiteNumbers is YearlySiteNumbers over any store (a test's is never routed). year is the year's first day, a
// civil date at UTC midnight; now is the clock the site's data window is read at.
//
// 🔴 A whole year is over DASHBOARD_CH_MAX_RANGE. Every read below is an unfiltered, whole-site-local-day range, the
// one shape the routing admits over the cap, from per-day state (chOverRangeDaystateEligible): the headline stats,
// the two lists (through the shared build) and the month series (per-day state alone). After the ingest cut there is
// no Postgres fallback, so a read that is not admitted fails the year instead of answering from Postgres: the job
// leaves the row claimed and tries again after the claim goes stale.
//
// 🔴 The context is marked as the growth reports' consumer once, here: an unmarked read is never routed, and a
// hand-written store cannot see the difference (TestYearlySiteNumbersMarksEveryReadAsTheReportsConsumer).
func yearlySiteNumbers(ctx context.Context, db ReportPayloadStore, site *database.Site, year, now time.Time) (jobs.YearlySiteNumbers, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()

	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	lastDay := time.Date(year.Year(), time.December, 31, 0, 0, 0, 0, time.UTC)
	start, end := reportInstants(year, lastDay, loc)
	// 🔑 A year still running in the site's timezone (a preview or a test send before 1 January) is read up to the end
	// of YESTERDAY, its last closed day: per-day state holds no day that has not begun, and it serves the open day only
	// while that day's state is under a minute old, which a site with steady traffic is almost never, so the month
	// series (per-day state alone, no raw arm, no Postgres fallback) refused every range that reached today (measured
	// on production 27-11-2026 for one busy site; quiet sites passed by chance). The job reads only years that have
	// ended in every site's timezone (its yearlyDue), so it always reads whole, closed years. A year with no closed day
	// yet (1 January itself, or a year not begun) has nothing to read.
	today := civilDay(now, loc)
	if !today.After(lastDay) {
		yesterday := today.AddDate(0, 0, -1)
		if yesterday.Before(year) {
			return jobs.YearlySiteNumbers{TopPages: []string{}, TopSources: []jobs.YearlySource{}}, nil
		}
		_, end = reportInstants(year, yesterday, loc)
	}

	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return jobs.YearlySiteNumbers{}, fmt.Errorf("load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)

	var (
		cur       *database.Stats
		pages     []*database.TopPage
		referrers []*database.TopReferrer
		series    []*database.DailyStat
		windows   database.SiteDataWindows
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
				return fmt.Errorf("yearly summary %s: %w", name, err)
			}
			return nil
		})
	}
	run("stats", func(c context.Context) (err error) {
		cur, err = routedStats(c, site, start, end, nil, scope, func(c context.Context) (*database.Stats, error) {
			return db.GetStatsForDateRange(c, site.ID, start, end, tz)
		})
		return
	})
	run("pages", func(c context.Context) (err error) {
		pages, err = routedList(c, db, site, start, end, nil, yearlySummaryTopN, func(c context.Context) ([]*database.TopPage, error) {
			return db.GetTopPages(c, site.ID, start, end, yearlySummaryTopN, nil)
		}, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
		return
	})
	run("referrers", func(c context.Context) (err error) {
		referrers, err = routedList(c, db, site, start, end, nil, yearlySummarySourceRows, func(c context.Context) ([]*database.TopReferrer, error) {
			return db.GetTopReferrers(c, site.ID, start, end, yearlySummarySourceRows, nil)
		}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
		return
	})
	run("months", func(c context.Context) (err error) {
		series, err = routedSeries(c, db, site, start, end, "month", nil, scope, func(c context.Context) ([]*database.DailyStat, error) {
			return db.GetTimeSeriesStats(c, site.ID, start, end, "month", nil, tz)
		})
		return
	})
	run("data window", func(c context.Context) (err error) { windows, err = siteDataWindows(c, db, site, now); return })
	if err := g.Wait(); err != nil {
		return jobs.YearlySiteNumbers{}, err
	}

	out := jobs.YearlySiteNumbers{TopPages: []string{}, TopSources: []jobs.YearlySource{}}
	if cur != nil {
		out.Visitors, out.Pageviews = int64(cur.Visitors), int64(cur.Pageviews)
	}
	for _, p := range pages {
		if p != nil && len(out.TopPages) < yearlySummaryTopN {
			out.TopPages = append(out.TopPages, p.Path)
		}
	}
	for _, r := range referrers {
		if r != nil && len(out.TopSources) < yearlySummarySourceRows {
			out.TopSources = append(out.TopSources, jobs.YearlySource{Referrer: r.Referrer, Visitors: int64(r.Visitors)})
		}
	}
	out.FirstDay = yearlyFirstDay(windows, year)
	out.BusiestMonth, out.AllVisitsInDecember = yearlyMonths(series, year, loc)
	return out, nil
}

// yearlyFirstDay is the first day the site's numbers cover, when it is after the year's first day and inside the year:
// the dashboard's own data window (the surface "All time" starts from). nil when the window starts on or before
// 1 January (the year is covered from its start), when there is no window, or when it is unreadable or outside the year.
func yearlyFirstDay(windows database.SiteDataWindows, year time.Time) *time.Time {
	w := windows[database.SurfaceDashboard]
	if w == nil {
		return nil
	}
	from, err := parseCivilDay(w.From)
	if err != nil {
		return nil
	}
	lastDay := time.Date(year.Year(), time.December, 31, 0, 0, 0, 0, time.UTC)
	if !from.After(year) || from.After(lastDay) {
		return nil
	}
	return &from
}

// yearlyMonths reads the year's month series (visitors per site-local month): the month with the most visitors, the
// earliest on a tie, only when two or more months had visitors; and whether every visit fell in December (December
// had visitors and no other month did). Buckets outside the year are ignored; a bucket's month is its site-local one,
// as the growth report reads it.
func yearlyMonths(series []*database.DailyStat, year time.Time, loc *time.Location) (busiest *jobs.YearlyBusiestMonth, onlyDecember bool) {
	var months [12]int64
	for _, s := range series {
		if s == nil || s.Visitors <= 0 {
			continue
		}
		d := s.Date.In(loc)
		if d.Year() != year.Year() {
			continue
		}
		months[d.Month()-1] += int64(s.Visitors)
	}
	withVisits, best := 0, -1
	for i, v := range months {
		if v <= 0 {
			continue
		}
		withVisits++
		if best < 0 || v > months[best] {
			best = i
		}
	}
	if withVisits >= 2 {
		busiest = &jobs.YearlyBusiestMonth{Month: time.Date(year.Year(), time.Month(best+1), 1, 0, 0, 0, 0, time.UTC), Visitors: months[best]}
	}
	return busiest, withVisits == 1 && months[time.December-1] > 0
}
