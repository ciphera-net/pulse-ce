package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// "Connect again" (settings overhaul R31): ConnectGSCConnection and ConnectBunnyConnection replace the credential of
// a connected site and keep what Pulse fetched, when the property or pull zone is the one the site already holds. A
// different property or zone deletes the rows, because they are keyed by site and day only and would mix two sources
// on one chart. Until then both connect paths deleted every row of the site on each reconnect.
//
// The Search Console fixtures (seedSearchConsole, searchTables, countSiteRows, gscDueSiteIDs) are site_reset_test.go's.
// These tests are DB-backed: ci/selectors/test/integration/internal/database/connect-again.txt selects them.

// readGSCConn is the site's Search Console connection plus failure_kind, which GSCConnection does not carry.
func readGSCConn(t *testing.T, c *database.Client, siteID string) (*database.GSCConnection, *string) {
	t.Helper()
	conn, err := c.GetGSCConnection(context.Background(), siteID)
	if err != nil || conn == nil {
		t.Fatalf("GetGSCConnection: %v (nil=%v)", err, conn == nil)
	}
	var failureKind *string
	if err := c.DB().QueryRow(`SELECT failure_kind FROM gsc_connections WHERE site_id = $1`, siteID).Scan(&failureKind); err != nil {
		t.Fatalf("read gsc failure_kind: %v", err)
	}
	return conn, failureKind
}

// stopGSC parks the connection the way the syncer does when Google refuses the tokens on every retry: status 'error',
// failure_kind 'auth', retry_count at gsc.MaxRetries (5), which leaves it out of every due list.
func stopGSC(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	for i := 0; i < 5; i++ {
		if err := c.MarkGSCConnectionAuthFailed(context.Background(), siteID, "Google token refresh failed: invalid_grant"); err != nil {
			t.Fatalf("MarkGSCConnectionAuthFailed: %v", err)
		}
	}
	if gscDueSiteIDs(t, c)[siteID] {
		t.Fatal("a Search Console connection at its retry limit is due: the 'syncing resumes' assertions would prove nothing")
	}
}

// gscOverviewClicks is the Search page's headline clicks around searchSeedDay: 47 from gsc_daily while the daily
// watermark is stamped, 19 from gsc_data's legacy aggregation while it is not.
func gscOverviewClicks(t *testing.T, c *database.Client, siteID string) int {
	t.Helper()
	day := searchSeedDay()
	o, err := c.GetGSCOverview(context.Background(), siteID, day.AddDate(0, 0, -1), day.AddDate(0, 0, 1), day.AddDate(0, 0, -10), day.AddDate(0, 0, -5))
	if err != nil {
		t.Fatalf("GetGSCOverview: %v", err)
	}
	return o.TotalClicks
}

