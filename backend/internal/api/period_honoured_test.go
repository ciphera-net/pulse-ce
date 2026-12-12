package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// These tests pin the F6 fix: parseDateRange's `period` parameter used to be
// VARIADIC, so a handler that forgot to pass it silently ignored `period=` on the
// wire and fell back to a 30-day default. The frontend's buildQuery sends `period`
// INSTEAD OF start_date/end_date (it is an else-branch, not an addition), so the
// affected handlers received neither and answered for 30 days regardless of the
// preset — measured 4.6x too high on the export's campaigns sheet.
//
// The durable fix is the signature (period is now a required parameter, so
// omission is a compile error, not a silent behaviour change). These tests pin the
// behaviour for the handler that was measurably wrong (campaigns) and one
// representative dimension handler (top pages), driving real SQL: an event inside
// the 7-day window is counted, an event 20 days old is not.
//
// MUTATION CHECK: pass "" instead of the query's period in campaigns.go or the
// TopPages handler and the corresponding test here goes red (the 20-day-old event
// reappears).

func TestCampaignsHonourPeriod(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	insert := func(age time.Duration, utmCampaign string) {
		t.Helper()
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, utm_source, utm_medium, utm_campaign)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, 'newsletter', 'email', $5)`,
			uuid.New().String(), site.ID, uuid.New().String()[:32], time.Now().Add(-age), utmCampaign)
		if err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	insert(48*time.Hour, "inside-week")  // inside a 7d window
	insert(20*24*time.Hour, "old-month") // outside 7d, inside the 30-day fallback

	router := gin.New()
	router.Use(setOrg(org))
	router.GET("/sites/:id/campaigns", GetCampaignsHandler(db))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/sites/%s/campaigns?period=7d", site.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("campaigns?period=7d: got %d, body %s", w.Code, w.Body.String())
	}

	var resp struct {
		Campaigns []struct {
			Campaign string `json:"campaign"`
		} `json:"campaigns"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, cmp := range resp.Campaigns {
		if cmp.Campaign == "old-month" {
			t.Errorf("period=7d returned the 20-day-old campaign — the period parameter was silently ignored (30-day fallback)")
		}
	}
	found := false
	for _, cmp := range resp.Campaigns {
		if cmp.Campaign == "inside-week" {
			found = true
		}
	}
	if !found {
		t.Errorf("period=7d did not return the 2-day-old campaign; body %s", w.Body.String())
	}
}

func TestDimensionHandlersHonourPeriod(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	insert := func(age time.Duration, path string) {
		t.Helper()
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
			VALUES ($1, $2, $3, 'pageview', $4, 'desktop', $5)`,
			uuid.New().String(), site.ID, uuid.New().String()[:32], path, time.Now().Add(-age))
		if err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	insert(48*time.Hour, "/fresh")
	insert(20*24*time.Hour, "/stale")

	router := gin.New()
	router.Use(setOrg(org))
	router.GET("/sites/:id/pages", GetTopPagesHandler(db))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/sites/%s/pages?period=7d", site.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("pages?period=7d: got %d, body %s", w.Code, w.Body.String())
	}

	var resp struct {
		Pages []struct {
			Path string `json:"path"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, p := range resp.Pages {
		if p.Path == "/stale" {
			t.Errorf("period=7d returned the 20-day-old page — the period parameter was silently ignored (30-day fallback)")
		}
	}
	found := false
	for _, p := range resp.Pages {
		if p.Path == "/fresh" {
			found = true
		}
	}
	if !found {
		t.Errorf("period=7d did not return the 2-day-old page; body %s", w.Body.String())
	}
}
