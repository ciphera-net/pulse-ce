package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The summaries' lines (copy round 24, C24-4 A; the Google line's days copy round 25, C25-1 A; jobs/summary_lines.go):
// each read the way the dashboard reads the same figure, so the email and the dashboard agree. Each line is read on its
// own; a failed read is named in Failed and joined into the error, and the other lines come back.

const (
	// summaryLineQueryMax and summaryLineFunnelNameMax are Iris's schema limits (pulse.summary_weekly.v1): a longer
	// string would make Iris refuse the whole summary, so it is cut here, on a character boundary.
	summaryLineQueryMax      = 200
	summaryLineFunnelNameMax = 100
	summaryLinePathMax       = 2048
	// tookOffPages is how many of the month's pages are candidates (the dashboard's pages order: most pageviews
	// first); tookOffPrevPages is how many of the month before's are read to find theirs, one more being asked so a
	// cut list is known to be cut. Both stay under the shared build's list limit (chdash.SharedBuildListLimit, 250).
	tookOffPages     = 100
	tookOffPrevPages = 200
	// tookOffMinVisitors and the rise twice the month before are the design's rule (L5), which Iris checks too.
	tookOffMinVisitors = 50
	// uptimeIncidentsMax bounds the month's incidents read; a month that reaches it is left out rather than
	// undercounted.
	uptimeIncidentsMax = 1000
)

// SummaryLinesStore is what the lines read: the reports' store (pages, import scope) and Search Console, funnels and
// uptime. *database.Client satisfies it.
type SummaryLinesStore interface {
	ReportPayloadStore
	GetGSCConnection(ctx context.Context, siteID string) (*database.GSCConnection, error)
	ListGSCDailyDates(ctx context.Context, siteID string, from, to time.Time) ([]string, error)
	GetGSCOverview(ctx context.Context, siteID string, startDate, endDate, prevStartDate, prevEndDate time.Time) (*database.GSCOverview, error)
	GetGSCTopQueries(ctx context.Context, siteID string, startDate, endDate time.Time, limit, offset int) ([]database.GSCDataRow, int, error)
	GetFunnelsBySiteID(ctx context.Context, siteID string) ([]*database.Funnel, error)
	GetAllFunnelStats(ctx context.Context, siteID string, from, to time.Time, pf database.PageFilters) (map[string]*database.FunnelStats, error)
	ListUptimeMonitorsBySiteID(ctx context.Context, siteID string) ([]*database.UptimeMonitor, error)
	GetUptimeDailyStatsForSite(ctx context.Context, siteID string, startDate, endDate string) ([]*database.UptimeDailyStat, error)
	ListUptimeIncidentsForSite(ctx context.Context, siteID string, startDate, endDate string, limit int) ([]*database.UptimeIncident, error)
}

// SummaryLines reads the summaries' lines: it satisfies jobs.SummaryLinesReader.
type SummaryLines struct {
	db    SummaryLinesStore
	holds BotFilterSummaryHolds // nil without ClickHouse: the kept-out line is then a failed read, never a 0
	now   func() time.Time
}

// NewSummaryLines builds the reader (main.go).
func NewSummaryLines(db SummaryLinesStore, holds BotFilterSummaryHolds, now func() time.Time) *SummaryLines {
	return &SummaryLines{db: db, holds: holds, now: now}
}

var _ jobs.SummaryLinesReader = (*SummaryLines)(nil)

// WeeklySiteLines reads one site's week (Monday to Sunday in its own timezone, week its Monday): Google search over
// Google's last seven days, the visits kept out and the funnel with the most entries.
func (s *SummaryLines) WeeklySiteLines(ctx context.Context, site *database.Site, week time.Time) (jobs.WeeklySiteLines, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()
	loc := database.SiteLocation(site)
	sunday := week.AddDate(0, 0, 6)
	start, end := reportInstants(week, sunday, loc)
	prevStart, prevEnd := reportInstants(week.AddDate(0, 0, -7), week.AddDate(0, 0, -1), loc)

	var out jobs.WeeklySiteLines
	var errs []error
	fail := func(line string, err error) {
		out.Failed = append(out.Failed, line)
		errs = append(errs, fmt.Errorf("%s: %w", line, err))
	}
	if g, err := s.searchLine(ctx, site, sunday); err != nil {
		fail(jobs.SummaryLineSearch, err)
	} else {
		out.Search = g
	}
	// * The week's held visits are those whose first event fell in it: [Monday 00:00, next Monday 00:00).
	if n, err := s.keptOut(ctx, site, start, end.Add(time.Microsecond)); err != nil {
		fail(jobs.SummaryLineKeptOut, err)
	} else {
		out.AutomatedKeptOut = n
	}
	if f, err := s.funnelLine(ctx, site, start, end, prevStart, prevEnd); err != nil {
		fail(jobs.SummaryLineFunnel, err)
	} else {
		out.Funnel = f
	}
	return out, errors.Join(errs...)
}

