package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func overviewRouter(db *database.Client, orgID, roleID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(setOrg(orgID))
	if roleID != "" {
		r.Use(func(c *gin.Context) {
			c.Set("roleID", roleID)
			c.Next()
		})
	}
	r.GET("/sites/overview", GetSitesOverviewHandler(db))
	return r
}

func getOverview(t *testing.T, r *gin.Engine) (int, []SiteOverview, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sites/overview", nil)
	r.ServeHTTP(w, req)
	var envelope map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &envelope)
	var typed struct {
		Sites []SiteOverview `json:"sites"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &typed)
	return w.Code, typed.Sites, envelope
}

// * TestSitesOverviewSeriesIsSiteLocal pins the timezone contract with a
// * date-line split: at 2026-08-22 01:00 UTC, Pacific/Kiritimati (UTC+14) is
// * already on the 22nd while America/New_York is still on the 21st. Each
// * site's "today", visitors_today and 7-day series must bucket to ITS OWN
// * local days, zero-filling absent days. Pure — no database.
func TestSitesOverviewSeriesIsSiteLocal(t *testing.T) {
	now := time.Date(2026, 8, 22, 1, 0, 0, 0, time.UTC)
	firstEvent := now.Add(-30 * 24 * time.Hour)
	lastEvent := now.Add(-1 * time.Hour)
	daily := map[string]int{"2026-08-22": 9, "2026-08-21": 5, "2026-08-16": 2}

	kir := &database.Site{ID: "kir", Timezone: "Pacific/Kiritimati", FirstEventAt: &firstEvent, LastEventAt: &lastEvent}
	got := buildSiteOverview(kir, daily, nil, now)
	if got.Today != "2026-08-22" {
		t.Fatalf("Kiritimati today: got %q, want 2026-08-22", got.Today)
	}
	if got.VisitorsToday != 9 {
		t.Fatalf("Kiritimati visitors_today: got %d, want 9", got.VisitorsToday)
	}
	if len(got.Daily) != 7 || got.Daily[0].Date != "2026-08-16" || got.Daily[6].Date != "2026-08-22" {
		t.Fatalf("Kiritimati series shape wrong: %#v", got.Daily)
	}
	if got.Daily[0].Visitors != 2 || got.Daily[1].Visitors != 0 || got.Daily[5].Visitors != 5 {
		t.Fatalf("Kiritimati series values wrong (want 2, zero-fill, 5): %#v", got.Daily)
	}
	if got.InstallStatus != "active" {
		t.Fatalf("install status: got %q, want active", got.InstallStatus)
	}

	ny := &database.Site{ID: "ny", Timezone: "America/New_York"}
	got = buildSiteOverview(ny, daily, nil, now)
	if got.Today != "2026-08-21" {
		t.Fatalf("New York today: got %q, want 2026-08-21 (still the 21st locally)", got.Today)
	}
	if got.VisitorsToday != 5 {
		t.Fatalf("New York visitors_today: got %d, want 5 (the 21st's row)", got.VisitorsToday)
	}
	if got.Daily[0].Date != "2026-08-15" || got.Daily[6].Date != "2026-08-21" {
		t.Fatalf("New York series must span its own local week: %#v", got.Daily)
	}
	if got.InstallStatus != "never_installed" {
		t.Fatalf("nil event timestamps must derive never_installed, got %q", got.InstallStatus)
	}
	if got.UptimeStatus != nil {
		t.Fatalf("no monitor must stay nil, got %v", *got.UptimeStatus)
	}
}

// * TestSitesOverviewCarriesTheWeekAndTheWeekBefore: visitors_7d is the sum of
// * the 7 days in daily, today included, and visitors_prev_7d the sum of the 7
// * site-local days before them; a day outside both counts in neither. Both follow
// * each site's own calendar across the date line (the series test's instant).
// * Pure — no database. Mutation checks: starting the earlier loop one day later
// * (i >= overviewDays-1) puts Kiritimati's 08-16 into the week before (9, not 7);
// * dropping the earlier loop leaves both earlier sums at 0.
func TestSitesOverviewCarriesTheWeekAndTheWeekBefore(t *testing.T) {
	now := time.Date(2026, 8, 22, 1, 0, 0, 0, time.UTC)
	daily := map[string]int{
		"2026-08-22": 9, "2026-08-21": 5, "2026-08-16": 2, // Kiritimati's 7 days: 08-16 to 08-22
		"2026-08-15": 4, "2026-08-09": 3, // Kiritimati's 7 before: 08-09 to 08-15
		"2026-08-08": 100,  // before Kiritimati's 14 days; New York's 7 before
		"2026-08-01": 1000, // before both sites' 14 days
	}

	kir := buildSiteOverview(&database.Site{ID: "kir", Timezone: "Pacific/Kiritimati"}, daily, nil, now)
	if kir.Visitors7d != 16 {
		t.Fatalf("Kiritimati visitors_7d: got %d, want 16 (9 + 5 + 2)", kir.Visitors7d)
	}
	if kir.VisitorsPrev7d != 7 {
		t.Fatalf("Kiritimati visitors_prev_7d: got %d, want 7 (4 + 3; 08-08 and 08-01 are outside)", kir.VisitorsPrev7d)
	}

	// * New York is still on the 21st: its 7 days are 08-15 to 08-21 (the 22nd's 9 is
	// * tomorrow there) and the 7 before them 08-08 to 08-14.
	ny := buildSiteOverview(&database.Site{ID: "ny", Timezone: "America/New_York"}, daily, nil, now)
	if ny.Visitors7d != 11 {
		t.Fatalf("New York visitors_7d: got %d, want 11 (5 + 2 + 4)", ny.Visitors7d)
	}
	if ny.VisitorsPrev7d != 103 {
		t.Fatalf("New York visitors_prev_7d: got %d, want 103 (100 + 3)", ny.VisitorsPrev7d)
	}

	for _, o := range []SiteOverview{kir, ny} {
		sum := 0
		for _, d := range o.Daily {
			sum += d.Visitors
		}
		if sum != o.Visitors7d {
			t.Fatalf("%s: visitors_7d %d must equal the sum of its daily series %d", o.SiteID, o.Visitors7d, sum)
		}
	}
}

// * TestSitesOverviewCrossTenantIsScoped: a caller from org B sees exactly org
// * B's sites — org A's never enter the batch.
func TestSitesOverviewCrossTenantIsScoped(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	siteA := dbtesting.SeedSite(t, db, orgA)
	siteB := dbtesting.SeedSite(t, db, orgB)

	code, sites, _ := getOverview(t, overviewRouter(db, orgB, ""))
	if code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", code)
	}
	if len(sites) != 1 || sites[0].SiteID != siteB.ID {
		t.Fatalf("org B must see exactly its own site, got %#v", sites)
	}
	for _, s := range sites {
		if s.SiteID == siteA.ID {
			t.Fatalf("cross-tenant leak: org A site %s in org B overview", siteA.ID)
		}
	}
	if len(sites[0].Daily) != 7 {
		t.Fatalf("series must be 7 zero-filled days even with no data, got %d", len(sites[0].Daily))
	}
}

// * TestSitesOverviewHonoursSiteScopedRole: a site-scoped role sees only its
// * granted sites in the overview — the batched queries never widen access
// * beyond what GET /sites returns.
func TestSitesOverviewHonoursSiteScopedRole(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	granted := dbtesting.SeedSite(t, db, org)
	hidden := dbtesting.SeedSite(t, db, org)

	role, err := db.CreateOrganizationRole(ctx, org, "Fleet Scoped", "fleet-scoped", "", []string{"analytics.view"}, true)
	if err != nil {
		t.Fatalf("CreateOrganizationRole: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM role_site_grants WHERE role_id = $1`, role.ID)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, role.ID)
	})
	if err := db.AddSiteGrant(ctx, role.ID, org, granted.ID); err != nil {
		t.Fatalf("AddSiteGrant: %v", err)
	}

	code, sites, _ := getOverview(t, overviewRouter(db, org, role.ID))
	if code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", code)
	}
	if len(sites) != 1 || sites[0].SiteID != granted.ID {
		t.Fatalf("site-scoped role must see only its granted site, got %#v", sites)
	}
	for _, s := range sites {
		if s.SiteID == hidden.ID {
			t.Fatalf("ungranted site %s leaked into a site-scoped overview", hidden.ID)
		}
	}
}

// * TestSitesOverviewFailureIsAnError: a failed lookup is a 500, never a 200
// * full of fabricated zeros — the card renders a visible error, not "0".
func TestSitesOverviewFailureIsAnError(t *testing.T) {
	db := database.NewTestClient() // unreachable DSN: every query errors
	code, sites, envelope := getOverview(t, overviewRouter(db, uuid.New().String(), ""))
	if code != http.StatusInternalServerError {
		t.Fatalf("status: got %d, want 500", code)
	}
	if len(sites) != 0 {
		t.Fatalf("a failure must not fabricate site entries, got %#v", sites)
	}
	if _, ok := envelope["error"]; !ok {
		t.Fatalf("error body missing: %#v", envelope)
	}
}
