package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
)

func TestListSitesHandler_NoAuth_Returns401(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/sites", ListSitesHandler(database.NewTestClient()))

	req := httptest.NewRequest(http.MethodGet, "/sites", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestCreateSiteHandler_NoAuth_Returns401(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RequireAuth())
	router.POST("/sites", CreateSiteHandler(database.NewTestClient(), nil))

	body := `{"domain":"example.com","name":"My Site"}`
	req := httptest.NewRequest(http.MethodPost, "/sites", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestCreateSiteHandler_NoOrg_Returns403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-1")
		c.Next()
	})
	router.Use(RequireAuth())
	router.POST("/sites", CreateSiteHandler(database.NewTestClient(), nil))

	body := `{"domain":"example.com","name":"My Site"}`
	req := httptest.NewRequest(http.MethodPost, "/sites", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["code"] != "ORG_REQUIRED" {
		t.Errorf("expected code ORG_REQUIRED, got %v", resp["code"])
	}
}

// TestCreateSiteHandler_StampsOrganizationOnboarding pins PULSE-84 phase 1's
// other write (design §7, build step 4): a team's FIRST site stamps its
// Pulse-side onboarding_completed_at to now — best effort, never failing the
// site creation itself, and distinct from the poller's own backfill (a fresh
// org here has no organizations row yet, so this proves CreateSiteHandler's
// own stamp, not the poller's). DB-backed; self-skips without a live test
// database configured (dbtesting.OpenDB).
func TestCreateSiteHandler_StampsOrganizationOnboarding(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", uuid.New().String())
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST("/sites", CreateSiteHandler(db, nil))

	domain := "stamp-" + uuid.New().String() + ".example.com"
	body := `{"domain":"` + domain + `","name":"Stamp Test Site"}`
	req := httptest.NewRequest(http.MethodPost, "/sites", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	before := time.Now()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("create site = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	var created struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err == nil && created.ID != "" {
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, created.ID) })
	}

	var stamped sql.NullTime
	if err := db.DB().QueryRow(
		`SELECT onboarding_completed_at FROM organizations WHERE id = $1`, orgID,
	).Scan(&stamped); err != nil {
		t.Fatalf("read onboarding_completed_at: %v", err)
	}
	if !stamped.Valid {
		t.Fatal("onboarding_completed_at is still null after this team's first site was created")
	}
	if stamped.Time.Before(before.Add(-time.Second)) {
		t.Errorf("onboarding_completed_at = %v, want close to %v (stamped NOW, not a site timestamp)", stamped.Time, before)
	}

	// No site_added notification (retired 20-10-2026, pulse-backend#1193). This
	// database wires no Iris producer, so a produce call fails as unavailable and
	// spools to iris_outbox: the old handler left one 'site_added:<id>' row here.
	if created.ID == "" {
		t.Fatal("create site returned no id, so the outbox check would match nothing")
	}
	var spooled int
	if err := db.DB().QueryRow(
		`SELECT count(*) FROM iris_outbox WHERE dedup_key = 'site_added:' || $1`, created.ID,
	).Scan(&spooled); err != nil {
		t.Fatalf("read iris_outbox: %v", err)
	}
	if spooled != 0 {
		t.Errorf("%d site_added produce(s) spooled for the new site, want 0: the producer is retired", spooled)
	}
}

