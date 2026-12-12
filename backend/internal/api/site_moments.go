package api

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// SiteMomentsReader is internal/jobs' SiteMomentsReader (the best-day and visitor-milestone emails, iris migration 061):
// a site's own figures through the dashboard's routed reads, under the growth reports' surface (CH_READ_REPORTS) as the
// summaries' reads are, so every number an email states is the one the dashboard shows for the same days.
type SiteMomentsReader struct {
	Store ReportPayloadStore
}

// DayVisitors returns the site's visitors per day, first to last (inclusive, civil days in the site's timezone), for
// the days its OWN tracking covers: not before the site was created, and after any import's span (those days are the
// import's), as Analyst's watcher reads them (AnalystWatchReader.NativeDays). first is the first such day ("" when it
// covers none of the range). A day with no row has no visitors.
func (r SiteMomentsReader) DayVisitors(ctx context.Context, site *database.Site, first, last time.Time) (map[string]int64, string, error) {
	tz := EffectiveSiteTimezone(site)
	from, to := first.Format("2006-01-02"), last.Format("2006-01-02")
	start, end, _, perr := ResolvePublicRangeValues("", from, to, tz)
	if perr != nil {
		return nil, "", fmt.Errorf("site moments: range %s..%s: %s", from, to, perr.Message)
	}
	rows, _, span, err := PublicDailySeries(WithCHConsumer(ctx, CHReportsSurface), r.Store, site, start, end)
	if err != nil {
		return nil, "", err
	}
	own := watchFirstDay(site.CreatedAt, tz, span, from)
	days := map[string]int64{}
	if own > to {
		return days, "", nil
	}
	for _, row := range rows {
		if row == nil {
			continue
		}
		d := row.Date.Format("2006-01-02")
		if d < own || d > to || row.Visitors <= 0 {
			continue
		}
		days[d] = int64(row.Visitors)
	}
	return days, own, nil
}

// VisitorsBetween returns the site's visitors first to last (inclusive, civil days in the site's timezone) as ONE range
// read, the dashboard's headline: a visitor seen on several of those days counts once, as it does on the dashboard's
// own range (measured 29-11-2026: on 6 of 33 sites the union is below the sum of the days, by 205 visitors in all).
// The site's own import scope and history window apply, as on the dashboard; the job starts the range at the first day
// of the site's own tracking (DayVisitors), so no imported day is inside it.
func (r SiteMomentsReader) VisitorsBetween(ctx context.Context, site *database.Site, first, last time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()
	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	start, end := reportInstants(first, last, loc)
	scope, err := r.Store.LoadImportScope(ctx, site)
	if err != nil {
		return 0, fmt.Errorf("site moments: load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)
	leaf := func(c context.Context) (*database.Stats, error) {
		return r.Store.GetStatsForDateRange(c, site.ID, start, end, tz)
	}
	var stats *database.Stats
	if _, routed := chConsumerStatsCtx(ctx, site.ID, start, end, nil, scope, loc); routed {
		stats, err = routedStats(ctx, site, start, end, nil, scope, leaf)
	} else {
		stats, err = pgOnlyRead(analytics.WithIneligible(ctx, CHReportsSurface), leaf)
	}
	if err != nil {
		return 0, fmt.Errorf("site moments visitors: %w", err)
	}
	if stats == nil {
		return 0, nil
	}
	return int64(stats.Visitors), nil
}

// DaySources returns the stored referrer rows of one day (most visitors first, at most the dashboard's ten), which the
// job names and merges as the weekly summary does (jobs.WeeklySourcesFor).
func (r SiteMomentsReader) DaySources(ctx context.Context, site *database.Site, day time.Time) ([]jobs.WeeklySource, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()
	loc := database.SiteLocation(site)
	start, end := reportInstants(day, day, loc)
	scope, err := r.Store.LoadImportScope(ctx, site)
	if err != nil {
		return nil, fmt.Errorf("site moments: load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)
	rows, err := routedList(ctx, r.Store, site, start, end, nil, weeklySummarySourceRows, func(c context.Context) ([]*database.TopReferrer, error) {
		return r.Store.GetTopReferrers(c, site.ID, start, end, weeklySummarySourceRows, nil)
	}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
	if err != nil {
		return nil, fmt.Errorf("site moments sources: %w", err)
	}
	out := []jobs.WeeklySource{}
	for _, row := range rows {
		if row != nil {
			out = append(out, jobs.WeeklySource{Referrer: row.Referrer, Visitors: int64(row.Visitors)})
		}
	}
	return out, nil
}
