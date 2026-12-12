package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Unit tests for the member export (PULSE-132): the parameters and range rules, the series
// chunking, the table build over a fake store, and the overrun classification. The writers
// and the notes have their own files; the DB-backed handler test is site_export_db_test.go.

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return loc
}

func TestParseSiteExportParams(t *testing.T) {
	ok := func(q string) *siteExportRequest {
		t.Helper()
		v, err := url.ParseQuery(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		req, err := parseSiteExportParams(v)
		if err != nil {
			t.Fatalf("%q: unexpected error %v", q, err)
		}
		return req
	}
	bad := func(q, wantInMessage string) {
		t.Helper()
		v, _ := url.ParseQuery(q)
		_, err := parseSiteExportParams(v)
		if err == nil {
			t.Fatalf("%q: accepted, want a 400", q)
		}
		if !strings.Contains(err.Error(), wantInMessage) {
			t.Errorf("%q: message %q, want it to mention %q", q, err.Error(), wantInMessage)
		}
	}

	// Defaults: every metric, day grain, 100 rows, csv.
	req := ok("tables=pages&from=2026-09-01&to=2026-09-07")
	if req.Grain != "day" || req.Limit != 100 || req.LimitAll || req.Format != "csv" || req.AllTime {
		t.Errorf("defaults = grain %q limit %d all %v format %q allTime %v", req.Grain, req.Limit, req.LimitAll, req.Format, req.AllTime)
	}
	for _, m := range exportMetrics {
		if !req.Metrics[m] {
			t.Errorf("default metrics lack %q — an absent metrics parameter means all of them", m)
		}
	}

	// Tables come back in REGISTRY order, deduplicated, whatever order they were asked in.
	req = ok("tables=named_events, daily,pages,daily&period=all")
	var names []string
	for _, tb := range req.Tables {
		names = append(names, tb.Name)
	}
	if got := strings.Join(names, ","); got != "daily,pages,named_events" {
		t.Errorf("tables = %s, want daily,pages,named_events (registry order, once each)", got)
	}
	if !req.AllTime {
		t.Error("period=all did not set AllTime")
	}

	// Every registry table is accepted, and the registry is exactly the 18 the spec names.
	want := "daily,pages,entry_pages,exit_pages,referrers,channels,utm_source,utm_medium,utm_campaign,countries,regions,browsers,operating_systems,devices,languages,named_events,events,event_properties"
	if got := strings.Join(exportTableNames(), ","); got != want {
		t.Errorf("registry = %s\nwant       %s", got, want)
	}
	req = ok("tables=" + want + "&from=2026-09-01&to=2026-09-07")
	if len(req.Tables) != 18 {
		t.Errorf("all tables: got %d, want 18", len(req.Tables))
	}

	req = ok("tables=pages&metrics=visitors,bounce_rate&from=2026-09-01&to=2026-09-01")
	if !req.Metrics["visitors"] || !req.Metrics["bounce_rate"] || req.Metrics["pageviews"] {
		t.Errorf("metrics = %v, want exactly visitors and bounce_rate", req.Metrics)
	}
	for _, g := range exportGrains {
		if got := ok("tables=daily&grain=" + g + "&period=all").Grain; got != g {
			t.Errorf("grain %s parsed as %s", g, got)
		}
	}
	if r := ok("tables=pages&limit=1000&from=2026-09-01&to=2026-09-01"); r.Limit != 1000 || r.LimitAll {
		t.Errorf("limit=1000 → %d all=%v", r.Limit, r.LimitAll)
	}
	if r := ok("tables=pages&limit=all&from=2026-09-01&to=2026-09-01"); r.Limit != exportRowCap || !r.LimitAll {
		t.Errorf("limit=all → %d all=%v, want the %d cap", r.Limit, r.LimitAll, exportRowCap)
	}
	for _, f := range exportFormats {
		if got := ok("tables=pages&format=" + f + "&period=all").Format; got != f {
			t.Errorf("format %s parsed as %s", f, got)
		}
	}

	bad("from=2026-09-01&to=2026-09-07", "tables is required")
	bad("tables=pages,visitors&period=all", `unknown table "visitors"`)
	bad("tables=sessions&period=all", `unknown table "sessions"`)
	bad("tables=pages&metrics=revenue&period=all", `unknown metric "revenue"`)
	bad("tables=daily&grain=minute&period=all", "grain must be one of")
	bad("tables=pages&period=30d", "period must be all")
	bad("tables=pages&period=all&from=2026-09-01&to=2026-09-02", "not both")
	bad("tables=pages&from=2026-09-01", "from and to are required")
	bad("tables=pages", "from and to are required")
	bad("tables=pages&limit=50&period=all", "limit must be 100, 1000 or all")
	bad("tables=pages&limit=50000&period=all", "limit must be 100, 1000 or all")
	bad("tables=pages&format=pdf&period=all", "format must be one of")
}

func TestExportDateRange(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")

	start, end, err := exportDateRange("2026-09-01", "2026-09-07", brussels)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 9, 1, 0, 0, 0, 0, brussels); !start.Equal(want) {
		t.Errorf("start = %v, want the first day's site-local midnight %v", start, want)
	}
	// `to` is inclusive, to the MICROSECOND (a nanosecond rounds into the next day in Postgres).
	if want := time.Date(2026, 9, 8, 0, 0, 0, 0, brussels).Add(-time.Microsecond); !end.Equal(want) {
		t.Errorf("end = %v, want the last day's final microsecond %v", end, want)
	}

	// Across the autumn DST change the last day still ends at its own midnight.
	_, end, err = exportDateRange("2026-10-24", "2026-10-25", brussels)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 10, 26, 0, 0, 0, 0, brussels).Add(-time.Microsecond); !end.Equal(want) {
		t.Errorf("DST end = %v, want %v", end, want)
	}

	// No 366-day cap here: the daily table may run past a year.
	if _, _, err := exportDateRange("2024-01-01", "2026-09-01", brussels); err != nil {
		t.Errorf("a multi-year range was refused at parse time: %v", err)
	}
	for _, c := range [][2]string{{"2026-09-08", "2026-09-07"}, {"2026-9-1", "2026-09-07"}, {"2026-09-01", "07-09-2026"}} {
		if _, _, err := exportDateRange(c[0], c[1], brussels); err == nil {
			t.Errorf("from=%s to=%s accepted, want a 400", c[0], c[1])
		}
	}
}

