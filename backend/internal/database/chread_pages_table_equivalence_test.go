package database_test

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-236 B1 (plan §9.1): the Pages table's raw ClickHouse arm (chdash.GetPagesTableCH, built on
// database.PagesTableClickHouseSQL) must return exactly what the Postgres leaf (GetPagesTable,
// raw path for a today range) returns — every column, in the same order — unfiltered and under
// row filters.

// pagesTableFixture seeds one day covering every Pages-table edge: a session with TWO visits (a
// > 30 min gap), one-pageview visits (entry bounce), a page nobody entered on, unmeasured time on
// page and scroll (NULL averages, never 0), one visitor across two sessions (visitors < visits),
// a legacy session without visitor_id (visitor key falls back to session_id), and a custom event
// that must count nowhere.
func pagesTableFixture(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	seeds := []rrEvent{
		// Session A, visit 1: /landing → /pricing (+ a custom event between them).
		{sessionID: "pt-a", visitorID: "pt-v1", path: "/landing", country: "BE", ts: rrTodayTS(5 * time.Hour), engagedDuration: rrF64(30), scrollDepth: rrF64(80)},
		{sessionID: "pt-a", visitorID: "pt-v1", eventName: "signup", path: "/pricing", country: "BE", ts: rrTodayTS(5*time.Hour - 30*time.Second)},
		{sessionID: "pt-a", visitorID: "pt-v1", path: "/pricing", country: "BE", ts: rrTodayTS(5*time.Hour - 60*time.Second), engagedDuration: rrF64(20), scrollDepth: rrF64(40)},
		// Session A, visit 2 (> 30 min later): a one-pageview visit with no measurement at all.
		{sessionID: "pt-a", visitorID: "pt-v1", path: "/landing", country: "BE", ts: rrTodayTS(4 * time.Hour)},
		// Session B: a one-pageview visit (entry bounce), measured.
		{sessionID: "pt-b", visitorID: "pt-v2", path: "/landing", country: "DE", ts: rrTodayTS(3 * time.Hour), engagedDuration: rrF64(5), scrollDepth: rrF64(100)},
		// Session C: the SAME visitor as A in a new session — one visitor, two sessions.
		{sessionID: "pt-c", visitorID: "pt-v1", path: "/pricing", country: "DE", ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(12)},
		// Session D: legacy (no visitor_id) — /docs is entered, /pricing is never an entry here.
		{sessionID: "pt-d", path: "/docs", country: "BE", ts: rrTodayTS(1 * time.Hour), engagedDuration: rrF64(7), scrollDepth: rrF64(55)},
		{sessionID: "pt-d", path: "/pricing", country: "BE", ts: rrTodayTS(1*time.Hour - 30*time.Second)},
		// Session E: one pageview, nothing measured — every average NULL.
		{sessionID: "pt-e", visitorID: "pt-v3", path: "/about", country: "BE", ts: rrTodayTS(30 * time.Minute)},
	}
	for _, e := range seeds {
		rrSeedEvent(t, c, siteID, e)
	}
}

func pagesTableCH(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, limit int, filters []database.DimensionFilter) []*database.PageTableRow {
	t.Helper()
	var where string
	var args []any
	if len(filters) > 0 {
		w, a, _, err := chfilter.Compile(filters, rrTZ)
		if err != nil {
			t.Fatalf("chfilter.Compile: %v", err)
		}
		where, args = w, a
	}
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: time.Now(), Limit: limit, CountryLimit: 250, GoalsLimit: 100,
	}
	rows, err := cc.GetPagesTableCH(context.Background(), in, time.Now(), time.Second, where, args, limit)
	if err != nil {
		t.Fatalf("GetPagesTableCH: %v", err)
	}
	return rows
}