// The same property: new tokens, address and connector; every row, the watermark, created_at and last_synced_at
// kept; the stop cleared and a full sync requested, so the syncer picks it up and fills the days it was stopped.
//
// MUTATION CHECKS (06-11-2026, by hand, on this scenario against a disposable Postgres 16 with every migration
// applied): purging on ConnectAgain fails the row counts and the overview; dropping retry_count = 0, status = 'active'
// or failure_kind = NULL fails the stop assertion (not the due list: the full-sync request alone makes it due);
// dropping full_sync_requested_at fails the full-sync assertion and the due list; clearing the watermark fails the
// watermark assertion and the overview.
func TestConnectAgainGSCSamePropertyKeepsRowsAndClearsTheStop(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	seedSearchConsole(t, c, site.ID, orgID)
	stopGSC(t, c, site.ID)
	if got := gscOverviewClicks(t, c, site.ID); got != 47 {
		t.Fatalf("before connecting again the overview serves %d clicks, want gsc_daily's 47", got)
	}
	before, _ := readGSCConn(t, c, site.ID)
	if before.GSCDailyBackfilledAt == nil || before.LastSyncedAt == nil {
		t.Fatal("the fixture did not stamp the watermark and last_synced_at: their survival below would prove nothing")
	}

	connector := uuid.NewString()
	conn := &database.GSCConnection{
		SiteID: site.ID, OrgID: orgID, GoogleEmail: "again@example.com", GSCProperty: before.GSCProperty,
		EncryptedTokens: []byte("new tokens"), ConnectedByUserID: &connector,
	}
	outcome, previous, err := c.ConnectGSCConnection(ctx, site.Domain, conn)
	if err != nil {
		t.Fatalf("ConnectGSCConnection: %v", err)
	}
	if outcome != database.ConnectAgain || previous != before.GSCProperty {
		t.Fatalf("outcome %q, previous %q; want %q, %q", outcome, previous, database.ConnectAgain, before.GSCProperty)
	}

	for _, table := range searchTables {
		if n := countSiteRows(t, c, table, site.ID); n != 1 {
			t.Errorf("%s after connecting again to the same property = %d rows, want the 1 Pulse fetched", table, n)
		}
	}
	if got := gscOverviewClicks(t, c, site.ID); got != 47 {
		t.Errorf("after connecting again the overview serves %d clicks, want gsc_daily's 47 (watermark kept)", got)
	}

	after, failureKind := readGSCConn(t, c, site.ID)
	if after.ID != before.ID || conn.ID != before.ID {
		t.Errorf("connection id %q (returned %q), want the existing %q", after.ID, conn.ID, before.ID)
	}
	if !after.CreatedAt.Equal(before.CreatedAt) || !conn.CreatedAt.Equal(before.CreatedAt) {
		t.Errorf("created_at %v (returned %v), want the existing %v: the ready email is keyed on it", after.CreatedAt, conn.CreatedAt, before.CreatedAt)
	}
	if !sameInstant(after.LastSyncedAt, before.LastSyncedAt) {
		t.Errorf("last_synced_at %v, want the existing %v", after.LastSyncedAt, before.LastSyncedAt)
	}
	if !sameInstant(after.GSCDailyBackfilledAt, before.GSCDailyBackfilledAt) {
		t.Errorf("gsc_daily_backfilled_at %v, want the existing %v: the kept gsc_daily is this property's backfill", after.GSCDailyBackfilledAt, before.GSCDailyBackfilledAt)
	}
	if string(after.EncryptedTokens) != "new tokens" || after.GoogleEmail != "again@example.com" {
		t.Errorf("credential not replaced: tokens %q, email %q", after.EncryptedTokens, after.GoogleEmail)
	}
	if after.ConnectedByUserID == nil || *after.ConnectedByUserID != connector {
		t.Errorf("connected_by_user_id %v, want who signed in this time (%s)", after.ConnectedByUserID, connector)
	}
	if after.Status != "active" || conn.Status != "active" || after.ErrorMessage != nil || after.RetryCount != 0 || failureKind != nil {
		t.Errorf("the stop was not cleared: status %q, error %v, retry_count %d, failure_kind %v", after.Status, after.ErrorMessage, after.RetryCount, failureKind)
	}
	if after.FullSyncRequestedAt == nil {
		t.Error("full_sync_requested_at is NULL: an ordinary pass re-fetches 7 days, so the days the connection was stopped would stay missing")
	}
	if !gscDueSiteIDs(t, c)[site.ID] {
		t.Error("the connection is not due after connecting again: syncing does not resume")
	}
}

// A different property: the old property's rows go, in every table, and the connection starts over as a new one
// (watermark, last_synced_at and last_attempt_at NULL, created_at now, a full sync requested). Another site's rows are
// untouched.
//
// MUTATION CHECKS (06-11-2026, by hand, as above): dropping any one of the four deletes fails that table's count
// (gsc_data's also the overview); keeping the watermark fails only the watermark assertion (an emptied gsc_daily
// served as Google's totals reads 0 as well); keeping last_synced_at or last_attempt_at fails their assertion;
// dropping the full-sync request fails its assertion; keeping created_at fails the created_at assertion.
func TestConnectAgainGSCOtherPropertyStartsOver(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID, otherOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	other := dbtesting.SeedSite(t, c, otherOrg)
	seedSearchConsole(t, c, site.ID, orgID)
	seedSearchConsole(t, c, other.ID, otherOrg)
	stopGSC(t, c, site.ID)
	before, _ := readGSCConn(t, c, site.ID)

	conn := &database.GSCConnection{
		SiteID: site.ID, OrgID: orgID, GoogleEmail: "other-account@example.com", GSCProperty: "https://www.example.com/",
		EncryptedTokens: []byte("new tokens"),
	}
	outcome, previous, err := c.ConnectGSCConnection(ctx, site.Domain, conn)
	if err != nil {
		t.Fatalf("ConnectGSCConnection: %v", err)
	}
	if outcome != database.ConnectSwitched || previous != before.GSCProperty {
		t.Fatalf("outcome %q, previous %q; want %q, %q", outcome, previous, database.ConnectSwitched, before.GSCProperty)
	}

	for _, table := range searchTables {
		if n := countSiteRows(t, c, table, site.ID); n != 0 {
			t.Errorf("%s after switching property = %d rows, want 0: they are the old property's", table, n)
		}
		if n := countSiteRows(t, c, table, other.ID); n != 1 {
			t.Errorf("%s for ANOTHER site = %d rows after the switch, want 1 (untouched)", table, n)
		}
	}
	if got := gscOverviewClicks(t, c, site.ID); got != 0 {
		t.Errorf("after the switch the overview serves %d clicks, want 0", got)
	}

	after, failureKind := readGSCConn(t, c, site.ID)
	if after.GSCProperty != "https://www.example.com/" || string(after.EncryptedTokens) != "new tokens" {
		t.Errorf("property %q, tokens %q: not replaced", after.GSCProperty, after.EncryptedTokens)
	}
	if after.ConnectedByUserID != nil {
		t.Errorf("connected_by_user_id %q, want NULL: this sign-in carried no attributable user", *after.ConnectedByUserID)
	}
	if after.GSCDailyBackfilledAt != nil {
		t.Errorf("gsc_daily_backfilled_at %v, want NULL: the emptied gsc_daily is no backfill of the new property", *after.GSCDailyBackfilledAt)
	}
	if after.LastSyncedAt != nil || after.LastAttemptAt != nil {
		t.Errorf("last_synced_at %v, last_attempt_at %v; want both NULL for a new connection", after.LastSyncedAt, after.LastAttemptAt)
	}
	if after.FullSyncRequestedAt == nil {
		t.Error("full_sync_requested_at is NULL: a pass of the old property still running could then mark the new one synced")
	}
	if !after.CreatedAt.After(before.CreatedAt) || !conn.CreatedAt.Equal(after.CreatedAt) {
		t.Errorf("created_at %v (returned %v), want later than %v: a new property is a new connection with its own import", after.CreatedAt, conn.CreatedAt, before.CreatedAt)
	}
	if after.ID != before.ID {
		t.Errorf("connection id %q, want the existing row %q updated in place", after.ID, before.ID)
	}
	if after.Status != "active" || after.ErrorMessage != nil || after.RetryCount != 0 || failureKind != nil {
		t.Errorf("the stop was not cleared: status %q, error %v, retry_count %d, failure_kind %v", after.Status, after.ErrorMessage, after.RetryCount, failureKind)
	}
	if !gscDueSiteIDs(t, c)[site.ID] {
		t.Error("the switched connection is not due")
	}
	if otherAfter, _ := readGSCConn(t, c, other.ID); otherAfter.GSCDailyBackfilledAt == nil {
		t.Error("another site's daily watermark was cleared")
	}
}

