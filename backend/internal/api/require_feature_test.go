package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

func TestRequireFeature(t *testing.T) {
	gin.SetMode(gin.TestMode)
	flags := featurestest.New()
	flags.SetFor("beta-x", "org-1")

	serve := func(org string) *httptest.ResponseRecorder {
		r := gin.New()
		// What AuthMiddleware and ResolveTeam leave in the context for a member of org.
		r.Use(func(c *gin.Context) {
			c.Set("userID", "user-1")
			c.Set("organizationID", org)
		})
		r.GET("/beta", RequireFeature(flags, "beta-x"), func(c *gin.Context) { c.Status(http.StatusNoContent) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/beta", nil))
		return w
	}

	if w := serve("org-1"); w.Code != http.StatusNoContent {
		t.Errorf("enrolled team: status %d, want 204 (the handler ran)", w.Code)
	}
	// * Closed, the route answers what the router answers for a path nothing is mounted on, byte for
	// * byte, so a beta's endpoints do not announce themselves.
	control := httptest.NewRecorder()
	gin.New().ServeHTTP(control, httptest.NewRequest(http.MethodGet, "/never-existed", nil))
	if w := serve("org-2"); w.Code != http.StatusNotFound || w.Body.String() != control.Body.String() ||
		w.Header().Get("Content-Type") != control.Header().Get("Content-Type") {
		t.Errorf("other team: %d %q (%s), want the router's 404 %q", w.Code, w.Body.String(),
			w.Header().Get("Content-Type"), control.Body.String())
	}
	want := features.Subject{UserID: "user-1", OrganizationID: "org-1"}
	if seen := flags.Seen(); len(seen) == 0 || seen[0] != want {
		t.Errorf("evaluated for %+v, want the request's user and resolved team %+v", seen, want)
	}
}

// With flags off by configuration, every beta route is closed.
func TestRequireFeatureOffClosesTheRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "user-1"); c.Set("organizationID", "org-1") })
	r.GET("/beta", RequireFeature(features.Off(), "beta-x"), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/beta", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", w.Code)
	}
}
