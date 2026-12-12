package database

import (
	"context"
	"math"
	"testing"
)

// The Search page's lists, fixed 03-12-2026 (S-B1, S-B2, S-B4, S-B12 and S-F9 in
// an internal note). Self-skip without TEST_DATABASE_URL, as gsc_daily_test.go;
// the dates are gscTestDates' (a few days back, so they land in an existing monthly partition).

// TestGSCListsWeightPositionByImpressions: a search on one page at 1.0 with 1,000 impressions and on another at 50
// with 5 is at about 1.24, as Search Console and the figure at the top count it. A plain average said 25.5.
func TestGSCListsWeightPositionByImpressions(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	if err := c.UpsertGSCData(ctx, site.ID, d1, "bikes", "https://x/a", 1000, 40, 0.04, 1.0); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertGSCData(ctx, site.ID, d1, "bikes", "https://x/b", 5, 0, 0, 50.0); err != nil {
		t.Fatal(err)
	}
	want := (1.0*1000 + 50.0*5) / 1005
	rows, _, err := c.GetGSCTopQueries(ctx, site.ID, d1, d2, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || math.Abs(rows[0].Position-want) > 1e-9 {
		t.Fatalf("top queries: %+v, want one row at %.4f (impression-weighted, not 25.5)", rows, want)
	}
	// The same search's pages, each its own position.
	pages, err := c.GetGSCQueryPages(ctx, site.ID, "bikes", d1, d2)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || pages[0].Page != "https://x/a" || pages[0].Position != 1.0 || pages[1].Position != 50.0 {
		t.Fatalf("query pages: %+v", pages)
	}
	// A page over two days: 4.0 with 100 impressions and 10.0 with 300 is 8.5, not 7.
	if err := c.UpsertGSCData(ctx, site.ID, d1, "repair", "https://x/c", 100, 1, 0.01, 4.0); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertGSCData(ctx, site.ID, d2, "repair", "https://x/c", 300, 1, 0.003, 10.0); err != nil {
		t.Fatal(err)
	}
	top, _, err := c.GetGSCTopPages(ctx, site.ID, d1, d2, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range top {
		if p.Page == "https://x/c" && math.Abs(p.Position-8.5) > 1e-9 {
			t.Fatalf("top pages: %s at %v, want 8.5", p.Page, p.Position)
		}
	}
	// Countries and devices weight the same way.
	if err := c.UpsertGSCCountry(ctx, site.ID, d1, "nor", 1, 100, 0.01, 4.0); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertGSCCountry(ctx, site.ID, d2, "nor", 1, 300, 0.003, 10.0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM gsc_countries WHERE site_id = $1`, site.ID) })
	countries, _, err := c.GetGSCTopCountries(ctx, site.ID, d1, d2, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(countries) != 1 || math.Abs(countries[0].Position-8.5) > 1e-9 {
		t.Fatalf("top countries: %+v, want one at 8.5", countries)
	}
}

// TestGSCOpportunitiesPickOnTheWeightedPosition: a search at 1 on its main page (1,000 impressions) and 38 on a stray
// one (10) is not just off the first page; its plain average, 19.5, listed it. A search at 8 is.
func TestGSCOpportunitiesPickOnTheWeightedPosition(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	for _, r := range []struct {
		q, page string
		impr    int
		pos     float64
	}{
		{"ranks first", "https://x/a", 1000, 1.0},
		{"ranks first", "https://x/b", 10, 38.0},
		{"just off", "https://x/c", 100, 8.0},
	} {
		if err := c.UpsertGSCData(ctx, site.ID, d1, r.q, r.page, r.impr, 0, 0, r.pos); err != nil {
			t.Fatal(err)
		}
	}
	list, err := c.GetGSCOpportunities(ctx, site.ID, d1, d2, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 || len(list.Rows) != 1 || list.Rows[0].Query != "just off" {
		t.Fatalf("opportunities: total %d, %+v; want only \"just off\"", list.Total, list.Rows)
	}
}

// TestGSCOpportunitiesCouldGain (03-12-2026): each search's Could gain is the clicks it would get at the click rate
// this site gets in the top three places (here 50 of 200, a quarter), less the clicks it gets now, never below 0; the
// most to gain first, whatever the impressions; paged. Under 100 impressions in the top three places the rate is not
// measured: no Could gain, and the list goes by impressions as before.
func TestGSCOpportunitiesCouldGain(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	for _, r := range []struct {
		q            string
		impr, clicks int
		pos          float64
	}{
		{"own name", 200, 50, 1.0}, // the top three places: 50 clicks of 200 impressions
		{"a", 400, 10, 8.0},        // 100 - 10 = 90
		{"b", 300, 0, 12.0},        // 75 - 0 = 75
		{"c", 500, 200, 6.0},       // 125 - 200: already more than the rate, 0
	} {
		if err := c.UpsertGSCData(ctx, site.ID, d1, r.q, "https://x/"+r.q, r.impr, r.clicks, 0, r.pos); err != nil {
			t.Fatal(err)
		}
	}
	list, err := c.GetGSCOpportunities(ctx, site.ID, d1, d2, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if list.TopClickRate == nil || math.Abs(*list.TopClickRate-0.25) > 1e-9 {
		t.Fatalf("top click rate: %v, want 0.25", list.TopClickRate)
	}
	want := []struct {
		q    string
		gain int
	}{{"a", 90}, {"b", 75}, {"c", 0}}
	if list.Total != 3 || len(list.Rows) != 3 {
		t.Fatalf("opportunities: total %d, %+v", list.Total, list.Rows)
	}
	for i, w := range want {
		r := list.Rows[i]
		if r.Query != w.q || r.CouldGain == nil || *r.CouldGain != w.gain {
			t.Fatalf("row %d: %s could gain %v, want %s %d (the most to gain first)", i, r.Query, r.CouldGain, w.q, w.gain)
		}
	}
	page2, err := c.GetGSCOpportunities(ctx, site.ID, d1, d2, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Rows) != 1 || page2.Rows[0].Query != "b" || page2.Total != 3 {
		t.Fatalf("second page of one: %+v (total %d), want b", page2.Rows, page2.Total)
	}

	// Too few impressions in the top three places: 60 of them on another site.
	other := seedSite(t, c, org)
	cleanupGSCData(t, c, other.ID)
	for _, r := range []struct {
		q            string
		impr, clicks int
		pos          float64
	}{{"own name", 60, 30, 1.0}, {"a", 400, 10, 8.0}, {"c", 500, 200, 6.0}} {
		if err := c.UpsertGSCData(ctx, other.ID, d1, r.q, "https://y/"+r.q, r.impr, r.clicks, 0, r.pos); err != nil {
			t.Fatal(err)
		}
	}
	few, err := c.GetGSCOpportunities(ctx, other.ID, d1, d2, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if few.TopClickRate != nil || len(few.Rows) != 2 || few.Rows[0].Query != "c" || few.Rows[0].CouldGain != nil || few.Rows[1].CouldGain != nil {
		t.Fatalf("too few top impressions: rate %v, %+v; want no rate, no Could gain, c first by impressions", few.TopClickRate, few.Rows)
	}
}

// TestGSCListsOrderTiesTheSameEveryTime: most searches have no clicks, so a list ordered by clicks alone left ties to
// chance and page 2 could repeat or skip page 1's rows. Ties go by impressions, then by name.
func TestGSCListsOrderTiesTheSameEveryTime(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	for _, r := range []struct {
		q    string
		impr int
	}{{"c", 9}, {"a", 9}, {"b", 5}, {"d", 9}} {
		if err := c.UpsertGSCData(ctx, site.ID, d1, r.q, "https://x/"+r.q, r.impr, 0, 0, 12.0); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for offset := 0; offset < 4; offset += 2 {
		rows, _, err := c.GetGSCTopQueries(ctx, site.ID, d1, d2, 2, offset)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			got = append(got, r.Query)
		}
	}
	if want := []string{"a", "c", "d", "b"}; len(got) != 4 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("two pages of two: %v, want %v", got, want)
	}
}

// TestGSCNewQueriesMostSearchedFirst: the hundred new searches shown are the most searched, not the first hundred in
// the alphabet; the count is still every new search.
func TestGSCNewQueriesMostSearchedFirst(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	if err := c.UpsertGSCData(ctx, site.ID, d1, "aaa rare", "https://x/a", 1, 0, 0, 30.0); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertGSCData(ctx, site.ID, d2, "zzz popular", "https://x/z", 50, 2, 0.04, 6.0); err != nil {
		t.Fatal(err)
	}
	prevEnd := d1.AddDate(0, 0, -1)
	prevStart := prevEnd.AddDate(0, 0, -1)
	got, err := c.GetGSCNewQueries(ctx, site.ID, d1, d2, prevStart, prevEnd)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 2 || len(got.Queries) != 2 || got.Queries[0] != "zzz popular" {
		t.Fatalf("new queries: %+v, want 2 with \"zzz popular\" first", got)
	}
}

// TestLastReportedSearchDay: the last day each engine has reported, from the table the figures read.
func TestLastReportedSearchDay(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	cleanupGSCData(t, c, site.ID)
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM bing_daily WHERE site_id = $1`, site.ID) })
	ctx := context.Background()
	d1, d2 := gscTestDates()

	if _, ok, err := c.LastReportedSearchDay(ctx, site.ID, SurfaceSearch); err != nil || ok {
		t.Fatalf("nothing stored: ok %v, err %v; want no day", ok, err)
	}
	// Before the daily backfill is stamped the figures read gsc_data, so its last day counts, not gsc_daily's.
	seedGSCConnection(t, c, site.ID, org)
	if err := c.UpsertGSCData(ctx, site.ID, d1, "q", "https://x/", 1, 0, 0, 3.0); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertGSCDaily(ctx, site.ID, d2, 0, 1, 0, 3.0); err != nil {
		t.Fatal(err)
	}
	if day, ok, err := c.LastReportedSearchDay(ctx, site.ID, SurfaceSearch); err != nil || !ok || !day.Equal(d1) {
		t.Fatalf("legacy source: %v %v %v, want %v", day, ok, err, d1)
	}
	markDailyBackfilled(t, c, site.ID)
	if day, ok, err := c.LastReportedSearchDay(ctx, site.ID, SurfaceSearch); err != nil || !ok || !day.Equal(d2) {
		t.Fatalf("daily source: %v %v %v, want %v", day, ok, err, d2)
	}
	if err := c.UpsertBingDaily(ctx, site.ID, d1, 1, 10); err != nil {
		t.Fatal(err)
	}
	if day, ok, err := c.LastReportedSearchDay(ctx, site.ID, SurfaceSearchBing); err != nil || !ok || !day.Equal(d1) {
		t.Fatalf("bing: %v %v %v, want %v", day, ok, err, d1)
	}
	if _, _, err := c.LastReportedSearchDay(ctx, site.ID, SurfaceDashboard); err == nil {
		t.Fatal("a surface that is not a search engine's must be refused")
	}
}
