package api

// Every site, workspace and account deletion path revokes a live import's credential (analytics
// import M1, design an internal note §3.2). The cascade takes
// a data_imports row with its site but never reaches the SOURCE; migration 195's triggers queue
// the credential in the same statement, and the worker's drain revokes it. No path calls a source
// itself, so none can be slowed or stranded by one. Each test asserts the credential was queued
// exactly once by the path, and that one drain revoked it, decrypted, exactly once.
//
// Integration tests — self-skip without TEST_DATABASE_URL via dbtesting.OpenDB.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
)

func newImportFake() *dataimporttest.Fake {
	return &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]}
}

// assertQueued checks that the path queued exactly this credential for this import.
func assertQueued(t *testing.T, db *database.Client, importID, credential string) {
	t.Helper()
	if q := dataimporttest.Queued(t, db, importID); len(q) != 1 || q[0] != credential {
		t.Fatalf("import %s: queued %d credentials for revocation, want exactly %q once", importID, len(q), credential)
	}
}

func assertRevokedOnce(t *testing.T, fake *dataimporttest.Fake, credential string) {
	t.Helper()
	got := fake.Revoked()
	n := 0
	for _, c := range got {
		if string(c) == credential {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("credential %q revoked %d times at the source (all revokes: %d), want exactly once", credential, n, len(got))
	}
}

// siteRouter mounts a site-delete handler behind the context the auth middleware would set.
func siteRouter(orgID, method, path string, h gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", uuid.NewString())
		c.Set("organizationID", orgID)
	})
	r.Handle(method, path, h)
	return r
}

func TestDataImportRevokeOnSiteSoftDelete(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, orgID) })
	fake := newImportFake()
	imp := dataimporttest.SeedLiveImport(t, db, fake.Name, site.ID, nil, "grant-soft")

	w := httptest.NewRecorder()
	siteRouter(orgID, http.MethodDelete, "/sites/:id", DeleteSiteHandler(db)).
		ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sites/"+site.ID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("soft delete = %d (%s)", w.Code, w.Body.String())
	}
	assertQueued(t, db, imp.ID, "grant-soft")
	fake.Drain(db)
	assertRevokedOnce(t, fake, "grant-soft")
	// The soft-deleted site can be restored, so its import must say what happened to it.
	got, err := db.GetDataImport(context.Background(), imp.ID)
	if err != nil || got == nil || got.Status != database.DataImportFailed || got.EncryptedCredential != nil ||
		got.ErrorCode == nil || *got.ErrorCode != "reconnect_required" {
		t.Fatalf("import after soft delete: %+v %v", got, err)
	}
}

func TestDataImportRevokeOnSitePermanentDelete(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, orgID) })
	fake := newImportFake()
	imp := dataimporttest.SeedLiveImport(t, db, fake.Name, site.ID, nil, "grant-permanent")

	w := httptest.NewRecorder()
	siteRouter(orgID, http.MethodDelete, "/sites/:id/permanent", PermanentDeleteSiteHandler(db)).
		ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sites/"+site.ID+"/permanent", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("permanent delete = %d (%s)", w.Code, w.Body.String())
	}
	assertQueued(t, db, imp.ID, "grant-permanent")
	fake.Drain(db)
	assertRevokedOnce(t, fake, "grant-permanent")
	if got, err := db.GetDataImport(context.Background(), imp.ID); err != nil || got != nil {
		t.Fatalf("the import must cascade away with its site, got %+v %v", got, err)
	}
}

func TestDataImportRevokeOnOrganizationDelete(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, owner := seedDeletableOrg(t, db)
	fake := newImportFake()
	var sites, imports []string
	for i, grant := range []string{"grant-org-1", "grant-org-2"} {
		site := dbtesting.SeedSite(t, db, orgID)
		sites = append(sites, site.ID)
		imports = append(imports, dataimporttest.SeedLiveImport(t, db, fake.Name, site.ID, nil, grant).ID)
		if i == 1 {
			// A soft-deleted site is deleted by the org delete too, and must be revoked with it.
			if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, site.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// No billing row: the Mollie branch is not what this test is about.
	if _, err := db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID); err != nil {
		t.Fatal(err)
	}

	r := orgDeleteRouter(db, owner)
	if w := doOrgDelete(t, r, orgID); w.Code != http.StatusOK {
		t.Fatalf("org delete = %d (%s)", w.Code, w.Body.String())
	}
	assertQueued(t, db, imports[0], "grant-org-1")
	assertQueued(t, db, imports[1], "grant-org-2")
	fake.Drain(db)
	assertRevokedOnce(t, fake, "grant-org-1")
	assertRevokedOnce(t, fake, "grant-org-2")
	if n := countRows(t, db, `SELECT COUNT(*) FROM data_imports WHERE site_id = $1`, sites[0]); n != 0 {
		t.Fatalf("data_imports rows survive the org delete: %d", n)
	}
}

// User erasure revokes the imports the person CONNECTED (severing them, keeping every imported
// row) and the imports of their org-less sites (whose delete cascades the rows).
func TestDataImportRevokeOnUserErasure(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, orgID) })
	userID := uuid.NewString()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, userID) })
	fake := newImportFake()

	// 1. An org site whose import the erased user connected: severed, rows kept.
	orgSite := dbtesting.SeedSite(t, db, orgID)
	connected := dataimporttest.SeedLiveImport(t, db, fake.Name, orgSite.ID, &userID, "grant-connected")
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: connected.ID, Returned: 1, Exhausted: true, Report: "daily",
		Rows: database.ImportedRows{Daily: []database.ImportedDaily{{Date: "2025-01-07", Visitors: 2, Visits: 2, Pageviews: 3}}}}); err != nil {
		t.Fatal(err)
	}

	// 2. An org-LESS site the user created, whose import someone else connected: the delete
	//    cascades it, so it is revoked by site, not by connector.
	orphanID := uuid.NewString()
	if _, err := db.DB().Exec(`INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		VALUES ($1, $2, NULL, $3, 'Orphan', $4)`, orphanID, userID, "orphan-"+orphanID+".example.com", "orphan-"+orphanID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, orphanID) })
	orphanImport := dataimporttest.SeedLiveImport(t, db, fake.Name, orphanID, nil, "grant-orphan")

	w := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/internal/users/:user_id/erase", InternalEraseUserHandler(db, nil, nil, nil))
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/users/"+userID+"/erase", nil))
	var body struct {
		Erased database.UserErasureCounts `json:"erased"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Erased.DataImports != 1 {
		t.Fatalf("erase = %d, data_imports_severed = %d (%s), want 1", w.Code, body.Erased.DataImports, w.Body.String())
	}
	assertQueued(t, db, connected.ID, "grant-connected")
	assertQueued(t, db, orphanImport.ID, "grant-orphan")
	fake.Drain(db)
	assertRevokedOnce(t, fake, "grant-connected")
	assertRevokedOnce(t, fake, "grant-orphan")

	got, err := db.GetDataImport(ctx, connected.ID)
	if err != nil || got == nil {
		t.Fatalf("erasure deleted the import row the user connected: %v", err)
	}
	if got.ConnectedByUserID != nil || got.SourceAccountLabel != nil || got.ErrorCode == nil || *got.ErrorCode != "connector_erased" {
		t.Fatalf("severed import: user %v label %v code %v", got.ConnectedByUserID, got.SourceAccountLabel, got.ErrorCode)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM imported_daily WHERE import_id = $1`, connected.ID); n != 1 {
		t.Fatalf("erasure deleted imported history: %d rows left, want 1", n)
	}
}
