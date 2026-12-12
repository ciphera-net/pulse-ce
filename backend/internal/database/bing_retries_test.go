package database

import (
	"context"
	"testing"
)

// Migration 250: a failed Bing pass is retried on the Search Console backoff until BingMaxRetries; a rejected or
// unreadable key is parked at the limit; a success or a reconnect starts again from zero.

func bingRetriesSeed(t *testing.T) (*Client, string, string) {
	t.Helper()
	c := testDB(t)
	orgID := seedOrg(t, c)
	site := seedSite(t, c, orgID)
	conn := &BingConnection{SiteID: site.ID, OrgID: orgID, SiteURL: "https://bing-retries.example", EncryptedAPIKey: []byte("sealed")}
	if _, _, err := c.ConnectBingConnection(context.Background(), conn); err != nil {
		t.Fatalf("seed bing connection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM bing_connections WHERE site_id = $1`, site.ID)
	})
	return c, orgID, site.ID
}

func bingRetriesRow(t *testing.T, c *Client, siteID string) *BingConnection {
	t.Helper()
	conn, err := c.GetBingConnection(context.Background(), siteID)
	if err != nil || conn == nil {
		t.Fatalf("get bing connection: %v %v", conn, err)
	}
	return conn
}

func TestBingRetriesMarkFailedCountsAndCaps(t *testing.T) {
	c, _, siteID := bingRetriesSeed(t)
	ctx := context.Background()

	for want := 1; want <= BingMaxRetries+1; want++ {
		got, err := c.MarkBingSyncFailed(ctx, siteID, "Bing did not answer.", true, false)
		if err != nil {
			t.Fatal(err)
		}
		if exp := min(want, BingMaxRetries); got != exp {
			t.Fatalf("passing failure %d: retry count %d, want %d (capped at the limit)", want, got, exp)
		}
	}
	row := bingRetriesRow(t, c, siteID)
	if row.Status != "error" || row.ErrorMessage == nil || *row.ErrorMessage != "Bing did not answer." || row.LastAttemptAt == nil {
		t.Errorf("a failed pass parks with its message and attempt time: %+v", row)
	}

	if err := c.UpdateBingConnectionSynced(ctx, siteID); err != nil {
		t.Fatal(err)
	}
	if row := bingRetriesRow(t, c, siteID); row.Status != "active" || row.RetryCount != 0 || row.ErrorMessage != nil {
		t.Errorf("a success starts again from zero: %+v", row)
	}

	got, err := c.MarkBingSyncFailed(ctx, siteID, "Bing rejected the API key.", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got != BingMaxRetries {
		t.Errorf("a rejected key is parked at the limit, not counted: %d", got)
	}
}

func TestBingRetriesDueListFollowsTheBackoff(t *testing.T) {
	c, _, siteID := bingRetriesSeed(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name          string
		retries       int
		attemptMins   float64 // minutes since the last attempt
		syncedMinsAgo float64 // minutes since the last good sync; < 0 means never synced
		due           bool
	}{
		{"first_retry_after_an_hour", 1, 61, 24 * 60, true},
		{"first_retry_not_before_an_hour", 1, 50, 24 * 60, false},
		{"third_retry_waits_four_hours", 3, 3 * 60, 24 * 60, false},
		{"third_retry_after_four_hours", 3, 4*60 + 5, 24 * 60, true},
		{"fourth_retry_waits_eight_hours", 4, 7 * 60, 24 * 60, false},
		{"never_synced_retries_after_ten_minutes", 1, 11, -1, true},
		{"never_synced_not_before_ten_minutes", 1, 5, -1, false},
		{"at_the_limit_never_listed", BingMaxRetries, 48 * 60, 24 * 60, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synced := any(nil)
			if tc.syncedMinsAgo >= 0 {
				synced = tc.syncedMinsAgo
			}
			if _, err := c.getDB().Exec(`
				UPDATE bing_connections
				   SET status = 'error', retry_count = $2,
				       last_attempt_at = NOW() - ($3::float8 * INTERVAL '1 minute'),
				       last_synced_at = CASE WHEN $4::float8 IS NULL THEN NULL ELSE NOW() - ($4::float8 * INTERVAL '1 minute') END
				 WHERE site_id = $1`, siteID, tc.retries, tc.attemptMins, synced); err != nil {
				t.Fatal(err)
			}
			conns, err := c.ListBingConnectionsDueSync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, conn := range conns {
				if conn.SiteID == siteID {
					listed = true
					if conn.RetryCount != tc.retries {
						t.Errorf("listed with retry count %d, want %d", conn.RetryCount, tc.retries)
					}
				}
			}
			if listed != tc.due {
				t.Errorf("due = %v, want %v", listed, tc.due)
			}
		})
	}
}

func TestBingRetriesReconnectStartsAgain(t *testing.T) {
	c, orgID, siteID := bingRetriesSeed(t)
	ctx := context.Background()
	if _, err := c.MarkBingSyncFailed(ctx, siteID, "Bing rejected the API key.", false, true); err != nil {
		t.Fatal(err)
	}
	conn := &BingConnection{SiteID: siteID, OrgID: orgID, SiteURL: "https://bing-retries.example", EncryptedAPIKey: []byte("sealed again")}
	if outcome, _, err := c.ConnectBingConnection(ctx, conn); err != nil || outcome != ConnectAgain {
		t.Fatalf("connect again: outcome %q, err %v", outcome, err)
	}
	// * last_attempt_at stays: it records the failed attempt, and a connection out of 'error' is due by last_synced_at.
	row := bingRetriesRow(t, c, siteID)
	if row.Status != "active" || row.RetryCount != 0 || row.ErrorMessage != nil || row.LastAttemptAt == nil {
		t.Errorf("a reconnect clears the retry state and keeps the last attempt: %+v", row)
	}
	conns, err := c.ListBingConnectionsDueSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, conn := range conns {
		if conn.SiteID == siteID {
			return
		}
	}
	t.Errorf("a reconnected connection (never synced) is due at once")
}