func TestCheckExportSpan(t *testing.T) {
	utc := time.UTC
	req := func(q string) *siteExportRequest {
		t.Helper()
		v, _ := url.ParseQuery(q + "&period=all")
		r, err := parseSiteExportParams(v)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	span := func(from, to string) (time.Time, time.Time) {
		t.Helper()
		s, e, err := exportDateRange(from, to, utc)
		if err != nil {
			t.Fatal(err)
		}
		return s, e
	}

	// 366 inclusive days is a year (a leap year's worth): allowed for every table.
	s, e := span("2027-01-01", "2028-01-01")
	if err := checkExportSpan(req("tables=pages"), s, e, utc); err != nil {
		t.Errorf("366 days refused for a ranked table: %v", err)
	}
	// 367 is past a year: the ranked tables refuse it with the message the tab mirrors.
	s, e = span("2027-01-01", "2028-01-02")
	if err := checkExportSpan(req("tables=pages"), s, e, utc); !errors.Is(err, errRankedRangeTooLong) {
		t.Errorf("367 days for pages: got %v, want errRankedRangeTooLong", err)
	}
	if err := checkExportSpan(req("tables=daily,countries"), s, e, utc); !errors.Is(err, errRankedRangeTooLong) {
		t.Errorf("daily+countries over a year: got %v, want the ranked refusal", err)
	}
	// The daily table alone reaches past a year.
	s, e = span("2024-01-01", "2026-09-28")
	if err := checkExportSpan(req("tables=daily"), s, e, utc); err != nil {
		t.Errorf("daily over three years refused: %v", err)
	}
	// …but not past ten.
	s, e = span("2010-01-01", "2026-09-28")
	if err := checkExportSpan(req("tables=daily"), s, e, utc); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("daily over sixteen years: got %v, want the span cap", err)
	}
	// Hourly rows must fit the cap whole: 2,083 days of hours is 49,992 rows, 2,084 is 50,016.
	s, e = span("2020-01-01", "2025-09-13") // 2,083 days
	if days := exportCalendarDays(s, e, utc); days != 2083 {
		t.Fatalf("fixture is %d days, want 2083", days)
	}
	if err := checkExportSpan(req("tables=daily&grain=hour"), s, e, utc); err != nil {
		t.Errorf("49,992 hourly rows refused: %v", err)
	}
	s, e = span("2020-01-01", "2025-09-14")
	if err := checkExportSpan(req("tables=daily&grain=hour"), s, e, utc); err == nil || !strings.Contains(err.Error(), "hourly rows") {
		t.Errorf("50,016 hourly rows: got %v, want the hourly refusal", err)
	}
	// Week buckets are one read, so the week cap (3 × 366 days) applies; month reaches ten years.
	s, e = span("2023-01-01", "2026-09-28")
	if err := checkExportSpan(req("tables=daily&grain=week"), s, e, utc); err == nil || !strings.Contains(err.Error(), "week rows cover at most") {
		t.Errorf("weekly over 3.7 years: got %v, want the week refusal", err)
	}
	if err := checkExportSpan(req("tables=daily&grain=month"), s, e, utc); err != nil {
		t.Errorf("monthly over 3.7 years refused: %v", err)
	}
}

func TestExportCalendarDaysIgnoresDST(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	// 2026-10-25 is 25 hours long in Brussels; three calendar days are still three.
	s, e, _ := exportDateRange("2026-10-24", "2026-10-26", brussels)
	if got := exportCalendarDays(s, e, brussels); got != 3 {
		t.Errorf("calendar days across DST = %d, want 3", got)
	}
}

