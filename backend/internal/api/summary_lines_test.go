package api

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ── The store the lines read, over the reports' fake ──

type fakeLinesStore struct {
	*fakeReportStore

	gscConn    *database.GSCConnection
	gscErr     error
	gscDates   []string
	datesFrom  time.Time
	datesTo    time.Time
	overview   *database.GSCOverview
	ovArgs     []time.Time
	queries    []database.GSCDataRow
	queryCalls int

	funnels   []*database.Funnel
	funnelCur map[string]*database.FunnelStats
	funnelPre map[string]*database.FunnelStats
	funnelArg []time.Time

	monitors  []*database.UptimeMonitor
	uptime    []*database.UptimeDailyStat
	incidents []*database.UptimeIncident
	incArgs   []string

	pagesCur, pagesPrev []*database.TopPage
	pagesStart          time.Time
	pageLimits          []int
}

func newFakeLinesStore() *fakeLinesStore { return &fakeLinesStore{fakeReportStore: &fakeReportStore{}} }

func (f *fakeLinesStore) GetGSCConnection(context.Context, string) (*database.GSCConnection, error) {
	return f.gscConn, f.gscErr
}
func (f *fakeLinesStore) ListGSCDailyDates(_ context.Context, _ string, from, to time.Time) ([]string, error) {
	f.datesFrom, f.datesTo = from, to
	return f.gscDates, nil
}
func (f *fakeLinesStore) GetGSCOverview(_ context.Context, _ string, s, e, ps, pe time.Time) (*database.GSCOverview, error) {
	f.ovArgs = []time.Time{s, e, ps, pe}
	return f.overview, nil
}
func (f *fakeLinesStore) GetGSCTopQueries(context.Context, string, time.Time, time.Time, int, int) ([]database.GSCDataRow, int, error) {
	f.queryCalls++
	return f.queries, len(f.queries), nil
}
func (f *fakeLinesStore) GetFunnelsBySiteID(context.Context, string) ([]*database.Funnel, error) {
	return f.funnels, nil
}
func (f *fakeLinesStore) GetAllFunnelStats(_ context.Context, _ string, from, _ time.Time, _ database.PageFilters) (map[string]*database.FunnelStats, error) {
	f.funnelArg = append(f.funnelArg, from)
	if len(f.funnelArg) == 1 {
		return f.funnelCur, nil
	}
	return f.funnelPre, nil
}
func (f *fakeLinesStore) ListUptimeMonitorsBySiteID(context.Context, string) ([]*database.UptimeMonitor, error) {
	return f.monitors, nil
}
func (f *fakeLinesStore) GetUptimeDailyStatsForSite(context.Context, string, string, string) ([]*database.UptimeDailyStat, error) {
	return f.uptime, nil
}
func (f *fakeLinesStore) ListUptimeIncidentsForSite(_ context.Context, _ string, start, end string, _ int) ([]*database.UptimeIncident, error) {
	f.incArgs = []string{start, end}
	return f.incidents, nil
}
func (f *fakeLinesStore) GetTopPages(_ context.Context, _ string, start, _ time.Time, limit int, _ []database.DimensionFilter) ([]*database.TopPage, error) {
	f.pageLimits = append(f.pageLimits, limit)
	if start.Equal(f.pagesStart) {
		return f.pagesCur, nil
	}
	return f.pagesPrev, nil
}

type fakeHolds struct {
	held  map[string][]int64
	err   error
	calls int
	from  []time.Time
	to    time.Time
}

func (h *fakeHolds) BotFilterHeld(_ context.Context, _ string, _ []string, starts []time.Time, to time.Time) (map[string][]int64, error) {
	h.calls++
	h.from, h.to = starts, to
	return h.held, h.err
}

func linesSite() *database.Site {
	return &database.Site{ID: "11111111-1111-4111-8111-111111111111", Domain: "example.com", Timezone: "Europe/Brussels", FilterBots: true}
}

var linesNow = func() time.Time { return time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC) }

// The week of the examples: Monday 23 to Sunday 29 November 2026.
func linesWeek(t *testing.T) time.Time { return day(t, "2026-11-23") }

// ── L1: Google over Google's last seven days (C25-1 A) ──