// No connection, but rows (a user erasure severs the connection row and keeps them): nothing records their property,
// so the first connect deletes them, as the connect flow always did, and inserts a fresh connection.
func TestConnectAgainGSCFirstConnectDeletesRowsWithoutAConnection(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	seedSearchConsole(t, c, site.ID, orgID)
	if _, err := c.DB().Exec(`DELETE FROM gsc_connections WHERE site_id = $1`, site.ID); err != nil {
		t.Fatalf("drop the connection row: %v", err)
	}

	conn := &database.GSCConnection{
		SiteID: site.ID, OrgID: orgID, GoogleEmail: "first@example.com", GSCProperty: "sc-domain:example.com",
		EncryptedTokens: []byte("tokens"),
	}
	outcome, previous, err := c.ConnectGSCConnection(ctx, site.Domain, conn)
	if err != nil {
		t.Fatalf("ConnectGSCConnection: %v", err)
	}
	if outcome != database.ConnectNew || previous != "" {
		t.Fatalf("outcome %q, previous %q; want %q and none", outcome, previous, database.ConnectNew)
	}
	for _, table := range searchTables {
		if n := countSiteRows(t, c, table, site.ID); n != 0 {
			t.Errorf("%s after a first connect = %d rows, want 0", table, n)
		}
	}
	after, _ := readGSCConn(t, c, site.ID)
	if after.ID != conn.ID || conn.ID == "" || !after.CreatedAt.Equal(conn.CreatedAt) {
		t.Errorf("stored id %q / created_at %v, returned %q / %v", after.ID, after.CreatedAt, conn.ID, conn.CreatedAt)
	}
	if after.Status != "active" || after.LastSyncedAt != nil || after.GSCDailyBackfilledAt != nil || after.FullSyncRequestedAt != nil {
		t.Errorf("a new connection: status %q, last_synced_at %v, watermark %v, full sync %v; want active and three NULLs",
			after.Status, after.LastSyncedAt, after.GSCDailyBackfilledAt, after.FullSyncRequestedAt)
	}
	if !gscDueSiteIDs(t, c)[site.ID] {
		t.Error("a new connection is not due: its first pass is the full backfill")
	}
}

// bunnyConnState is what ConnectBunnyConnection may change on a bunny.net connection, read straight from the row.
type bunnyConnState struct {
	id, status, key, zoneName                  string
	zoneID                                     int64
	errorMessage, failureKind                  *string
	parkedAt, lastSynced, firstSynced, fullReq *time.Time
	createdAt                                  time.Time
}

func readBunnyConn(t *testing.T, c *database.Client, siteID string) bunnyConnState {
	t.Helper()
	var s bunnyConnState
	var key []byte
	if err := c.DB().QueryRow(`
		SELECT id, status, encrypted_api_key, pull_zone_name, pull_zone_id, error_message, failure_kind,
		       parked_at, last_synced_at, first_synced_at, full_sync_requested_at, created_at
		  FROM bunny_connections WHERE site_id = $1`, siteID,
	).Scan(&s.id, &s.status, &key, &s.zoneName, &s.zoneID, &s.errorMessage, &s.failureKind,
		&s.parkedAt, &s.lastSynced, &s.firstSynced, &s.fullReq, &s.createdAt); err != nil {
		t.Fatalf("read bunny connection: %v", err)
	}
	s.key = string(key)
	return s
}

