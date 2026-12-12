package database_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * The site connections (migration 318, the WordPress plugin's "Connect to Pulse"). What holds them is in SQL (the
// * advisory lock and the cap, the CHECKs, the cascade, the join that refuses a site in the bin), so only a real
// * Postgres can test it. DB-backed: self-skips without TEST_DATABASE_URL.

func newStatusHash(t *testing.T) []byte {
	t.Helper()
	_, hash, err := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func connect(t *testing.T, c *database.Client, siteID, approver string) (*database.SiteConnection, []byte, []string) {
	t.Helper()
	hash := newStatusHash(t)
	sc, replaced, err := c.CreateSiteConnection(context.Background(), database.NewSiteConnection{
		Platform: database.SiteConnectionWordPress, SiteID: siteID, ApprovedBy: approver, Host: "example.com",
		PluginVersion: "1.5.0", TokenHash: hash,
	}, database.MaxLiveSiteConnections)
	if err != nil {
		t.Fatalf("CreateSiteConnection: %v", err)
	}
	return sc, hash, replaced
}

func liveCount(t *testing.T, c *database.Client, siteID string) int {
	t.Helper()
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM site_connections WHERE site_id = $1 AND revoked_at IS NULL`, siteID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The eleventh live connection of a site revokes the oldest ('replaced'), never the new one, and the ids it revoked
// come back for the audit rows.
//
// MUST FAIL ON: the cap keeping 11; the new row counted among the ones that may be revoked; no reason written.
func TestSiteConnections_TheEleventhRevokesTheOldest(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	approver := uuid.NewString()

	var ids []string
	for i := 0; i < database.MaxLiveSiteConnections; i++ {
		sc, _, replaced := connect(t, c, site.ID, approver)
		if len(replaced) != 0 {
			t.Fatalf("connection %d replaced %v below the cap", i+1, replaced)
		}
		if sc.Platform != "wordpress" || sc.SiteID != site.ID || sc.Host != "example.com" || sc.RevokedAt != nil ||
			sc.ApprovedBy == nil || *sc.ApprovedBy != approver || sc.PluginVersion == nil || *sc.PluginVersion != "1.5.0" {
			t.Fatalf("stored %+v", sc)
		}
		ids = append(ids, sc.ID)
		// * created_at is the transaction's start: keep the rows' order unambiguous.
		time.Sleep(2 * time.Millisecond)
	}
	eleventh, _, replaced := connect(t, c, site.ID, approver)
	if len(replaced) != 1 || replaced[0] != ids[0] {
		t.Fatalf("the eleventh replaced %v, want the oldest [%s]", replaced, ids[0])
	}
	if n := liveCount(t, c, site.ID); n != database.MaxLiveSiteConnections {
		t.Errorf("%d live, want %d", n, database.MaxLiveSiteConnections)
	}
	var reason string
	if err := c.DB().QueryRow(`SELECT revoked_reason FROM site_connections WHERE id = $1`, ids[0]).Scan(&reason); err != nil || reason != "replaced" {
		t.Errorf("the oldest's reason is %q (%v), want replaced", reason, err)
	}
	live, err := c.ListLiveSiteConnections(context.Background(), site.ID)
	if err != nil || len(live) != database.MaxLiveSiteConnections || live[0].ID != eleventh.ID {
		t.Fatalf("live list %d rows (%v), newest first must be the eleventh", len(live), err)
	}

	// * Another site's connections are not counted: its first connection replaces nothing.
	other := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, _, replaced := connect(t, c, other.ID, approver); len(replaced) != 0 {
		t.Errorf("another site's first connection replaced %v", replaced)
	}
}

// Connections made together never leave more than the cap live: the advisory lock serialises them.
func TestSiteConnections_TheCapHoldsUnderConcurrency(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	var wg sync.WaitGroup
	errs := make(chan error, 25)
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := c.CreateSiteConnection(context.Background(), database.NewSiteConnection{
				Platform: database.SiteConnectionWordPress, SiteID: site.ID, Host: "example.com",
				TokenHash: newStatusHash(t),
			}, database.MaxLiveSiteConnections)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("CreateSiteConnection: %v", err)
		}
	}
	if n := liveCount(t, c, site.ID); n != database.MaxLiveSiteConnections {
		t.Errorf("%d live after 25 at once, want exactly %d", n, database.MaxLiveSiteConnections)
	}
}

// A status token resolves only while its connection is live AND its site is not in the bin; every other case is the
// same ErrSiteConnectionNotFound (the route answers them alike).
func TestSiteConnections_TheTokenResolvesOnlyWhileLive(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	sc, hash, _ := connect(t, c, site.ID, uuid.NewString())

	got, err := c.GetLiveSiteConnectionByTokenHash(ctx, hash)
	if err != nil || got.ConnectionID != sc.ID || got.SiteID != site.ID || got.FirstEventAt != nil {
		t.Fatalf("live token: %+v %v", got, err)
	}
	if _, err := c.GetLiveSiteConnectionByTokenHash(ctx, newStatusHash(t)); !errors.Is(err, database.ErrSiteConnectionNotFound) {
		t.Errorf("unknown token: %v", err)
	}

	// * The site waits to be deleted: refused, and back once it is restored.
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetLiveSiteConnectionByTokenHash(ctx, hash); !errors.Is(err, database.ErrSiteConnectionNotFound) {
		t.Errorf("site in the bin: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NULL WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetLiveSiteConnectionByTokenHash(ctx, hash); err != nil {
		t.Errorf("site restored: %v", err)
	}

	// * Revoked by its token: answered with its site's team and address, and refused from then on.
	r, err := c.RevokeSiteConnectionByTokenHash(ctx, hash, database.SiteConnectionRevokedByPlugin)
	if err != nil || r == nil || r.ID != sc.ID || r.SiteID != site.ID || r.OrganizationID != *site.OrganizationID ||
		r.Reason != "plugin" || !strings.HasPrefix(r.Domain, "test-") {
		t.Fatalf("revoke: %+v %v", r, err)
	}
	if _, err := c.GetLiveSiteConnectionByTokenHash(ctx, hash); !errors.Is(err, database.ErrSiteConnectionNotFound) {
		t.Errorf("revoked token: %v", err)
	}
	// * A second revoke is a no-op, not an error (RFC 7009).
	if r, err := c.RevokeSiteConnectionByTokenHash(ctx, hash, database.SiteConnectionRevokedByPlugin); r != nil || err != nil {
		t.Errorf("second revoke: %+v %v", r, err)
	}
}

// Ending a connection from Pulse needs its own site: another site's connection id is not found and stays live.
func TestSiteConnections_RevokeNeedsTheSite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	mine, theirs := dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	sc, hash, _ := connect(t, c, theirs.ID, "")

	if _, err := c.RevokeSiteConnection(ctx, mine.ID, sc.ID, database.SiteConnectionRevokedByUser); !errors.Is(err, database.ErrSiteConnectionNotFound) {
		t.Fatalf("another site's connection: %v", err)
	}
	if _, err := c.GetLiveSiteConnectionByTokenHash(ctx, hash); err != nil {
		t.Fatalf("the connection was ended through another site: %v", err)
	}
	r, err := c.RevokeSiteConnection(ctx, theirs.ID, sc.ID, database.SiteConnectionRevokedByUser)
	if err != nil || r.Reason != "user" {
		t.Fatalf("own site: %+v %v", r, err)
	}
	if _, err := c.RevokeSiteConnection(ctx, theirs.ID, sc.ID, database.SiteConnectionRevokedByUser); !errors.Is(err, database.ErrSiteConnectionNotFound) {
		t.Errorf("already ended: %v", err)
	}
	if r, err := c.RevokeSiteConnectionByID(ctx, sc.ID, database.SiteConnectionRevokedCodeReplay); r != nil || err != nil {
		t.Errorf("by id when already ended: %+v %v", r, err)
	}
	if live, err := c.ListLiveSiteConnections(ctx, theirs.ID); err != nil || len(live) != 0 {
		t.Errorf("live after the revoke: %d (%v)", len(live), err)
	}
}

// last_used_at moves at most once an hour.
func TestSiteConnections_TouchAtMostHourly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	sc, _, _ := connect(t, c, site.ID, "")

	if wrote, err := c.TouchSiteConnection(ctx, sc.ID); err != nil || !wrote {
		t.Fatalf("first touch: %v %v", wrote, err)
	}
	if wrote, err := c.TouchSiteConnection(ctx, sc.ID); err != nil || wrote {
		t.Fatalf("second touch within the hour wrote: %v %v", wrote, err)
	}
	if _, err := c.DB().Exec(`UPDATE site_connections SET last_used_at = NOW() - interval '61 minutes' WHERE id = $1`, sc.ID); err != nil {
		t.Fatal(err)
	}
	if wrote, err := c.TouchSiteConnection(ctx, sc.ID); err != nil || !wrote {
		t.Fatalf("touch after an hour: %v %v", wrote, err)
	}
}

// The daily purge deletes a connection 30 days after it was revoked, never a live one, never a recent one.
func TestSiteConnections_PurgeKeepsLiveAndRecent(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	live, _, _ := connect(t, c, site.ID, "")
	recent, recentHash, _ := connect(t, c, site.ID, "")
	old, oldHash, _ := connect(t, c, site.ID, "")
	for _, h := range [][]byte{recentHash, oldHash} {
		if _, err := c.RevokeSiteConnectionByTokenHash(ctx, h, database.SiteConnectionRevokedByPlugin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DB().Exec(`UPDATE site_connections SET revoked_at = NOW() - interval '31 days', created_at = NOW() - interval '40 days' WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE site_connections SET revoked_at = NOW() - interval '29 days' WHERE id = $1`, recent.ID); err != nil {
		t.Fatal(err)
	}
	n, err := c.PurgeRevokedSiteConnections(ctx, time.Now().Add(-database.SiteConnectionRetention))
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := c.DB().Query(`SELECT id::text FROM site_connections WHERE site_id = $1 ORDER BY created_at`, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	has := map[string]bool{}
	for _, id := range left {
		has[id] = true
	}
	if n < 1 || has[old.ID] || !has[live.ID] || !has[recent.ID] {
		t.Errorf("purged %d; left %v: want the old revoked one gone, the live and the recent one kept", n, left)
	}
}

// Erasing a person forgets them as an approver; the connection stays live (it is the site's).
func TestSiteConnections_EraseForgetsTheApproverOnly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	person, other := uuid.NewString(), uuid.NewString()
	mine, hash, _ := connect(t, c, site.ID, person)
	theirs, _, _ := connect(t, c, site.ID, other)

	n, err := c.EraseSiteConnectionApprovers(ctx, person)
	if err != nil || n != 1 {
		t.Fatalf("erase: %d %v", n, err)
	}
	var approver *string
	if err := c.DB().QueryRow(`SELECT approved_by::text FROM site_connections WHERE id = $1`, mine.ID).Scan(&approver); err != nil || approver != nil {
		t.Errorf("approved_by after the erase: %v (%v)", approver, err)
	}
	if err := c.DB().QueryRow(`SELECT approved_by::text FROM site_connections WHERE id = $1`, theirs.ID).Scan(&approver); err != nil || approver == nil || *approver != other {
		t.Errorf("another person's approval was touched: %v (%v)", approver, err)
	}
	if _, err := c.GetLiveSiteConnectionByTokenHash(ctx, hash); err != nil {
		t.Errorf("the connection did not stay live: %v", err)
	}
	if n, err := c.EraseSiteConnectionApprovers(ctx, person); err != nil || n != 0 {
		t.Errorf("a second erase: %d %v, want a no-op", n, err)
	}
}

// What the schema refuses on its own, whatever code writes the rows; and the site's deletion takes its connections.
func TestSiteConnections_TheSchemaHoldsItsRules(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	insert := func(platform, host string, hash []byte, version, reason any, revoked bool) error {
		_, err := c.DB().Exec(`
			INSERT INTO site_connections (platform, site_id, host, token_hash, plugin_version, revoked_reason, revoked_at)
			VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $7::boolean THEN NOW() END)`,
			platform, site.ID, host, hash, version, reason, revoked)
		return err
	}
	good := newStatusHash(t)
	refused := map[string]error{
		"a platform outside the vocabulary": insert("joomla", "example.com", newStatusHash(t), nil, nil, false),
		"an empty host":                     insert("wordpress", "", newStatusHash(t), nil, nil, false),
		"a host of 254 bytes":               insert("wordpress", strings.Repeat("a", 254), newStatusHash(t), nil, nil, false),
		"a hash that is not 32 bytes":       insert("wordpress", "example.com", []byte("short"), nil, nil, false),
		"a version of another shape":        insert("wordpress", "example.com", newStatusHash(t), "1.5.0-beta", nil, false),
		"a reason outside the vocabulary":   insert("wordpress", "example.com", newStatusHash(t), nil, "lost", true),
		"revoked without a reason":          insert("wordpress", "example.com", newStatusHash(t), nil, nil, true),
		"a reason without being revoked":    insert("wordpress", "example.com", newStatusHash(t), nil, "user", false),
	}
	for what, err := range refused {
		if err == nil {
			t.Errorf("%s was stored", what)
		}
	}
	if err := insert("wordpress", "example.com", good, "1.5.0", nil, false); err != nil {
		t.Fatalf("a good row: %v", err)
	}
	if err := insert("wordpress", "example.com", good, nil, nil, false); err == nil {
		t.Error("a second row with the same token hash was stored")
	}
	if _, err := c.DB().Exec(`DELETE FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM site_connections WHERE site_id = $1`, site.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d connections outlived their site (%v)", n, err)
	}
}