func TestSummaryLinesSearchCoversGooglesLastSevenDays(t *testing.T) {
	db := newFakeLinesStore()
	backfilled := time.Now()
	db.gscConn = &database.GSCConnection{GSCDailyBackfilledAt: &backfilled}
	db.gscDates = []string{"2026-11-23", "2026-11-26", "2026-11-27"}
	db.overview = &database.GSCOverview{TotalClicks: 340, PrevClicks: 304}
	db.queries = []database.GSCDataRow{{Query: " privacy analytics ", Clicks: 41}}
	s := NewSummaryLines(db, &fakeHolds{}, linesNow)

	lines, err := s.WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
	if err != nil {
		t.Fatal(err)
	}
	want := &notifications.SummarySearch{Start: "2026-11-21", End: "2026-11-27", Clicks: 340, ClicksPrevious: 304, TopQuery: "privacy analytics"}
	if lines.Search == nil || *lines.Search != *want {
		t.Fatalf("search = %+v, want %+v", lines.Search, want)
	}
	// * Google's days are read in the email's week only, and the comparison is the seven days before.
	if !db.datesFrom.Equal(day(t, "2026-11-23")) || !db.datesTo.Equal(day(t, "2026-11-29")) {
		t.Errorf("dates read %s to %s, want the week 2026-11-23 to 2026-11-29", db.datesFrom, db.datesTo)
	}
	wantOv := []time.Time{day(t, "2026-11-21"), day(t, "2026-11-27"), day(t, "2026-11-14"), day(t, "2026-11-20")}
	if !slices.EqualFunc(db.ovArgs, wantOv, time.Time.Equal) {
		t.Errorf("overview read %v, want %v", db.ovArgs, wantOv)
	}
}

func TestSummaryLinesSearchSaysNothingWithoutATrueLine(t *testing.T) {
	backfilled := time.Now()
	for _, tc := range []struct {
		name  string
		setup func(*fakeLinesStore)
	}{
		{"no Search Console", func(f *fakeLinesStore) {}},
		{"connected, not backfilled (the Search page's watermark)", func(f *fakeLinesStore) {
			// * Days and clicks exist: only the watermark keeps a line from a table that is not yet the truth.
			f.gscConn = &database.GSCConnection{}
			f.gscDates = []string{"2026-11-27"}
			f.overview = &database.GSCOverview{TotalClicks: 5, PrevClicks: 3}
		}},
		{"no Google day in the email's week (a connection that stopped)", func(f *fakeLinesStore) {
			f.gscConn = &database.GSCConnection{GSCDailyBackfilledAt: &backfilled}
		}},
		{"no clicks either side", func(f *fakeLinesStore) {
			f.gscConn = &database.GSCConnection{GSCDailyBackfilledAt: &backfilled}
			f.gscDates = []string{"2026-11-27"}
			f.overview = &database.GSCOverview{}
		}},
	} {
		db := newFakeLinesStore()
		tc.setup(db)
		lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
		if err != nil || lines.Search != nil {
			t.Errorf("%s: search = %+v, err %v; want none", tc.name, lines.Search, err)
		}
		if db.queryCalls != 0 {
			t.Errorf("%s: the top query was read for a line that says nothing", tc.name)
		}
	}
}

func TestSummaryLinesSearchKeepsTheQueryWithinIrisLimit(t *testing.T) {
	db := newFakeLinesStore()
	backfilled := time.Now()
	db.gscConn = &database.GSCConnection{GSCDailyBackfilledAt: &backfilled}
	db.gscDates = []string{"2026-11-27"}
	db.overview = &database.GSCOverview{TotalClicks: 3}
	db.queries = []database.GSCDataRow{{Query: strings.Repeat("é", 300), Clicks: 3}}
	lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
	if err != nil || lines.Search == nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(lines.Search.TopQuery); n != summaryLineQueryMax || !utf8.ValidString(lines.Search.TopQuery) {
		t.Errorf("query cut to %d characters (valid UTF-8 %v), want %d", n, utf8.ValidString(lines.Search.TopQuery), summaryLineQueryMax)
	}
}

// ── L2: the visits kept out ──

