package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

const viewTestSite = "0b8f6d1e-2a7c-4f3e-9d51-6c2e8a4b7f10"

// collectViews swaps the builder-view write for a channel and returns a function reporting the
// site ids written within wait (each persist runs on its own goroutine).
func collectViews(t *testing.T) func(wait time.Duration) []string {
	t.Helper()
	calls := make(chan string, 64)
	swapPersistDaystateSiteView(t, func(_ context.Context, _ *database.Client, siteID string, _ time.Time) error {
		calls <- siteID
		return nil
	})
	return func(wait time.Duration) []string {
		var got []string
		deadline := time.After(wait)
		for {
			select {
			case s := <-calls:
				got = append(got, s)
			case <-deadline:
				return got
			}
		}
	}
}

// resetViewClaims clears the once-per-minute claims so the next request may write again.
func resetViewClaims() {
	daystateViewPersistMu.Lock()
	daystateViewPersistedAt = map[string]time.Time{}
	daystateViewPersistMu.Unlock()
}

// TestDaystateViewMiddlewareRecordsAttemptedSiteReads (PULSE-350): a 2xx read of a site records
// the builder's view whatever the range (Today alone, live), and so does a 5xx (somebody is trying
// to view the site, and a cold open day is what made it fail); a refused read (403, 404) or a path
// whose id is not a site UUID records nothing.
//
// Mutation: record before c.Next() (or ignore the status) and the 403/404 cases fail; count only
// 2xx and the 500 case fails; drop the middleware's call and the 200 cases fail.
func TestDaystateViewMiddlewareRecordsAttemptedSiteReads(t *testing.T) {
	gin.SetMode(gin.TestMode)
	views := collectViews(t)
	db := &database.Client{}
	status := http.StatusOK
	router := gin.New()
	router.GET("/sites/:id/dashboard", DaystateViewMiddleware(db), func(c *gin.Context) { c.Status(status) })

	for _, tc := range []struct {
		name   string
		path   string
		status int
		want   int
	}{
		{"Today alone", "/sites/" + viewTestSite + "/dashboard?period=today", 200, 1},
		{"live", "/sites/" + viewTestSite + "/dashboard?minutes=5", 200, 1},
		{"forbidden", "/sites/" + viewTestSite + "/dashboard?period=today", 403, 0},
		{"not found", "/sites/" + viewTestSite + "/dashboard?period=today", 404, 0},
		{"failed", "/sites/" + viewTestSite + "/dashboard?period=7d", 500, 1},
		{"not a uuid", "/sites/not-a-site/dashboard?period=today", 200, 0},
	} {
		resetViewClaims()
		status = tc.status
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		got := views(300 * time.Millisecond)
		if len(got) != tc.want {
			t.Errorf("%s: %d view writes %v, want %d", tc.name, len(got), got, tc.want)
		}
		for _, s := range got {
			if s != viewTestSite {
				t.Errorf("%s: view written for %q, want %q", tc.name, s, viewTestSite)
			}
		}
	}
}

// TestDaystateViewMiddlewareCountsAPanickingRead: a handler panic is a failed read (gin.Recovery
// answers 500) and counts as a view like any other 5xx.
//
// Mutation: drop the deferred recover (record only after c.Next() returns) and this fails.
func TestDaystateViewMiddlewareCountsAPanickingRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	views := collectViews(t)
	resetViewClaims()
	router := gin.New()
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
	router.GET("/sites/:id/dashboard", DaystateViewMiddleware(&database.Client{}), func(*gin.Context) { panic("handler bug") })
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sites/"+viewTestSite+"/dashboard?period=7d", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 from the recovery middleware", rec.Code)
	}
	if got := views(300 * time.Millisecond); len(got) != 1 || got[0] != viewTestSite {
		t.Fatalf("view writes %v, want exactly [%s]", got, viewTestSite)
	}
}

// TestStatsAndShareRoutesRecordTheBuildersView (PULSE-350): the registered dashboard routes —
// the authenticated stats routes (dashboard, a card, live) and the share-link routes — all carry
// DaystateViewMiddleware, so a site viewed only on Today, live or cards stays in the builder's
// open-day window.
//
// Mutation: remove DaystateViewMiddleware from RegisterStatsRoutes or RegisterPublicShareRoutes
// and the matching cases fail.
func TestStatsAndShareRoutesRecordTheBuildersView(t *testing.T) {
	gin.SetMode(gin.TestMode)
	views := collectViews(t)
	db := &database.Client{}
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }

	router := gin.New()
	RegisterStatsRoutes(router.Group("/api/v1"), (*redis.Client)(nil), &config.Config{}, db, BuildStatsRoutes(
		StatsRoute("/sites/:id/dashboard", ok),
		StatsRoute("/sites/:id/pages", ok),
		StatsRoute("/sites/:id/realtime", ok),
	))
	g := NewPublicShareGroup(router, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	// The gate admits viewTestSite as a public site sharing its dashboard (PUL-34), then the chain runs.
	registerPublicShareRoutes(g, (*redis.Client)(nil), &config.Config{}, db, fakeShareSites{
		viewTestSite: {ID: viewTestSite, IsPublic: true, SharePages: []string{SharePageDashboard}},
	}, []PublicShareRoute{
		ShareRoute("/sites/:id/stats", SharePageDashboard, ok),
		ShareRoute("/sites/:id/daily", SharePageDashboard, ok),
		ShareRoute("/sites/:id/realtime", SharePageDashboard, ok),
		ShareRoute("/sites/:id/dashboard", SharePageDashboard, ok),
		ShareRoute("/sites/:id/page-preview", SharePageDashboard, ok),
	})

	for _, path := range []string{
		"/api/v1/sites/" + viewTestSite + "/dashboard?period=today",
		"/api/v1/sites/" + viewTestSite + "/dashboard?minutes=5",
		"/api/v1/sites/" + viewTestSite + "/pages?period=today",
		"/api/v1/sites/" + viewTestSite + "/realtime",
		"/api/v1/public/sites/" + viewTestSite + "/dashboard?period=today",
		"/api/v1/public/sites/" + viewTestSite + "/daily?period=7d",
	} {
		resetViewClaims()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d, want 200 (test router)", path, rec.Code)
		}
		if got := views(300 * time.Millisecond); len(got) != 1 || got[0] != viewTestSite {
			t.Errorf("%s: view writes %v, want exactly [%s]", path, got, viewTestSite)
		}
	}
}
