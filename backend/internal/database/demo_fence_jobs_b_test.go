package database

import (
	"context"
	"testing"
	"time"
)

// The Search Console, Bunny and Bing syncers never pick up the demo site (the demo's Phase 3 fences;
// design an internal note §5b, decision E8).
//
// The demo site is synthetic: the generator writes its Search Console, Bing and CDN rows straight into
// the stores, its connections hold no real credential and its .example domain resolves nowhere, so a real
// pass would fail, park the connection in 'error' (a public "Sync failed" line) and raise an ops alert.
// Every test seeds an ordinary site and the demo site with a connection in the SAME state and asserts that
// the list returns the ordinary one exactly as it did before the fence, and never the demo one. The
// ordinary row's expectation is the control: a state that satisfied no arm would prove nothing about the
// fence, so each case also says whether the ordinary connection is due.
//
// 🔴 ListGSCConnectionsDueSync and ListBunnyConnectionsDueSync are OR queries (three arms, two arms), so
// the fence has to wrap the whole condition: ANDed after the last arm bare, it binds to that arm alone and
// the demo site leaks through the others. Those two tests therefore hold one case PER ARM, each state
// satisfying that arm and no other.
//
// Every helper here carries the fenceJobsB prefix, which keeps it apart from the other demo fences' tests
// in this package.
//
// MUTATION CHECKS (run by hand, 20-10-2026, each against the committed fences):
//   - removing the fence from any one of the five queries fails that query's test on every due state
//     ("returned the demo site's connection"; for MarkGSCConnectionsForFullSync on the returned list and
//     on the row);
//   - the fence appended WITHOUT the wrapping parentheses fails ListGSCConnectionsDueSync's arm 1 and arm 2
//     cases (arm 3 still passes: the AND binds to the last arm) and ListBunnyConnectionsDueSync's arm 1
//     cases (arm 2 still passes);
//   - a fence that drops its is_demo condition, so that it excludes EVERY site, fails all five tests on the
//     ordinary site's expectation ("the ordinary site's connection is returned = false, want true").

// fenceJobsBAgo is a moment given as "this long before NOW()", read off the DATABASE's clock: the due lists
// compare against NOW(), and the clock of a test process (or of a Docker VM) can disagree with it by
// minutes. The zero value is SQL NULL.
type fenceJobsBAgo struct {
	hours float64
	set   bool
}

func fenceJobsBHoursAgo(h float64) fenceJobsBAgo { return fenceJobsBAgo{hours: h, set: true} }

// arg is the statement parameter: NULL, or the age in seconds.
func (a fenceJobsBAgo) arg() any {
	if !a.set {
		return nil
	}
	return a.hours * 3600
}

// fenceJobsBCheck asserts one case of one list: the ordinary site's connection is in it exactly when
// wantOrdinary says so, and the demo site's connection never is.
func fenceJobsBCheck(t *testing.T, list string, got map[string]bool, ordinaryID, demoID string, wantOrdinary bool) {
	t.Helper()
	if got[ordinaryID] != wantOrdinary {
		t.Errorf("%s: the ordinary site's connection is returned = %v, want %v (the case's state is not the one it means to exercise, or a non-demo behaviour changed)",
			list, got[ordinaryID], wantOrdinary)
	}
	if got[demoID] {
		t.Errorf("%s returned the demo site's connection: its rows are written by the generator and its .example domain resolves nowhere, so a real pass would fail on it (design §5b E8)", list)
	}
}

// ---------- Search Console ----------

// fenceJobsBGSCState is the part of a gsc_connections row the three due lists read.
type fenceJobsBGSCState struct {
	status        string
	retryCount    int
	lastSynced    fenceJobsBAgo
	lastAttempt   fenceJobsBAgo
	fullSyncAsked fenceJobsBAgo
	// fineIncomplete: the finer tables do not reach back to the plan's start yet (gsc_fine_complete false, arm 4).
	// The zero value is a complete fill, so the other cases satisfy only the arm they name.
	fineIncomplete bool
}

