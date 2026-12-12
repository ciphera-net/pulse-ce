package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for the CDN data-layer rebuild (migration 137):
// the full-sync request lifecycle (race-safe clear), the immediate-due
// semantics of a pending request, and the overview's cached-bandwidth and
// 4xx+5xx-only error split. Self-skip without TEST_DATABASE_URL (same
// contract as testDB). These MUST be listed in .woodpecker/test.yml's
// anchored -run allowlist or CI never runs them — verified by
// ./scripts/check-ci-test-selection.sh.

func seedBunnyConnection(t *testing.T, c *Client, siteID, orgID string) *BunnyConnection {
	t.Helper()
	conn := &BunnyConnection{
		SiteID: siteID, OrgID: orgID, PullZoneID: 424242,
		PullZoneName: "qa-zone", EncryptedAPIKey: []byte("test"), Status: "active",
	}
	if err := c.CreateBunnyConnection(context.Background(), conn); err != nil {
		t.Fatalf("seedBunnyConnection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM bunny_data WHERE site_id = $1`, siteID)
		_, _ = c.getDB().Exec(`DELETE FROM bunny_connections WHERE site_id = $1`, siteID)
	})
	return conn
}

func setBunnyFullSyncRequested(t *testing.T, c *Client, siteID string, at time.Time) {
	t.Helper()
	if _, err := c.getDB().Exec(`UPDATE bunny_connections SET full_sync_requested_at = $2 WHERE site_id = $1`, siteID, at); err != nil {
		t.Fatalf("setBunnyFullSyncRequested: %v", err)
	}
}

func getBunnyFullSyncRequested(t *testing.T, c *Client, siteID string) *time.Time {
	t.Helper()
	var v *time.Time
	if err := c.getDB().QueryRow(`SELECT full_sync_requested_at FROM bunny_connections WHERE site_id = $1`, siteID).Scan(&v); err != nil {
		t.Fatalf("getBunnyFullSyncRequested: %v", err)
	}
	return v
}

// A pending full-sync request must make the connection due IMMEDIATELY —
// not after the 3-hour staleness window (migration 137 sets the flag so the
// error-history re-sync starts on the first post-deploy pass).
func TestBunnyFullSyncRequestMakesConnectionDue(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedBunnyConnection(t, c, site.ID, org)

	// * Freshly synced: not due.
	if err := c.UpdateBunnyConnectionSynced(context.Background(), site.ID, nil); err != nil {
		t.Fatalf("mark synced: %v", err)
	}
	due, err := c.ListBunnyConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	for _, d := range due {
		if d.SiteID == site.ID {
			t.Fatalf("freshly synced connection must not be due")
		}
	}

	// * Same connection with a pending request: due despite the fresh sync.
	setBunnyFullSyncRequested(t, c, site.ID, time.Now().UTC())
	due, err = c.ListBunnyConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatalf("list due after request: %v", err)
	}
	found := false
	for _, d := range due {
		if d.SiteID == site.ID {
			found = true
			if d.FullSyncRequestedAt == nil {
				t.Errorf("due row must carry full_sync_requested_at")
			}
		}
	}
	if !found {
		t.Fatalf("connection with pending full-sync request must be due immediately")
	}

	// * Even a PARKED connection (status='error') with a pending request is
	// * due — the flag is the operator recovery path for parked connections.
	if err := c.UpdateBunnyConnectionStatus(context.Background(), site.ID, "error", nil); err != nil {
		t.Fatalf("park: %v", err)
	}
	due, err = c.ListBunnyConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatalf("list due parked: %v", err)
	}
	found = false
	for _, d := range due {
		if d.SiteID == site.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("parked connection with pending full-sync request must still be due")
	}

	// * Parked WITHOUT a request stays parked.
	if err := c.UpdateBunnyConnectionSynced(context.Background(), site.ID, getBunnyFullSyncRequested(t, c, site.ID)); err != nil {
		t.Fatalf("clear flag: %v", err)
	}
	if err := c.UpdateBunnyConnectionStatus(context.Background(), site.ID, "error", nil); err != nil {
		t.Fatalf("re-park: %v", err)
	}
	due, err = c.ListBunnyConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatalf("list due re-parked: %v", err)
	}
	for _, d := range due {
		if d.SiteID == site.ID {
			t.Fatalf("parked connection without a pending request must NOT be due")
		}
	}
}

