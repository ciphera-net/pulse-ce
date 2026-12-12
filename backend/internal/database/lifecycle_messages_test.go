package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The per-workspace lookups behind a lifecycle message Dittofeed decided is due. Until 05-11-2026 each was one
// workspace's slice of an hourly job's window query, and the cases those queries' own tests held that apply to a
// lookup (a deleted site, the drops summed over hours and per reason) are here.
func TestLifecycleMessageLookups(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	day := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	t.Run("an unknown workspace is ErrNoSuchWorkspace for every lookup", func(t *testing.T) {
		unknown := uuid.NewString()
		if _, err := db.ListSiteLessOrgOwners(ctx, unknown); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("owners: %v", err)
		}
		if _, err := db.GetOrgFirstData(ctx, unknown); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("first data: %v", err)
		}
		if _, err := db.GetInstallNeverStarted(ctx, unknown, uuid.NewString()); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("install: %v", err)
		}
		if _, err := db.GetOrgDormancy(ctx, unknown); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("dormancy: %v", err)
		}
	})

	t.Run("a site-less workspace lists its owner; one with a live site lists nobody", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		owner := dbtesting.SeedOrgMember(t, db, org, "owner")
		dbtesting.SeedOrgMember(t, db, org, "member") // * a member is never the nudge's addressee
		owners, err := db.ListSiteLessOrgOwners(ctx, org)
		if err != nil {
			t.Fatal(err)
		}
		if len(owners) != 1 || owners[0].OrganizationID != org || owners[0].OwnerUserID != owner {
			t.Fatalf("owners = %+v, want the owner %s alone", owners, owner)
		}
		dbtesting.SeedSite(t, db, org)
		if owners, err := db.ListSiteLessOrgOwners(ctx, org); err != nil || len(owners) != 0 {
			t.Errorf("with a live site: %+v %v, want nobody", owners, err)
		}
	})

	t.Run("a deleted site does not stop the nudge (no LIVE site, owner ruling 09-09-2026)", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedOrgMember(t, db, org, "owner")
		s := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET deleted_at = now() WHERE id = $1`, s.ID)
		if owners, err := db.ListSiteLessOrgOwners(ctx, org); err != nil || len(owners) == 0 {
			t.Errorf("owners = %+v %v, want the owner", owners, err)
		}
	})

	t.Run("first data is the earliest live, non-demo site to report", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if o, err := db.GetOrgFirstData(ctx, org); err != nil || o != nil {
			t.Fatalf("no data yet: %+v %v", o, err)
		}
		later := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1 WHERE id = $2`, day.Add(24*time.Hour), later.ID)
		first := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1 WHERE id = $2`, day, first.ID)
		deleted := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1, deleted_at = now() WHERE id = $2`, day.Add(-24*time.Hour), deleted.ID)
		o, err := db.GetOrgFirstData(ctx, org)
		if err != nil || o == nil || o.SiteID != first.ID || !o.FirstEventAt.Equal(day) || o.Domain == "" {
			t.Errorf("first data = %+v %v, want the earliest live site with its domain", o, err)
		}
	})

	t.Run("install never started: only this workspace's live site without data", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		other := dbtesting.SeedOrg(t, db)
		site := dbtesting.SeedSite(t, db, org)
		sibling := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET is_verified = true WHERE id = $1`, site.ID)
		// * The drops are summed over hours and per reason, and only this site's: the sibling's never reach it.
		exec(t, `INSERT INTO site_ingest_drops (site_id, bucket_hour, reason, drops) VALUES
			($1, $2, 'page_rule_exclude', 4), ($1, $3, 'page_rule_exclude', 3), ($1, $2, 'quarantined', 50), ($4, $2, 'quarantined', 9)`,
			site.ID, day, day.Add(time.Hour), sibling.ID)
		si, err := db.GetInstallNeverStarted(ctx, org, site.ID)
		if err != nil || si == nil || !si.Verified || si.Dropped["page_rule_exclude"] != 7 || si.Dropped["quarantined"] != 50 || len(si.Dropped) != 2 || si.Domain == "" {
			t.Fatalf("install = %+v %v", si, err)
		}
		gone := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET deleted_at = now() WHERE id = $1`, gone.ID)
		if si, err := db.GetInstallNeverStarted(ctx, org, gone.ID); err != nil || si != nil {
			t.Errorf("a deleted site: %+v %v, want nil", si, err)
		}
		if si, err := db.GetInstallNeverStarted(ctx, other, site.ID); err != nil || si != nil {
			t.Errorf("another workspace's site: %+v %v, want nil", si, err)
		}
		if si, err := db.GetInstallNeverStarted(ctx, org, "not-a-uuid"); err != nil || si != nil {
			t.Errorf("a malformed site id: %+v %v, want nil and no error", si, err)
		}
		exec(t, `UPDATE sites SET first_event_at = $1 WHERE id = $2`, day, site.ID)
		if si, err := db.GetInstallNeverStarted(ctx, org, site.ID); err != nil || si != nil {
			t.Errorf("after its first event: %+v %v, want nil", si, err)
		}
	})

	t.Run("dormancy is the latest last event across live, non-demo sites", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if d, err := db.GetOrgDormancy(ctx, org); err != nil || d != nil {
			t.Fatalf("never had data: %+v %v", d, err)
		}
		a := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1, last_event_at = $2 WHERE id = $3`, day, day.Add(48*time.Hour), a.ID)
		b := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1, last_event_at = $2 WHERE id = $3`, day, day.Add(24*time.Hour), b.ID)
		gone := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1, last_event_at = $2, deleted_at = now() WHERE id = $3`, day, day.Add(240*time.Hour), gone.ID)
		d, err := db.GetOrgDormancy(ctx, org)
		if err != nil || d == nil || !d.LastEventAt.Equal(day.Add(48*time.Hour)) {
			t.Errorf("dormancy = %+v %v, want the latest live site's last event", d, err)
		}
		if d != nil && d.OnlySiteDomain != "" {
			t.Errorf("two live sites: OnlySiteDomain %q, want none", d.OnlySiteDomain)
		}
	})

	// * Ask 18 (29-11-2026): the emails about a whole workspace name its only live, non-demo site.
	t.Run("the only site: one live site names it; a second, deleted or demo site does not count or makes it plural", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if d, err := db.OnlySiteDomain(ctx, org); err != nil || d != "" {
			t.Fatalf("no site: %q %v, want none", d, err)
		}
		only := dbtesting.SeedSite(t, db, org)
		domain := "only-" + uuid.NewString()[:8] + ".example.com"
		exec(t, `UPDATE sites SET first_event_at = $1, last_event_at = $1, domain = $3 WHERE id = $2`, day, only.ID, domain)
		gone := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET deleted_at = now() WHERE id = $1`, gone.ID)
		demo := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET is_demo = true WHERE id = $1`, demo.ID)
		if d, err := db.OnlySiteDomain(ctx, org); err != nil || d != domain {
			t.Errorf("one live site (a deleted one and the demo beside it): %q %v", d, err)
		}
		if o, err := db.GetOrgFirstData(ctx, org); err != nil || o == nil || o.OnlySiteDomain != domain {
			t.Errorf("first data = %+v %v, want the only site named", o, err)
		}
		if d, err := db.GetOrgDormancy(ctx, org); err != nil || d == nil || d.OnlySiteDomain != domain {
			t.Errorf("dormancy = %+v %v, want the only site named", d, err)
		}
		dbtesting.SeedSite(t, db, org)
		if d, err := db.OnlySiteDomain(ctx, org); err != nil || d != "" {
			t.Errorf("two live sites: %q %v, want none", d, err)
		}
		if o, err := db.GetOrgFirstData(ctx, org); err != nil || o == nil || o.OnlySiteDomain != "" {
			t.Errorf("first data with two live sites = %+v %v, want none named", o, err)
		}
	})
}