func TestExportSeriesChunksCoverTheRangeInYearWindows(t *testing.T) {
	for _, tz := range []string{"UTC", "Europe/Brussels", "America/Los_Angeles", "Pacific/Auckland"} {
		loc := mustLoc(t, tz)
		start, end, err := exportDateRange("2023-02-27", "2026-09-28", loc)
		if err != nil {
			t.Fatal(err)
		}
		chunks := exportSeriesChunks(start, end, loc)
		if len(chunks) != 4 {
			t.Errorf("%s: %d chunks, want 4 for 1,310 days in 366-day windows", tz, len(chunks))
		}
		if !chunks[0][0].Equal(start) || !chunks[len(chunks)-1][1].Equal(end) {
			t.Errorf("%s: chunks span %v..%v, want exactly %v..%v", tz, chunks[0][0], chunks[len(chunks)-1][1], start, end)
		}
		for i, ch := range chunks {
			// Every chunk fits the series read's own day cap…
			if err := database.ValidateIntervalSpan("day", ch[0], ch[1]); err != nil {
				t.Errorf("%s chunk %d: %v", tz, i, err)
			}
			// …starts at a site-local midnight…
			if l := ch[0].In(loc); l.Hour() != 0 || l.Minute() != 0 || l.Second() != 0 {
				t.Errorf("%s chunk %d starts at %v, not a site-local midnight", tz, i, l)
			}
			// …and meets the next one with no gap and no overlap.
			if i > 0 && !chunks[i-1][1].Add(time.Microsecond).Equal(ch[0]) {
				t.Errorf("%s: chunk %d ends %v, chunk %d starts %v", tz, i-1, chunks[i-1][1], i, ch[0])
			}
		}
	}
	// A range within a year is one chunk, unchanged.
	start, end, _ := exportDateRange("2026-09-01", "2026-09-28", time.UTC)
	if ch := exportSeriesChunks(start, end, time.UTC); len(ch) != 1 || !ch[0][0].Equal(start) || !ch[0][1].Equal(end) {
		t.Errorf("short range chunks = %v", ch)
	}
}

func TestExportBucketLabelsAndDays(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	at := time.Date(2026, 2, 9, 14, 0, 0, 0, brussels) // a Monday
	cases := []struct {
		grain, label, first, last string
	}{
		{"hour", "2026-02-09 14:00", "2026-02-09", "2026-02-09"},
		{"day", "2026-02-09", "2026-02-09", "2026-02-09"},
		{"week", "2026-02-09", "2026-02-09", "2026-02-15"},
	}
	for _, c := range cases {
		label, first, last := exportBucket(at, c.grain)
		if label != c.label || first != c.first || last != c.last {
			t.Errorf("%s: got (%s, %s, %s), want (%s, %s, %s)", c.grain, label, first, last, c.label, c.first, c.last)
		}
	}
	// A month bucket ends on its own last day, February included.
	if _, first, last := exportBucket(time.Date(2028, 2, 1, 0, 0, 0, 0, brussels), "month"); first != "2028-02-01" || last != "2028-02-29" {
		t.Errorf("leap February = %s..%s", first, last)
	}
}

func TestExportFilenameIsSiteLocalAndSafe(t *testing.T) {
	e := &siteExport{Domain: "Example.COM", From: "2026-09-01", To: "2026-09-28"}
	if got := exportFilename(e, "xlsx"); got != "pulse-example.com-2026-09-01-2026-09-28.xlsx" {
		t.Errorf("filename = %q", got)
	}
	e.Domain = `evil"; filename=x.exe`
	if got := exportFilename(e, "zip"); strings.ContainsAny(got, `"; =`) {
		t.Errorf("filename %q carries header syntax", got)
	}
	e.Domain = "xn--mller-kva.de"
	if got := exportFilename(e, "json"); got != "pulse-xn--mller-kva.de-2026-09-01-2026-09-28.json" {
		t.Errorf("punycode filename = %q", got)
	}
}

func TestExportOverranClassifiesTimeoutsNotFailures(t *testing.T) {
	live := context.Background()
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	cases := []struct {
		name   string
		budget context.Context
		err    error
		want   bool
	}{
		{"row ceiling", live, errExportTooLarge, true},
		{"wrapped deadline", live, fmt.Errorf("export table pages: %w", context.DeadlineExceeded), true},
		{"statement cancelled by its context (57014)", live, fmt.Errorf("get top pages: %w", &pq.Error{Code: "57014"}), true},
		{"budget spent, whatever the error says", expired, errors.New("driver: bad connection"), true},
		{"a real failure", live, errors.New("relation does not exist"), false},
		{"another SQLSTATE", live, &pq.Error{Code: "42P01"}, false},
	}
	for _, c := range cases {
		if got := exportOverran(c.budget, c.err); got != c.want {
			t.Errorf("%s: overran = %v, want %v", c.name, got, c.want)
		}
	}
}

