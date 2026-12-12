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
)

// Integration; self-skips without TEST_DATABASE_URL. Same setOrg/UpdateSiteHandler shape as
// sites_privacy_signals_test.go and sites_page_rules_test.go.
//
// PULSE-171: show_referrer_domains gates whether the Referrers card renders a host-like referrer
// as the visitor's address (google.com) instead of a brand name (Google). It is display-only —
// nothing collected or stored changes — and default false, the opposite polarity from
// respect_dnt/respect_gpc. These tests pin THE CONTRACT: an omitted field merges against the
// stored value in both directions, an explicit true persists and round-trips through both the
// owner-authenticated response and the sanitized public/shared payload, and it writes NO
// org_audit_log row (a presentation preference, not a privacy or data-surface change).

func TestUpdateSite_ShowReferrerDomains_OmittedFieldKeepsStoredValue(t *testing.T) {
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

	fresh, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	if fresh.ShowReferrerDomains {
		t.Fatalf("a freshly seeded site must default show_referrer_domains to false, got %v", fresh.ShowReferrerDomains)
	}

	// First save: explicitly turn it on.
	body := `{"name":"Test Site","show_referrer_domains":true}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("first save: %d %s", w.Code, w.Body.String())
	}

	// Second save: a different tab's partial body, omitting the field entirely. It
	// must NOT reset it back to false — the direction that matters here is the
	// opposite of respect_dnt/respect_gpc, since this column defaults false.
	body2 := `{"name":"Test Site","timezone":"UTC"}`
	req2 := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("second (omitted) save: %d %s", w2.Code, w2.Body.String())
	}

	stored, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	if !stored.ShowReferrerDomains {
		t.Fatalf("after an omitted-field save, show_referrer_domains=%v, want still true (merge, not reset)", stored.ShowReferrerDomains)
	}

	var resp struct {
		ShowReferrerDomains bool `json:"show_referrer_domains"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.ShowReferrerDomains {
		t.Errorf("response after omitted-field save: show_referrer_domains=%v, want true", resp.ShowReferrerDomains)
	}
}

func TestUpdateSite_ShowReferrerDomains_SetTruePersistsAndIsReturned(t *testing.T) {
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

	body := `{"name":"Test Site","show_referrer_domains":true}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}

	var resp struct {
		ShowReferrerDomains bool `json:"show_referrer_domains"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.ShowReferrerDomains {
		t.Errorf("response show_referrer_domains = %v, want true", resp.ShowReferrerDomains)
	}

	stored, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	if !stored.ShowReferrerDomains {
		t.Errorf("stored show_referrer_domains = %v, want true", stored.ShowReferrerDomains)
	}
}

// The shared-dashboard payload (PublicSiteResponse, built by NewPublicSiteResponse) must also
// carry show_referrer_domains, or a shared link renders referrers differently than the owner's
// own dashboard for the site they configured.
func TestUpdateSite_ShowReferrerDomains_SharedPublicPayloadCarriesIt(t *testing.T) {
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

	body := `{"name":"Test Site","show_referrer_domains":true}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}

	stored, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}

	public := NewPublicSiteResponse(stored)
	if public == nil {
		t.Fatal("NewPublicSiteResponse returned nil for a real site")
	}
	if !public.ShowReferrerDomains {
		t.Errorf("PublicSiteResponse.ShowReferrerDomains = %v, want true", public.ShowReferrerDomains)
	}

	raw, err := json.Marshal(public)
	if err != nil {
		t.Fatalf("marshal PublicSiteResponse: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal PublicSiteResponse: %v", err)
	}
	if v, ok := decoded["show_referrer_domains"]; !ok || v != true {
		t.Errorf("PublicSiteResponse JSON show_referrer_domains = %v (present=%v), want true", v, ok)
	}
}

// Display-only: a display preference gets no audit row, unlike respect_dnt/respect_gpc
// (site_privacy_signals_changed) or visitor_views_enabled, both of which change what a visitor's
// browser-sent signal is honoured or open a new read surface.
func TestUpdateSite_ShowReferrerDomains_NoAuditRowWritten(t *testing.T) {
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

	var before int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1`, org).Scan(&before); err != nil {
		t.Fatalf("count audit rows before: %v", err)
	}

	body := `{"name":"Test Site","show_referrer_domains":true}`
	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}

	var after int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1`, org).Scan(&after); err != nil {
		t.Fatalf("count audit rows after: %v", err)
	}
	if after != before {
		t.Errorf("org_audit_log rows went from %d to %d after a show_referrer_domains-only save; want no change (display-only, no audit row)", before, after)
	}

	// Explicitly confirm there is no row under any referrer-domains-shaped action
	// name, not merely that the total count held (a coincidental offsetting change
	// elsewhere would pass the count check alone).
	var referrerActionCount int
	if err := db.DB().QueryRow(
		`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action ILIKE '%referrer_domain%'`,
		org,
	).Scan(&referrerActionCount); err != nil {
		t.Fatalf("count referrer-domain-shaped audit rows: %v", err)
	}
	if referrerActionCount != 0 {
		t.Errorf("found %d audit row(s) under a referrer-domains action; want 0 (display-only setting, no audit row)", referrerActionCount)
	}
}