// MonthlySiteLines reads one site's calendar month (month its first day): its uptime and the page that took off.
func (s *SummaryLines) MonthlySiteLines(ctx context.Context, site *database.Site, month time.Time) (jobs.MonthlySiteLines, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()
	first := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)

	var out jobs.MonthlySiteLines
	var errs []error
	fail := func(line string, err error) {
		out.Failed = append(out.Failed, line)
		errs = append(errs, fmt.Errorf("%s: %w", line, err))
	}
	if u, err := s.uptimeLine(ctx, site, first); err != nil {
		fail(jobs.SummaryLineUptime, err)
	} else {
		out.Uptime = u
	}
	if t, err := s.tookOffLine(ctx, site, first); err != nil {
		fail(jobs.SummaryLineTookOff, err)
	} else {
		out.TookOff = t
	}
	return out, errors.Join(errs...)
}

// searchLine is the Google line (C25-1 A): the seven whole days ending at Google's newest day for the site, which is
// never after the week's Sunday and never before its Monday, against the seven days before. Search Console runs two days
// behind, so on a Monday morning the email's own week is never complete in it. Only a site whose Search Console is
// connected and backfilled (the watermark the Search page gates on); none when Google has no day in the email's week
// (a connection that stopped), or no clicks either side.
func (s *SummaryLines) searchLine(ctx context.Context, site *database.Site, sunday time.Time) (*notifications.SummarySearch, error) {
	conn, err := s.db.GetGSCConnection(ctx, site.ID)
	if err != nil {
		return nil, err
	}
	if conn == nil || conn.GSCDailyBackfilledAt == nil {
		return nil, nil
	}
	last := civilDay(sunday, sunday.Location())
	dates, err := s.db.ListGSCDailyDates(ctx, site.ID, last.AddDate(0, 0, -6), last)
	if err != nil {
		return nil, err
	}
	if len(dates) == 0 {
		return nil, nil
	}
	end, err := time.Parse("2006-01-02", dates[len(dates)-1])
	if err != nil {
		return nil, fmt.Errorf("Google's newest day %q: %w", dates[len(dates)-1], err)
	}
	start := end.AddDate(0, 0, -6)
	ov, err := s.db.GetGSCOverview(ctx, site.ID, start, end, start.AddDate(0, 0, -7), end.AddDate(0, 0, -7))
	if err != nil {
		return nil, err
	}
	if ov == nil || (ov.TotalClicks <= 0 && ov.PrevClicks <= 0) {
		return nil, nil
	}
	line := &notifications.SummarySearch{
		Start: start.Format("2006-01-02"), End: end.Format("2006-01-02"),
		Clicks: int64(max(ov.TotalClicks, 0)), ClicksPrevious: int64(max(ov.PrevClicks, 0)),
	}
	if ov.TotalClicks > 0 {
		rows, _, err := s.db.GetGSCTopQueries(ctx, site.ID, start, end, 1, 0)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 && rows[0].Clicks > 0 {
			line.TopQuery = cutRunes(strings.TrimSpace(rows[0].Query), summaryLineQueryMax)
		}
	}
	return line, nil
}

// keptOut is the visits the bot filter held whose first event fell in [from, to): the Settings panel's "Kept out of
// your stats" visits (heldVisits), never its page views. None for a site whose bot filter is off.
func (s *SummaryLines) keptOut(ctx context.Context, site *database.Site, from, to time.Time) (int64, error) {
	if !site.FilterBots {
		return 0, nil
	}
	if s.holds == nil {
		return 0, errors.New("the bot filter's holds cannot be read (no ClickHouse)")
	}
	held, err := s.holds.BotFilterHeld(ctx, site.ID, botFilterVerdicts(), []time.Time{from}, to)
	if err != nil {
		return 0, err
	}
	return heldVisits(held, 0), nil
}

