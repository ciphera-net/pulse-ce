package api

import (
	"context"
	"fmt"
	"math"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The frozen report payload, version 1 (PULSE-133, design §5.3) ──────────
//
// Built ONCE, when the report is created, from the dashboard's own leaf reads (Get*Stats), so the
// imported-history merge and the conviction filter come with them and nothing is re-derived here.
// The frontend renders it and computes nothing.
//
// 🔴 NO PRIVACY FLOOR (ruling D2, 28-09-2026): a shared report shows every row exactly as a
// member sees it on the dashboard — it is the customer's own data and their choice who sees it.
// 🔴 AGGREGATES ONLY: every value is a count, a rate or a share over a range. No visitor, session
// or raw event is ever read into this struct.
// 🔴 A SECTION THE MEMBER LEFT OUT IS NOT COMPUTED AND NOT STORED. The payload is what the
// anonymous route serves, so data the member chose not to share must not be in it at all.

const reportPayloadVersion = 1

// The sections, in their one order.
var reportSections = []string{"headline", "growth", "sources", "content", "devices", "goals"}

// Row caps per list (the slides' rows).
const (
	reportChannelRows = 5
	reportListRows    = 6
	// reportGoalRankRows is how many custom events are read to find the configured goals among
	// them (goal rows are the ranking's rows that carry a goal name).
	reportGoalRankRows = 1000
	reportGrowthMonths = 12
	// reportBuildBudget is the time every query of one report shares.
	reportBuildBudget = 20 * time.Second
)

type reportPayload struct {
	Version  int            `json:"version"`
	Name     string         `json:"name"`
	Site     reportSite     `json:"site"`
	Timezone string         `json:"timezone"`
	FrozenAt string         `json:"frozen_at"`
	Period   reportRange    `json:"period"`
	Compare  *reportCompare `json:"compare"`
	Sections []string       `json:"sections"`
	// A left-out section is null.
	Headline *reportHeadline   `json:"headline"`
	Growth   *reportGrowth     `json:"growth"`
	Sources  *reportSources    `json:"sources"`
	Content  *reportContent    `json:"content"`
	Devices  []reportDeviceRow `json:"devices"`
	Goals    []reportGoalRow   `json:"goals"`
	Notes    []string          `json:"notes"`
}

type reportSite struct {
	Domain string `json:"domain"`
	Name   string `json:"name"`
}

type reportRange struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label"`
}

type reportCompare struct {
	Mode  string `json:"mode"`
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label"`
}

// reportChange is a change against the comparison: a relative change in percent, or for a rate
// (bounce rate) the difference in percentage points.
type reportChange struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// reportMetric is one headline tile. Value is null only when the metric was not measured (a rate
// over no visits); Previous and Change are null without a comparison, or when there is nothing to
// compare against (a relative change from zero is not a number).
type reportMetric struct {
	Value    *float64      `json:"value"`
	Previous *float64      `json:"previous"`
	Change   *reportChange `json:"change"`
}

type reportTopGoal struct {
	Label    string        `json:"label"`
	Value    float64       `json:"value"`
	Previous *float64      `json:"previous"`
	Change   *reportChange `json:"change"`
}

type reportHeadline struct {
	Visitors      reportMetric   `json:"visitors"`
	Visits        reportMetric   `json:"visits"`
	Pageviews     reportMetric   `json:"pageviews"`
	BounceRate    reportMetric   `json:"bounce_rate"`
	VisitDuration reportMetric   `json:"visit_duration"`
	TopGoal       *reportTopGoal `json:"top_goal"`
}

type reportMonth struct {
	Month string `json:"month"`
	// Visitors is null for a month the site holds no data for (before its first day, or purged
	// by its retention) — never a 0 nobody measured.
	Visitors   *int   `json:"visitors"`
	Instrument string `json:"instrument"`
	Partial    bool   `json:"partial"`
}

