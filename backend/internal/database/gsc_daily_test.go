package database

import (
	"context"
	"math"
	"testing"
	"time"
)

// Integration tests for the gsc_daily read/write path (migration 132).
// Self-skip without TEST_DATABASE_URL (same contract as testDB in
// notifications_test_helpers_test.go). Dates stay within the last few days so
// they always land in an existing monthly partition.
//
// The source choice is gated on the connection's gsc_daily_backfilled_at
// watermark — NOT on row presence. These tests pin both directions of that
// gate: no watermark → legacy even when gsc_daily has rows (a partial
// backfill must never shadow complete data), watermark → gsc_daily even when
// empty (a true zero must never fall back to the undercounted legacy table).

func gscTestDates() (d1, d2 time.Time) {
	base := time.Now().UTC().Truncate(24 * time.Hour)
	return base.AddDate(0, 0, -3), base.AddDate(0, 0, -2)
}

func seedGSCConnection(t *testing.T, c *Client, siteID, orgID string) {
	t.Helper()
	conn := &GSCConnection{
		SiteID: siteID, OrgID: orgID, GoogleEmail: "qa@example.com",
		GSCProperty: "sc-domain:example.com", EncryptedTokens: []byte("test"), Status: "active",
	}
	if err := c.CreateGSCConnection(context.Background(), conn); err != nil {
		t.Fatalf("seedGSCConnection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM gsc_connections WHERE site_id = $1`, siteID)
	})
}

func markDailyBackfilled(t *testing.T, c *Client, siteID string) {
	t.Helper()
	stamped, err := c.SetGSCDailyBackfilled(context.Background(), siteID, nil)
	if err != nil {
		t.Fatalf("markDailyBackfilled: %v", err)
	}
	if !stamped {
		t.Fatal("markDailyBackfilled: the watermark was not stamped (a full sync is pending on the connection)")
	}
}

