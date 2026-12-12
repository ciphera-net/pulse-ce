package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Three user-input shapes that used to corrupt funnel reads (17-08 audit):
// an out-of-range ?step= 500'd instead of 400ing; ?dimension=channel passed
// ValidDimension but had no column mapping and 500'd; and an event_name
// filter from the shared filter bar ANDed against the hardcoded
// event_name='pageview' in page steps, silently zeroing the whole funnel
// with a 200.
func TestFunnelErrorSurfacing(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), site.ID, "errors", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// Ensure this month's partition exists, then seed 5 entrants, 1 converting.
	for _, monthsAhead := range []int{-1, 0} {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition: %v", err)
		}
	}
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Hour)
	insert := func(session, path string, ts time.Time) {
		id := uuid.New().String()
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', $4, 'desktop', $5, false)`,
			id, site.ID, session, path, ts); err != nil {
			t.Fatalf("insert event: %v", err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	}
	// Five entrants (one converting), so "the channel dimension resolves" is
	// proven on a real slice. (From 26-08 to 21-10-2026 the breakdown withheld
	// rows under five entrants, which is why it was five; D8 removed that floor.)
	insert("err-s1", "/", base)
	insert("err-s1", "/pricing", base.Add(5*time.Minute))
	insert("err-s2", "/", base)
	insert("err-s3", "/", base)
	insert("err-s4", "/", base)
	insert("err-s5", "/", base)

	router := gin.New()
	router.Use(setOrg(orgID))
	router.GET("/sites/:id/funnels/:funnelID/stats", GetFunnelStatsHandler(db))
	router.GET("/sites/:id/funnels/:funnelID/breakdown", GetFunnelBreakdownHandler(db))

	rangeQS := fmt.Sprintf("start_date=%s&end_date=%s",
		base.AddDate(0, 0, -1).Format("2006-01-02"), base.AddDate(0, 0, 1).Format("2006-01-02"))
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}

	t.Run("an out-of-range step is a 400, not a 500", func(t *testing.T) {
		w := get("/sites/" + site.ID + "/funnels/" + funnel.ID + "/breakdown?step=99&dimension=device&" + rangeQS)
		if w.Code != http.StatusBadRequest {
			t.Errorf("step=99: got %d, want 400 (body: %s)", w.Code, w.Body.String())
		}
	})

	t.Run("the channel dimension resolves instead of 500ing", func(t *testing.T) {
		w := get("/sites/" + site.ID + "/funnels/" + funnel.ID + "/breakdown?step=0&dimension=channel&" + rangeQS)
		if w.Code != http.StatusOK {
			t.Fatalf("dimension=channel: got %d, want 200 (body: %s)", w.Code, w.Body.String())
		}
		var resp database.FunnelBreakdown
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(resp.Entries) == 0 {
			t.Error("channel breakdown returned no rows for seeded traffic")
		}
	})

	t.Run("an event_name filter does not zero the funnel", func(t *testing.T) {
		unfiltered := get("/sites/" + site.ID + "/funnels/" + funnel.ID + "/stats?" + rangeQS)
		filtered := get("/sites/" + site.ID + "/funnels/" + funnel.ID + "/stats?filters=event_name%7Cis%7Csignup&" + rangeQS)
		if unfiltered.Code != http.StatusOK || filtered.Code != http.StatusOK {
			t.Fatalf("stats: got %d / %d, want 200 / 200", unfiltered.Code, filtered.Code)
		}
		var a, b database.FunnelStats
		if err := json.Unmarshal(unfiltered.Body.Bytes(), &a); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if err := json.Unmarshal(filtered.Body.Bytes(), &b); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if a.Steps[0].Visitors == 0 {
			t.Fatal("seed produced no entrants; the comparison below would be vacuous")
		}
		if b.Steps[0].Visitors != a.Steps[0].Visitors {
			t.Errorf("event_name filter changed entrants from %d to %d — it must be stripped on the pageview-hardcoded funnel scan", a.Steps[0].Visitors, b.Steps[0].Visitors)
		}
	})
}
