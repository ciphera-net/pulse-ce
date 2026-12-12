package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for the daily index checks (migration 295). Self-skip without TEST_DATABASE_URL (testDB).

func cleanupGSCIndex(t *testing.T, c *Client, siteID string) {
	t.Helper()
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM gsc_index_checks WHERE site_id = $1`, siteID) })
}

func gscIndexStates(t *testing.T, c *Client, siteID string) map[string]string {
	t.Helper()
	rows, err := c.getDB().Query(`SELECT path || '@' || day::text, state || '/' || error FROM gsc_index_checks WHERE site_id = $1`, siteID)
	if err != nil {
		t.Fatalf("read checks: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[k] = v
	}
	return out
}

// A day's checks are written, a second check of the day rewrites them, and old days are deleted.
func TestGSCIndexChecksWriteRewriteAndAge(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCIndex(t, c, site.ID)
	ctx := context.Background()
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	crawl := time.Date(2026, 11, 24, 10, 11, 12, 0, time.UTC)

	if err := c.UpsertGSCIndexChecks(ctx, site.ID, day, []GSCIndexCheck{
		{Path: "/a", URL: "https://x.example/a", State: "indexed", Coverage: "Submitted and indexed", Verdict: "PASS", LastCrawl: &crawl},
		{Path: "/b", URL: "https://x.example/b", State: "error", Error: "url inspection: status 500"},
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.UpsertGSCIndexChecks(ctx, site.ID, day.AddDate(0, 0, -200), []GSCIndexCheck{{Path: "/a", URL: "https://x.example/a", State: "crawled"}}); err != nil {
		t.Fatalf("write an old day: %v", err)
	}
	if err := c.UpsertGSCIndexChecks(ctx, site.ID, day, []GSCIndexCheck{{Path: "/b", URL: "https://x.example/b", State: "notfound", Coverage: "Not found (404)"}}); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if err := c.DeleteGSCIndexChecksBefore(ctx, site.ID, day.AddDate(0, 0, -120)); err != nil {
		t.Fatalf("age: %v", err)
	}
	got := gscIndexStates(t, c, site.ID)
	if len(got) != 2 || got["/a@2026-12-03"] != "indexed/" || got["/b@2026-12-03"] != "notfound/" {
		t.Fatalf("checks: %v", got)
	}
	var lastCrawl time.Time
	if err := c.getDB().QueryRow(`SELECT last_crawl FROM gsc_index_checks WHERE site_id = $1 AND path = '/a'`, site.ID).Scan(&lastCrawl); err != nil || !lastCrawl.Equal(crawl) {
		t.Fatalf("last crawl %v (%v), want %v", lastCrawl, err, crawl)
	}

	if err := c.SetGSCIndexCheckedOn(ctx, site.ID, day); err != nil {
		t.Fatalf("checked on: %v", err)
	}
	conn, err := c.GetGSCConnection(ctx, site.ID)
	if err != nil || conn == nil || conn.GSCIndexCheckedOn == nil || conn.GSCIndexCheckedOn.Format("2006-01-02") != "2026-12-03" {
		t.Fatalf("the connection's check day: %+v, %v", conn, err)
	}
}

// A path maps to the address Google showed it under most, in web search and in the window.
func TestGSCPageURLsForPathsPicksTheMostShown(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCFine(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()
	row := func(d time.Time, page, path string, shown int) GSCFineRow {
		return GSCFineRow{Date: d, Query: "q " + page, Page: page, Path: path, Country: "nor", Device: "MOBILE", Impressions: shown}
	}
	if err := c.UpsertGSCRows(ctx, site.ID, "web", []GSCFineRow{
		row(d1, "https://x.example/a", "/a", 5),
		row(d1, "https://www.x.example/a", "/a", 9),
		row(d2, "https://x.example/b", "/b", 3),
	}); err != nil {
		t.Fatalf("rows: %v", err)
	}
	// An image row of /c does not count: the check asks about web pages.
	if err := c.UpsertGSCRows(ctx, site.ID, "image", []GSCFineRow{row(d1, "https://x.example/c", "/c", 50)}); err != nil {
		t.Fatalf("image rows: %v", err)
	}
	got, err := c.GSCPageURLsForPaths(ctx, site.ID, []string{"/a", "/b", "/c", "/d"}, d1.AddDate(0, 0, -1), d2)
	if err != nil {
		t.Fatalf("urls: %v", err)
	}
	if len(got) != 2 || got["/a"] != "https://www.x.example/a" || got["/b"] != "https://x.example/b" {
		t.Fatalf("urls: %v", got)
	}
}

// A Search Console reset empties the checks and clears the connection's check day.
func TestGSCIndexChecksClearedByReset(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCIndex(t, c, site.ID)
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	if err := c.UpsertGSCIndexChecks(ctx, site.ID, day, []GSCIndexCheck{{Path: "/a", URL: "https://x.example/a", State: "indexed"}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.SetGSCIndexCheckedOn(ctx, site.ID, day); err != nil {
		t.Fatalf("checked on: %v", err)
	}
	if _, err := c.ResetSiteData(ctx, site.ID, []ResetModule{ResetModuleSearchConsole}); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := gscIndexStates(t, c, site.ID); len(got) != 0 {
		t.Fatalf("checks after a reset: %v", got)
	}
	conn, err := c.GetGSCConnection(ctx, site.ID)
	if err != nil || conn == nil || conn.GSCIndexCheckedOn != nil {
		t.Fatalf("the reset kept the check day: %+v, %v", conn, err)
	}
}