func bunnyDueSiteIDs(t *testing.T, c *database.Client) map[string]bool {
	t.Helper()
	conns, err := c.ListBunnyConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	due := map[string]bool{}
	for _, conn := range conns {
		due[conn.SiteID] = true
	}
	return due
}

// seedParkedBunny connects bunny.net for a site through ConnectBunnyConnection (a first connect), stores one day,
// completes a pass four hours ago, then parks the connection as the syncer does when bunny.net rejects the key.
func seedParkedBunny(t *testing.T, c *database.Client, siteID, orgID string, zoneID int64) {
	t.Helper()
	ctx := context.Background()
	conn := &database.BunnyConnection{
		SiteID: siteID, OrgID: orgID, PullZoneID: zoneID, PullZoneName: "zone-before", EncryptedAPIKey: []byte("old key"),
	}
	outcome, _, err := c.ConnectBunnyConnection(ctx, conn)
	if err != nil || outcome != database.ConnectNew {
		t.Fatalf("first connect: outcome %q, err %v; want %q", outcome, err, database.ConnectNew)
	}
	if err := c.UpsertBunnyData(ctx, siteID, searchSeedDay(), 1000, 750, 40, 30, 1, 2, 0, 81.5); err != nil {
		t.Fatalf("UpsertBunnyData: %v", err)
	}
	if err := c.UpdateBunnyConnectionSynced(ctx, siteID, nil); err != nil {
		t.Fatalf("UpdateBunnyConnectionSynced: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE bunny_connections SET last_synced_at = NOW() - INTERVAL '4 hours' WHERE site_id = $1`, siteID); err != nil {
		t.Fatalf("age last_synced_at: %v", err)
	}
	if err := c.MarkBunnyConnectionParked(ctx, siteID, "Failed to fetch CDN statistics: invalid API key", true); err != nil {
		t.Fatalf("MarkBunnyConnectionParked: %v", err)
	}
	if bunnyDueSiteIDs(t, c)[siteID] {
		t.Fatal("a parked bunny.net connection is due: the 'syncing resumes' assertions would prove nothing")
	}
}

// The same pull zone: the new key and the zone's new name stored, the park cleared, a full sync requested, and every
// row, last_synced_at, first_synced_at and created_at kept. The request makes the connection due at once even when its
// last pass was minutes ago, so the sweep the connect triggers syncs it now (as Search Console's connect again does).
//
// MUTATION CHECKS (06-11-2026, by hand, on this scenario against a disposable Postgres 16 with every migration
// applied): purging on ConnectAgain fails the row count; dropping status = 'active' fails the park assertion;
// dropping parked_at = NULL or failure_kind = NULL fails the park assertion; resetting last_synced_at fails its
// assertion (it would also force a full backfill). (07-11-2026, the same way): dropping full_sync_requested_at = NOW()
// fails the full-sync assertion, the due list after a recent pass and the newer-request assertion.
func TestConnectAgainBunnySameZoneKeepsRowsAndUnparks(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	seedParkedBunny(t, c, site.ID, orgID, 515151)
	before := readBunnyConn(t, c, site.ID)
	if before.status != "error" || before.parkedAt == nil || before.lastSynced == nil || before.firstSynced == nil {
		t.Fatalf("fixture: status %q, parked_at %v, last_synced_at %v, first_synced_at %v", before.status, before.parkedAt, before.lastSynced, before.firstSynced)
	}

	conn := &database.BunnyConnection{
		SiteID: site.ID, OrgID: orgID, PullZoneID: 515151, PullZoneName: "zone-renamed", EncryptedAPIKey: []byte("new key"),
	}
	outcome, previous, err := c.ConnectBunnyConnection(ctx, conn)
	if err != nil {
		t.Fatalf("ConnectBunnyConnection: %v", err)
	}
	if outcome != database.ConnectAgain || previous != 515151 {
		t.Fatalf("outcome %q, previous zone %d; want %q, 515151", outcome, previous, database.ConnectAgain)
	}
	if n := countSiteRows(t, c, "bunny_data", site.ID); n != 1 {
		t.Errorf("bunny_data after connecting again to the same zone = %d rows, want the 1 Pulse fetched", n)
	}

	after := readBunnyConn(t, c, site.ID)
	if after.key != "new key" || after.zoneName != "zone-renamed" || after.zoneID != 515151 {
		t.Errorf("key %q, zone %d %q: want the new key and name on the same zone", after.key, after.zoneID, after.zoneName)
	}
	if after.status != "active" || conn.Status != "active" || after.errorMessage != nil || after.failureKind != nil || after.parkedAt != nil {
		t.Errorf("the park was not cleared: status %q, error %v, failure_kind %v, parked_at %v", after.status, after.errorMessage, after.failureKind, after.parkedAt)
	}
	if after.id != before.id || conn.ID != before.id || !after.createdAt.Equal(before.createdAt) || !conn.CreatedAt.Equal(before.createdAt) {
		t.Errorf("id %q / created_at %v (returned %q / %v), want the existing %q / %v", after.id, after.createdAt, conn.ID, conn.CreatedAt, before.id, before.createdAt)
	}
	if !sameInstant(after.lastSynced, before.lastSynced) || !sameInstant(after.firstSynced, before.firstSynced) {
		t.Errorf("last_synced_at %v -> %v, first_synced_at %v -> %v: both must be kept", before.lastSynced, after.lastSynced, before.firstSynced, after.firstSynced)
	}
	if after.fullReq == nil {
		t.Error("full_sync_requested_at is NULL: connecting again must request a full sync, which makes it due at once")
	}
	if !bunnyDueSiteIDs(t, c)[site.ID] {
		t.Error("the connection is not due after connecting again: syncing does not resume")
	}

	// A connection whose last pass was minutes ago (a key replaced before the old one stopped working) is due at once
	// too: the request, not the 3-hour window, is what makes it due.
	if err := c.UpdateBunnyConnectionSynced(ctx, site.ID, after.fullReq); err != nil {
		t.Fatalf("UpdateBunnyConnectionSynced: %v", err)
	}
	if synced := readBunnyConn(t, c, site.ID); synced.fullReq != nil || bunnyDueSiteIDs(t, c)[site.ID] {
		t.Fatalf("fixture: after a pass that served the request, full sync %v, due %v; want none and not due", synced.fullReq, bunnyDueSiteIDs(t, c)[site.ID])
	}
	connectAgain := func(key string) {
		t.Helper()
		if outcome, _, err := c.ConnectBunnyConnection(ctx, &database.BunnyConnection{
			SiteID: site.ID, OrgID: orgID, PullZoneID: 515151, PullZoneName: "zone-renamed", EncryptedAPIKey: []byte(key),
		}); err != nil || outcome != database.ConnectAgain {
			t.Fatalf("connect again: outcome %q, err %v", outcome, err)
		}
	}
	connectAgain("newer key")
	if got := readBunnyConn(t, c, site.ID).fullReq; got == nil {
		t.Error("connecting again minutes after a pass requested no full sync")
	}
	if !bunnyDueSiteIDs(t, c)[site.ID] {
		t.Error("connecting again minutes after a pass left the connection not due: it would wait for the 3-hour window")
	}

	// A request already pending (a CDN reset, the operator recipe) is replaced by a newer one, which a pass that read
	// the old request cannot clear.
	requested := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if _, err := c.DB().Exec(`UPDATE bunny_connections SET full_sync_requested_at = $2 WHERE site_id = $1`, site.ID, requested); err != nil {
		t.Fatalf("request a full sync: %v", err)
	}
	connectAgain("newest key")
	if got := readBunnyConn(t, c, site.ID).fullReq; got == nil || !got.After(requested) {
		t.Errorf("full sync %v after connecting again over a request from %v: want a newer request", got, requested)
	}
}

// A different pull zone: the old zone's rows go and the connection starts over (last_synced_at and first_synced_at
// NULL, created_at now, a full sync requested). Another site's rows are untouched.
//
// MUTATION CHECKS (06-11-2026, by hand, as above): dropping the delete fails the row count (and the first-connect
// test's); keeping last_synced_at or first_synced_at fails their assertion; dropping full_sync_requested_at = NOW()
// fails its assertion; keeping created_at fails the created_at assertion.
func TestConnectAgainBunnyOtherZoneStartsOver(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID, otherOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	other := dbtesting.SeedSite(t, c, otherOrg)
	seedParkedBunny(t, c, site.ID, orgID, 616161)
	seedParkedBunny(t, c, other.ID, otherOrg, 717171)
	before := readBunnyConn(t, c, site.ID)

	conn := &database.BunnyConnection{
		SiteID: site.ID, OrgID: orgID, PullZoneID: 626262, PullZoneName: "zone-other", EncryptedAPIKey: []byte("new key"),
	}
	outcome, previous, err := c.ConnectBunnyConnection(ctx, conn)
	if err != nil {
		t.Fatalf("ConnectBunnyConnection: %v", err)
	}
	if outcome != database.ConnectSwitched || previous != 616161 {
		t.Fatalf("outcome %q, previous zone %d; want %q, 616161", outcome, previous, database.ConnectSwitched)
	}
	if n := countSiteRows(t, c, "bunny_data", site.ID); n != 0 {
		t.Errorf("bunny_data after switching zone = %d rows, want 0: they are the old zone's", n)
	}
	if n := countSiteRows(t, c, "bunny_data", other.ID); n != 1 {
		t.Errorf("bunny_data for ANOTHER site = %d rows after the switch, want 1 (untouched)", n)
	}

	after := readBunnyConn(t, c, site.ID)
	if after.zoneID != 626262 || after.zoneName != "zone-other" || after.key != "new key" {
		t.Errorf("zone %d %q, key %q: not replaced", after.zoneID, after.zoneName, after.key)
	}
	if after.lastSynced != nil || after.firstSynced != nil {
		t.Errorf("last_synced_at %v, first_synced_at %v; want both NULL for a new connection", after.lastSynced, after.firstSynced)
	}
	if after.fullReq == nil {
		t.Error("full_sync_requested_at is NULL: a pass of the old zone still running could then mark the new one synced")
	}
	if !after.createdAt.After(before.createdAt) || !conn.CreatedAt.Equal(after.createdAt) {
		t.Errorf("created_at %v (returned %v), want later than %v: a new zone is a new connection", after.createdAt, conn.CreatedAt, before.createdAt)
	}
	if after.status != "active" || after.errorMessage != nil || after.failureKind != nil || after.parkedAt != nil {
		t.Errorf("the park was not cleared: status %q, error %v, failure_kind %v, parked_at %v", after.status, after.errorMessage, after.failureKind, after.parkedAt)
	}
	if !bunnyDueSiteIDs(t, c)[site.ID] {
		t.Error("the switched connection is not due")
	}
	if otherAfter := readBunnyConn(t, c, other.ID); otherAfter.zoneID != 717171 || otherAfter.status != "error" {
		t.Errorf("another site's connection changed: zone %d, status %q", otherAfter.zoneID, otherAfter.status)
	}
}

// No connection, but rows: nothing records their zone, so the first connect deletes them, as the connect flow always
// did, and inserts a fresh connection due for its full backfill.
func TestConnectAgainBunnyFirstConnectDeletesRowsWithoutAConnection(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	if err := c.UpsertBunnyData(ctx, site.ID, searchSeedDay(), 1000, 750, 40, 30, 1, 2, 0, 81.5); err != nil {
		t.Fatalf("UpsertBunnyData: %v", err)
	}

	conn := &database.BunnyConnection{
		SiteID: site.ID, OrgID: orgID, PullZoneID: 818181, PullZoneName: "zone", EncryptedAPIKey: []byte("key"),
	}
	outcome, previous, err := c.ConnectBunnyConnection(ctx, conn)
	if err != nil {
		t.Fatalf("ConnectBunnyConnection: %v", err)
	}
	if outcome != database.ConnectNew || previous != 0 {
		t.Fatalf("outcome %q, previous zone %d; want %q and none", outcome, previous, database.ConnectNew)
	}
	if n := countSiteRows(t, c, "bunny_data", site.ID); n != 0 {
		t.Errorf("bunny_data after a first connect = %d rows, want 0", n)
	}
	after := readBunnyConn(t, c, site.ID)
	if after.id != conn.ID || conn.ID == "" || !after.createdAt.Equal(conn.CreatedAt) {
		t.Errorf("stored id %q / created_at %v, returned %q / %v", after.id, after.createdAt, conn.ID, conn.CreatedAt)
	}
	if after.status != "active" || after.lastSynced != nil || after.fullReq != nil {
		t.Errorf("a new connection: status %q, last_synced_at %v, full sync %v; want active and two NULLs", after.status, after.lastSynced, after.fullReq)
	}
	if !bunnyDueSiteIDs(t, c)[site.ID] {
		t.Error("a new connection is not due: its first pass is the full backfill")
	}
}

// bingConnState is what ConnectBingConnection may change on a Bing connection, read straight from the row.
type bingConnState struct {
	id, status, key, siteURL             string
	retryCount                           int
	errorMessage, failureKind            *string
	lastSynced, lastAttempt, firstSynced *time.Time
	createdAt                            time.Time
}

func readBingConn(t *testing.T, c *database.Client, siteID string) bingConnState {
	t.Helper()
	var s bingConnState
	var key []byte
	if err := c.DB().QueryRow(`
		SELECT id, status, encrypted_api_key, site_url, retry_count, error_message, failure_kind,
		       last_synced_at, last_attempt_at, first_synced_at, created_at
		  FROM bing_connections WHERE site_id = $1`, siteID,
	).Scan(&s.id, &s.status, &key, &s.siteURL, &s.retryCount, &s.errorMessage, &s.failureKind,
		&s.lastSynced, &s.lastAttempt, &s.firstSynced, &s.createdAt); err != nil {
		t.Fatalf("read bing connection: %v", err)
	}
	s.key = string(key)
	return s
}

// seedStoppedBing connects Bing for a site (a first connect), stores two days, completes a pass seven hours ago (past
// the six-hour cadence), then stops the connection as the syncer does when Bing rejects the key: status 'error' at the
// retry limit, which no due list reaches.
func seedStoppedBing(t *testing.T, c *database.Client, siteID, orgID, siteURL string) {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM bing_daily WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM bing_connections WHERE site_id = $1`, siteID)
	})
	conn := &database.BingConnection{SiteID: siteID, OrgID: orgID, SiteURL: siteURL, EncryptedAPIKey: []byte("old key")}
	outcome, previous, err := c.ConnectBingConnection(ctx, conn)
	if err != nil || outcome != database.ConnectNew || previous != "" {
		t.Fatalf("first connect: outcome %q, previous %q, err %v; want %q and none", outcome, previous, err, database.ConnectNew)
	}
	for _, day := range []time.Time{searchSeedDay(), searchSeedDay().AddDate(0, 0, -1)} {
		if err := c.UpsertBingDaily(ctx, siteID, day, 12, 340); err != nil {
			t.Fatalf("UpsertBingDaily: %v", err)
		}
	}
	if err := c.UpdateBingConnectionSynced(ctx, siteID); err != nil {
		t.Fatalf("UpdateBingConnectionSynced: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE bing_connections SET last_synced_at = NOW() - INTERVAL '7 hours' WHERE site_id = $1`, siteID); err != nil {
		t.Fatalf("age last_synced_at: %v", err)
	}
	if _, err := c.MarkBingSyncFailed(ctx, siteID, "Bing rejected the API key.", false, true); err != nil {
		t.Fatalf("MarkBingSyncFailed: %v", err)
	}
	if bingDueSiteIDs(t, c)[siteID] {
		t.Fatal("a stopped Bing connection is due: the 'syncing resumes' assertions would prove nothing")
	}
}

