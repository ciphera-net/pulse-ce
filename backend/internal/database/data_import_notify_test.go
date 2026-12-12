package database_test

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// * M13's storage half (design an internal note §3.10c,
// * PULSE-121): who started an import (migration 198), how erasure forgets them, and who else may
// * be told about a site's import.

// Every create path records its starter; a pull connect defaults the starter to the connector.
func TestDataImportStartedByIsRecordedAtCreate(t *testing.T) {
	f := newImportFixture(t, 3)
	ctx := context.Background()
	starter, connector := uuid.NewString(), uuid.NewString()

	up, err := f.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{
		SiteID: f.sites[0].ID, Source: sourceid.Plausible, SourceTimezone: "Europe/Brussels",
		RangeStart: "2025-01-01", RangeEnd: "2025-02-28", Steps: twoMonthPlan(), Upload: uploadFlags(),
		StartedByUserID: &starter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustGetImport(t, f.db, up.ID); got.StartedByUserID == nil || *got.StartedByUserID != starter || got.ConnectedByUserID != nil {
		t.Fatalf("an upload records its starter and no connector: started=%v connected=%v", got.StartedByUserID, got.ConnectedByUserID)
	}

	pull := f.connect(t, f.sites[1].ID, &connector)
	if got := mustGetImport(t, f.db, pull.ID); got.StartedByUserID == nil || *got.StartedByUserID != connector {
		t.Fatalf("a pull connect's starter defaults to its connector, got %v", got.StartedByUserID)
	}

	label := "owner@example.com"
	named, err := f.db.CreateDataImport(ctx, database.NewDataImport{
		SiteID: f.sites[2].ID, Source: "fake", Kind: sourceid.KindOAuth, ConnectedByUserID: &connector,
		StartedByUserID: &starter, SourceAccountLabel: &label, EncryptedCredential: []byte("sealed"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustGetImport(t, f.db, named.ID); got.StartedByUserID == nil || *got.StartedByUserID != starter {
		t.Fatalf("an explicit starter wins over the connector, got %v", got.StartedByUserID)
	}
}

// 🔴 Erasure forgets the starter WITHOUT failing an upload: a starter holds no credential, and the
// upload carries on for whoever holds the file. Only a connector's live import is failed.
func TestDataImportSeverForgetsTheStarterWithoutFailingAnUpload(t *testing.T) {
	f := newImportFixture(t, 3)
	ctx := context.Background()
	erased, other := uuid.NewString(), uuid.NewString()

	up, err := f.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{
		SiteID: f.sites[0].ID, Source: sourceid.Plausible, SourceTimezone: "Europe/Brussels",
		RangeStart: "2025-01-01", RangeEnd: "2025-02-28", Steps: twoMonthPlan(), Upload: uploadFlags(),
		StartedByUserID: &erased,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A pull import the erased person started and someone else connected.
	label := "owner@example.com"
	otherConnected, err := f.db.CreateDataImport(ctx, database.NewDataImport{
		SiteID: f.sites[1].ID, Source: "fake", Kind: sourceid.KindOAuth, ConnectedByUserID: &other,
		StartedByUserID: &erased, SourceAccountLabel: &label, EncryptedCredential: []byte("sealed"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// And one they connected, and so started.
	own := f.connect(t, f.sites[2].ID, &erased)

	n, failed, err := f.db.SeverDataImportConnector(ctx, erased)
	if err != nil || n != 3 {
		t.Fatalf("sever = %d, %v; want the person detached from 3 imports", n, err)
	}
	if !reflect.DeepEqual(failed, []string{own.ID}) {
		t.Fatalf("only the import they CONNECTED fails connector_erased; named %v, want [%s]", failed, own.ID)
	}

	u := mustGetImport(t, f.db, up.ID)
	if u.StartedByUserID != nil || u.Status != database.DataImportPending || u.ErrorCode != nil {
		t.Fatalf("the upload loses its starter and nothing else: started=%v status=%s code=%v", u.StartedByUserID, u.Status, u.ErrorCode)
	}
	o := mustGetImport(t, f.db, otherConnected.ID)
	if o.StartedByUserID != nil || o.ConnectedByUserID == nil || *o.ConnectedByUserID != other || o.Status != database.DataImportAwaitingProperty {
		t.Fatalf("another's connection keeps running without the erased starter: started=%v connected=%v status=%s",
			o.StartedByUserID, o.ConnectedByUserID, o.Status)
	}
	w := mustGetImport(t, f.db, own.ID)
	if w.StartedByUserID != nil || w.ConnectedByUserID != nil || w.Status != database.DataImportFailed {
		t.Fatalf("their own connection fails and forgets them: started=%v connected=%v status=%s", w.StartedByUserID, w.ConnectedByUserID, w.Status)
	}

	if n, failed, err := f.db.SeverDataImportConnector(ctx, erased); err != nil || n != 0 || len(failed) != 0 {
		t.Fatalf("a repeat erase is a no-op, got %d %v %v", n, failed, err)
	}
}

// M13-f's fallback audience: the organization's live members whose role grants the permission on
// the site. An erased person and another organization's member are never named.
func TestDataImportListSiteMembersWithPermission(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, org)
	site := dbtesting.SeedSite(t, db, org)
	owner := dbtesting.SeedOrgMember(t, db, org, "owner")
	admin := dbtesting.SeedOrgMember(t, db, org, "admin")
	_ = dbtesting.SeedOrgMember(t, db, org, "member")
	gone := dbtesting.SeedOrgMember(t, db, org, "admin")
	if _, err := db.DB().Exec(`INSERT INTO deleted_users (user_id) VALUES ($1)`, gone); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, gone) })

	// A site-scoped role with the permission counts only on a site it is granted.
	scopedRole := uuid.NewString()
	if _, err := db.DB().Exec(`INSERT INTO organization_roles (id, organization_id, name, slug, permissions, site_scoped)
		VALUES ($1, $2, 'Scoped', 'scoped', ARRAY['integrations.manage'], TRUE)`, scopedRole, org); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, scopedRole) })
	scoped := dbtesting.SeedOrgMember(t, db, org, "scoped")
	other := dbtesting.SeedSite(t, db, org)

	otherOrg := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, otherOrg)
	_ = dbtesting.SeedOrgMember(t, db, otherOrg, "owner")

	want := []string{owner, admin}
	sort.Strings(want)
	got, err := db.ListSiteMembersWithPermission(ctx, org, site.ID, "integrations.manage")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("members = %v, %v; want the owner and the live admin %v (no member, no erased admin, no ungranted scoped role)", got, err, want)
	}

	if _, err := db.DB().Exec(`INSERT INTO role_site_grants (organization_id, role_id, site_id) VALUES ($1, $2, $3)`,
		org, scopedRole, other.ID); err != nil {
		t.Fatal(err)
	}
	got, err = db.ListSiteMembersWithPermission(ctx, org, other.ID, "integrations.manage")
	want = append([]string{scoped}, owner, admin)
	sort.Strings(want)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("on the granted site, members = %v, %v; want %v", got, err, want)
	}
}

// The site a notification is about: its domain and calendar, and whether it is soft-deleted.
func TestDataImportNoticeSite(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	s, err := db.GetDataImportNoticeSite(ctx, site.ID)
	if err != nil || s == nil || s.Domain != "test-"+site.ID+".example.com" || s.Timezone != "Europe/Brussels" || s.Deleted {
		t.Fatalf("notice site = %+v, %v", s, err)
	}
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	if s, err := db.GetDataImportNoticeSite(ctx, site.ID); err != nil || s == nil || !s.Deleted {
		t.Fatalf("a soft-deleted site must read as deleted, got %+v, %v", s, err)
	}
	if s, err := db.GetDataImportNoticeSite(ctx, uuid.NewString()); err != nil || s != nil {
		t.Fatalf("a missing site is nil, got %+v, %v", s, err)
	}
}
