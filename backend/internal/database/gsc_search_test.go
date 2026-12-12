package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for the rebuilt Search page's reads (gsc_search.go) over the finer tables (migrations 294, 295).
// Self-skip without TEST_DATABASE_URL (testDB). Dates stay within the last few weeks, in existing partitions.

// searchFixture seeds one site's web data: a three-day period and the three days before it, totals by country and
// device (exact, with clicks no named keyword carries) and named rows. The site's own name is "ciphera".
//
//	now:    pulse analytics  /         deu DESKTOP  6 clicks  50 shown  position 2
//	        pulse analytics  /pricing  deu DESKTOP  2 clicks  20 shown  position 5
//	        privacy analytics /blog/x  nor MOBILE   3 clicks  30 shown  position 7
//	        cookieless       /blog/x   deu MOBILE   0 clicks  25 shown  position 12 (day 2)
//	        ciphera          /         deu MOBILE   4 clicks  10 shown  position 1  (day 2)
//	before: pulse analytics  /         deu DESKTOP  3 clicks  40 shown  position 3
//	        privacy analytics /blog/x  deu DESKTOP  5 clicks  20 shown  position 4
//	        old keyword      /old      deu DESKTOP  2 clicks  10 shown  position 9
func searchFixture(t *testing.T) (*Client, SearchQuery) {
	t.Helper()
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCFine(t, c, site.ID)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -9)
	q := SearchQuery{SiteID: site.ID, Type: "web", Start: base, End: base.AddDate(0, 0, 2)}
	b, _ := q.Before()
	d2 := base.AddDate(0, 0, 1)

	totals := []GSCTotalRow{
		{Date: base, Country: "deu", Device: "DESKTOP", Clicks: 10, Impressions: 100, Position: 3},
		{Date: base, Country: "nor", Device: "MOBILE", Clicks: 5, Impressions: 50, Position: 6},
		{Date: d2, Country: "deu", Device: "MOBILE", Clicks: 4, Impressions: 40, Position: 8},
		{Date: b, Country: "deu", Device: "DESKTOP", Clicks: 6, Impressions: 80, Position: 4},
	}
	if err := c.UpsertGSCTotals(ctx, site.ID, "web", totals); err != nil {
		t.Fatalf("seed totals: %v", err)
	}
	row := func(d time.Time, query, path, country, device string, clicks, shown int, pos float64) GSCFineRow {
		return GSCFineRow{Date: d, Query: query, Page: "https://example.com" + path, Path: path, Country: country, Device: device, Clicks: clicks, Impressions: shown, Position: pos}
	}
	rows := []GSCFineRow{
		row(base, "pulse analytics", "/", "deu", "DESKTOP", 6, 50, 2),
		row(base, "pulse analytics", "/pricing", "deu", "DESKTOP", 2, 20, 5),
		row(base, "privacy analytics", "/blog/x", "nor", "MOBILE", 3, 30, 7),
		row(d2, "cookieless", "/blog/x", "deu", "MOBILE", 0, 25, 12),
		row(d2, "ciphera", "/", "deu", "MOBILE", 4, 10, 1),
		row(b, "pulse analytics", "/", "deu", "DESKTOP", 3, 40, 3),
		row(b, "privacy analytics", "/blog/x", "deu", "DESKTOP", 5, 20, 4),
		row(b, "old keyword", "/old", "deu", "DESKTOP", 2, 10, 9),
	}
	if err := c.UpsertGSCRows(ctx, site.ID, "web", rows); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	// Another kind of result beside it, which no web read may count.
	if err := c.UpsertGSCRows(ctx, site.ID, "image", rows[:1]); err != nil {
		t.Fatalf("seed image rows: %v", err)
	}
	return c, q
}

var brand = []string{"ciphera"}

func sumRows(rows []SearchRow) (clicks, shown int64) {
	for _, r := range rows {
		clicks += r.Now.Clicks
		shown += r.Now.Impressions
	}
	return clicks, shown
}