// botFilterVerdicts is every verdict the bot filter holds a visit under, as botFilterSummary asks for them.
func botFilterVerdicts() []string {
	out := make([]string, 0, len(botfilter.Rules)+1)
	for _, r := range botfilter.Rules {
		out = append(out, r.VerdictID())
	}
	return append(out, botfilter.ManualVerdictID())
}

// heldVisits is the visits held in window i, summed as botFilterSummary sums its Visits: every rule judged after the
// visit, the visits held by hand, and the previous filter's (under ""). TestHeldVisitsMatchesTheBotFilterPanel keeps
// the two sums equal.
func heldVisits(held map[string][]int64, i int) int64 {
	at := func(key string) int64 {
		if v, ok := held[key]; ok && i < len(v) {
			return v[i]
		}
		return 0
	}
	var n int64
	for _, r := range botfilter.Rules {
		if r.AfterVisit() {
			n += at(r.VerdictID())
		}
	}
	return n + at(botfilter.ManualVerdictID()) + at("")
}

// funnelLine is the site's funnel with the most entries that week (at least one, and at least two steps), with the
// same funnel the week before, read as the dashboard's funnel list reads them (GetAllFunnelStats under the funnels
// surface). Ties go to the name first in order, so the pick never depends on map order.
func (s *SummaryLines) funnelLine(ctx context.Context, site *database.Site, start, end, prevStart, prevEnd time.Time) (*notifications.SummaryFunnel, error) {
	funnels, err := s.db.GetFunnelsBySiteID(ctx, site.ID)
	if err != nil {
		return nil, err
	}
	if len(funnels) == 0 {
		return nil, nil
	}
	cur, err := s.db.GetAllFunnelStats(chFunnelsSurfaceCtx(ctx, site.ID, start, end), site.ID, start, end, database.PageFilters{})
	if err != nil {
		return nil, err
	}
	var best *database.Funnel
	var entered, completed int64
	for _, f := range funnels {
		e, c, ok := funnelEnds(cur[f.ID])
		if !ok || e < 1 || strings.TrimSpace(f.Name) == "" {
			continue
		}
		if best == nil || e > entered || (e == entered && f.Name < best.Name) {
			best, entered, completed = f, e, c
		}
	}
	if best == nil {
		return nil, nil
	}
	prev, err := s.db.GetAllFunnelStats(chFunnelsSurfaceCtx(ctx, site.ID, prevStart, prevEnd), site.ID, prevStart, prevEnd, database.PageFilters{})
	if err != nil {
		return nil, err
	}
	ep, cp, _ := funnelEnds(prev[best.ID])
	return &notifications.SummaryFunnel{
		Name:    cutRunes(strings.TrimSpace(best.Name), summaryLineFunnelNameMax),
		Entered: entered, Completed: completed, EnteredPrevious: ep, CompletedPrevious: cp,
	}, nil
}

// funnelEnds is a funnel's first and last step's visitors; ok is false for no stats or fewer than two steps.
func funnelEnds(st *database.FunnelStats) (entered, completed int64, ok bool) {
	if st == nil || len(st.Steps) < 2 {
		return 0, 0, false
	}
	return int64(st.Steps[0].Visitors), int64(st.Steps[len(st.Steps)-1].Visitors), true
}