func fenceJobsBSeedGSC(t *testing.T, c *Client, siteID, orgID string) {
	t.Helper()
	conn := &GSCConnection{
		SiteID: siteID, OrgID: orgID,
		GoogleEmail: "fence-jobs-b@gmail.example", GSCProperty: "sc-domain:fence-jobs-b.example",
		EncryptedTokens: []byte("sealed"), Status: "active",
	}
	if err := c.CreateGSCConnection(context.Background(), conn); err != nil {
		t.Fatalf("seed gsc connection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM gsc_connections WHERE id = $1`, conn.ID)
	})
}

func fenceJobsBSetGSCState(t *testing.T, c *Client, siteID string, s fenceJobsBGSCState) {
	t.Helper()
	res, err := c.getDB().Exec(`
		UPDATE gsc_connections
		   SET status = $2, retry_count = $3,
		       last_synced_at         = NOW() - ($4::float8 * INTERVAL '1 second'),
		       last_attempt_at        = NOW() - ($5::float8 * INTERVAL '1 second'),
		       full_sync_requested_at = NOW() - ($6::float8 * INTERVAL '1 second'),
		       gsc_fine_complete      = NOT $7
		 WHERE site_id = $1`,
		siteID, s.status, s.retryCount, s.lastSynced.arg(), s.lastAttempt.arg(), s.fullSyncAsked.arg(), s.fineIncomplete)
	if err != nil {
		t.Fatalf("set gsc connection state: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("set gsc connection state: updated %d rows for site %s, want 1", n, siteID)
	}
}

func fenceJobsBGSCSites(t *testing.T, list func(context.Context) ([]*GSCConnection, error)) map[string]bool {
	t.Helper()
	conns, err := list(context.Background())
	if err != nil {
		t.Fatalf("list gsc connections: %v", err)
	}
	ids := make(map[string]bool, len(conns))
	for _, conn := range conns {
		ids[conn.SiteID] = true
	}
	return ids
}

func fenceJobsBGSCFullSyncAsked(t *testing.T, c *Client, siteID string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := c.getDB().QueryRow(`SELECT full_sync_requested_at FROM gsc_connections WHERE site_id = $1`, siteID).Scan(&at); err != nil {
		t.Fatalf("read full_sync_requested_at: %v", err)
	}
	return at
}

// ListGSCConnectionsDueSync is four OR arms: (1) healthy and not synced for 24 hours, (2) in error, retries
// left and past the backoff, (3) a full sync requested, (4) healthy, the finer tables not filled back to the
// plan's start, and no attempt for an hour. Each case puts BOTH connections in a state that satisfies exactly
// one arm, so a fence that guards the last arm only still returns the demo site in cases 1 to 3. Arm 4 waits 30
// minutes after an attempt.
func TestDemoFenceJobsBGSCDueSyncSkipsTheDemoSiteInEveryArm(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, ordinary.ID, orgID)
	// * The demo connection is seeded after the demo site, so its cleanup runs before the site's (LIFO).
	demo := seedDemoSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, demo.ID, orgID)

	for _, tc := range []struct {
		name  string
		state fenceJobsBGSCState
		due   bool // whether the ORDINARY connection is due in this state
	}{
		// * Arm 1: status is not 'error' and the last sync is NULL or older than 24 hours.
		{"arm1_healthy_stale", fenceJobsBGSCState{status: "active", lastSynced: fenceJobsBHoursAgo(48)}, true},
		{"arm1_healthy_never_synced", fenceJobsBGSCState{status: "active"}, true},
		// * Arm 2: status 'error', retry_count under 5, and the wait since the last attempt is over
		// * (10 minutes when never synced, 1h * 2^(retry_count-1) otherwise).
		{"arm2_error_never_synced", fenceJobsBGSCState{status: "error", retryCount: 1, lastAttempt: fenceJobsBHoursAgo(1)}, true},
		{"arm2_error_previously_synced", fenceJobsBGSCState{status: "error", retryCount: 1, lastSynced: fenceJobsBHoursAgo(48), lastAttempt: fenceJobsBHoursAgo(3)}, true},
		// * Arm 3: a full sync is requested and the status is not 'syncing', whatever the sync age.
		{"arm3_healthy_fresh_flagged", fenceJobsBGSCState{status: "active", lastSynced: fenceJobsBHoursAgo(1), fullSyncAsked: fenceJobsBHoursAgo(0.1)}, true},
		{"arm3_parked_exhausted_flagged", fenceJobsBGSCState{status: "error", retryCount: 5, lastSynced: fenceJobsBHoursAgo(48), lastAttempt: fenceJobsBHoursAgo(48), fullSyncAsked: fenceJobsBHoursAgo(0.1)}, true},
		// * Arm 4: not in error or syncing, the finer tables incomplete, no attempt for an hour, whatever the sync age.
		{"arm4_healthy_fresh_filling", fenceJobsBGSCState{status: "active", lastSynced: fenceJobsBHoursAgo(3), lastAttempt: fenceJobsBHoursAgo(3), fineIncomplete: true}, true},
		{"none_filling_attempted_lately", fenceJobsBGSCState{status: "active", lastSynced: fenceJobsBHoursAgo(0.25), lastAttempt: fenceJobsBHoursAgo(0.25), fineIncomplete: true}, false},
		{"none_filling_parked_exhausted", fenceJobsBGSCState{status: "error", retryCount: 5, lastAttempt: fenceJobsBHoursAgo(48), fineIncomplete: true}, false},
		// * Controls: no arm holds, so nothing is returned, the ordinary connection included.
		{"none_healthy_fresh", fenceJobsBGSCState{status: "active", lastSynced: fenceJobsBHoursAgo(1)}, false},
		{"none_parked_exhausted", fenceJobsBGSCState{status: "error", retryCount: 5, lastAttempt: fenceJobsBHoursAgo(48)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fenceJobsBSetGSCState(t, c, ordinary.ID, tc.state)
			fenceJobsBSetGSCState(t, c, demo.ID, tc.state)
			fenceJobsBCheck(t, "ListGSCConnectionsDueSync", fenceJobsBGSCSites(t, c.ListGSCConnectionsDueSync), ordinary.ID, demo.ID, tc.due)
		})
	}
}