// Under a keyword or a page filter every block reads the named rows, so the figures at the top are the sum of each
// list: the keywords, the pages, the countries, the devices, the days and Keywords by page.
func TestSearchReadsKeepOneCountUnderAKeywordOrPageFilter(t *testing.T) {
	c, base := searchFixture(t)
	ctx := context.Background()
	cases := []struct {
		name          string
		filters       []DimensionFilter
		clicks, shown int64
	}{
		{"a keyword", []DimensionFilter{{Dimension: "keyword", Operator: "is", Values: []string{"pulse analytics"}}}, 8, 70},
		{"a page", []DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/blog/x"}}}, 3, 55},
		{"keywords holding a word", []DimensionFilter{{Dimension: "keyword", Operator: "contains", Values: []string{"ANALYTICS"}}}, 11, 100},
		{"every page but one", []DimensionFilter{{Dimension: "page", Operator: "is_not", Values: []string{"/"}}}, 5, 75},
		{"a keyword and a country", []DimensionFilter{
			{Dimension: "keyword", Operator: "not_contains", Values: []string{"ciph"}},
			{Dimension: "country", Operator: "is", Values: []string{"DEU"}},
		}, 8, 95},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := base
			q.Filters = tc.filters
			now, _, err := c.SearchOverview(ctx, q)
			if err != nil {
				t.Fatalf("overview: %v", err)
			}
			if now.Clicks != tc.clicks || now.Impressions != tc.shown {
				t.Fatalf("overview: %d clicks, %d shown; want %d and %d", now.Clicks, now.Impressions, tc.clicks, tc.shown)
			}
			kw, _, err := c.SearchKeywords(ctx, q, KeywordsTop, brand, 500)
			if err != nil {
				t.Fatalf("keywords: %v", err)
			}
			if cl, sh := sumRows(kw); cl != tc.clicks || sh != tc.shown {
				t.Errorf("keywords add up to %d clicks, %d shown; want %d and %d", cl, sh, tc.clicks, tc.shown)
			}
			for _, by := range []string{"page", "country", "device"} {
				rows, _, err := c.SearchGroups(ctx, q, by, 500)
				if err != nil {
					t.Fatalf("%s: %v", by, err)
				}
				if cl, sh := sumRows(rows); cl != tc.clicks || sh != tc.shown {
					t.Errorf("%s list adds up to %d clicks, %d shown; want %d and %d", by, cl, sh, tc.clicks, tc.shown)
				}
			}
			days, _, err := c.SearchDaily(ctx, q)
			if err != nil {
				t.Fatalf("daily: %v", err)
			}
			var dc, ds int64
			for _, d := range days {
				dc, ds = dc+d.Clicks, ds+d.Impressions
			}
			if dc != tc.clicks || ds != tc.shown {
				t.Errorf("days add up to %d clicks, %d shown; want %d and %d", dc, ds, tc.clicks, tc.shown)
			}
			pairs, err := c.SearchKeywordsByPage(ctx, q, brand, false, PairsByClicks, 2000)
			if err != nil {
				t.Fatalf("keywords by page: %v", err)
			}
			if pairs.Clicks != tc.clicks {
				t.Errorf("keywords by page: %d clicks; want %d", pairs.Clicks, tc.clicks)
			}
		})
	}
}

