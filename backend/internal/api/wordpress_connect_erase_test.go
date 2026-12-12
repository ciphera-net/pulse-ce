//go:build !community

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Erasing a person (POST /internal/users/:user_id/erase) forgets them as the approver of a WordPress connection, and
// the connection stays live: it is its site's (the security review's S20, B7). DB-backed.
func TestUserEraseForgetsTheApproverOfASiteConnection(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	user := uuid.NewString()
	dbtesting.SeedOrgMemberAs(t, db, org, user, "admin")
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, user)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
	})
	token, hash, err := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := db.CreateSiteConnection(ctx, database.NewSiteConnection{Platform: database.SiteConnectionWordPress,
		SiteID: site.ID, ApprovedBy: user, Host: "example.com", TokenHash: hash}, database.MaxLiveSiteConnections)
	if err != nil {
		t.Fatal(err)
	}

	code, body := callErase(t, db, user)
	if code != http.StatusOK {
		t.Fatalf("erase: %d %v", code, body)
	}
	erased, _ := body["erased"].(map[string]any)
	if erased["site_connection_approvers_cleared"] != float64(1) {
		t.Errorf("erased counts %v, want site_connection_approvers_cleared 1", erased)
	}
	var approver *string
	if err := db.DB().QueryRow(`SELECT approved_by::text FROM site_connections WHERE id = $1`, conn.ID).Scan(&approver); err != nil || approver != nil {
		t.Errorf("approved_by after the erase: %v (%v)", approver, err)
	}
	if _, err := db.GetLiveSiteConnectionByTokenHash(ctx, apikey.Hash(token)); err != nil {
		t.Errorf("the connection did not stay live: %v", err)
	}
}