// ListGSCConnectionsInError is the startup pass's force-retry list: status 'error' with retries left,
// whatever the backoff. It is one conjunction, so the fence is a plain AND.
func TestDemoFenceJobsBGSCInErrorSkipsTheDemoSite(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, ordinary.ID, orgID)
	demo := seedDemoSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, demo.ID, orgID)

	for _, tc := range []struct {
		name   string
		state  fenceJobsBGSCState
		listed bool
	}{
		{"error_retries_left", fenceJobsBGSCState{status: "error", retryCount: 1, lastAttempt: fenceJobsBHoursAgo(1)}, true},
		// * Inside its backoff, yet listed: the startup pass retries regardless of the timers.
		{"error_inside_the_backoff", fenceJobsBGSCState{status: "error", retryCount: 2, lastAttempt: fenceJobsBHoursAgo(0.01)}, true},
		{"none_error_exhausted", fenceJobsBGSCState{status: "error", retryCount: 5, lastAttempt: fenceJobsBHoursAgo(48)}, false},
		{"none_healthy", fenceJobsBGSCState{status: "active", lastSynced: fenceJobsBHoursAgo(48)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fenceJobsBSetGSCState(t, c, ordinary.ID, tc.state)
			fenceJobsBSetGSCState(t, c, demo.ID, tc.state)
			fenceJobsBCheck(t, "ListGSCConnectionsInError", fenceJobsBGSCSites(t, c.ListGSCConnectionsInError), ordinary.ID, demo.ID, tc.listed)
		})
	}
}