// The clear is race-safe: only the exact request value the syncer READ at
// pass start clears the flag. A request arriving mid-sync survives; a nil
// clear (partial pass) leaves any pending request untouched.
func TestBunnyFullSyncClearIsRaceSafe(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedBunnyConnection(t, c, site.ID, org)
	ctx := context.Background()

	t1 := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	setBunnyFullSyncRequested(t, c, site.ID, t1)

	// * Partial pass (nil clear): flag stays.
	if err := c.UpdateBunnyConnectionSynced(ctx, site.ID, nil); err != nil {
		t.Fatalf("synced nil clear: %v", err)
	}
	if got := getBunnyFullSyncRequested(t, c, site.ID); got == nil {
		t.Fatalf("nil clear must not clear a pending request")
	}

	// * A NEWER request landed mid-sync; clearing with the OLD value must keep it.
	t2 := time.Date(2026, 8, 14, 11, 0, 0, 0, time.UTC)
	setBunnyFullSyncRequested(t, c, site.ID, t2)
	if err := c.UpdateBunnyConnectionSynced(ctx, site.ID, &t1); err != nil {
		t.Fatalf("synced stale clear: %v", err)
	}
	if got := getBunnyFullSyncRequested(t, c, site.ID); got == nil || !got.Equal(t2) {
		t.Fatalf("stale clear must not clear a newer request; got %v", got)
	}

	// * Clearing with the matching value clears.
	if err := c.UpdateBunnyConnectionSynced(ctx, site.ID, &t2); err != nil {
		t.Fatalf("synced exact clear: %v", err)
	}
	if got := getBunnyFullSyncRequested(t, c, site.ID); got != nil {
		t.Fatalf("exact clear must clear the request; got %v", got)
	}
}

// Overview: cached bandwidth is reported for both periods, total_errors
// counts 4xx+5xx ONLY (3xx are redirects, split into their own field so a
// redirect-heavy site cannot read as an error storm), and the latency average
// covers MEASURED days only — an idle day Bunny zero-filled is absence, not a
// 0ms measurement.
func TestBunnyOverviewCachedBandwidthAndErrorSplit(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedBunnyConnection(t, c, site.ID, org)
	ctx := context.Background()

	base := time.Now().UTC().Truncate(24 * time.Hour)
	// * Current window: idle day (-3, origin RT 0) + two measured days.
	idle, cur1, cur2 := base.AddDate(0, 0, -3), base.AddDate(0, 0, -2), base.AddDate(0, 0, -1)
	prev1, prev2 := base.AddDate(0, 0, -6), base.AddDate(0, 0, -5)

	// * site, date, bwUsed, bwCached, served, cached, e3xx, e4xx, e5xx, originRT
	up := func(d time.Time, bw, bwc, srv, cached, e3, e4, e5 int64, rt float64) {
		t.Helper()
		if err := c.UpsertBunnyData(ctx, site.ID, d, bw, bwc, srv, cached, e3, e4, e5, rt); err != nil {
			t.Fatalf("upsert %s: %v", d, err)
		}
	}
	up(idle, 10, 10, 1, 1, 0, 0, 0, 0)
	up(cur1, 1000, 600, 100, 60, 10, 5, 1, 40)
	up(cur2, 3000, 1400, 300, 140, 20, 15, 2, 60)
	up(prev1, 500, 100, 50, 10, 3, 2, 0, 50)
	up(prev2, 500, 100, 50, 10, 3, 2, 1, 50)

	o, err := c.GetBunnyOverview(ctx, site.ID, idle, cur2, prev1, prev2)
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if o.TotalBandwidthCached != 2010 {
		t.Errorf("total_bandwidth_cached = %d, want 2010", o.TotalBandwidthCached)
	}
	if o.PrevTotalBandwidthCached != 200 {
		t.Errorf("prev_total_bandwidth_cached = %d, want 200", o.PrevTotalBandwidthCached)
	}
	if o.TotalErrors != 23 { // 5+1+15+2 — NO 3xx
		t.Errorf("total_errors = %d, want 23 (4xx+5xx only)", o.TotalErrors)
	}
	if o.Total3xx != 30 {
		t.Errorf("total_3xx = %d, want 30", o.Total3xx)
	}
	if o.AvgOriginResponse != 50 { // (40+60)/2 — the idle 0ms day is NOT a measurement
		t.Errorf("avg_origin_response = %v, want 50 (idle day excluded)", o.AvgOriginResponse)
	}
	if o.PrevTotalErrors != 5 { // 2+0+2+1
		t.Errorf("prev_total_errors = %d, want 5", o.PrevTotalErrors)
	}
	if o.TotalRequests != 401 {
		t.Errorf("total_requests = %d, want 401", o.TotalRequests)
	}
}

// Upserting the same day twice keeps one row with the second values — this is
// what lets the trailing re-sync heal partial days and the 137 re-sync
// rewrite fabricated-zero error history in place.
func TestBunnyUpsertRewritesDayInPlace(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedBunnyConnection(t, c, site.ID, org)
	ctx := context.Background()

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	if err := c.UpsertBunnyData(ctx, site.ID, day, 100, 50, 10, 5, 0, 0, 0, 10); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if err := c.UpsertBunnyData(ctx, site.ID, day, 200, 80, 20, 9, 3, 7, 1, 20); err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	rows, err := c.GetBunnyDailyStats(ctx, site.ID, day, day)
	if err != nil {
		t.Fatalf("daily stats: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	r := rows[0]
	if r.BandwidthUsed != 200 || r.RequestsCached != 9 || r.Error4xx != 7 || r.Error5xx != 1 || r.Error3xx != 3 {
		t.Errorf("second upsert must win: %+v", r)
	}
}