// ─── buildSiteExport over a fake store ───────────────────────────────────────

// fakeExportStore answers every leaf from fixed rows and records the limits it was asked
// for. It embeds the interface so a leaf the test did not stub panics loudly.
type fakeExportStore struct {
	SiteExportStore
	pages     []*database.TopPage
	channels  []*database.ChannelStat
	referrers []*database.TopReferrer
	countries []*database.CountryStat
	goals     []*database.GoalCountStat
	props     []*database.EventPropertyStat
	series    []*database.DailyStat
	// pagesErr, when set, is what the pages read fails with.
	pagesErr error
	// The fan-out is concurrent, so what the fake records is guarded.
	mu        sync.Mutex
	limits    map[string]int
	filters   map[string][]database.DimensionFilter
	goalReads atomic.Int32
}

// record notes what a leaf was asked for.
func (f *fakeExportStore) record(leaf string, limit int, filters []database.DimensionFilter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limits[leaf], f.filters[leaf] = limit, filters
}

func newFakeExportStore() *fakeExportStore {
	return &fakeExportStore{limits: map[string]int{}, filters: map[string][]database.DimensionFilter{}}
}

func (f *fakeExportStore) LoadImportScope(_ context.Context, site *database.Site) (*database.ImportScope, error) {
	return &database.ImportScope{SiteID: site.ID, Timezone: site.Timezone}, nil
}

func (f *fakeExportStore) DimensionProvenance(_ context.Context, scope *database.ImportScope, _ string, start, end time.Time, filtered bool) (database.ImportedProvenance, error) {
	return scope.Provenance(start, end, filtered), nil
}

func (f *fakeExportStore) GetTopPages(_ context.Context, _ string, _, _ time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error) {
	f.record("pages", limit, filters)
	if f.pagesErr != nil {
		return nil, f.pagesErr
	}
	if len(f.pages) > limit {
		return f.pages[:limit], nil
	}
	return f.pages, nil
}

func (f *fakeExportStore) GetChannelStats(_ context.Context, _ string, _, _ time.Time, filters []database.DimensionFilter) ([]*database.ChannelStat, error) {
	f.record("channels", 0, filters)
	return f.channels, nil
}

func (f *fakeExportStore) GetGoalCounts(_ context.Context, _ string, _, _ time.Time, limit int, filters []database.DimensionFilter) ([]*database.GoalCountStat, error) {
	f.goalReads.Add(1)
	f.record("goal_counts", limit, filters)
	if len(f.goals) > limit {
		return f.goals[:limit], nil
	}
	return f.goals, nil
}

func (f *fakeExportStore) GetTopReferrers(_ context.Context, _ string, _, _ time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopReferrer, error) {
	f.record("referrers", limit, filters)
	if len(f.referrers) > limit {
		return f.referrers[:limit], nil
	}
	return f.referrers, nil
}

func (f *fakeExportStore) GetCountryStats(_ context.Context, _ string, _, _ time.Time, limit int, filters []database.DimensionFilter, _ bool) ([]*database.CountryStat, error) {
	f.record("countries", limit, filters)
	if len(f.countries) > limit {
		return f.countries[:limit], nil
	}
	return f.countries, nil
}

func (f *fakeExportStore) GetEventPropertyStats(_ context.Context, _ string, _, _ time.Time, limit int, filters []database.DimensionFilter) ([]*database.EventPropertyStat, error) {
	f.record("event_properties", limit, filters)
	return f.props, nil
}

func (f *fakeExportStore) GetTimeSeriesStats(_ context.Context, _ string, _, _ time.Time, interval string, _ []database.DimensionFilter, _ ...string) ([]*database.DailyStat, error) {
	return f.series, nil
}

// f64p lives in stats_test.go and strPtr in billing_invoice_pdf_test.go.
func intp(v int) *int { return &v }

func buildFake(t *testing.T, f *fakeExportStore, q string) (*siteExport, error) {
	t.Helper()
	v, err := url.ParseQuery(q)
	if err != nil {
		t.Fatal(err)
	}
	req, err := parseSiteExportParams(v)
	if err != nil {
		t.Fatal(err)
	}
	site := &database.Site{ID: "6b1d6c1e-0000-4000-8000-000000000001", Domain: "example.com", Timezone: "Europe/Brussels"}
	loc := database.SiteLocation(site)
	start, end, err := exportDateRange(req.From, req.To, loc)
	if err != nil {
		t.Fatal(err)
	}
	var filters []database.DimensionFilter
	if strings.Contains(q, "event_name") {
		filters = []database.DimensionFilter{{Dimension: "event_name", Operator: "is", Values: []string{"signup"}}}
	}
	return buildSiteExport(context.Background(), f, site, req, start, end, database.PageFilters{Dimensions: filters}, time.Date(2026, 9, 28, 21, 0, 0, 0, time.UTC))
}