// MarkGSCConnectionsForFullSync is a plan change's way of asking every Search Console connection of the
// organization for a full re-sync, and its caller (triggerGSCFullResync) hands EVERY returned site id to
// the syncer's TriggerSync, which syncs it against Google at once, outside the due lists. So the demo
// site must neither be marked nor returned. The organization is this test's own, which is why the
// returned list can be compared whole.
func TestDemoFenceJobsBGSCFullSyncRequestSkipsTheDemoSite(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, ordinary.ID, orgID)
	// * A parked connection is not marked either (status != 'error'): the non-demo behaviour the fence must not move.
	parked := seedSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, parked.ID, orgID)
	fenceJobsBSetGSCState(t, c, parked.ID, fenceJobsBGSCState{status: "error", retryCount: 1, lastAttempt: fenceJobsBHoursAgo(1)})
	demo := seedDemoSite(t, c, orgID)
	fenceJobsBSeedGSC(t, c, demo.ID, orgID)

	for _, id := range []string{ordinary.ID, parked.ID, demo.ID} {
		if at := fenceJobsBGSCFullSyncAsked(t, c, id); at != nil {
			t.Fatalf("the seed left a full-sync request on %s: the assertions below would prove nothing", id)
		}
	}

	ids, err := c.MarkGSCConnectionsForFullSync(context.Background(), orgID)
	if err != nil {
		t.Fatalf("MarkGSCConnectionsForFullSync: %v", err)
	}
	if len(ids) != 1 || ids[0] != ordinary.ID {
		t.Errorf("MarkGSCConnectionsForFullSync returned %v, want only the ordinary site %s (the demo site %s must not be handed to TriggerSync)", ids, ordinary.ID, demo.ID)
	}

	if at := fenceJobsBGSCFullSyncAsked(t, c, ordinary.ID); at == nil {
		t.Error("the ordinary site's connection carries no full-sync request after the mark: a non-demo behaviour changed")
	}
	if at := fenceJobsBGSCFullSyncAsked(t, c, demo.ID); at != nil {
		t.Errorf("the demo site's connection was marked for a full sync (%v): a real pass would fail on its synthetic connection", *at)
	}
	if at := fenceJobsBGSCFullSyncAsked(t, c, parked.ID); at != nil {
		t.Errorf("a parked connection was marked for a full sync (%v): a non-demo behaviour changed", *at)
	}
}

// ---------- Bunny ----------

func fenceJobsBSetBunnyState(t *testing.T, c *Client, siteID, status string, lastSynced, fullSyncAsked fenceJobsBAgo) {
	t.Helper()
	res, err := c.getDB().Exec(`
		UPDATE bunny_connections
		   SET status = $2,
		       last_synced_at         = NOW() - ($3::float8 * INTERVAL '1 second'),
		       full_sync_requested_at = NOW() - ($4::float8 * INTERVAL '1 second')
		 WHERE site_id = $1`,
		siteID, status, lastSynced.arg(), fullSyncAsked.arg())
	if err != nil {
		t.Fatalf("set bunny connection state: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("set bunny connection state: updated %d rows for site %s, want 1", n, siteID)
	}
}

func fenceJobsBBunnySites(t *testing.T, c *Client) map[string]bool {
	t.Helper()
	conns, err := c.ListBunnyConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatalf("list bunny connections: %v", err)
	}
	ids := make(map[string]bool, len(conns))
	for _, conn := range conns {
		ids[conn.SiteID] = true
	}
	return ids
}