type reportGrowth struct {
	Months      []reportMonth `json:"months"`
	MonthChange *reportChange `json:"month_change"`
}

type reportShareRow struct {
	Name     string   `json:"name"`
	Visitors int      `json:"visitors"`
	Share    *float64 `json:"share"`
}

type reportSources struct {
	Channels  []reportShareRow `json:"channels"`
	Referrers []reportShareRow `json:"referrers"`
}

type reportPageRow struct {
	Path     string `json:"path"`
	Visitors int    `json:"visitors"`
}

type reportCountryRow struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Visitors int      `json:"visitors"`
	Share    *float64 `json:"share"`
}

type reportContent struct {
	Pages     []reportPageRow    `json:"pages"`
	Countries []reportCountryRow `json:"countries"`
}

type reportDeviceRow struct {
	Name  string   `json:"name"`
	Share *float64 `json:"share"`
}

type reportGoalRow struct {
	Name        string   `json:"name"`
	Conversions int      `json:"conversions"`
	Visitors    int      `json:"visitors"`
	Rate        *float64 `json:"rate"`
}

// ReportPayloadStore is the slice of the database client a report reads.
type ReportPayloadStore interface {
	DataWindowReader
	LoadImportScope(ctx context.Context, site *database.Site) (*database.ImportScope, error)
	GetStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*database.Stats, error)
	GetGoalCounts(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.GoalCountStat, error)
	GetTimeSeriesStats(ctx context.Context, siteID string, startDate, endDate time.Time, interval string, filters []database.DimensionFilter, timezone ...string) ([]*database.DailyStat, error)
	GetChannelStats(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) ([]*database.ChannelStat, error)
	GetTopReferrers(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopReferrer, error)
	GetTopPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetCountryStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, hideUnknown bool) ([]*database.CountryStat, error)
	GetDeviceStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.DeviceStat, error)
}

// reportSpec is a validated request to freeze a report.
type reportSpec struct {
	Name     string
	From, To time.Time // civil days
	Compare  string
	Sections []string // a subset of reportSections, in their order
	PDFTheme string
}

func (s *reportSpec) has(section string) bool {
	for _, x := range s.Sections {
		if x == section {
			return true
		}
	}
	return false
}

// normaliseReportSections validates a section list and returns it in the one order. Empty is an
// error: a report of nothing is not a report.
func normaliseReportSections(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("sections is required: one or more of %v", reportSections)
	}
	asked := map[string]bool{}
	for _, s := range in {
		if !exportAllows(reportSections, s) {
			return nil, fmt.Errorf("unknown section %q", s)
		}
		asked[s] = true
	}
	out := []string{}
	for _, s := range reportSections {
		if asked[s] {
			out = append(out, s)
		}
	}
	return out, nil
}

// round1 rounds to one decimal, the precision every rate here publishes.
func round1(v float64) float64 { return math.Round(v*10) / 10 }

func floatPtr(v float64) *float64 { return &v }

// relativeChange is (cur - prev) / prev in percent, or nil when prev is missing or zero.
func relativeChange(cur, prev *float64) *reportChange {
	if cur == nil || prev == nil || *prev == 0 {
		return nil
	}
	return &reportChange{Value: round1((*cur - *prev) / *prev * 100), Unit: "%"}
}

// pointChange is cur - prev in percentage points, for a rate.
func pointChange(cur, prev *float64) *reportChange {
	if cur == nil || prev == nil {
		return nil
	}
	return &reportChange{Value: round1(*cur - *prev), Unit: "pp"}
}

func countMetric(cur int, prev *database.Stats, pick func(*database.Stats) int) reportMetric {
	m := reportMetric{Value: floatPtr(float64(cur))}
	if prev != nil {
		m.Previous = floatPtr(float64(pick(prev)))
		m.Change = relativeChange(m.Value, m.Previous)
	}
	return m
}