func exportTableNamed(e *siteExport, name string) *exportTable {
	for _, t := range e.Tables {
		if t.Spec.Name == name {
			return t
		}
	}
	return nil
}

func TestBuildSiteExportCutsRankedTablesAndSaysSo(t *testing.T) {
	f := newFakeExportStore()
	for i := 0; i < 150; i++ {
		f.pages = append(f.pages, &database.TopPage{Path: fmt.Sprintf("/p%d", i), Pageviews: 1000 - i, Visitors: 500 - i, BounceRate: f64p(41.26), AvgDuration: nil})
	}
	for i := 0; i < 5; i++ {
		f.channels = append(f.channels, &database.ChannelStat{Channel: fmt.Sprintf("C%d", i), Visitors: 10 - i, Pageviews: 20})
	}
	e, err := buildFake(t, f, "tables=pages,channels&from=2026-09-01&to=2026-09-07&limit=100")
	if err != nil {
		t.Fatal(err)
	}
	// The read is asked for limit+1, so a table that fits is told apart from one that was cut.
	if f.limits["pages"] != 101 {
		t.Errorf("pages read with limit %d, want 101", f.limits["pages"])
	}
	pages := exportTableNamed(e, "pages")
	if len(pages.Rows) != 100 || !pages.Truncated {
		t.Errorf("pages: %d rows, truncated %v — want 100 and truncated", len(pages.Rows), pages.Truncated)
	}
	// Rates are rounded to one decimal; an unmeasured duration stays nil, never 0.
	if got := pages.Rows[0]; got[3] != 41.3 || got[4] != nil {
		t.Errorf("pages row 0 = %v, want bounce 41.3 and a nil duration", got)
	}
	channels := exportTableNamed(e, "channels")
	if len(channels.Rows) != 5 || channels.Truncated {
		t.Errorf("channels: %d rows, truncated %v — five classes fit a limit of 100", len(channels.Rows), channels.Truncated)
	}
	if !strings.Contains(strings.Join(e.Notes, "\n"), "Pages: more rows exist than the 100 shown.") {
		t.Errorf("the notes do not name the cut table:\n%s", strings.Join(e.Notes, "\n"))
	}
}

func TestBuildSiteExportChannelsAreCutInGo(t *testing.T) {
	f := newFakeExportStore()
	for i := 0; i < 120; i++ {
		f.channels = append(f.channels, &database.ChannelStat{Channel: fmt.Sprintf("C%d", i), Visitors: 1})
	}
	e, err := buildFake(t, f, "tables=channels&from=2026-09-01&to=2026-09-07&limit=100")
	if err != nil {
		t.Fatal(err)
	}
	if ch := exportTableNamed(e, "channels"); len(ch.Rows) != 100 || !ch.Truncated {
		t.Errorf("channels: %d rows truncated %v, want 100 and truncated (the read has no LIMIT)", len(ch.Rows), ch.Truncated)
	}
}

func TestBuildSiteExportProjectsMetrics(t *testing.T) {
	f := newFakeExportStore()
	f.pages = []*database.TopPage{{Path: "/", Pageviews: 9, Visitors: 4, BounceRate: f64p(50), AvgDuration: f64p(12.34)}}
	e, err := buildFake(t, f, "tables=pages&metrics=visitors,visit_duration,scroll_depth&from=2026-09-01&to=2026-09-07")
	if err != nil {
		t.Fatal(err)
	}
	p := exportTableNamed(e, "pages")
	if got := strings.Join(p.Columns, ","); got != "page,visitors,visit_duration" {
		t.Errorf("columns = %s, want page,visitors,visit_duration (scroll_depth is not a pages metric)", got)
	}
	if got := fmt.Sprint(p.Rows[0]); got != "[/ 4 12.3]" {
		t.Errorf("row = %s", got)
	}
}