// Without a keyword or page filter the figures, the countries and the devices read the exact totals (clicks no named
// keyword carries included); the keyword and page lists read the named rows, which hold less.
func TestSearchReadsWithoutAKeywordFilterReadTheTotals(t *testing.T) {
	c, q := searchFixture(t)
	ctx := context.Background()

	now, before, err := c.SearchOverview(ctx, q)
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if now.Clicks != 19 || now.Impressions != 190 || before.Clicks != 6 || before.Impressions != 80 {
		t.Fatalf("overview: now %+v, before %+v; want 19/190 and 6/80", now, before)
	}
	// Position is weighted by impressions: (3*100 + 6*50 + 8*40) / 190.
	if now.Position == nil || *now.Position < 4.84 || *now.Position > 4.85 {
		t.Errorf("position %v; want about 4.84", now.Position)
	}
	countries, total, err := c.SearchGroups(ctx, q, "country", 500)
	if err != nil {
		t.Fatalf("countries: %v", err)
	}
	if cl, _ := sumRows(countries); cl != 19 || total != 2 || countries[0].Key != "deu" || countries[0].Now.Clicks != 14 {
		t.Errorf("countries: %+v (total %d); want deu 14 first, 19 in all", countries, total)
	}
	if countries[0].Before == nil || countries[0].Before.Clicks != 6 || countries[1].Before != nil {
		t.Errorf("countries' period before: deu %v, nor %v; want 6 and none", countries[0].Before, countries[1].Before)
	}
	devices, _, err := c.SearchGroups(ctx, q, "device", 500)
	if err != nil {
		t.Fatalf("devices: %v", err)
	}
	if cl, _ := sumRows(devices); cl != 19 {
		t.Errorf("devices add up to %d; want 19", cl)
	}

	// A country filter keeps reading the totals: the figures and the countries agree.
	q.Filters = []DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"deu"}}}
	now, _, err = c.SearchOverview(ctx, q)
	if err != nil || now.Clicks != 14 {
		t.Fatalf("overview under a country: %+v, %v; want 14 clicks", now, err)
	}
	devices, _, err = c.SearchGroups(ctx, q, "device", 500)
	if err != nil {
		t.Fatalf("devices under a country: %v", err)
	}
	if cl, _ := sumRows(devices); cl != 14 || len(devices) != 2 {
		t.Errorf("devices under a country: %+v; want DESKTOP 10 and MOBILE 4", devices)
	}

	// The named keywords hold less: 15 of the 19 clicks.
	q.Filters = nil
	kw, _, err := c.SearchKeywords(ctx, q, KeywordsTop, brand, 500)
	if err != nil {
		t.Fatalf("keywords: %v", err)
	}
	if cl, _ := sumRows(kw); cl != 15 {
		t.Errorf("keywords add up to %d; want 15", cl)
	}
}