// TestHeldVisitsMatchesTheBotFilterPanel: the email's count is the Settings panel's Visits for the same holds, so the
// two cannot drift apart (heldVisits copies botFilterSummary's sum; this fails the day either changes alone).
func TestHeldVisitsMatchesTheBotFilterPanel(t *testing.T) {
	held := map[string][]int64{"": {5, 50, 500}, "some-unknown-verdict": {1000, 1000, 1000}}
	for i, v := range botFilterVerdicts() {
		held[v] = []int64{int64(i + 1), int64(10 * (i + 1)), int64(100 * (i + 1))}
	}
	out, err := botFilterSummary(context.Background(), linesSite().ID, zeroCounts{}, &fakeHolds{held: held}, linesNow())
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Windows) == 0 {
		t.Fatal("the panel returned no windows")
	}
	for i, w := range out.Windows {
		if got := heldVisits(held, i); got != w.Visits {
			t.Errorf("window %s: heldVisits %d, the panel's Visits %d", w.Window, got, w.Visits)
		}
	}
}

type zeroCounts struct{}

func (zeroCounts) BotFilterTurnedAway(context.Context, string, []time.Time, time.Time) (map[string][]int64, error) {
	return map[string][]int64{}, nil
}
func (zeroCounts) BotFilterEarlierPageviews(_ context.Context, _ string, starts []time.Time, _ time.Time) ([]int64, error) {
	return make([]int64, len(starts)), nil
}

func TestSummaryLinesKeptOutReadsTheSitesWeek(t *testing.T) {
	held := map[string][]int64{"": {7}}
	for _, v := range botFilterVerdicts() {
		held[v] = []int64{2}
	}
	holds := &fakeHolds{held: held}
	lines, err := NewSummaryLines(newFakeLinesStore(), holds, linesNow).WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := heldVisits(held, 0); lines.AutomatedKeptOut != want || want < 8 {
		t.Errorf("kept out %d, want %d", lines.AutomatedKeptOut, want)
	}
	brussels, _ := time.LoadLocation("Europe/Brussels")
	from, to := time.Date(2026, 11, 23, 0, 0, 0, 0, brussels), time.Date(2026, 11, 30, 0, 0, 0, 0, brussels)
	if len(holds.from) != 1 || !holds.from[0].Equal(from) || !holds.to.Equal(to) {
		t.Errorf("read [%v, %v), want [%v, %v): the site's own Monday to Monday", holds.from, holds.to, from, to)
	}
}

func TestSummaryLinesKeptOutNoneWhenTheBotFilterIsOff(t *testing.T) {
	holds := &fakeHolds{held: map[string][]int64{"": {9}}}
	site := linesSite()
	site.FilterBots = false
	lines, err := NewSummaryLines(newFakeLinesStore(), holds, linesNow).WeeklySiteLines(context.Background(), site, linesWeek(t))
	if err != nil || lines.AutomatedKeptOut != 0 || holds.calls != 0 {
		t.Errorf("kept out %d (calls %d, err %v) for a site whose bot filter is off", lines.AutomatedKeptOut, holds.calls, err)
	}
}

// ── L3: the busiest funnel ──

func TestSummaryLinesFunnelPicksTheMostEntries(t *testing.T) {
	steps := func(n ...int) *database.FunnelStats {
		st := &database.FunnelStats{}
		for _, v := range n {
			st.Steps = append(st.Steps, database.FunnelStepStats{Visitors: v})
		}
		return st
	}
	db := newFakeLinesStore()
	db.funnels = []*database.Funnel{
		{ID: "one-step", Name: "Landing"}, {ID: "small", Name: "Newsletter"}, {ID: "busy", Name: strings.Repeat("Checkout ", 20)},
		{ID: "tie", Name: "Zebra"}, {ID: "empty", Name: "Nobody"},
	}
	db.funnelCur = map[string]*database.FunnelStats{
		"one-step": steps(900), "small": steps(10, 2), "busy": steps(410, 200, 13), "tie": steps(410, 1), "empty": steps(0, 0),
	}
	db.funnelPre = map[string]*database.FunnelStats{"busy": steps(420, 190, 10)}
	lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
	if err != nil || lines.Funnel == nil {
		t.Fatalf("funnel %+v, err %v", lines.Funnel, err)
	}
	f := lines.Funnel
	if !strings.HasPrefix(f.Name, "Checkout") || f.Entered != 410 || f.Completed != 13 || f.EnteredPrevious != 420 || f.CompletedPrevious != 10 {
		t.Errorf("funnel %+v, want Checkout 410/13 against 420/10 (a tie goes to the name first in order)", f)
	}
	if n := utf8.RuneCountInString(f.Name); n > summaryLineFunnelNameMax {
		t.Errorf("funnel name of %d characters, Iris's limit is %d", n, summaryLineFunnelNameMax)
	}
	brussels, _ := time.LoadLocation("Europe/Brussels")
	if len(db.funnelArg) != 2 || !db.funnelArg[0].Equal(time.Date(2026, 11, 23, 0, 0, 0, 0, brussels)) || !db.funnelArg[1].Equal(time.Date(2026, 11, 16, 0, 0, 0, 0, brussels)) {
		t.Errorf("funnel weeks read from %v, want 23 November then 16 November in the site's timezone", db.funnelArg)
	}
}