func cleanupGSCData(t *testing.T, c *Client, siteID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM gsc_daily WHERE site_id = $1`, siteID)
		_, _ = c.getDB().Exec(`DELETE FROM gsc_data WHERE site_id = $1`, siteID)
	})
}

func TestUpsertAndGetGSCDailyTotals(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	markDailyBackfilled(t, c, site.ID)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()

	if err := c.UpsertGSCDaily(ctx, site.ID, d1, 5, 100, 0.05, 8.2); err != nil {
		t.Fatalf("upsert d1: %v", err)
	}
	if err := c.UpsertGSCDaily(ctx, site.ID, d2, 1, 10, 0.1, 12.0); err != nil {
		t.Fatalf("upsert d2: %v", err)
	}
	// * Re-upsert d2 with new values — must UPDATE via the (site_id, date)
	// * conflict, not insert a second row.
	if err := c.UpsertGSCDaily(ctx, site.ID, d2, 3, 60, 0.05, 9.5); err != nil {
		t.Fatalf("re-upsert d2: %v", err)
	}

	totals, err := c.GetGSCDailyTotals(ctx, site.ID, d1, d2)
	if err != nil {
		t.Fatalf("get daily totals: %v", err)
	}
	if len(totals) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(totals))
	}
	if totals[0].Date != d1.Format("2006-01-02") || totals[1].Date != d2.Format("2006-01-02") {
		t.Fatalf("rows not ordered by date: %q, %q", totals[0].Date, totals[1].Date)
	}
	if totals[1].Clicks != 3 || totals[1].Impressions != 60 {
		t.Errorf("re-upsert did not update: clicks=%d impressions=%d", totals[1].Clicks, totals[1].Impressions)
	}
	if totals[0].Position == nil || math.Abs(*totals[0].Position-8.2) > 1e-9 {
		t.Errorf("d1 position = %v, want 8.2", totals[0].Position)
	}
}

func TestGSCDailyTotalsLegacyBeforeWatermark(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org) // no watermark
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()

	// * Legacy rows AND a partial gsc_daily row: without the watermark the
	// * partial daily table must NOT shadow the complete legacy aggregation.
	if err := c.UpsertGSCData(ctx, site.ID, d1, "q1", "https://x/", 40, 2, 0.05, 3.0); err != nil {
		t.Fatalf("upsert gsc_data: %v", err)
	}
	if err := c.UpsertGSCData(ctx, site.ID, d1, "q2", "https://x/", 60, 1, 0.0166, 9.0); err != nil {
		t.Fatalf("upsert gsc_data: %v", err)
	}
	if err := c.UpsertGSCDaily(ctx, site.ID, d2, 99, 999, 0.1, 1.0); err != nil {
		t.Fatalf("upsert partial gsc_daily: %v", err)
	}

	totals, err := c.GetGSCDailyTotals(ctx, site.ID, d1, d2)
	if err != nil {
		t.Fatalf("get daily totals: %v", err)
	}
	if len(totals) != 1 {
		t.Fatalf("expected 1 legacy row (partial daily must not shadow), got %d", len(totals))
	}
	r := totals[0]
	if r.Date != d1.Format("2006-01-02") || r.Clicks != 3 || r.Impressions != 100 {
		t.Errorf("legacy aggregation wrong: %s clicks=%d impressions=%d, want %s/3/100", r.Date, r.Clicks, r.Impressions, d1.Format("2006-01-02"))
	}
	if math.Abs(r.CTR-0.03) > 1e-9 {
		t.Errorf("legacy ctr = %v, want 0.03", r.CTR)
	}
	// * The whole point of the nullable field: legacy rows must NOT invent a position.
	if r.Position != nil {
		t.Errorf("legacy row position = %v, want nil", *r.Position)
	}
}

func TestGSCDailyTotalsTrueZeroAfterWatermark(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	markDailyBackfilled(t, c, site.ID)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()

	// * Legacy rows exist, gsc_daily is empty, watermark set: the empty daily
	// * series is the truth (a completed pass wrote nothing) — no legacy shadow.
	if err := c.UpsertGSCData(ctx, site.ID, d1, "q1", "https://x/", 40, 2, 0.05, 3.0); err != nil {
		t.Fatalf("upsert gsc_data: %v", err)
	}

	totals, err := c.GetGSCDailyTotals(ctx, site.ID, d1, d2)
	if err != nil {
		t.Fatalf("get daily totals: %v", err)
	}
	if len(totals) != 0 {
		t.Fatalf("expected empty daily series after watermark, got %d rows", len(totals))
	}
}

func TestGSCOverviewWeightsPositionAfterWatermark(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	markDailyBackfilled(t, c, site.ID)
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()

	// * Conflicting gsc_data row: if the overview reads legacy despite the
	// * watermark, totals come out 1/1 and this fails.
	if err := c.UpsertGSCData(ctx, site.ID, d1, "q1", "https://x/", 1, 1, 1.0, 1.0); err != nil {
		t.Fatalf("upsert gsc_data: %v", err)
	}
	if err := c.UpsertGSCDaily(ctx, site.ID, d1, 4, 100, 0.04, 4.0); err != nil {
		t.Fatalf("upsert daily d1: %v", err)
	}
	if err := c.UpsertGSCDaily(ctx, site.ID, d2, 6, 300, 0.02, 10.0); err != nil {
		t.Fatalf("upsert daily d2: %v", err)
	}

	prevEnd := d1.AddDate(0, 0, -1)
	prevStart := prevEnd.AddDate(0, 0, -1)
	o, err := c.GetGSCOverview(ctx, site.ID, d1, d2, prevStart, prevEnd)
	if err != nil {
		t.Fatalf("get overview: %v", err)
	}
	if o.TotalClicks != 10 || o.TotalImpressions != 400 {
		t.Errorf("totals = %d/%d, want 10/400 (daily source, not legacy)", o.TotalClicks, o.TotalImpressions)
	}
	// * Impression-weighted: (4.0*100 + 10.0*300) / 400 = 8.5 — a plain AVG
	// * would give 7.0, which is the mutation this assertion exists to catch.
	if math.Abs(o.AvgPosition-8.5) > 1e-9 {
		t.Errorf("avg position = %v, want 8.5 (impression-weighted)", o.AvgPosition)
	}
	if math.Abs(o.AvgCTR-0.025) > 1e-9 {
		t.Errorf("avg ctr = %v, want 0.025", o.AvgCTR)
	}
	if o.PrevClicks != 0 || o.PrevImpressions != 0 {
		t.Errorf("prev period should be empty, got %d/%d", o.PrevClicks, o.PrevImpressions)
	}
}

func TestGSCOverviewLegacyBeforeWatermark(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org) // no watermark
	cleanupGSCData(t, c, site.ID)
	ctx := context.Background()
	d1, d2 := gscTestDates()

	// * A partial gsc_daily row exists — the overview must still read legacy.
	if err := c.UpsertGSCData(ctx, site.ID, d1, "q1", "https://x/", 50, 2, 0.04, 5.0); err != nil {
		t.Fatalf("upsert gsc_data: %v", err)
	}
	if err := c.UpsertGSCDaily(ctx, site.ID, d2, 99, 999, 0.1, 1.0); err != nil {
		t.Fatalf("upsert partial gsc_daily: %v", err)
	}

	prevEnd := d1.AddDate(0, 0, -1)
	prevStart := prevEnd.AddDate(0, 0, -1)
	o, err := c.GetGSCOverview(ctx, site.ID, d1, d2, prevStart, prevEnd)
	if err != nil {
		t.Fatalf("get overview: %v", err)
	}
	if o.TotalClicks != 2 || o.TotalImpressions != 50 {
		t.Errorf("legacy totals = %d/%d, want 2/50 (partial daily must not shadow)", o.TotalClicks, o.TotalImpressions)
	}
}
