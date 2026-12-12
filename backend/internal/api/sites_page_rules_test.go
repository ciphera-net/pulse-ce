package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// Integration; self-skips without TEST_DATABASE_URL. Same setOrg/UpdateSiteHandler shape as
// sites_filter_bots_permission_test.go.
//
// PULSE-128 adversarial review finding #7: a "keep" rule needs no label (design §3.2 — it pins a
// matching path to be stored verbatim, so there is nothing to name), and an unknown rule type is
// rejected outright. See internal/pagerules/reprocess_test.go's
// TestReprocessorRunActionKeepPinsPathVerbatim for the other half of this finding — that a "keep"
// rule saved here is actually honoured by the real Reprocessor.Run.
func TestUpdateSite_KeepRuleWithoutLabel_Accepted(t *testing.T) {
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

	body := `{"name":"Test Site","page_rules":[{"type":"keep","pattern":"/blog/*"}]}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("a keep rule with no label must be accepted, got %d (%s)", w.Code, w.Body.String())
	}

	stored, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	rules := stored.ParsedPageRules()
	if len(rules) != 1 || rules[0].Type != "keep" || rules[0].Pattern != "/blog/*" || rules[0].Label != "" {
		t.Fatalf("stored rules = %+v, want one keep rule with pattern /blog/* and no label", rules)
	}
}

func TestUpdateSite_UnknownRuleType_Rejected(t *testing.T) {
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

	body := `{"name":"Test Site","page_rules":[{"type":"archive","pattern":"/old/*"}]}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("an unknown rule type must be rejected with 400, got %d (%s)", w.Code, w.Body.String())
	}

	stored, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	if len(stored.ParsedPageRules()) != 0 {
		t.Fatalf("a rejected update must write nothing: stored rules = %+v", stored.ParsedPageRules())
	}
}
