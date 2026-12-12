package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for the first day the last complete full sync of the Search Console tables fetched (migration 297):
// the syncer syncs in full again only when the plan's window reaches further back than it. Self-skip without
// TEST_DATABASE_URL (testDB); ci/selectors/test/integration/internal/database/gsc-window-from.txt selects them.

// gscWindowFrom is the site's recorded day as YYYY-MM-DD, or "null".
func gscWindowFrom(t *testing.T, c *Client, siteID string) string {
	t.Helper()
	conn, err := c.GetGSCConnection(context.Background(), siteID)
	if err != nil || conn == nil {
		t.Fatalf("GetGSCConnection: %v (nil=%v)", err, conn == nil)
	}
	if conn.GSCWindowFrom == nil {
		return "null"
	}
	return conn.GSCWindowFrom.UTC().Format("2006-01-02")
}

// The day is kept as a date, read back with the connection, and written to its own site's connection only.
func TestGSCWindowFromIsKeptAsTheDayOnItsOwnSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	other := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	seedGSCConnection(t, c, other.ID, org)

	if got := gscWindowFrom(t, c, site.ID); got != "null" {
		t.Fatalf("a new connection's day is %s, want null: no full sync recorded, so its next pass is one", got)
	}
	// A full sync starts at a time of day (two days before the pass, less the plan's window); the day is what stays.
	if err := c.SetGSCWindowFrom(ctx, site.ID, time.Date(2025, 8, 10, 13, 56, 26, 0, time.UTC)); err != nil {
		t.Fatalf("SetGSCWindowFrom: %v", err)
	}
	if got := gscWindowFrom(t, c, site.ID); got != "2025-08-10" {
		t.Fatalf("the day read back is %s, want 2025-08-10", got)
	}
	// Control: the other site's connection keeps no day.
	if got := gscWindowFrom(t, c, other.ID); got != "null" {
		t.Fatalf("the other site's day is %s, want null: the write reached past its own site", got)
	}
}

// A site reset and a switch to another property clear the day, as they delete the rows it describes and ask for a full
// sync; connecting again to the same property keeps the rows, and the day with them.
func TestGSCWindowFromClearedByAResetAndAPropertySwitch(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGSCConnection(t, c, site.ID, org)
	set := func() {
		t.Helper()
		if err := c.SetGSCWindowFrom(ctx, site.ID, time.Date(2025, 8, 10, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("SetGSCWindowFrom: %v", err)
		}
	}

	set()
	if _, err := c.ResetSiteData(ctx, site.ID, []ResetModule{ResetModuleSearchConsole}); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := gscWindowFrom(t, c, site.ID); got != "null" {
		t.Fatalf("after a reset the day is %s, want null", got)
	}

	set()
	again := &GSCConnection{SiteID: site.ID, OrgID: org, GoogleEmail: "qa@example.com", GSCProperty: "sc-domain:example.com",
		EncryptedTokens: []byte("new tokens")}
	if outcome, _, err := c.ConnectGSCConnection(ctx, site.Domain, again); err != nil || outcome != ConnectAgain {
		t.Fatalf("connecting again: outcome %q, %v; want %q", outcome, err, ConnectAgain)
	}
	if got := gscWindowFrom(t, c, site.ID); got != "2025-08-10" {
		t.Fatalf("after connecting again to the same property the day is %s, want 2025-08-10: the rows stay", got)
	}

	switched := &GSCConnection{SiteID: site.ID, OrgID: org, GoogleEmail: "qa@example.com",
		GSCProperty: "sc-domain:another.example", EncryptedTokens: []byte("new tokens")}
	if outcome, _, err := c.ConnectGSCConnection(ctx, site.Domain, switched); err != nil || outcome != ConnectSwitched {
		t.Fatalf("switching the property: outcome %q, %v; want %q", outcome, err, ConnectSwitched)
	}
	if got := gscWindowFrom(t, c, site.ID); got != "null" {
		t.Fatalf("after a switch to another property the day is %s, want null", got)
	}
}