// The same property: the new key stored, the stop cleared (so the connection is due again, its last pass being seven
// hours old), and every row, last_synced_at, last_attempt_at, first_synced_at and created_at kept, so the "data is in
// Pulse" email, keyed on created_at, is not sent again. Until then Bing's reconnect reset created_at and
// first_synced_at, and the next sync announced the same data a second time.
//
// MUTATION CHECKS (07-11-2026, by hand, on this scenario against a disposable Postgres 16 with every migration
// applied): purging on ConnectAgain fails the row count; dropping status = 'active' or retry_count = 0 fails the stop
// assertion and the due list; dropping error_message = NULL or failure_kind = NULL fails the stop assertion;
// resetting created_at or first_synced_at fails their assertion.
func TestConnectAgainBingSamePropertyKeepsRowsAndClearsTheStop(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	seedStoppedBing(t, c, site.ID, orgID, "https://www.example.com/")
	before := readBingConn(t, c, site.ID)
	if before.status != "error" || before.retryCount != database.BingMaxRetries || before.firstSynced == nil || before.lastAttempt == nil {
		t.Fatalf("fixture: status %q, retries %d, first_synced_at %v, last_attempt_at %v", before.status, before.retryCount, before.firstSynced, before.lastAttempt)
	}

	conn := &database.BingConnection{SiteID: site.ID, OrgID: orgID, SiteURL: "https://www.example.com/", EncryptedAPIKey: []byte("new key")}
	outcome, previous, err := c.ConnectBingConnection(ctx, conn)
	if err != nil {
		t.Fatalf("ConnectBingConnection: %v", err)
	}
	if outcome != database.ConnectAgain || previous != "https://www.example.com/" {
		t.Fatalf("outcome %q, previous property %q; want %q on the same property", outcome, previous, database.ConnectAgain)
	}
	if n := countSiteRows(t, c, "bing_daily", site.ID); n != 2 {
		t.Errorf("bing_daily after connecting again to the same property = %d rows, want the 2 Pulse fetched", n)
	}

	after := readBingConn(t, c, site.ID)
	if after.key != "new key" || after.siteURL != "https://www.example.com/" {
		t.Errorf("key %q on %q: want the new key on the same property", after.key, after.siteURL)
	}
	if after.status != "active" || conn.Status != "active" || after.retryCount != 0 || after.errorMessage != nil || after.failureKind != nil {
		t.Errorf("the stop was not cleared: status %q, retries %d, error %v, failure_kind %v", after.status, after.retryCount, after.errorMessage, after.failureKind)
	}
	if after.id != before.id || conn.ID != before.id || !after.createdAt.Equal(before.createdAt) || !conn.CreatedAt.Equal(before.createdAt) {
		t.Errorf("id %q / created_at %v (returned %q / %v), want the existing %q / %v", after.id, after.createdAt, conn.ID, conn.CreatedAt, before.id, before.createdAt)
	}
	if !sameInstant(after.firstSynced, before.firstSynced) || !sameInstant(after.lastSynced, before.lastSynced) || !sameInstant(after.lastAttempt, before.lastAttempt) {
		t.Errorf("first_synced_at %v -> %v, last_synced_at %v -> %v, last_attempt_at %v -> %v: all must be kept",
			before.firstSynced, after.firstSynced, before.lastSynced, after.lastSynced, before.lastAttempt, after.lastAttempt)
	}
	if !bingDueSiteIDs(t, c)[site.ID] {
		t.Error("the connection is not due after connecting again: syncing does not resume")
	}
}