// ListBunnyConnectionsDueSync is two OR arms: (1) not in error and not synced for 3 hours, (2) a full sync
// requested, which deliberately includes a connection parked in 'error' (the recovery path). Each case puts
// both connections in a state that satisfies exactly one arm, so a fence that guards the last arm only
// still returns the demo site in case 1.
func TestDemoFenceJobsBBunnyDueSyncSkipsTheDemoSiteInEveryArm(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	seedBunnyConnection(t, c, ordinary.ID, orgID)
	demo := seedDemoSite(t, c, orgID)
	seedBunnyConnection(t, c, demo.ID, orgID)

	for _, tc := range []struct {
		name          string
		status        string
		lastSynced    fenceJobsBAgo
		fullSyncAsked fenceJobsBAgo
		due           bool // whether the ORDINARY connection is due in this state
	}{
		// * Arm 1: status is not 'error' and the last sync is NULL or older than 3 hours.
		{"arm1_healthy_stale", "active", fenceJobsBHoursAgo(6), fenceJobsBAgo{}, true},
		{"arm1_healthy_never_synced", "active", fenceJobsBAgo{}, fenceJobsBAgo{}, true},
		// * Arm 2: a full sync is requested, whatever the status and the sync age.
		{"arm2_parked_flagged", "error", fenceJobsBHoursAgo(1), fenceJobsBHoursAgo(0.1), true},
		{"arm2_healthy_fresh_flagged", "active", fenceJobsBHoursAgo(1), fenceJobsBHoursAgo(0.1), true},
		// * Controls: no arm holds, so nothing is returned, the ordinary connection included.
		{"none_healthy_fresh", "active", fenceJobsBHoursAgo(1), fenceJobsBAgo{}, false},
		{"none_parked_stale", "error", fenceJobsBHoursAgo(10), fenceJobsBAgo{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fenceJobsBSetBunnyState(t, c, ordinary.ID, tc.status, tc.lastSynced, tc.fullSyncAsked)
			fenceJobsBSetBunnyState(t, c, demo.ID, tc.status, tc.lastSynced, tc.fullSyncAsked)
			fenceJobsBCheck(t, "ListBunnyConnectionsDueSync", fenceJobsBBunnySites(t, c), ordinary.ID, demo.ID, tc.due)
		})
	}
}

// ---------- Bing ----------

func fenceJobsBSeedBing(t *testing.T, c *Client, siteID, orgID string) {
	t.Helper()
	conn := &BingConnection{SiteID: siteID, OrgID: orgID, SiteURL: "https://fence-jobs-b.example", EncryptedAPIKey: []byte("sealed")}
	if _, _, err := c.ConnectBingConnection(context.Background(), conn); err != nil {
		t.Fatalf("seed bing connection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM bing_connections WHERE site_id = $1`, siteID)
	})
}

func fenceJobsBSetBingState(t *testing.T, c *Client, siteID, status string, lastSynced fenceJobsBAgo) {
	t.Helper()
	res, err := c.getDB().Exec(`
		UPDATE bing_connections
		   SET status = $2,
		       last_synced_at = NOW() - ($3::float8 * INTERVAL '1 second')
		 WHERE site_id = $1`,
		siteID, status, lastSynced.arg())
	if err != nil {
		t.Fatalf("set bing connection state: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("set bing connection state: updated %d rows for site %s, want 1", n, siteID)
	}
}

func fenceJobsBBingSites(t *testing.T, c *Client) map[string]bool {
	t.Helper()
	conns, err := c.ListBingConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatalf("list bing connections: %v", err)
	}
	ids := make(map[string]bool, len(conns))
	for _, conn := range conns {
		ids[conn.SiteID] = true
	}
	return ids
}

// ListBingConnectionsDueSync is one conjunction (not in error AND never synced or older than 6 hours), so
// the fence is a plain AND; the two due states below are the two halves of its inner OR.
func TestDemoFenceJobsBBingDueSyncSkipsTheDemoSite(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	fenceJobsBSeedBing(t, c, ordinary.ID, orgID)
	demo := seedDemoSite(t, c, orgID)
	fenceJobsBSeedBing(t, c, demo.ID, orgID)

	for _, tc := range []struct {
		name       string
		status     string
		lastSynced fenceJobsBAgo
		due        bool // whether the ORDINARY connection is due in this state
	}{
		{"healthy_never_synced", "active", fenceJobsBAgo{}, true},
		{"healthy_stale", "active", fenceJobsBHoursAgo(12), true},
		// * Controls: not due, the ordinary connection included.
		{"none_healthy_fresh", "active", fenceJobsBHoursAgo(1), false},
		{"none_parked_stale", "error", fenceJobsBHoursAgo(12), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fenceJobsBSetBingState(t, c, ordinary.ID, tc.status, tc.lastSynced)
			fenceJobsBSetBingState(t, c, demo.ID, tc.status, tc.lastSynced)
			fenceJobsBCheck(t, "ListBingConnectionsDueSync", fenceJobsBBingSites(t, c), ordinary.ID, demo.ID, tc.due)
		})
	}
}