// uptimeLine is the site's monitors over the month, as the uptime card counts them (uptimeShare: answered checks
// against failed ones), with the outages (confirmed down episodes) that started in the month and their length within
// it. None for a site with no monitor, or a month in which no check counted.
func (s *SummaryLines) uptimeLine(ctx context.Context, site *database.Site, first time.Time) (*notifications.SummaryUptime, error) {
	monitors, err := s.db.ListUptimeMonitorsBySiteID(ctx, site.ID)
	if err != nil {
		return nil, err
	}
	if len(monitors) == 0 {
		return nil, nil
	}
	last := first.AddDate(0, 1, -1)
	stats, err := s.db.GetUptimeDailyStatsForSite(ctx, site.ID, first.Format("2006-01-02"), last.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	counted := 0
	for _, st := range stats {
		counted += st.SuccessfulChecks + st.FailedChecks
	}
	if counted == 0 {
		return nil, nil
	}
	// * The incidents list compares calendar dates in the database's timezone, so it is asked a day wider each side
	// * and the month's instants in the site's timezone decide.
	incidents, err := s.db.ListUptimeIncidentsForSite(ctx, site.ID, first.AddDate(0, 0, -1).Format("2006-01-02"),
		last.AddDate(0, 0, 1).Format("2006-01-02"), uptimeIncidentsMax)
	if err != nil {
		return nil, err
	}
	if len(incidents) >= uptimeIncidentsMax {
		return nil, fmt.Errorf("%d or more incidents around the month: its outages would be undercounted", uptimeIncidentsMax)
	}
	loc := database.SiteLocation(site)
	from := time.Date(first.Year(), first.Month(), 1, 0, 0, 0, 0, loc)
	to := from.AddDate(0, 1, 0)
	now := s.now()
	var outages, downSeconds int64
	for _, in := range incidents {
		if in == nil || in.Status != "down" || in.StartedAt.Before(from) || !in.StartedAt.Before(to) {
			continue
		}
		outages++
		ended := now
		if in.EndedAt != nil {
			ended = *in.EndedAt
		}
		if ended.After(to) {
			ended = to
		}
		if d := ended.Sub(in.StartedAt); d > 0 {
			downSeconds += int64(d / time.Second)
		}
	}
	return &notifications.SummaryUptime{UpPercent: uptimeShare(stats), Outages: outages, DownSeconds: downSeconds}, nil
}

// tookOffLine is the page whose visitors rose most against the month before: at least tookOffMinVisitors and at least
// twice the month before's, read as the monthly summary reads its pages (the dashboard's pages, under the reports'
// surface). A page missing from a month-before list that was cut is left out (its month before is not known); missing
// from a whole list, it had none. Ties go to the path first in order.
func (s *SummaryLines) tookOffLine(ctx context.Context, site *database.Site, first time.Time) (*notifications.SummaryTookOff, error) {
	loc := database.SiteLocation(site)
	start, end := reportInstants(first, first.AddDate(0, 1, -1), loc)
	prevStart, prevEnd := reportInstants(first.AddDate(0, -1, 0), first.AddDate(0, 0, -1), loc)
	scope, err := s.db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, fmt.Errorf("load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)
	read := func(from, to time.Time, limit int) ([]*database.TopPage, error) {
		release, err := acquireExportQuerySlot(ctx, site.ID)
		if err != nil {
			return nil, err
		}
		defer release()
		return routedList(ctx, s.db, site, from, to, nil, limit, func(c context.Context) ([]*database.TopPage, error) {
			return s.db.GetTopPages(c, site.ID, from, to, limit, nil)
		}, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
	}
	cur, err := read(start, end, tookOffPages)
	if err != nil {
		return nil, err
	}
	prev, err := read(prevStart, prevEnd, tookOffPrevPages+1)
	if err != nil {
		return nil, err
	}
	cut := len(prev) > tookOffPrevPages
	before := make(map[string]int64, len(prev))
	for i, p := range prev {
		if i == tookOffPrevPages {
			break
		}
		if p != nil {
			before[p.Path] = int64(p.Visitors)
		}
	}
	var best *notifications.SummaryTookOff
	var bestRise int64
	for _, p := range cur {
		if p == nil || p.Path == "" || int64(p.Visitors) < tookOffMinVisitors {
			continue
		}
		v := int64(p.Visitors)
		pv, seen := before[p.Path]
		if !seen && cut {
			continue
		}
		if v < 2*pv {
			continue
		}
		if rise := v - pv; best == nil || rise > bestRise || (rise == bestRise && p.Path < best.Path) {
			best, bestRise = &notifications.SummaryTookOff{Path: cutRunes(p.Path, summaryLinePathMax), Visitors: v, VisitorsPrevious: pv}, rise
		}
	}
	return best, nil
}

// cutRunes cuts s to at most n characters, never inside one.
func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n]))
}