// The named-events table was `goals` until 17-11-2026. A request may still ask for it by that
// name and gets the one table, once; nothing the server answers with says the old name.
func TestExportTableAliasResolvesAndIsNeverSaid(t *testing.T) {
	parse := func(q string) (*siteExportRequest, error) {
		t.Helper()
		v, err := url.ParseQuery(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		return parseSiteExportParams(v)
	}
	names := func(req *siteExportRequest) string {
		var out []string
		for _, tb := range req.Tables {
			out = append(out, tb.Name)
		}
		return strings.Join(out, ",")
	}

	for _, q := range []string{
		"tables=goals&period=all",
		"tables=named_events&period=all",
		"tables=goals,named_events&period=all",
		"tables=named_events, goals,goals&period=all",
	} {
		req, err := parse(q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if got := names(req); got != "named_events" {
			t.Errorf("%q: tables = %s, want named_events once", q, got)
		}
	}
	// In registry order beside other tables, whichever name asked for it.
	req, err := parse("tables=events,goals,daily&period=all")
	if err != nil {
		t.Fatal(err)
	}
	if got := names(req); got != "daily,named_events,events" {
		t.Errorf("tables = %s, want daily,named_events,events", got)
	}

	// The 400s list the tables by their current names only.
	for _, q := range []string{"tables=nope&period=all", "period=all"} {
		_, err := parse(q)
		if err == nil {
			t.Fatalf("%q: accepted, want a 400", q)
		}
		if msg := err.Error(); !strings.Contains(msg, "named_events") || strings.Contains(msg, "goals") {
			t.Errorf("%q: message %q, want named_events listed and goals nowhere", q, msg)
		}
	}

	// Every alias stands for a table that exists, and none hides a current name.
	if len(exportTableAliases) == 0 {
		t.Fatal("no aliases: the goals name must stay accepted")
	}
	for alias, current := range exportTableAliases {
		if _, ok := exportTableByName[current]; !ok {
			t.Errorf("alias %q points at %q, which is not a table", alias, current)
		}
		if _, ok := exportTableByName[alias]; ok {
			t.Errorf("alias %q is also a table's current name", alias)
		}
	}

	// Built from a request by the old name, the export holds the table under its current name:
	// the CSV file, the JSON key and the audit row's counts all read it from there.
	f := newFakeExportStore()
	f.goals = []*database.GoalCountStat{{EventName: "signup", Count: 12, Visitors: 10, DisplayName: strPtr("Sign-ups")}}
	e, err := buildFake(t, f, "tables=goals&from=2026-09-01&to=2026-09-07&limit=100")
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Tables) != 1 || e.Tables[0].Spec.Name != "named_events" {
		t.Fatalf("built %d tables, the first %q; want the one named_events table", len(e.Tables), e.Tables[0].Spec.Name)
	}
	if got := strings.Join(e.Tables[0].Columns, ","); got != "event_name,name,count,visitors" {
		t.Errorf("columns = %s, want event_name,name,count,visitors", got)
	}
	counts := e.RowCounts()
	if _, old := counts["goals"]; old || counts["named_events"] != 1 {
		t.Errorf("row counts = %v, want named_events: 1 and no goals key", counts)
	}
}

func TestBuildSiteExportNamedEventsAndEventsFromOneRanking(t *testing.T) {
	f := newFakeExportStore()
	// click is busier than the goal and is not one; signup is the goal.
	f.goals = []*database.GoalCountStat{
		{EventName: "click", Count: 90, Visitors: 40},
		{EventName: "signup", Count: 12, Visitors: 10, DisplayName: strPtr("Sign-ups")},
		{EventName: "=cmd", Count: 3, Visitors: 1},
	}
	e, err := buildFake(t, f, "tables=named_events,events&from=2026-09-01&to=2026-09-07&limit=100")
	if err != nil {
		t.Fatal(err)
	}
	// The whole ranking is read, as many rows as the dashboard's goals card holds, so a quiet goal is
	// never lost below busier events.
	if f.limits["goal_counts"] != chGoalsBuiltLimit {
		t.Errorf("GetGoalCounts limit = %d, want the goals card's %d", f.limits["goal_counts"], chGoalsBuiltLimit)
	}
	if got := fmt.Sprint(exportTableNamed(e, "named_events").Rows); got != "[[signup Sign-ups 12 10]]" {
		t.Errorf("named_events = %s, want only the events that carry a name", got)
	}
	if got := fmt.Sprint(exportTableNamed(e, "events").Rows); got != "[[click 90 40] [signup 12 10] [=cmd 3 1]]" {
		t.Errorf("events = %s, want every custom event once, in ranking order", got)
	}
	// Both tables derive from ONE read of the ranking.
	if n := f.goalReads.Load(); n != 1 {
		t.Errorf("GetGoalCounts read %d times for named_events + events, want once", n)
	}
}

func TestBuildSiteExportEventTablesReadTheUnstrippedFilters(t *testing.T) {
	f := newFakeExportStore()
	f.props = []*database.EventPropertyStat{{EventName: "signup", Property: "plan", Value: nil, Count: 2, Visitors: 2}}
	e, err := buildFake(t, f, "tables=pages,event_properties&from=2026-09-01&to=2026-09-07&event_name")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.filters["pages"]) != 0 {
		t.Errorf("pages read the event_name filter %v — pageview tables must read it stripped", f.filters["pages"])
	}
	if len(f.filters["event_properties"]) != 1 {
		t.Errorf("event_properties read filters %v, want the event_name filter", f.filters["event_properties"])
	}
	if row := exportTableNamed(e, "event_properties").Rows[0]; row[2] != nil {
		t.Errorf("a JSON-null property value became %v, want nil", row[2])
	}
	if !strings.Contains(strings.Join(e.Notes, "\n"), "The event_name filter applies to the Named events, Events and Event properties tables only.") {
		t.Error("the notes do not say the pageview tables ignore event_name")
	}
}