// A different property: the old property's rows go, as a Bing reset deletes them, and the connection starts over as a
// new one (last_synced_at, last_attempt_at and first_synced_at NULL, created_at now), due at once. Another site's rows
// and connection are untouched.
//
// MUTATION CHECKS (07-11-2026, by hand, as above): dropping the delete fails the row count (and the first-connect
// test's); keeping last_synced_at, last_attempt_at or first_synced_at fails their assertion; keeping created_at fails
// the created_at assertion; keeping site_url fails the property assertion.
func TestConnectAgainBingOtherPropertyStartsOver(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID, otherOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	other := dbtesting.SeedSite(t, c, otherOrg)
	seedStoppedBing(t, c, site.ID, orgID, "http://example.com/")
	seedStoppedBing(t, c, other.ID, otherOrg, "https://other.example/")
	before := readBingConn(t, c, site.ID)

	conn := &database.BingConnection{SiteID: site.ID, OrgID: orgID, SiteURL: "https://example.com/", EncryptedAPIKey: []byte("new key")}
	outcome, previous, err := c.ConnectBingConnection(ctx, conn)
	if err != nil {
		t.Fatalf("ConnectBingConnection: %v", err)
	}
	if outcome != database.ConnectSwitched || previous != "http://example.com/" {
		t.Fatalf("outcome %q, previous property %q; want %q from http://example.com/", outcome, previous, database.ConnectSwitched)
	}
	if n := countSiteRows(t, c, "bing_daily", site.ID); n != 0 {
		t.Errorf("bing_daily after switching property = %d rows, want 0: they are the old property's", n)
	}
	if n := countSiteRows(t, c, "bing_daily", other.ID); n != 2 {
		t.Errorf("bing_daily for ANOTHER site = %d rows after the switch, want 2 (untouched)", n)
	}

	after := readBingConn(t, c, site.ID)
	if after.siteURL != "https://example.com/" || after.key != "new key" {
		t.Errorf("property %q, key %q: not replaced", after.siteURL, after.key)
	}
	if after.lastSynced != nil || after.lastAttempt != nil || after.firstSynced != nil {
		t.Errorf("last_synced_at %v, last_attempt_at %v, first_synced_at %v; want all NULL for a new connection", after.lastSynced, after.lastAttempt, after.firstSynced)
	}
	if !after.createdAt.After(before.createdAt) || !conn.CreatedAt.Equal(after.createdAt) {
		t.Errorf("created_at %v (returned %v), want later than %v: another property is a new connection", after.createdAt, conn.CreatedAt, before.createdAt)
	}
	if after.status != "active" || after.retryCount != 0 || after.errorMessage != nil || after.failureKind != nil {
		t.Errorf("the stop was not cleared: status %q, retries %d, error %v, failure_kind %v", after.status, after.retryCount, after.errorMessage, after.failureKind)
	}
	if !bingDueSiteIDs(t, c)[site.ID] {
		t.Error("the switched connection is not due")
	}
	if otherAfter := readBingConn(t, c, other.ID); otherAfter.siteURL != "https://other.example/" || otherAfter.status != "error" {
		t.Errorf("another site's connection changed: property %q, status %q", otherAfter.siteURL, otherAfter.status)
	}
}

