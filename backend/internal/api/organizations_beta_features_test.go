package api

// PUT /api/v1/organizations/:id/beta-features (Settings → Team → Beta, migration 247). DB-backed;
// self-skips without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/beta-features.txt.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

func betaRoutesRouter(db *database.Client, optIns *features.OptIns, flags features.Flags, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/organizations")
	g.Use(func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Next()
	})
	g.GET("/:id", GetOrganizationHandler(db))
	g.PUT("/:id/beta-features", SetBetaFeaturesHandler(db, optIns, flags, nil))
	return r
}

func betaAuditRows(t *testing.T, db *database.Client, orgID string) []map[string]bool {
	t.Helper()
	rows, err := db.DB().Query(`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'org_beta_features_changed' ORDER BY occurred_at`, orgID)
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	defer rows.Close()
	var out []map[string]bool
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		var p map[string]bool
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("audit payload %s: %v", raw, err)
		}
		out = append(out, p)
	}
	return out
}

func TestSetBetaFeaturesHandler_OwnerAndAdminSwitchIt(t *testing.T) {
	for _, role := range []string{"owner", "admin"} {
		t.Run(role, func(t *testing.T) {
			db := dbtesting.OpenDB(t)
			ctx := context.Background()
			owner := uuid.New().String()
			org, err := db.CreateOrganizationWithOwner(ctx, "Beta", "beta-"+uuid.New().String()[:8], owner)
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			cleanupOrgRoute(t, db, org.ID)
			caller := owner
			if role == "admin" {
				caller = dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
			}
			optIns := &features.OptIns{}
			// A beta with the opt-in strategy, read through the same set the handler updates.
			flags := featurestest.New()
			flags.SetOptIn("beta-x", optIns)
			r := betaRoutesRouter(db, optIns, flags, caller)

			w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID+"/beta-features", map[string]bool{"enabled": true})
			if w.Code != http.StatusOK {
				t.Fatalf("on: status = %d, want 200 (%s)", w.Code, w.Body.String())
			}
			var got struct {
				database.Organization
				Features []string `json:"features"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if !got.BetaFeaturesEnabled || got.ID != org.ID {
				t.Errorf("on: response = %s", w.Body.String())
			}
			if !optIns.Has(org.ID) {
				t.Error("on: this replica's opt-in set does not have the team")
			}
			// The response carries the betas as they are after this switch, for the dashboard's /me cache.
			if len(got.Features) != 1 || got.Features[0] != "beta-x" {
				t.Errorf("on: features = %v, want [beta-x]", got.Features)
			}
			// The team's GET carries the switch for the Settings page.
			g := orgRoutesDo(t, r, http.MethodGet, "/api/v1/organizations/"+org.ID, nil)
			var read database.Organization
			_ = json.Unmarshal(g.Body.Bytes(), &read)
			if g.Code != http.StatusOK || !read.BetaFeaturesEnabled {
				t.Errorf("GET after switching on: %d %s", g.Code, g.Body.String())
			}

			w = orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID+"/beta-features", map[string]bool{"enabled": false})
			if w.Code != http.StatusOK {
				t.Fatalf("off: status = %d, want 200 (%s)", w.Code, w.Body.String())
			}
			if optIns.Has(org.ID) {
				t.Error("off: the opt-in set still has the team")
			}
			var off struct {
				Features []string `json:"features"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &off); err != nil || off.Features == nil || len(off.Features) != 0 {
				t.Errorf("off: features = %v (%v), want an empty list", off.Features, err)
			}

			audit := betaAuditRows(t, db, org.ID)
			if len(audit) != 2 || audit[0]["from"] || !audit[0]["to"] || !audit[1]["from"] || audit[1]["to"] {
				t.Errorf("audit rows = %v, want [{from:false to:true} {from:true to:false}]", audit)
			}
		})
	}
}

func TestSetBetaFeaturesHandler_PlainMemberRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Beta", "beta-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")
	optIns := &features.OptIns{}

	w := orgRoutesDo(t, betaRoutesRouter(db, optIns, featurestest.New(), member), http.MethodPut, "/api/v1/organizations/"+org.ID+"/beta-features", map[string]bool{"enabled": true})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
	if got, _ := db.GetOrganizationByID(ctx, org.ID); got == nil || got.BetaFeaturesEnabled {
		t.Errorf("a member's refused request changed the team: %+v", got)
	}
	if optIns.Has(org.ID) || len(betaAuditRows(t, db, org.ID)) != 0 {
		t.Error("a refused request reached the opt-in set or the audit log")
	}
}

func TestSetBetaFeaturesHandler_NonMemberGetsNotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Beta", "beta-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	w := orgRoutesDo(t, betaRoutesRouter(db, &features.OptIns{}, featurestest.New(), uuid.New().String()), http.MethodPut, "/api/v1/organizations/"+org.ID+"/beta-features", map[string]bool{"enabled": true})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

// A body that does not say on or off is refused: a missing field is never read as "off".
func TestSetBetaFeaturesHandler_BodyWithoutEnabledRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Beta", "beta-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	if _, err := db.SetBetaFeatures(ctx, org.ID, true); err != nil {
		t.Fatalf("seed on: %v", err)
	}
	r := betaRoutesRouter(db, &features.OptIns{}, featurestest.New(), owner)
	for _, body := range []interface{}{map[string]interface{}{}, map[string]interface{}{"enabled": nil}} {
		w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID+"/beta-features", body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %v: status = %d, want 400 (%s)", body, w.Code, w.Body.String())
		}
	}
	if got, _ := db.GetOrganizationByID(ctx, org.ID); got == nil || !got.BetaFeaturesEnabled {
		t.Errorf("a refused body switched the team off: %+v", got)
	}
}

// Saying what is already true answers 200 and writes no audit row.
func TestSetBetaFeaturesHandler_NoChangeWritesNoAuditRow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Beta", "beta-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	w := orgRoutesDo(t, betaRoutesRouter(db, &features.OptIns{}, featurestest.New(), owner), http.MethodPut, "/api/v1/organizations/"+org.ID+"/beta-features", map[string]bool{"enabled": false})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if n := len(betaAuditRows(t, db, org.ID)); n != 0 {
		t.Errorf("%d audit rows for a request that changed nothing", n)
	}
}