func TestBuildSiteExportRefusesPastTheTotalRowCeiling(t *testing.T) {
	f := newFakeExportStore()
	for i := 0; i < exportRowCap; i++ {
		f.pages = append(f.pages, &database.TopPage{Path: fmt.Sprintf("/p%d", i)})
		f.channels = append(f.channels, &database.ChannelStat{Channel: fmt.Sprintf("c%d", i)})
		f.referrers = append(f.referrers, &database.TopReferrer{Referrer: fmt.Sprintf("r%d", i)})
		f.countries = append(f.countries, &database.CountryStat{Country: fmt.Sprintf("k%d", i)})
		f.props = append(f.props, &database.EventPropertyStat{EventName: "e", Property: fmt.Sprintf("p%d", i), Count: 1, Visitors: 1})
	}
	// Five full tables are exactly the ceiling: allowed. (The Goals and Events tables stop at the goals
	// card's rows, TestBuildSiteExportCustomEventTablesStopAtTheGoalsCard.)
	const five = "tables=pages,referrers,channels,countries,event_properties&limit=all&from=2026-09-01&to=2026-09-07"
	e, err := buildFake(t, f, five)
	if err != nil {
		t.Fatalf("%d rows refused: %v", exportMaxTotalRows, err)
	}
	total := 0
	for _, tb := range e.Tables {
		total += len(tb.Rows)
		if tb.Truncated {
			t.Errorf("%s marked truncated at exactly the cap", tb.Spec.Name)
		}
	}
	if total != exportMaxTotalRows {
		t.Fatalf("fixture built %d rows, want exactly %d", total, exportMaxTotalRows)
	}
	// One more row anywhere is past it: refused as too large, never shipped partial.
	f.series = []*database.DailyStat{{Date: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)}}
	if _, err := buildFake(t, f, "tables=daily,"+strings.TrimPrefix(five, "tables=")); !errors.Is(err, errExportTooLarge) {
		t.Fatalf("%d rows: got %v, want errExportTooLarge", exportMaxTotalRows+1, err)
	}
}

// The Goals and Events tables read the dashboard's goals card, built at chGoalsBuiltLimit rows: a
// ranking that fills it may hold more events, so both tables say so and name that cap in the notes;
// one row fewer is complete.
func TestBuildSiteExportCustomEventTablesStopAtTheGoalsCard(t *testing.T) {
	f := newFakeExportStore()
	for i := 0; i < chGoalsBuiltLimit+500; i++ {
		f.goals = append(f.goals, &database.GoalCountStat{EventName: fmt.Sprintf("e%d", i), Count: 1, Visitors: 1, DisplayName: strPtr("g")})
	}
	const q = "tables=named_events,events&limit=all&from=2026-09-01&to=2026-09-07"
	e, err := buildFake(t, f, q)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"named_events", "events"} {
		if tb := exportTableNamed(e, name); len(tb.Rows) != chGoalsBuiltLimit || !tb.Truncated {
			t.Errorf("%s: %d rows truncated %v, want %d and truncated", name, len(tb.Rows), tb.Truncated, chGoalsBuiltLimit)
		}
	}
	if text := strings.Join(e.Notes, "\n"); !strings.Contains(text, "Events: stopped at the 1,000-row cap. More rows exist.") ||
		!strings.Contains(text, "Named events: stopped at the 1,000-row cap. More rows exist.") {
		t.Errorf("the notes do not name the goals card's cap:\n%s", text)
	}
	f.goals = f.goals[:chGoalsBuiltLimit-1]
	if e, err = buildFake(t, f, q); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"named_events", "events"} {
		if tb := exportTableNamed(e, name); len(tb.Rows) != chGoalsBuiltLimit-1 || tb.Truncated {
			t.Errorf("%s below the cap: %d rows truncated %v, want %d and complete", name, len(tb.Rows), tb.Truncated, chGoalsBuiltLimit-1)
		}
	}
}

func TestBuildSiteExportSeriesKeepsNullsAndInstrument(t *testing.T) {
	f := newFakeExportStore()
	brussels := mustLoc(t, "Europe/Brussels")
	f.series = []*database.DailyStat{
		{Date: time.Date(2026, 9, 1, 0, 0, 0, 0, brussels), Visitors: 3, Pageviews: 7, Visits: nil, BounceRate: f64p(33.333), AvgDuration: f64p(61.26), AvgScrollDepth: nil},
		{Date: time.Date(2026, 9, 2, 0, 0, 0, 0, brussels), Visitors: 0, Pageviews: 0, Visits: intp(0)},
	}
	e, err := buildFake(t, f, "tables=daily&from=2026-09-01&to=2026-09-02")
	if err != nil {
		t.Fatal(err)
	}
	d := exportTableNamed(e, "daily")
	if got := strings.Join(d.Columns, ","); got != "date,visitors,visits,pageviews,bounce_rate,visit_duration,scroll_depth,instrument" {
		t.Errorf("daily columns = %s", got)
	}
	if got := fmt.Sprint(d.Rows[0]); got != "[2026-09-01 3 <nil> 7 33.3 61.3 <nil> measured]" {
		t.Errorf("row 0 = %s — visits NULL (frozen before 164) and an unmeasured scroll must stay nil", got)
	}
	if got := fmt.Sprint(d.Rows[1]); got != "[2026-09-02 0 0 0 <nil> <nil> <nil> measured]" {
		t.Errorf("row 1 = %s", got)
	}
	if d.Truncated {
		t.Error("the series was marked truncated; it is never cut by the row limit")
	}
}

