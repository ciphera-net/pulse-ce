package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// TestUpdateSiteIgnoresDataRetentionMonths: a site keeps its team's plan's retention (ruling
// R26, 06-11-2026). The settings page still sends data_retention_months, so the route accepts any
// value, including the ones it used to refuse, stores nothing, and answers with the plan's months.
// Integration; self-skips without TEST_DATABASE_URL; selected by
// ci/selectors/test/integration/internal/api/site-retention-plan.txt.
//
// MUTATION CHECK: restore the handler's retention block and "-3" and "36" answer 400, and "1" is stored.
func TestUpdateSiteIgnoresDataRetentionMonths(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, org, "business")
	site := dbtesting.SeedSite(t, db, org)
	editor := seedRoleWithPermissions(t, db, org, []string{"sites.edit"})
	router := gin.New()
	router.Use(setOrg(org), func(c *gin.Context) {
		c.Set("roleID", editor)
		c.Next()
	})
	router.PUT("/sites/:id", UpdateSiteHandler(db, permissions.NewResolver(db)))

	stored := func() int {
		t.Helper()
		var n int
		if err := db.DB().QueryRow(`SELECT data_retention_months FROM sites WHERE id = $1`, site.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := stored()

	for _, v := range []string{"1", "0", "6", "36", "-3"} {
		body := `{"name":"Test Site","data_retention_months":` + v + `}`
		req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("data_retention_months %s: %d %s, want 200", v, w.Code, w.Body.String())
		}
		var resp struct {
			DataRetentionMonths int `json:"data_retention_months"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.DataRetentionMonths != 24 {
			t.Errorf("data_retention_months %s: answered %d, want the business plan's 24", v, resp.DataRetentionMonths)
		}
		if got := stored(); got != before {
			t.Errorf("data_retention_months %s: the column moved from %d to %d; the route stores nothing", v, before, got)
		}
	}
	if got, err := db.GetSiteByID(context.Background(), site.ID); err != nil || got == nil || got.DataRetentionMonths != 24 {
		t.Errorf("after the saves the site keeps %+v (%v), want the plan's 24 months", got, err)
	}
}

// TestEveryBillingPlanIDKeepsItsOwnRetention: every plan id the API accepts on a billing row is one
// plans.SiteRetentionMonths knows, so none falls through to the unknown-plan rule (the longest
// retention) instead of its own maximum.
func TestEveryBillingPlanIDKeepsItsOwnRetention(t *testing.T) {
	for _, id := range AllowedBillingPlanID {
		if got, want := plans.SiteRetentionMonths(id), plans.MaxRetentionMonths(id); got != want {
			t.Errorf("plan %q keeps %d months, want its own maximum %d: add it to plans.planOrder", id, got, want)
		}
	}
}
