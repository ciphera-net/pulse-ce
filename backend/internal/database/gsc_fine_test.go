package database

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Integration tests for the finer Search Console tables (migration 294: gsc_totals and gsc_rows) and how far back
// they are filled (gsc_connections.gsc_fine_filled_from).
// Self-skip without TEST_DATABASE_URL (testDB). Dates stay within the last few days, in existing partitions.

func cleanupGSCFine(t *testing.T, c *Client, siteID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM gsc_totals WHERE site_id = $1`, siteID)
		_, _ = c.getDB().Exec(`DELETE FROM gsc_rows WHERE site_id = $1`, siteID)
	})
}

func countGSCFine(t *testing.T, c *Client, table, siteID string) (rows, clicks int) {
	t.Helper()
	if err := c.getDB().QueryRow(`SELECT count(*), COALESCE(sum(clicks), 0) FROM `+table+` WHERE site_id = $1`, siteID).Scan(&rows, &clicks); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return rows, clicks
}

// A write stores every row, across a batch's end, and a second write of the same days rewrites them in place.
func TestGSCFineRowsWriteAndRewrite(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCFine(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()

	totals := []GSCTotalRow{
		{Date: d1, Country: "nor", Device: "MOBILE", Clicks: 3, Impressions: 40, Position: 6.5},
		{Date: d2, Country: "swe", Device: "DESKTOP", Clicks: 1, Impressions: 9, Position: 11},
	}
	if err := c.UpsertGSCTotals(ctx, site.ID, "web", totals); err != nil {
		t.Fatalf("upsert totals: %v", err)
	}
	// One more than a batch, so the second statement is exercised.
	var rows []GSCFineRow
	for i := 0; i < gscFineBatch+1; i++ {
		rows = append(rows, GSCFineRow{Date: d1, Query: fmt.Sprintf("q%d", i), Page: "https://example.com/p?size=m",
			Path: "/p?size=m", Country: "nor", Device: "MOBILE", Clicks: 1, Impressions: 5, Position: 3})
	}
	if err := c.UpsertGSCRows(ctx, site.ID, "web", rows); err != nil {
		t.Fatalf("upsert rows: %v", err)
	}
	if n, clicks := countGSCFine(t, c, "gsc_totals", site.ID); n != 2 || clicks != 4 {
		t.Fatalf("gsc_totals: %d rows, %d clicks; want 2 and 4", n, clicks)
	}
	if n, clicks := countGSCFine(t, c, "gsc_rows", site.ID); n != gscFineBatch+1 || clicks != gscFineBatch+1 {
		t.Fatalf("gsc_rows: %d rows, %d clicks; want %d of each", n, clicks, gscFineBatch+1)
	}

	// The same days again with new figures: rewritten, never doubled. Another kind of result stands beside them.
	totals[0].Clicks = 7
	if err := c.UpsertGSCTotals(ctx, site.ID, "web", totals); err != nil {
		t.Fatalf("rewrite totals: %v", err)
	}
	if err := c.UpsertGSCTotals(ctx, site.ID, "image", totals[:1]); err != nil {
		t.Fatalf("upsert image totals: %v", err)
	}
	rows[0].Clicks = 9
	rows[0].Path = "/p"
	if err := c.UpsertGSCRows(ctx, site.ID, "web", rows[:1]); err != nil {
		t.Fatalf("rewrite a row: %v", err)
	}
	if n, clicks := countGSCFine(t, c, "gsc_totals", site.ID); n != 3 || clicks != 7+1+7 {
		t.Fatalf("gsc_totals after the rewrite: %d rows, %d clicks; want 3 and 15", n, clicks)
	}
	var clicks int
	var path string
	if err := c.getDB().QueryRow(`SELECT clicks, path FROM gsc_rows WHERE site_id = $1 AND search_type = 'web' AND query = 'q0'`, site.ID).Scan(&clicks, &path); err != nil {
		t.Fatalf("read q0: %v", err)
	}
	if clicks != 9 || path != "/p" {
		t.Fatalf("q0 after the rewrite: %d clicks, path %q; want 9 and /p", clicks, path)
	}
}

// The filled day moves back only, the completeness follows each pass, and both only while the full-sync request is
// the one the pass read.
func TestGSCFineFilledMovesBackUnderTheRequestItServed(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	ctx := context.Background()
	day := func(s string) time.Time { d, _ := time.Parse("2006-01-02", s); return d }
	state := func() string {
		t.Helper()
		conn, err := c.GetGSCConnection(ctx, site.ID)
		if err != nil || conn == nil {
			t.Fatalf("read the connection: %v", err)
		}
		filled := "none"
		if conn.GSCFineFilledFrom != nil {
			filled = conn.GSCFineFilledFrom.Format("2006-01-02")
		}
		return fmt.Sprintf("%s complete=%v", filled, conn.GSCFineComplete)
	}
	write := func(from string, complete bool, served *time.Time) bool {
		t.Helper()
		wrote, err := c.SetGSCFineFilled(ctx, site.ID, day(from), complete, served)
		if err != nil {
			t.Fatalf("set filled %s: %v", from, err)
		}
		return wrote
	}

	if got := state(); got != "none complete=false" {
		t.Fatalf("a new connection: %s", got)
	}
	if !write("2026-10-02", false, nil) || state() != "2026-10-02 complete=false" {
		t.Fatalf("first pass: %s", state())
	}
	if !write("2026-11-25", false, nil) || state() != "2026-10-02 complete=false" {
		t.Fatalf("a pass of the recent days only must not move it forward: %s", state())
	}
	if !write("2025-08-09", true, nil) || state() != "2025-08-09 complete=true" {
		t.Fatalf("a pass that reached the plan's start: %s", state())
	}
	// A longer window (an upgrade): the next pass records the same day as incomplete, and the connection fills on.
	if !write("2025-08-09", false, nil) || state() != "2025-08-09 complete=false" {
		t.Fatalf("after an upgrade: %s", state())
	}

	asked := time.Now().UTC().Truncate(time.Second)
	if _, err := c.getDB().Exec(`UPDATE gsc_connections SET gsc_fine_filled_from = NULL, gsc_fine_complete = false, full_sync_requested_at = $2 WHERE site_id = $1`, site.ID, asked); err != nil {
		t.Fatalf("a reset: %v", err)
	}
	// A pass that read no request (it started before the reset) must not write over the emptied tables.
	if write("2026-06-02", true, nil) || state() != "none complete=false" {
		t.Fatalf("a pass from before the reset: %s", state())
	}
	if !write("2026-10-02", false, &asked) || state() != "2026-10-02 complete=false" {
		t.Fatalf("the pass that served the request: %s", state())
	}
}

// A Search Console reset and a disconnect empty both tables, and the reset clears the filled day so the next sync
// fills the window again.
func TestGSCFineTablesClearedByResetAndDisconnect(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	cleanupGSCFine(t, c, site.ID)
	ctx := context.Background()
	d1, _ := gscTestDates()

	fill := func() {
		t.Helper()
		if err := c.UpsertGSCTotals(ctx, site.ID, "web", []GSCTotalRow{{Date: d1, Country: "nor", Device: "MOBILE", Clicks: 1, Impressions: 2}}); err != nil {
			t.Fatalf("fill totals: %v", err)
		}
		if err := c.UpsertGSCRows(ctx, site.ID, "web", []GSCFineRow{{Date: d1, Query: "q", Page: "https://example.com/", Path: "/", Country: "nor", Device: "MOBILE", Clicks: 1, Impressions: 2}}); err != nil {
			t.Fatalf("fill rows: %v", err)
		}
		d0, _ := gscTestDates()
		if wrote, err := c.SetGSCFineFilled(ctx, site.ID, d0, true, nil); err != nil || !wrote {
			t.Fatalf("filled from: %v %v", wrote, err)
		}
	}

	fill()
	if _, err := c.ResetSiteData(ctx, site.ID, []ResetModule{ResetModuleSearchConsole}); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if n, _ := countGSCFine(t, c, "gsc_totals", site.ID); n != 0 {
		t.Fatalf("gsc_totals after a reset: %d rows", n)
	}
	if n, _ := countGSCFine(t, c, "gsc_rows", site.ID); n != 0 {
		t.Fatalf("gsc_rows after a reset: %d rows", n)
	}
	conn, err := c.GetGSCConnection(ctx, site.ID)
	if err != nil || conn == nil || conn.GSCFineFilledFrom != nil || conn.GSCFineComplete {
		t.Fatalf("the reset kept the filled day or its completeness: %+v, %v", conn, err)
	}

	if _, err := c.getDB().Exec(`UPDATE gsc_connections SET full_sync_requested_at = NULL WHERE site_id = $1`, site.ID); err != nil {
		t.Fatalf("clear the request: %v", err)
	}
	fill()
	if err := c.DeleteGSCConnection(ctx, site.ID); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if n, _ := countGSCFine(t, c, "gsc_totals", site.ID); n != 0 {
		t.Fatalf("gsc_totals after a disconnect: %d rows", n)
	}
	if n, _ := countGSCFine(t, c, "gsc_rows", site.ID); n != 0 {
		t.Fatalf("gsc_rows after a disconnect: %d rows", n)
	}
}