func rateMetric(cur *float64, prev *database.Stats, pick func(*database.Stats) *float64, points bool) reportMetric {
	m := reportMetric{}
	if cur != nil {
		m.Value = floatPtr(round1(*cur))
	}
	if prev != nil {
		if p := pick(prev); p != nil {
			m.Previous = floatPtr(round1(*p))
		}
		if points {
			m.Change = pointChange(m.Value, m.Previous)
		} else {
			m.Change = relativeChange(m.Value, m.Previous)
		}
	}
	return m
}

// share is part of total in percent, one decimal; nil over a total of zero.
func share(part, total int) *float64 {
	if total <= 0 {
		return nil
	}
	return floatPtr(round1(float64(part) / float64(total) * 100))
}

// reportCountryName is an ISO code's English name, or the code itself when it is not a country
// (the "Unknown" bucket).
func reportCountryName(code string) string {
	if n, ok := reportCountryNames[code]; ok {
		return n
	}
	return code
}

// buildReportPayload freezes a report: every enabled section's numbers, the growth months and the
// methodology notes, read inside one budget over a bounded fan-out.
func buildReportPayload(ctx context.Context, db ReportPayloadStore, site *database.Site, spec *reportSpec, now time.Time) (*reportPayload, error) {
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()

	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	start, end := reportInstants(spec.From, spec.To, loc)

	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, fmt.Errorf("load imported history: %w", err)
	}
	ctx = database.WithImportScope(ctx, scope)

	p := &reportPayload{
		Version:  reportPayloadVersion,
		Name:     spec.Name,
		Site:     reportSite{Domain: site.Domain, Name: site.Name},
		Timezone: tz,
		FrozenAt: now.UTC().Format(time.RFC3339),
		Period:   reportRange{From: dayString(spec.From), To: dayString(spec.To), Label: reportPeriodLabel(spec.From, spec.To)},
		Sections: spec.Sections,
	}

	var cmpStart, cmpEnd time.Time
	hasCompare := false
	if cf, ct, label, ok := reportCompareRange(spec.Compare, spec.From, spec.To); ok {
		hasCompare = true
		cmpStart, cmpEnd = reportInstants(cf, ct, loc)
		p.Compare = &reportCompare{Mode: spec.Compare, From: dayString(cf), To: dayString(ct), Label: label}
	}

	// The growth window: the 12 site-local months ending with the period's last month.
	lastMonth := monthStart(spec.To)
	growthFirst := lastMonth.AddDate(0, -(reportGrowthMonths - 1), 0)
	growthStart, growthEnd := reportInstants(growthFirst, monthEnd(lastMonth), loc)

	var (
		cur, prev            *database.Stats
		goalsCur, goalsPrev  []*database.GoalCountStat
		series               []*database.DailyStat
		windows              database.SiteDataWindows
		channels             []*database.ChannelStat
		referrers            []*database.TopReferrer
		pages                []*database.TopPage
		countries            []*database.CountryStat
		devices              []*database.DeviceStat
		needGoals, needPrevG = spec.has("headline") || spec.has("goals"), spec.has("headline") && hasCompare
	)

	// CH_READ_REPORTS (PULSE-298): the period's totals, its four rankings and (PUL-17) the monthly
	// growth series and the goals ranking read ClickHouse when eligible. 🔑 Both periods on ONE engine
	// (plan §4.1): the growth deltas divide the current period by the previous one, so the two totals
	// are routed together or not at all — never an exact number compared with a rollup estimate. The
	// goals ranking (reportGoalRankRows, 1,000) is within the shared build's goals card since PUL-17
	// (chGoalsBuiltLimit).
	ctx = WithCHConsumer(ctx, CHReportsSurface)
	_, statsRouted := chConsumerStatsCtx(ctx, site.ID, start, end, nil, scope, database.SiteLocation(site))
	if statsRouted && spec.has("headline") && hasCompare {
		_, statsRouted = chConsumerStatsCtx(ctx, site.ID, cmpStart, cmpEnd, nil, scope, database.SiteLocation(site))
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
				return fmt.Errorf("report %s: %w", name, err)
			}
			return nil
		})
	}

	// The period's own totals are always read: every share and rate divides by them.
	run("stats", func(c context.Context) (err error) {
		cur, err = readStats(c, start, end)
		return
	})
	if spec.has("headline") && hasCompare {
		run("previous stats", func(c context.Context) (err error) {
			prev, err = readStats(c, cmpStart, cmpEnd)
			return
		})
	}
	if needGoals {
		run("goals", func(c context.Context) (err error) {
			goalsCur, err = routedGoals(c, db, site, start, end, nil, reportGoalRankRows, func(c context.Context) ([]*database.GoalCountStat, error) {
				return db.GetGoalCounts(c, site.ID, start, end, reportGoalRankRows, nil)
			})
			return
		})
	}
	if needPrevG {
		run("previous goals", func(c context.Context) (err error) {
			goalsPrev, err = routedGoals(c, db, site, cmpStart, cmpEnd, nil, reportGoalRankRows, func(c context.Context) ([]*database.GoalCountStat, error) {
				return db.GetGoalCounts(c, site.ID, cmpStart, cmpEnd, reportGoalRankRows, nil)
			})
			return
		})
	}
	if spec.has("growth") {
		run("growth", func(c context.Context) (err error) {
			series, err = routedSeries(c, db, site, growthStart, growthEnd, "month", nil, scope, func(c context.Context) ([]*database.DailyStat, error) {
				return db.GetTimeSeriesStats(c, site.ID, growthStart, growthEnd, "month", nil, tz)
			})
			return
		})
		run("data window", func(c context.Context) (err error) { windows, err = siteDataWindows(c, db, site, now); return })
	}
	if spec.has("sources") {
		run("channels", func(c context.Context) (err error) {
			channels, err = routedList(c, db, site, start, end, nil, chChannelsLimit, func(c context.Context) ([]*database.ChannelStat, error) {
				return db.GetChannelStats(c, site.ID, start, end, nil)
			}, func(d *database.TodayDashboard) []*database.ChannelStat { return d.Channels })
			return
		})
		run("referrers", func(c context.Context) (err error) {
			referrers, err = routedList(c, db, site, start, end, nil, reportListRows, func(c context.Context) ([]*database.TopReferrer, error) {
				return db.GetTopReferrers(c, site.ID, start, end, reportListRows, nil)
			}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
			return
		})
	}
	if spec.has("content") {
		run("pages", func(c context.Context) (err error) {
			pages, err = routedList(c, db, site, start, end, nil, reportListRows, func(c context.Context) ([]*database.TopPage, error) {
				return db.GetTopPages(c, site.ID, start, end, reportListRows, nil)
			}, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
			return
		})
		run("countries", func(c context.Context) (err error) {
			countries, err = routedList(c, db, site, start, end, nil, reportListRows, func(c context.Context) ([]*database.CountryStat, error) {
				return db.GetCountryStats(c, site.ID, start, end, reportListRows, nil, site.HideUnknownLocations)
			}, func(d *database.TodayDashboard) []*database.CountryStat { return d.Countries })
			return
		})
	}
	if spec.has("devices") {
		run("devices", func(c context.Context) (err error) {
			devices, err = routedList(c, db, site, start, end, nil, 20, func(c context.Context) ([]*database.DeviceStat, error) {
				return db.GetDeviceStats(c, site.ID, start, end, 20, nil)
			}, func(d *database.TodayDashboard) []*database.DeviceStat { return d.Devices })
			return
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	total := cur.Visitors
	if spec.has("headline") {
		p.Headline = buildReportHeadline(cur, prev, goalsCur, goalsPrev, hasCompare)
	}
	if spec.has("growth") {
		p.Growth = buildReportGrowth(series, windows, scope.SeriesSpan(growthStart, growthEnd, "month", false), growthFirst, now, loc)
	}
	if spec.has("sources") {
		p.Sources = &reportSources{Channels: []reportShareRow{}, Referrers: []reportShareRow{}}
		for i, ch := range channels {
			if i == reportChannelRows {
				break
			}
			p.Sources.Channels = append(p.Sources.Channels, reportShareRow{Name: ch.Channel, Visitors: ch.Visitors, Share: share(ch.Visitors, total)})
		}
		for _, r := range referrers {
			p.Sources.Referrers = append(p.Sources.Referrers, reportShareRow{Name: r.Referrer, Visitors: r.Visitors, Share: share(r.Visitors, total)})
		}
	}
	if spec.has("content") {
		p.Content = &reportContent{Pages: []reportPageRow{}, Countries: []reportCountryRow{}}
		for _, pg := range pages {
			p.Content.Pages = append(p.Content.Pages, reportPageRow{Path: pg.Path, Visitors: pg.Visitors})
		}
		for _, c := range countries {
			p.Content.Countries = append(p.Content.Countries, reportCountryRow{Code: c.Country, Name: reportCountryName(c.Country), Visitors: c.Visitors, Share: share(c.Visitors, total)})
		}
	}
	if spec.has("devices") {
		p.Devices = []reportDeviceRow{}
		for _, d := range devices {
			p.Devices = append(p.Devices, reportDeviceRow{Name: d.Device, Share: share(d.Visitors, total)})
		}
	}
	if spec.has("goals") {
		p.Goals = []reportGoalRow{}
		for _, gc := range goalsCur {
			if gc.DisplayName == nil {
				continue
			}
			p.Goals = append(p.Goals, reportGoalRow{Name: *gc.DisplayName, Conversions: gc.Count, Visitors: gc.Visitors, Rate: share(gc.Visitors, total)})
		}
	}

	notesStart := start
	durationStart := start
	if hasCompare && spec.has("headline") && cmpStart.Before(notesStart) {
		notesStart, durationStart = cmpStart, cmpStart
	}
	if spec.has("growth") && growthStart.Before(notesStart) {
		notesStart = growthStart
	}
	// * An instrument note is about numbers on either side of its date. Where the site holds no
	// * data before some day (its first day, or its retention floor), the ranges start there.
	if w := windows[database.SurfaceDashboard]; w != nil {
		if first, err := time.ParseInLocation("2006-01-02", w.From, loc); err == nil && !first.After(end) {
			if first.After(notesStart) {
				notesStart = first
			}
			if first.After(durationStart) {
				durationStart = first
			}
		}
	}
	p.Notes = buildReportNotes(scope, notesStart, durationStart, end, spec.has("headline"), tz, loc, now)
	return p, nil
}

// buildReportHeadline is the five tiles and the top goal.
func buildReportHeadline(cur, prev *database.Stats, goalsCur, goalsPrev []*database.GoalCountStat, hasCompare bool) *reportHeadline {
	if !hasCompare {
		prev = nil
	}
	h := &reportHeadline{
		Visitors:      countMetric(cur.Visitors, prev, func(s *database.Stats) int { return s.Visitors }),
		Visits:        countMetric(cur.Visits, prev, func(s *database.Stats) int { return s.Visits }),
		Pageviews:     countMetric(cur.Pageviews, prev, func(s *database.Stats) int { return s.Pageviews }),
		BounceRate:    rateMetric(cur.BounceRate, prev, func(s *database.Stats) *float64 { return s.BounceRate }, true),
		VisitDuration: rateMetric(cur.AvgDuration, prev, func(s *database.Stats) *float64 { return s.AvgDuration }, false),
	}
	// The top goal: the configured goal converted most often in the period.
	var top *database.GoalCountStat
	for _, g := range goalsCur {
		if g.DisplayName != nil && (top == nil || g.Count > top.Count) {
			top = g
		}
	}
	if top != nil {
		tg := &reportTopGoal{Label: *top.DisplayName, Value: float64(top.Count)}
		if hasCompare {
			prevCount := 0.0
			for _, g := range goalsPrev {
				if g.EventName == top.EventName {
					prevCount = float64(g.Count)
				}
			}
			tg.Previous = floatPtr(prevCount)
			tg.Change = relativeChange(&tg.Value, tg.Previous)
		}
		h.TopGoal = tg
	}
	return h
}

// buildReportGrowth is the twelve months, each measured or imported, the unmeasured ones null, and
// the change between the last two months.
func buildReportGrowth(series []*database.DailyStat, windows database.SiteDataWindows, span *database.ImportedSpan, first, now time.Time, loc *time.Location) *reportGrowth {
	byMonth := make(map[string]int, len(series))
	for _, s := range series {
		byMonth[s.Date.In(loc).Format("2006-01")] = s.Visitors
	}
	// The first day the site holds data for; months ending before it are null.
	dataFrom := ""
	if w := windows[database.SurfaceDashboard]; w != nil {
		dataFrom = w.From
	}
	current := civilDay(now, loc).Format("2006-01")

	g := &reportGrowth{Months: make([]reportMonth, 0, reportGrowthMonths)}
	for i := 0; i < reportGrowthMonths; i++ {
		m := first.AddDate(0, i, 0)
		key := m.Format("2006-01")
		mFirst, mLast := dayString(m), dayString(monthEnd(m))
		row := reportMonth{Month: key, Instrument: "measured", Partial: key == current}
		if dataFrom != "" && mLast >= dataFrom {
			v := byMonth[key]
			row.Visitors = &v
		}
		// * A month partly imported still carries imported numbers, so it is marked imported:
		// * the payload's instrument has two values and "mixed" reads as imported on a slide.
		if span != nil && span.Instrument(mFirst, mLast) != database.InstrumentMeasured {
			row.Instrument = "imported"
		}
		g.Months = append(g.Months, row)
	}
	if n := len(g.Months); n >= 2 {
		last, before := g.Months[n-1].Visitors, g.Months[n-2].Visitors
		if last != nil && before != nil {
			g.MonthChange = relativeChange(floatPtr(float64(*last)), floatPtr(float64(*before)))
		}
	}
	return g
}

// buildReportNotes is the methodology slide: imported history, the rule for visitors over a
// range, the restatement and the instrument change the report's ranges reach (the ruled
// wording, verbatim), the timezone and the moment the numbers froze.
func buildReportNotes(scope *database.ImportScope, start, durationStart, end time.Time, hasDuration bool, tz string, loc *time.Location, now time.Time) []string {
	var notes []string
	if p := scope.Provenance(start, end, false); p.Included && p.From != nil && p.Through != nil {
		notes = append(notes, fmt.Sprintf("Days from %s to %s were imported from %s. Every other number was measured by Pulse.",
			reportLongDay(*p.From), reportLongDay(*p.Through), exportSourceName(p.Source)))
	}
	// * The rule first, so the restatement (when the ranges reach a restated day) reads after it.
	notes = append(notes, reportVisitorsRuleNote)
	notes = append(notes, exportInstrumentNotes(start, end, loc, true, false)...)
	if hasDuration {
		notes = append(notes, exportInstrumentNotes(durationStart, end, loc, false, true)...)
	}
	frozen := now.In(loc)
	notes = append(notes, fmt.Sprintf("Days follow %s. The numbers were fixed on %s at %s.", tz, frozen.Format("2 January 2006"), frozen.Format("15:04")))
	return notes
}

// reportLongDay writes YYYY-MM-DD as "1 October 2025", or the input unchanged if it is not a day.
func reportLongDay(day string) string {
	d, err := parseCivilDay(day)
	if err != nil {
		return day
	}
	return d.Format("2 January 2006")
}
