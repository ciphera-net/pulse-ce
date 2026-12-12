package database

import (
	"context"
	"testing"
)

// TestGSCDueSyncFullSyncOnAnErrorConnection: a full sync asked for on a connection in error was retried every round,
// with no cap or backoff and an alert each time (03-12-2026, S-B8). A request newer than the last attempt gets one
// attempt; after it, the error arm's cap and backoff decide.
func TestGSCDueSyncFullSyncOnAnErrorConnection(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	due := func(siteID string) bool {
		t.Helper()
		conns, err := c.ListGSCConnectionsDueSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, conn := range conns {
			if conn.SiteID == siteID {
				return true
			}
		}
		return false
	}
	set := func(siteID, assignments string) {
		t.Helper()
		if _, err := c.getDB().ExecContext(ctx, `UPDATE gsc_connections SET `+assignments+` WHERE site_id = $1`, siteID); err != nil {
			t.Fatal(err)
		}
	}

	exhausted := seedSite(t, c, org)
	seedGSCConnection(t, c, exhausted.ID, org)
	// Five failures, the last a minute ago, the request older than it: parked, retried by nothing.
	set(exhausted.ID, `status = 'error', retry_count = 5, last_synced_at = NOW() - INTERVAL '3 days',
		full_sync_requested_at = NOW() - INTERVAL '2 hours', last_attempt_at = NOW() - INTERVAL '1 minute'`)
	if due(exhausted.ID) {
		t.Fatal("an exhausted connection whose request was already attempted is due again")
	}
	// An operator (or a plan upgrade) asks again: one attempt.
	set(exhausted.ID, `full_sync_requested_at = NOW()`)
	if !due(exhausted.ID) {
		t.Fatal("a request newer than the last attempt is not due")
	}

	backoff := seedSite(t, c, org)
	seedGSCConnection(t, c, backoff.ID, org)
	// One failure a minute ago: the error arm's backoff (1 h) holds it, the request does not jump it.
	set(backoff.ID, `status = 'error', retry_count = 1, last_synced_at = NOW() - INTERVAL '3 days',
		full_sync_requested_at = NOW() - INTERVAL '2 hours', last_attempt_at = NOW() - INTERVAL '1 minute'`)
	if due(backoff.ID) {
		t.Fatal("a failed full sync is retried inside its backoff")
	}
	set(backoff.ID, `last_attempt_at = NOW() - INTERVAL '2 hours'`)
	if !due(backoff.ID) {
		t.Fatal("after its backoff, the error arm retries it")
	}

	healthy := seedSite(t, c, org)
	seedGSCConnection(t, c, healthy.ID, org)
	set(healthy.ID, `status = 'active', last_synced_at = NOW() - INTERVAL '1 hour', full_sync_requested_at = NOW()`)
	if !due(healthy.ID) {
		t.Fatal("a healthy connection with a full sync asked for is not due")
	}
}

// TestGSCDueSyncWhileTheFineTablesFill: a connection whose finer tables do not reach back to the plan's start yet
// (gsc_fine_complete false, migration 296) is due at every pass of the sync, at most once in 30 minutes, not once a day;
// once they do, the daily rule applies again. A connection in error or syncing is left to its own arms.
func TestGSCDueSyncWhileTheFineTablesFill(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	due := func() bool {
		t.Helper()
		conns, err := c.ListGSCConnectionsDueSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, conn := range conns {
			if conn.SiteID == site.ID {
				return true
			}
		}
		return false
	}
	set := func(assignments string) {
		t.Helper()
		if _, err := c.getDB().ExecContext(ctx, `UPDATE gsc_connections SET `+assignments+` WHERE site_id = $1`, site.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Synced three hours ago (the last pass), the tables still filling: due at this pass.
	set(`status = 'active', full_sync_requested_at = NULL, last_synced_at = NOW() - INTERVAL '3 hours',
		last_attempt_at = NOW() - INTERVAL '3 hours', gsc_fine_complete = false`)
	if !due() {
		t.Fatal("a connection whose finer tables are still filling is not due at the next pass")
	}
	// The same, filled back to the plan's start: only the daily rule, and the last sync is three hours old.
	set(`gsc_fine_complete = true`)
	if due() {
		t.Fatal("a complete connection synced three hours ago is due")
	}
	// Still filling, but attempted twenty minutes ago (a restart's pass): not again within 30 minutes.
	set(`gsc_fine_complete = false, last_attempt_at = NOW() - INTERVAL '20 minutes'`)
	if due() {
		t.Fatal("a filling connection attempted twenty minutes ago is due again")
	}
	// A pass is running on it: never twice.
	set(`status = 'syncing', last_attempt_at = NOW() - INTERVAL '3 hours'`)
	if due() {
		t.Fatal("a filling connection that is syncing is due")
	}
	// In error with no retries left: the error arm decides, filling or not.
	set(`status = 'error', retry_count = 5, last_attempt_at = NOW() - INTERVAL '3 hours'`)
	if due() {
		t.Fatal("an exhausted connection in error is due because its finer tables are incomplete")
	}
}
