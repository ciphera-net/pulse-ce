package database

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// * The site key's column (migration 289), against Postgres. The DEFAULT writes the key, so every way a site row is
// * made gets one with no code of its own: CreateSite, and an INSERT that has never heard of the column, as the demo
// * site's provisioning, the test helpers and the binary of the commit before 289 all are. Each key is well-formed and
// * no two sites share one.
// *
// * (That 289 gives each row that EXISTED before it a key of its own was proven on Postgres 16.14 against 5,000 rows
// * in a temporary table, 03-12-2026: a migrated test database is empty when 289 runs, so no test here can see it.)
// *
// * MUTATION CHECK: drop the DEFAULT from migration 289 and the bare INSERT fails (NOT NULL); make the default a
// * constant and the distinct count goes red; drop the UNIQUE constraint or the CHECK and its refusal goes red.
func TestEverySiteGetsItsOwnKeyFromTheColumn(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()

	created, err := c.CreateSite(ctx, uuid.New().String(), &orgID, "k"+uuid.New().String()[:8]+".example.com", "Keyed", "UTC")
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, created.ID) })
	if !IsSiteKey(created.SiteKey) {
		t.Fatalf("CreateSite returned site_key %q, want 16 characters of 0-9a-f", created.SiteKey)
	}

	keys := map[string]string{created.SiteKey: created.ID}
	for i := 0; i < 40; i++ {
		// * seedSiteAt's INSERT names no site_key: the column's DEFAULT is all that can write it.
		id := seedSiteAt(t, c, orgID, "k"+uuid.New().String()[:12]+".example.com", false)
		site, err := c.GetSiteByID(ctx, id)
		if err != nil || site == nil {
			t.Fatalf("GetSiteByID(%s): %v", id, err)
		}
		if !IsSiteKey(site.SiteKey) {
			t.Fatalf("a site inserted without the column has site_key %q, want 16 characters of 0-9a-f", site.SiteKey)
		}
		if other, dup := keys[site.SiteKey]; dup {
			t.Fatalf("sites %s and %s share the key %s", other, id, site.SiteKey)
		}
		keys[site.SiteKey] = id
	}

	// * The column holds only keys, and no two sites one key: both are the database's to refuse.
	second := seedSiteAt(t, c, orgID, "k"+uuid.New().String()[:12]+".example.com", false)
	for label, bad := range map[string]string{
		"upper case": "0123456789ABCDEF", "15 characters": "0123456789abcde", "17 characters": "0123456789abcdef0",
		"not hexadecimal": "zzzzzzzzzzzzzzzz", "empty": "",
	} {
		if _, err := c.getDB().ExecContext(ctx, `UPDATE sites SET site_key = $2 WHERE id = $1`, second, bad); err == nil {
			t.Errorf("the column took %s (%q); sites_site_key_format must refuse it", label, bad)
		}
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE sites SET site_key = $2 WHERE id = $1`, second, created.SiteKey); err == nil {
		t.Error("two sites were given the same key; sites_site_key_key must refuse it")
	}
}

// * The real query behind the key's look-up at ingest (api.CreateEventHandler through api.WithSiteKeyCache). Every
// * handler test hands the handler a Site from a fake, so which site a key names is proven only here: the live site
// * that has it, nothing for a key no site has, and nothing for the key of a site pending deletion, whose traffic
// * ingest refuses whichever way it is named. A restored site answers to its key again: the key is the site's for life.
// *
// * MUTATION CHECK: drop `deleted_at IS NULL` from the query and the pending-deletion case goes red; look the key up
// * in another column and every case goes red.
func TestGetSiteForIngestKey(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()

	keyOf := func(id string) string {
		t.Helper()
		var key string
		if err := c.getDB().QueryRowContext(ctx, `SELECT site_key FROM sites WHERE id = $1`, id).Scan(&key); err != nil {
			t.Fatalf("read site_key of %s: %v", id, err)
		}
		return key
	}
	expect := func(label, key, wantID string) {
		t.Helper()
		got, err := c.GetSiteForIngestKey(ctx, key)
		if err != nil {
			t.Fatalf("%s: GetSiteForIngestKey(%q): %v", label, key, err)
		}
		switch {
		case wantID == "" && got != nil:
			t.Fatalf("%s: GetSiteForIngestKey(%q) = site %s, want none", label, key, got.ID)
		case wantID != "" && (got == nil || got.ID != wantID):
			t.Fatalf("%s: GetSiteForIngestKey(%q) = %+v, want site %s", label, key, got, wantID)
		case wantID != "" && got.SiteKey != key:
			t.Fatalf("%s: the site came back with site_key %q, want %q", label, got.SiteKey, key)
		}
	}

	live := seedSiteAt(t, c, orgID, "k"+uuid.New().String()[:12]+".example.com", false)
	other := seedSiteAt(t, c, orgID, "k"+uuid.New().String()[:12]+".example.com", false)
	gone := seedSiteAt(t, c, orgID, "k"+uuid.New().String()[:12]+".example.com", true)

	expect("a live site's key", keyOf(live), live)
	expect("another live site's key", keyOf(other), other)
	expect("the key of a site pending deletion", keyOf(gone), "")

	// * A key no site has. Made from a key that exists, so it is well-formed; a clash with a real key would need two
	// * sites to differ in one character only.
	missing := []byte(keyOf(live))
	if missing[0] == '0' {
		missing[0] = '1'
	} else {
		missing[0] = '0'
	}
	if string(missing) != keyOf(other) && string(missing) != keyOf(gone) {
		expect("a key no site has", string(missing), "")
	}

	// * A string that is not a key is no site, and no error.
	for _, notAKey := range []string{"", "example.com", "0123456789ABCDEF", "' OR 1=1 --"} {
		expect("not a key", notAKey, "")
	}

	// * Restored: the same key names the site again.
	goneKey := keyOf(gone)
	if _, err := c.getDB().ExecContext(ctx, `UPDATE sites SET deleted_at = NULL WHERE id = $1`, gone); err != nil {
		t.Fatalf("restore: %v", err)
	}
	expect("a restored site's key", goneKey, gone)
}
