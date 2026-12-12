package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// Integration; self-skips without TEST_DATABASE_URL. Same setOrg/UpdateSiteHandler shape as
// sites_page_rules_test.go and sites_filter_bots_permission_test.go.
//
// respect_dnt/respect_gpc (PULSE-164) are retired since 05-12-2026: every site leaves out browsers that
// send Do Not Track and counts those that send Global Privacy Control, and the two switches
// are gone. A settings tab loaded before that may still send them. This pins the contract for such a
// save: it succeeds, the answer no longer carries the fields, and no site_privacy_signals_changed audit
// row is written (old rows of that action stay readable; nothing writes new ones).

func TestUpdateSite_PrivacySignals_RetiredFieldsAreIgnored(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	editor := seedRoleWithPermissions(t, db, org, []string{"sites.edit"})
	resolver := permissions.NewResolver(db)

	router := gin.New()
	router.Use(setOrg(org), func(c *gin.Context) {
		c.Set("roleID", editor)
		c.Next()
	})
	router.PUT("/sites/:id", UpdateSiteHandler(db, resolver))

	body := `{"name":"Test Site","respect_dnt":false,"respect_gpc":true}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("a save carrying the retired fields: %d %s, want 200", w.Code, w.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	for _, key := range []string{"respect_dnt", "respect_gpc"} {
		if _, ok := resp[key]; ok {
			t.Errorf("the site answer still carries %q", key)
		}
	}

	var count int
	if err := db.DB().QueryRow(
		`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'site_privacy_signals_changed'`,
		org,
	).Scan(&count); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if count != 0 {
		t.Fatalf("site_privacy_signals_changed audit rows = %d, want 0: nothing writes that action any more", count)
	}
}