// assertPagesTablesEqual compares two Pages tables row by row: integers exactly, averages to
// 1e-9 relative (summation order differs between engines), NULL against NULL only.
func assertPagesTablesEqual(t *testing.T, label string, pg, ch []*database.PageTableRow) {
	t.Helper()
	if len(pg) != len(ch) {
		t.Fatalf("%s: %d Postgres rows, %d ClickHouse rows\npg=%s\nch=%s", label, len(pg), len(ch), pagesTableDump(pg), pagesTableDump(ch))
	}
	for i := range pg {
		p, c := pg[i], ch[i]
		if p.Path != c.Path || p.Pageviews != c.Pageviews || p.Visitors != c.Visitors || p.Entries != c.Entries || p.Exits != c.Exits {
			t.Errorf("%s row %d: pg %s pv=%d vis=%d ent=%d ext=%d, ch %s pv=%d vis=%d ent=%d ext=%d", label, i,
				p.Path, p.Pageviews, p.Visitors, p.Entries, p.Exits, c.Path, c.Pageviews, c.Visitors, c.Entries, c.Exits)
		}
		for _, f := range []struct {
			name string
			a, b *float64
		}{{"exit_rate", p.ExitRate, c.ExitRate}, {"avg_time_on_page", p.AvgTimeOnPage, c.AvgTimeOnPage},
			{"entry_bounce_rate", p.EntryBounceRate, c.EntryBounceRate}, {"avg_scroll_depth", p.AvgScrollDepth, c.AvgScrollDepth}} {
			if (f.a == nil) != (f.b == nil) {
				t.Errorf("%s row %d (%s) %s: pg %v, ch %v (NULL must match NULL)", label, i, p.Path, f.name, ptrStr(f.a), ptrStr(f.b))
				continue
			}
			if f.a != nil && math.Abs(*f.a-*f.b) > 1e-9*math.Max(1, math.Abs(*f.a)) {
				t.Errorf("%s row %d (%s) %s: pg %v, ch %v", label, i, p.Path, f.name, *f.a, *f.b)
			}
		}
	}
}

func ptrStr(p *float64) string {
	if p == nil {
		return "NULL"
	}
	return strconv.FormatFloat(*p, 'g', -1, 64)
}

func pagesTableDump(rows []*database.PageTableRow) string {
	out := ""
	for _, r := range rows {
		out += r.Path + " "
	}
	return out
}

func TestCHPagesTableEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	pagesTableFixture(t, c, siteID)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	today := rrDayStart(0)
	end := rrLiveEnd(today)
	cases := []struct {
		label   string
		limit   int
		filters []database.DimensionFilter
	}{
		{"unfiltered", 10, nil},
		{"unfiltered limit 2 (cut inside the ranking)", 2, nil},
		{"country filter", 10, []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}},
		{"page filter (visits re-cut over the admitted rows)", 10, []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/pricing"}}}},
	}
	for _, tc := range cases {
		pg, err := c.GetPagesTable(ctx, siteID, today, end, tc.limit, tc.filters)
		if err != nil {
			t.Fatalf("%s: GetPagesTable: %v", tc.label, err)
		}
		if len(pg) == 0 {
			t.Fatalf("%s: Postgres returned no rows — the fixture no longer exercises this case", tc.label)
		}
		ch := pagesTableCH(t, cc, siteID, today, end, tc.limit, tc.filters)
		assertPagesTablesEqual(t, tc.label, pg, ch)
	}

	// The fixture must actually exercise the NULL and multi-visit edges, or equality above proves
	// less than it claims.
	pg, _ := c.GetPagesTable(ctx, siteID, today, end, 10, nil)
	byPath := map[string]*database.PageTableRow{}
	for _, r := range pg {
		byPath[r.Path] = r
	}
	if r := byPath["/about"]; r == nil || r.AvgTimeOnPage != nil || r.AvgScrollDepth != nil {
		t.Errorf("fixture: /about must have NULL time on page and scroll, got %+v", r)
	}
	if r := byPath["/landing"]; r == nil || r.Entries != 3 || r.Visitors != 2 {
		t.Errorf("fixture: /landing must have 3 entries from 2 visitors (two visits in one session), got %+v", r)
	}
	if r := byPath["/pricing"]; r == nil || r.Entries != 1 || r.Exits != 3 {
		t.Errorf("fixture: /pricing must have 1 entry and 3 exits, got %+v", r)
	}
}