// The keyword tabs split the keywords: shown in both periods (rising, falling), now only (new), before only (lost).
func TestSearchKeywordTabs(t *testing.T) {
	c, q := searchFixture(t)
	ctx := context.Background()
	keys := func(tab string) []string {
		t.Helper()
		rows, total, err := c.SearchKeywords(ctx, q, tab, brand, 500)
		if err != nil {
			t.Fatalf("%s: %v", tab, err)
		}
		if total != len(rows) {
			t.Fatalf("%s: total %d for %d rows", tab, total, len(rows))
		}
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.Key
		}
		return out
	}
	want := map[string][]string{
		KeywordsTop:     {"pulse analytics", "ciphera", "privacy analytics", "cookieless"},
		KeywordsRising:  {"pulse analytics"},
		KeywordsFalling: {"privacy analytics"},
		KeywordsNew:     {"ciphera", "cookieless"},
		KeywordsLost:    {"old keyword"},
		KeywordsName:    {"ciphera"},
	}
	for tab, w := range want {
		if got := keys(tab); !equalStrings(got, w) {
			t.Errorf("%s: %v; want %v", tab, got, w)
		}
	}

	top, _, err := c.SearchKeywords(ctx, q, KeywordsTop, brand, 500)
	if err != nil {
		t.Fatalf("top: %v", err)
	}
	pa := top[0]
	if pa.Page != "/" || pa.Now.Clicks != 8 || pa.Before == nil || pa.Before.Clicks != 3 || pa.Brand {
		t.Errorf("pulse analytics: %+v; want page /, 8 clicks, 3 before, not the site's name", pa)
	}
	if !top[1].Brand {
		t.Errorf("ciphera is not marked as the site's name: %+v", top[1])
	}
	lost, _, err := c.SearchKeywords(ctx, q, KeywordsLost, brand, 500)
	if err != nil {
		t.Fatalf("lost: %v", err)
	}
	if lost[0].Now.Clicks != 0 || lost[0].Before == nil || lost[0].Before.Clicks != 2 {
		t.Errorf("a lost keyword: %+v; want nothing now and 2 clicks before", lost[0])
	}
	// A limit keeps the tab's count whole.
	rows, total, err := c.SearchKeywords(ctx, q, KeywordsTop, brand, 1)
	if err != nil || len(rows) != 1 || total != 4 {
		t.Errorf("limit 1: %d rows, total %d, %v; want 1 row of 4", len(rows), total, err)
	}
	if _, _, err := c.SearchKeywords(ctx, q, "shown", brand, 10); err == nil {
		t.Error("an unknown tab was read")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Keywords by page answers pairs: a keyword that brought clicks to two pages is two pairs. The site's name is left out
// at rest, and its clicks are counted even when nothing else is left to draw.
func TestSearchKeywordsByPagePairs(t *testing.T) {
	c, q := searchFixture(t)
	ctx := context.Background()

	got, err := c.SearchKeywordsByPage(ctx, q, brand, true, PairsByClicks, 2000)
	if err != nil {
		t.Fatalf("without the name: %v", err)
	}
	if len(got.Pairs) != 3 || got.PairsTotal != 3 || got.Clicks != 11 || got.BrandClicks != 4 || got.Unclicked != 1 {
		t.Fatalf("without the name: %+v; want 3 pairs, 11 clicks, 4 of the name's, 1 keyword unclicked", got)
	}
	// Two keywords (pulse analytics on two pages) on three pages.
	if got.Keywords != 2 || got.Pages != 3 {
		t.Errorf("without the name: %d keywords on %d pages; want 2 on 3", got.Keywords, got.Pages)
	}
	first := got.Pairs[0]
	if first.Path != "/" || first.Query != "pulse analytics" || first.Clicks != 6 || first.Position == nil || *first.Position != 2 {
		t.Errorf("first pair: %+v; want / and pulse analytics, 6 clicks, position 2", first)
	}
	if got.Pairs[2].Path != "/pricing" || got.Pairs[2].Query != "pulse analytics" {
		t.Errorf("the keyword's second page is not its own pair: %+v", got.Pairs)
	}

	got, err = c.SearchKeywordsByPage(ctx, q, brand, false, PairsByClicks, 2000)
	if err != nil || got.PairsTotal != 4 || got.Clicks != 15 {
		t.Fatalf("with the name: %+v, %v; want 4 pairs and 15 clicks", got, err)
	}

	got, err = c.SearchKeywordsByPage(ctx, q, brand, true, PairsByClicks, 1)
	if err != nil || len(got.Pairs) != 1 || got.PairsTotal != 3 || got.Clicks != 11 || got.Keywords != 2 || got.Pages != 3 {
		t.Fatalf("limit 1: %+v, %v; want 1 pair drawn of 3, 11 clicks, 2 keywords and 3 pages in all", got, err)
	}

	// Only the site's name under the filter: nothing to draw, and its clicks still told.
	q.Filters = []DimensionFilter{{Dimension: "keyword", Operator: "is", Values: []string{"ciphera"}}}
	got, err = c.SearchKeywordsByPage(ctx, q, brand, true, PairsByClicks, 2000)
	if err != nil || len(got.Pairs) != 0 || got.PairsTotal != 0 || got.BrandClicks != 4 {
		t.Fatalf("only the name: %+v, %v; want no pair and 4 clicks of the name's", got, err)
	}

	// A page's keywords shown without a click are counted for its line.
	q.Filters = []DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/blog/x"}}}
	got, err = c.SearchKeywordsByPage(ctx, q, brand, false, PairsByClicks, 2000)
	if err != nil || len(got.Pairs) != 1 || got.Unclicked != 1 {
		t.Fatalf("a page: %+v, %v; want 1 pair and 1 keyword unclicked", got, err)
	}
}

// Under the impressions measure Keywords by page draws every pair Google showed, the most impressions first, a pair
// without a click included; the counts of the pairs that brought a click are the same as under clicks.
func TestSearchKeywordsByPageImpressions(t *testing.T) {
	c, q := searchFixture(t)
	ctx := context.Background()

	got, err := c.SearchKeywordsByPage(ctx, q, brand, true, PairsByImpressions, 2000)
	if err != nil {
		t.Fatalf("without the name: %v", err)
	}
	// pulse analytics on / (50) and /pricing (20); privacy analytics (30) and cookieless (25, no click) on /blog/x.
	want := []struct {
		path, query   string
		clicks, shown int64
	}{
		{"/", "pulse analytics", 6, 50},
		{"/blog/x", "privacy analytics", 3, 30},
		{"/blog/x", "cookieless", 0, 25},
		{"/pricing", "pulse analytics", 2, 20},
	}
	if len(got.Pairs) != len(want) {
		t.Fatalf("without the name: %d pairs; want %d: %+v", len(got.Pairs), len(want), got.Pairs)
	}
	for i, w := range want {
		p := got.Pairs[i]
		if p.Path != w.path || p.Query != w.query || p.Clicks != w.clicks || p.Impressions != w.shown {
			t.Errorf("pair %d: %+v; want %s %s, %d clicks, %d impressions", i, p, w.path, w.query, w.clicks, w.shown)
		}
	}
	if got.Shown != 125 || got.ShownPairs != 4 || got.ShownKeywords != 3 || got.ShownPages != 3 {
		t.Errorf("without the name: %d impressions over %d pairs, %d keywords, %d pages; want 125, 4, 3, 3",
			got.Shown, got.ShownPairs, got.ShownKeywords, got.ShownPages)
	}
	if got.PairsTotal != 3 || got.Clicks != 11 || got.Keywords != 2 || got.Pages != 3 || got.BrandClicks != 4 || got.Unclicked != 1 {
		t.Errorf("without the name, the clicked pairs: %+v; want 3 pairs, 11 clicks, 2 keywords, 3 pages, 4 of the name's, 1 unclicked", got)
	}

	// With the name, ciphera on / joins with its 10 impressions.
	got, err = c.SearchKeywordsByPage(ctx, q, brand, false, PairsByImpressions, 2000)
	if err != nil || len(got.Pairs) != 5 || got.Shown != 135 || got.ShownKeywords != 4 || got.ShownPages != 3 {
		t.Fatalf("with the name: %+v, %v; want 5 pairs, 135 impressions, 4 keywords on 3 pages", got, err)
	}
	if last := got.Pairs[4]; last.Query != "ciphera" || last.Impressions != 10 {
		t.Errorf("with the name, the last pair: %+v; want ciphera with 10 impressions", last)
	}

	// The limit draws the most impressions first and still counts every pair.
	got, err = c.SearchKeywordsByPage(ctx, q, brand, true, PairsByImpressions, 2)
	if err != nil || len(got.Pairs) != 2 || got.Pairs[1].Query != "privacy analytics" || got.ShownPairs != 4 || got.Shown != 125 {
		t.Fatalf("limit 2: %+v, %v; want 2 pairs drawn (pulse analytics, privacy analytics) of 4, 125 impressions", got, err)
	}

	// A filter applies as under clicks: the page /blog/x has two keywords shown, one of them clicked.
	q.Filters = []DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/blog/x"}}}
	got, err = c.SearchKeywordsByPage(ctx, q, brand, true, PairsByImpressions, 2000)
	if err != nil || len(got.Pairs) != 2 || got.ShownKeywords != 2 || got.PairsTotal != 1 || got.Clicks != 3 {
		t.Fatalf("a page: %+v, %v; want 2 pairs shown, 1 of them clicked (3 clicks)", got, err)
	}

	if _, err := c.SearchKeywordsByPage(ctx, q, brand, true, "shown", 2000); err == nil {
		t.Error("an unknown measure was read")
	}
}

// The last reported day is the kind's newest row; the filled day is the connection's.
func TestSearchThroughAndFilledFrom(t *testing.T) {
	c, q := searchFixture(t)
	ctx := context.Background()
	through, filled, err := c.SearchThrough(ctx, q.SiteID, "web")
	if err != nil {
		t.Fatalf("through: %v", err)
	}
	if through == nil || !through.Equal(q.Start.AddDate(0, 0, 1)) || filled != nil {
		t.Fatalf("through %v, filled %v; want %s and none", through, filled, q.Start.AddDate(0, 0, 1).Format("2006-01-02"))
	}
	if through, _, err = c.SearchThrough(ctx, q.SiteID, "news"); err != nil || through != nil {
		t.Fatalf("a kind with no rows: %v, %v; want none", through, err)
	}
	if _, err := c.SetGSCFineFilled(ctx, q.SiteID, q.Start, false, nil); err != nil {
		t.Fatalf("set filled: %v", err)
	}
	if _, filled, err = c.SearchThrough(ctx, q.SiteID, "web"); err != nil || filled == nil || !filled.Equal(q.Start) {
		t.Fatalf("filled %v, %v; want %s", filled, err, q.Start.Format("2006-01-02"))
	}
}

// The index block reads the pages of the last check in its order, each with its states of the last 30 days.
func TestSearchIndexReadsTheLastCheck(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCIndex(t, c, site.ID)
	ctx := context.Background()

	if day, pages, err := c.SearchIndex(ctx, site.ID); err != nil || day != nil || len(pages) != 0 {
		t.Fatalf("never checked: %v, %v, %v; want nothing", day, pages, err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	d2, d1, old := today.AddDate(0, 0, -1), today.AddDate(0, 0, -2), today.AddDate(0, 0, -40)
	check := func(path string, rank int, state string) GSCIndexCheck {
		return GSCIndexCheck{Path: path, URL: "https://example.com" + path, Rank: rank, State: state, Coverage: state}
	}
	for _, w := range []struct {
		day    time.Time
		checks []GSCIndexCheck
	}{
		{old, []GSCIndexCheck{check("/a", 0, "crawled")}},
		{d1, []GSCIndexCheck{check("/a", 0, "indexed"), check("/b", 1, "crawled")}},
		{d2, []GSCIndexCheck{check("/b", 0, "notfound"), check("/a", 1, "indexed"), check("/c", 2, "discovered")}},
	} {
		if err := c.UpsertGSCIndexChecks(ctx, site.ID, w.day, w.checks); err != nil {
			t.Fatalf("write %s: %v", w.day.Format("2006-01-02"), err)
		}
	}
	day, pages, err := c.SearchIndex(ctx, site.ID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if day == nil || !day.Equal(d2) {
		t.Fatalf("last day %v; want %s", day, d2.Format("2006-01-02"))
	}
	if len(pages) != 3 || pages[0].Path != "/b" || pages[1].Path != "/a" || pages[2].Path != "/c" {
		t.Fatalf("pages %+v; want /b, /a, /c", pages)
	}
	if pages[0].State != "notfound" || len(pages[0].Days) != 2 || pages[0].Days[0].State != "crawled" || pages[0].Days[1].State != "notfound" {
		t.Errorf("/b: %+v; want notfound now, crawled the day before", pages[0])
	}
	if len(pages[1].Days) != 2 {
		t.Errorf("/a keeps a check older than 30 days: %+v", pages[1].Days)
	}
	if len(pages[2].Days) != 1 {
		t.Errorf("/c: %+v; want one day", pages[2].Days)
	}
}

// Google does not split Discover by device, so its rows carry none (”): the devices list has no row for it, while
// its countries and its figures count every row. The other kinds keep their devices.
func TestSearchDevicesLeaveOutDiscoversMissingDevice(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCFine(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	if err := c.UpsertGSCTotals(ctx, site.ID, "web", []GSCTotalRow{{Date: d1, Country: "nor", Device: "MOBILE", Clicks: 4, Impressions: 9}}); err != nil {
		t.Fatalf("web totals: %v", err)
	}
	if err := c.UpsertGSCTotals(ctx, site.ID, "discover", []GSCTotalRow{{Date: d1, Country: "nor", Device: "", Clicks: 6, Impressions: 20}, {Date: d2, Country: "bel", Device: "", Clicks: 1, Impressions: 3}}); err != nil {
		t.Fatalf("discover totals: %v", err)
	}
	q := SearchQuery{SiteID: site.ID, Type: "discover", Start: d1, End: d2}
	devices, total, err := c.SearchGroups(ctx, q, "device", 10)
	if err != nil || len(devices) != 0 || total != 0 {
		t.Fatalf("discover devices: %v rows, total %d, %v; want none", devices, total, err)
	}
	countries, _, err := c.SearchGroups(ctx, q, "country", 10)
	if err != nil || len(countries) != 2 || countries[0].Now.Clicks+countries[1].Now.Clicks != 7 {
		t.Fatalf("discover countries: %+v, %v; want nor and bel, 7 clicks", countries, err)
	}
	q.Type = "web"
	devices, _, err = c.SearchGroups(ctx, q, "device", 10)
	if err != nil || len(devices) != 1 || devices[0].Key != "MOBILE" || devices[0].Now.Clicks != 4 {
		t.Fatalf("web devices: %+v, %v; want MOBILE with 4 clicks", devices, err)
	}
}