func TestSummaryLinesFunnelNoneWithoutAFunnelWithEntries(t *testing.T) {
	db := newFakeLinesStore()
	lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
	if err != nil || lines.Funnel != nil || len(db.funnelArg) != 0 {
		t.Errorf("no funnels: %+v (reads %d, err %v)", lines.Funnel, len(db.funnelArg), err)
	}
}

// ── L4: uptime over the month ──

func TestSummaryLinesUptimeCountsTheMonthsOutages(t *testing.T) {
	brussels, _ := time.LoadLocation("Europe/Brussels")
	at := func(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, brussels) }
	end := func(t time.Time) *time.Time { return &t }
	db := newFakeLinesStore()
	db.monitors = []*database.UptimeMonitor{{ID: "m1"}}
	db.uptime = []*database.UptimeDailyStat{{SuccessfulChecks: 9998, FailedChecks: 2}}
	db.incidents = []*database.UptimeIncident{
		{Status: "down", StartedAt: at(3, 10, 0), EndedAt: end(at(3, 10, 12))},                                   // 12 minutes
		{Status: "inconclusive", StartedAt: at(5, 10, 0), EndedAt: end(at(5, 11, 0))},                            // not an outage
		{Status: "down", StartedAt: time.Date(2026, 10, 31, 23, 0, 0, 0, brussels), EndedAt: end(at(1, 1, 0))},   // started in October
		{Status: "down", StartedAt: at(30, 23, 50), EndedAt: end(time.Date(2026, 12, 1, 0, 30, 0, 0, brussels))}, // 10 minutes in November
	}
	lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).MonthlySiteLines(context.Background(), linesSite(), day(t, "2026-11-01"))
	if err != nil || lines.Uptime == nil {
		t.Fatalf("uptime %+v, err %v", lines.Uptime, err)
	}
	if u := lines.Uptime; u.Outages != 2 || u.DownSeconds != 22*60 || math.Abs(u.UpPercent-99.98) > 1e-9 {
		t.Errorf("uptime %+v, want 2 outages, 1,320 s, 99.98%%", u)
	}
	if !slices.Equal(db.incArgs, []string{"2026-10-31", "2026-12-01"}) {
		t.Errorf("incidents read %v, want a day wider each side of November", db.incArgs)
	}
}

func TestSummaryLinesUptimeNoneWithoutAMonitorOrACountedCheck(t *testing.T) {
	db := newFakeLinesStore()
	lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).MonthlySiteLines(context.Background(), linesSite(), day(t, "2026-11-01"))
	if err != nil || lines.Uptime != nil {
		t.Errorf("no monitor: %+v, err %v", lines.Uptime, err)
	}
	db.monitors = []*database.UptimeMonitor{{ID: "m1"}}
	db.uptime = []*database.UptimeDailyStat{{InconclusiveChecks: 40}}
	lines, err = NewSummaryLines(db, &fakeHolds{}, linesNow).MonthlySiteLines(context.Background(), linesSite(), day(t, "2026-11-01"))
	if err != nil || lines.Uptime != nil {
		t.Errorf("no counted check: %+v, err %v (the card's 100%% for nothing counted must not reach an email)", lines.Uptime, err)
	}
}

