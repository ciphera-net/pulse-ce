package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The dashboard's reads answer `private, no-cache` (R92, 10-12-2026): no shared cache may store them, and a browser
// asks again before every use. The API's edge overwrote every answer's Cache-Control with `public, max-age=0`, which
// is how browsers revalidated every read until now; with this header they keep doing so once the edge stops
// overwriting it, without the edge's "public". One assertion per route group: the stats routes, the public share
// surface, and the two reads main.go mounts by hand (/sites/overview, /sites/:id/data-window). The routes that must
// never be stored keep NoCacheMiddleware's no-store.
//
// MUTATION CHECK: put a max-age or stale-while-revalidate back in CacheControlMiddleware, or drop "private", and every
// group fails; mount either hand-mounted read without the middleware and its source check fails; touch
// NoCacheMiddleware's header and its case fails.

const dashboardCacheControl = "private, no-cache"

func TestCacheControlMiddlewareSendsPrivateNoCacheOnReadsOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CacheControlMiddleware())
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.POST("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if got := w.Header().Get("Cache-Control"); got != dashboardCacheControl {
		t.Errorf("GET: Cache-Control %q, want %q", got, dashboardCacheControl)
	}
	if got := w.Header().Get("Vary"); got != "Authorization, Cookie, X-Pulse-Team" {
		t.Errorf("GET: Vary %q, want the credentials and the team", got)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
	if got := w.Header().Get("Cache-Control"); got != "" {
		t.Errorf("POST: Cache-Control %q, want none (the middleware is for reads)", got)
	}
}

func TestStatsRoutesAnswerPrivateNoCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var stats []StatsRouteEntry
	for _, p := range mainStatsPaths(t) {
		stats = append(stats, StatsRoute(p, func(c *gin.Context) { c.Status(http.StatusOK) }))
	}
	RegisterStatsRoutes(r.Group("/api/v1"), (*redis.Client)(nil), &config.Config{}, (*database.Client)(nil), stats)
	for _, rt := range stats {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1"+fillShareParams(rt.Path, shareTestDemo), nil))
		if w.Code != http.StatusOK {
			t.Errorf("GET %s: %d, want the stub's 200", rt.Path, w.Code)
			continue
		}
		if got := w.Header().Get("Cache-Control"); got != dashboardCacheControl {
			t.Errorf("GET %s: Cache-Control %q, want %q", rt.Path, got, dashboardCacheControl)
		}
	}
}

func TestPublicShareRoutesAnswerPrivateNoCache(t *testing.T) {
	r, list := shareTestRouter(t)
	for _, rt := range list {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/public"+fillShareParams(rt.Path, shareTestDemo), nil))
		if got := w.Header().Get("Cache-Control"); got != dashboardCacheControl {
			t.Errorf("GET %s (%d): Cache-Control %q, want %q", rt.Path, w.Code, got, dashboardCacheControl)
		}
	}
}

func TestHandMountedDashboardReadsCarryTheMiddleware(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	// The mount's chain runs from its GET to the next route the group mounts.
	next := regexp.MustCompile(`\bprotected\.(GET|POST|PUT|PATCH|DELETE)\(`)
	for _, path := range []string{"/sites/overview", "/sites/:id/data-window"} {
		open := `protected.GET("` + path + `",`
		at := bytes.Index(src, []byte(open))
		if at < 0 {
			t.Errorf("%s is not mounted in main.go", path)
			continue
		}
		chain := src[at+len(open):]
		if loc := next.FindIndex(chain); loc != nil {
			chain = chain[:loc[0]]
		}
		if !bytes.Contains(chain, []byte("api.CacheControlMiddleware()")) {
			t.Errorf("%s is not mounted with api.CacheControlMiddleware(): %s", path, chain)
		}
	}
}

func TestNoCacheMiddlewareStillSendsNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/x", NoCacheMiddleware(), func(c *gin.Context) { c.Status(http.StatusOK) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if got, want := w.Header().Get("Cache-Control"), "no-store, no-cache, must-revalidate, proxy-revalidate"; got != want {
		t.Errorf("Cache-Control %q, want %q", got, want)
	}
}