// No connection, but rows: nothing records their property, so the first connect deletes them, as Search Console's and
// bunny.net's do, and inserts a connection due for its first sync.
func TestConnectAgainBingFirstConnectDeletesRowsWithoutAConnection(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM bing_daily WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM bing_connections WHERE site_id = $1`, site.ID)
	})
	if err := c.UpsertBingDaily(ctx, site.ID, searchSeedDay(), 12, 340); err != nil {
		t.Fatalf("UpsertBingDaily: %v", err)
	}

	conn := &database.BingConnection{SiteID: site.ID, OrgID: orgID, SiteURL: "https://example.com/", EncryptedAPIKey: []byte("key")}
	outcome, previous, err := c.ConnectBingConnection(ctx, conn)
	if err != nil {
		t.Fatalf("ConnectBingConnection: %v", err)
	}
	if outcome != database.ConnectNew || previous != "" {
		t.Fatalf("outcome %q, previous property %q; want %q and none", outcome, previous, database.ConnectNew)
	}
	if n := countSiteRows(t, c, "bing_daily", site.ID); n != 0 {
		t.Errorf("bing_daily after a first connect = %d rows, want 0", n)
	}
	after := readBingConn(t, c, site.ID)
	if after.id != conn.ID || conn.ID == "" || !after.createdAt.Equal(conn.CreatedAt) {
		t.Errorf("stored id %q / created_at %v, returned %q / %v", after.id, after.createdAt, conn.ID, conn.CreatedAt)
	}
	if after.status != "active" || after.lastSynced != nil || after.firstSynced != nil {
		t.Errorf("a new connection: status %q, last_synced_at %v, first_synced_at %v; want active and two NULLs", after.status, after.lastSynced, after.firstSynced)
	}
	if !bingDueSiteIDs(t, c)[site.ID] {
		t.Error("a new connection is not due: its first pass is the whole import")
	}
}