// ── L5: the page that took off ──

func TestSummaryLinesTookOffPicksTheLargestRise(t *testing.T) {
	brussels, _ := time.LoadLocation("Europe/Brussels")
	page := func(p string, v int) *database.TopPage { return &database.TopPage{Path: p, Visitors: v} }
	for _, tc := range []struct {
		name      string
		cur, prev []*database.TopPage
		want      *notifications.SummaryTookOff
	}{
		{"the largest rise wins", []*database.TopPage{page("/", 5000), page("/blog/x", 1240), page("/new", 300)},
			[]*database.TopPage{page("/", 4900), page("/blog/x", 180)}, &notifications.SummaryTookOff{Path: "/blog/x", Visitors: 1240, VisitorsPrevious: 180}},
		{"a page the whole list before did not see", []*database.TopPage{page("/new", 300)}, nil,
			&notifications.SummaryTookOff{Path: "/new", Visitors: 300, VisitorsPrevious: 0}},
		{"under 50 visitors", []*database.TopPage{page("/small", 49)}, nil, nil},
		{"less than twice the month before", []*database.TopPage{page("/steady", 600)}, []*database.TopPage{page("/steady", 301)}, nil},
	} {
		db := newFakeLinesStore()
		db.pagesStart = time.Date(2026, 11, 1, 0, 0, 0, 0, brussels)
		db.pagesCur, db.pagesPrev = tc.cur, tc.prev
		lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).MonthlySiteLines(context.Background(), linesSite(), day(t, "2026-11-01"))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if (lines.TookOff == nil) != (tc.want == nil) || (tc.want != nil && *lines.TookOff != *tc.want) {
			t.Errorf("%s: took off %+v, want %+v", tc.name, lines.TookOff, tc.want)
		}
		if !slices.Equal(db.pageLimits, []int{tookOffPages, tookOffPrevPages + 1}) {
			t.Errorf("%s: page limits %v, want %d then %d (one more, to know a cut list)", tc.name, db.pageLimits, tookOffPages, tookOffPrevPages+1)
		}
	}
}

func TestSummaryLinesTookOffSkipsAPageACutListCannotPlace(t *testing.T) {
	brussels, _ := time.LoadLocation("Europe/Brussels")
	db := newFakeLinesStore()
	db.pagesStart = time.Date(2026, 11, 1, 0, 0, 0, 0, brussels)
	db.pagesCur = []*database.TopPage{{Path: "/unplaced", Visitors: 900}}
	for i := 0; i <= tookOffPrevPages; i++ {
		db.pagesPrev = append(db.pagesPrev, &database.TopPage{Path: "/p" + strings.Repeat("x", i), Visitors: 1000})
	}
	lines, err := NewSummaryLines(db, &fakeHolds{}, linesNow).MonthlySiteLines(context.Background(), linesSite(), day(t, "2026-11-01"))
	if err != nil || lines.TookOff != nil {
		t.Errorf("took off %+v (err %v): a page missing from a cut list has an unknown month before", lines.TookOff, err)
	}
}

// ── A failed line leaves the others ──

func TestSummaryLinesAFailedLineLeavesTheOthers(t *testing.T) {
	db := newFakeLinesStore()
	db.gscErr = errors.New("connection refused")
	db.funnels = []*database.Funnel{{ID: "f", Name: "Signup"}}
	db.funnelCur = map[string]*database.FunnelStats{"f": {Steps: []database.FunnelStepStats{{Visitors: 30}, {Visitors: 3}}}}
	lines, err := NewSummaryLines(db, nil, linesNow).WeeklySiteLines(context.Background(), linesSite(), linesWeek(t))
	if err == nil {
		t.Fatal("want the joined error of the failed lines")
	}
	if !slices.Equal(lines.Failed, []string{jobs.SummaryLineSearch, jobs.SummaryLineKeptOut}) {
		t.Errorf("failed %v, want search (its read failed) and kept_out (no ClickHouse: a failed read, never a 0)", lines.Failed)
	}
	if lines.Search != nil || lines.AutomatedKeptOut != 0 || lines.Funnel == nil || lines.Funnel.Entered != 30 {
		t.Errorf("lines %+v: the funnel must still come back", lines)
	}
}