// TestExtendExportWriteDeadlineReachesTheConnection pins the claim the export's budget rests
// on: behind a REAL http.Server, gin's writer unwraps to the connection, so the route can
// extend its own write deadline past the server-wide WriteTimeout. (A recorder cannot: the
// handler tests see "feature not supported", which is why the budget fits 30 s on its own.)
func TestExtendExportWriteDeadlineReachesTheConnection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/", func(c *gin.Context) {
		if err := extendExportWriteDeadline(c); err != nil {
			c.String(http.StatusInternalServerError, err.Error())
			return
		}
		c.String(http.StatusOK, "extended")
	})
	srv := httptest.NewUnstartedServer(r)
	srv.Config.WriteTimeout = 30 * time.Second
	srv.Start()
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SetWriteDeadline through gin's writer: %d %s — the export could not outlive the server's WriteTimeout", resp.StatusCode, body)
	}
}

// ─── The per-table read log (PULSE-143) ──────────────────────────────────────

// exportReadsLogged returns the one "export: table reads" line a build left, keyed by table.
func exportReadsLogged(t *testing.T, lines func(string) []map[string]any) (map[string]any, map[string]map[string]any) {
	t.Helper()
	got := lines("export: table reads")
	if len(got) != 1 {
		t.Fatalf("want exactly one table-reads line, got %d", len(got))
	}
	byTable := map[string]map[string]any{}
	for _, raw := range got[0]["tables"].([]any) {
		r := raw.(map[string]any)
		name := r["table"].(string)
		if _, dup := byTable[name]; dup {
			t.Fatalf("table %s logged twice", name)
		}
		byTable[name] = r
	}
	return got[0], byTable
}

func TestSiteExportLogsEveryTableRead(t *testing.T) {
	lines := captureLogs(t)
	f := newFakeExportStore()
	f.pages = []*database.TopPage{{Path: "/", Pageviews: 9}, {Path: "/about", Pageviews: 3}}
	f.channels = []*database.ChannelStat{{Channel: "Direct", Visitors: 4}}
	if _, err := buildFake(t, f, "tables=pages,channels&from=2026-09-01&to=2026-09-07&limit=100"); err != nil {
		t.Fatal(err)
	}
	line, byTable := exportReadsLogged(t, lines)
	if _, ok := line["error"]; ok {
		t.Fatalf("a built export logged an error: %v", line["error"])
	}
	if line["rows"] != float64(3) {
		t.Fatalf("rows = %v, want 3", line["rows"])
	}
	for name, wantRows := range map[string]float64{"pages": 2, "channels": 1} {
		r, ok := byTable[name]
		if !ok {
			t.Fatalf("table %s missing from the log", name)
		}
		if r["outcome"] != "read" || r["rows"] != wantRows {
			t.Fatalf("%s logged %v, want outcome read with %v rows", name, r, wantRows)
		}
		for _, k := range []string{"wait_ms", "read_ms"} {
			if _, ok := r[k]; !ok {
				t.Fatalf("%s logged no %s", name, k)
			}
		}
	}
	if len(byTable) != 2 {
		t.Fatalf("logged %d tables, want 2", len(byTable))
	}
}

// A refused or failed export is exactly when the line matters: it must still be written, and
// name the table that failed.
func TestSiteExportLogsTheTableThatFailed(t *testing.T) {
	lines := captureLogs(t)
	f := newFakeExportStore()
	f.pagesErr = errors.New("canceling statement due to statement timeout")
	f.channels = []*database.ChannelStat{{Channel: "Direct", Visitors: 4}}
	if _, err := buildFake(t, f, "tables=pages,channels&from=2026-09-01&to=2026-09-07&limit=100"); err == nil {
		t.Fatal("want the pages failure to fail the export")
	}
	line, byTable := exportReadsLogged(t, lines)
	if msg, _ := line["error"].(string); !strings.Contains(msg, "export table pages") {
		t.Fatalf("error = %v, want it to name the pages table", line["error"])
	}
	if byTable["pages"]["outcome"] != "failed" {
		t.Fatalf("pages logged %v, want outcome failed", byTable["pages"])
	}
	// channels may have finished, been cancelled or never started: any of those is honest, but
	// it must be there.
	if _, ok := byTable["channels"]; !ok {
		t.Fatal("channels missing from a failed export's log")
	}
}
