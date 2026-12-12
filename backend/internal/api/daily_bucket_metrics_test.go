package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A small day keeps its per-session metrics on every surface (D8, 21-10-2026: "all data needs to be
// accurate"). Until then a public-scoped read (a share link, or a signed-in non-member on a public site)
// nulled the bounce rate and the three durations of any day bucket under five visitors; the member
// read kept them. Now the cross-tenant read and the member read are the same, on /daily and in the
// dashboard's daily_stats, and /daily carries no `suppression` key.
//
// MUTATION CHECK: null a public-scoped bucket's metrics under five again, in either handler, and the
// cross-tenant cases here go red.

// seedDayBucket writes a closed day's traffic as raw events — the source the unfiltered day series
// computes every past day from since the dashboard rollups were retired (PUL-17 Phase 2) — with
// measured per-session metrics: `visitors` single-pageview visits, each with engaged, scroll and
// visible measurements.
func seedDayBucket(t *testing.T, db *database.Client, siteID string, day time.Time, visitors int) {
	t.Helper()
	f := func(v float64) *float64 { return &v }
	dbtesting.SeedDayVisits(t, db, siteID, day.Add(12*time.Hour), dbtesting.DayVisits{
		Visits: visitors, EngagedDuration: f(42), ScrollDepth: f(55), VisibleDuration: f(30),
	})
}

func TestPublicScopedDayBucketsKeepPerSessionMetrics(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true, timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("mark public: %v", err)
	}

	// Two past days inside a 7d window: one with a SINGLE visitor, one with five. Both carry
	// measured per-session metrics.
	ensurePartitionsBack(t, db, 1)
	now := time.Now().UTC()
	dayOne := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	dayFive := dayOne.AddDate(0, 0, -1)
	seedDayBucket(t, db, site.ID, dayOne, 1)
	seedDayBucket(t, db, site.ID, dayFive, 5)

	type bucket struct {
		Date        string   `json:"date"`
		Pageviews   int      `json:"pageviews"`
		Visitors    int      `json:"visitors"`
		BounceRate  *float64 `json:"bounce_rate"`
		AvgDuration *float64 `json:"avg_duration"`
		AvgScroll   *float64 `json:"avg_scroll_depth"`
		AvgVisible  *float64 `json:"avg_visible_duration"`
	}

	fetchDaily := func(org string) []bucket {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(org))
		r.GET("/sites/:id/daily", GetDailyStatsHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/sites/%s/daily?period=7d", site.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("daily got %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Stats       []bucket        `json:"stats"`
			Suppression json.RawMessage `json:"suppression"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Suppression != nil {
			t.Errorf("/daily carries a suppression block (%s); nothing is withheld any more", resp.Suppression)
		}
		return resp.Stats
	}

	checkBuckets := func(label string, buckets []bucket) {
		t.Helper()
		seen := map[int]bool{}
		for _, b := range buckets {
			switch b.Visitors {
			case 1, 5:
				seen[b.Visitors] = true
				if b.BounceRate == nil || b.AvgDuration == nil || b.AvgScroll == nil || b.AvgVisible == nil {
					t.Errorf("%s: the %d-visitor bucket %s lost a per-session metric (%v %v %v %v)",
						label, b.Visitors, b.Date, b.BounceRate, b.AvgDuration, b.AvgScroll, b.AvgVisible)
				}
				if b.Pageviews != b.Visitors {
					t.Errorf("%s: bucket %s counts changed (%d pv / %d vis)", label, b.Date, b.Pageviews, b.Visitors)
				}
			}
		}
		if !seen[1] || !seen[5] {
			t.Errorf("%s: the seeded buckets are missing (%v)", label, seen)
		}
	}

	// Cross-tenant (public-scoped) and member: the same buckets, every metric.
	checkBuckets("cross-tenant /daily", fetchDaily(orgB))
	checkBuckets("member /daily", fetchDaily(orgA))

	// The dashboard's daily_stats field the same, and a member read AFTER a public-scoped read of
	// the same cache key sees the same buckets.
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	dc := cache.NewDashboardCache(rc)

	fetchDashboard := func(org string) []bucket {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(org))
		r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dc))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/sites/%s/dashboard?period=7d", site.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("dashboard got %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			DailyStats []bucket `json:"daily_stats"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return resp.DailyStats
	}

	checkBuckets("cross-tenant /dashboard", fetchDashboard(orgB))
	checkBuckets("member /dashboard after public read", fetchDashboard(orgA))
}