func TestGetSiteHandler_NoAuth_Returns401(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RequireAuth())
	router.GET("/sites/:id", GetSiteHandler(database.NewTestClient()))

	req := httptest.NewRequest(http.MethodGet, "/sites/site-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

// TestUpdateSiteRequest_PartialMergeContract locks the contract that the
// omitted-field merge in UpdateSiteHandler depends on: a settings tab that PUTs
// a partial body without the visibility controls (e.g. General sends only
// name/timezone/script_features) must leave is_public and excluded_paths as
// "unset" so the handler can fall back to the site's existing values. If
// IsPublic ever regresses to a non-pointer bool, an omitted field would
// unmarshal to false and silently force the dashboard private — the exact bug
// this guards against.
func TestUpdateSiteRequest_PartialMergeContract(t *testing.T) {
	// General-tab style partial save: no visibility fields present.
	var partial UpdateSiteRequest
	if err := json.Unmarshal([]byte(`{"name":"My Site","timezone":"UTC"}`), &partial); err != nil {
		t.Fatalf("unmarshal partial: %v", err)
	}
	if partial.IsPublic != nil {
		t.Errorf("omitted is_public: got non-nil %v, want nil (merge with existing)", *partial.IsPublic)
	}
	if partial.ExcludedPaths != nil {
		t.Errorf("omitted excluded_paths: got %v, want nil (merge with existing)", partial.ExcludedPaths)
	}

	// Visibility-tab style explicit save: fields present and must be honored,
	// including an explicit "make private" and an explicit "clear exclusions".
	var explicit UpdateSiteRequest
	if err := json.Unmarshal([]byte(`{"name":"My Site","is_public":false,"excluded_paths":[]}`), &explicit); err != nil {
		t.Fatalf("unmarshal explicit: %v", err)
	}
	if explicit.IsPublic == nil || *explicit.IsPublic != false {
		t.Errorf("explicit is_public=false: got %v, want a pointer to false", explicit.IsPublic)
	}
	if explicit.ExcludedPaths == nil {
		t.Errorf("explicit excluded_paths=[]: got nil, want non-nil empty slice (explicit clear)")
	}
	if len(explicit.ExcludedPaths) != 0 {
		t.Errorf("explicit excluded_paths=[]: got len %d, want 0", len(explicit.ExcludedPaths))
	}

	// Explicit make-public must round-trip too.
	var public UpdateSiteRequest
	if err := json.Unmarshal([]byte(`{"name":"My Site","is_public":true}`), &public); err != nil {
		t.Fatalf("unmarshal public: %v", err)
	}
	if public.IsPublic == nil || *public.IsPublic != true {
		t.Errorf("explicit is_public=true: got %v, want a pointer to true", public.IsPublic)
	}
}

// TestResolveSiteTimezone_NeverStoresEmpty locks the invariant that broke 98 days
// of daily_stats on production.
//
// sites.timezone used to be a plain string assigned unconditionally from the
// request, while every sibling field in UpdateSiteRequest used a merge-fallback.
// Three of the four settings tabs PUT a partial body without the timezone, so
// saving an unrelated tab wrote timezone = ”. Every consumer reads ” as UTC, so
// nothing looked wrong — until the value changed, at which point every frozen
// daily_stats row for that site was reinterpreted in a different timezone. On
// ciphera.net that happened on 2026-07-12 and left 45 of 98 days disagreeing with
// the aggregate shown beside them.
//
// MUTATION CHECK: make the handler assign req.Timezone directly again and the
// omitted/empty cases return "", failing here.
func TestResolveSiteTimezone_NeverStoresEmpty(t *testing.T) {
	ptr := func(s string) *string { return &s }

	for _, tc := range []struct {
		name      string
		requested *string
		existing  string
		want      string
	}{
		{"omitted keeps existing", nil, "Europe/Brussels", "Europe/Brussels"},
		{"explicit empty keeps existing", ptr(""), "Europe/Brussels", "Europe/Brussels"},
		{"explicit value wins", ptr("Asia/Tokyo"), "Europe/Brussels", "Asia/Tokyo"},
		{"omitted with empty existing falls back to the default", nil, "", defaultSiteTimezone},
		{"explicit empty with empty existing falls back to the default", ptr(""), "", defaultSiteTimezone},
		{"explicit value with empty existing wins", ptr("Asia/Tokyo"), "", "Asia/Tokyo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveSiteTimezone(tc.requested, tc.existing)
			if got != tc.want {
				t.Errorf("resolveSiteTimezone(%v, %q) = %q, want %q", tc.requested, tc.existing, got, tc.want)
			}
			if got == "" {
				t.Error("resolved to the empty string — that sentinel is exactly what this guards against")
			}
		})
	}
}

// TestUpdateSiteRequest_TimezoneIsPointer extends the partial-merge contract above
// to the timezone field: an omitted timezone must be distinguishable from an
// explicitly supplied one, or the handler cannot merge.
func TestUpdateSiteRequest_TimezoneIsPointer(t *testing.T) {
	var partial UpdateSiteRequest
	if err := json.Unmarshal([]byte(`{"name":"My Site","is_public":true}`), &partial); err != nil {
		t.Fatalf("unmarshal partial: %v", err)
	}
	if partial.Timezone != nil {
		t.Errorf("omitted timezone: got non-nil %q, want nil (merge with existing)", *partial.Timezone)
	}

	var explicit UpdateSiteRequest
	if err := json.Unmarshal([]byte(`{"name":"My Site","timezone":"Europe/Brussels"}`), &explicit); err != nil {
		t.Fatalf("unmarshal explicit: %v", err)
	}
	if explicit.Timezone == nil || *explicit.Timezone != "Europe/Brussels" {
		t.Errorf("explicit timezone: got %v, want a pointer to Europe/Brussels", explicit.Timezone)
	}
}
