package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/permissions"
)

// scopeChecker is a role that holds every permission and whose limit to some sites reads as scoped, or fails.
type scopeChecker struct {
	scoped    bool
	scopeErr  error
	scopeAsks int
}

func (s *scopeChecker) HasPermission(context.Context, string, permissions.Permission) (bool, error) {
	return true, nil
}

func (s *scopeChecker) IsSiteScoped(context.Context, string) (bool, error) {
	s.scopeAsks++
	return s.scoped, s.scopeErr
}

// A role's limit to some sites that cannot be read refuses the request (500 SITE_SCOPE_CHECK_FAILED, as a grant that
// cannot be read does) and never reaches the handler: until 10-12-2026 the error passed the request as if the role
// covered every site (R92). The control is the same request with the scope read: it reaches the handler. A route
// without a site in its path asks nothing of the scope.
//
// MUTATION CHECK: go back to `if err == nil && scoped` and the failed read reaches the handler.
func TestRequirePermissionRefusesWhenTheSiteScopeCannotBeRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	serve := func(checker *scopeChecker, path string) (*httptest.ResponseRecorder, bool) {
		reached := false
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("roleID", "role-1"); c.Next() })
		handler := func(c *gin.Context) { reached = true; c.Status(http.StatusOK) }
		r.GET("/sites/:id/stats", RequirePermission(nil, checker, permissions.SitesEdit), handler)
		r.GET("/settings", RequirePermission(nil, checker, permissions.SitesEdit), handler)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w, reached
	}

	failing := &scopeChecker{scopeErr: errors.New("pq: the connection is away")}
	w, reached := serve(failing, "/sites/11111111-1111-1111-1111-111111111111/stats")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "SITE_SCOPE_CHECK_FAILED") || reached {
		t.Errorf("a scope that cannot be read: %d %s, handler reached %v; want 500 SITE_SCOPE_CHECK_FAILED and no handler",
			w.Code, w.Body.String(), reached)
	}
	if failing.scopeAsks != 1 {
		t.Errorf("the scope was asked %d times, want once", failing.scopeAsks)
	}

	// The control: the same request with a scope that reads (not limited) reaches the handler.
	if w, reached := serve(&scopeChecker{}, "/sites/11111111-1111-1111-1111-111111111111/stats"); w.Code != http.StatusOK || !reached {
		t.Errorf("a role not limited to some sites: %d, handler reached %v; want 200 through the handler", w.Code, reached)
	}

	// No site in the path: the scope is not asked, so its failure cannot refuse.
	other := &scopeChecker{scopeErr: errors.New("pq: the connection is away")}
	if w, reached := serve(other, "/settings"); w.Code != http.StatusOK || !reached || other.scopeAsks != 0 {
		t.Errorf("a route without a site: %d, handler reached %v, scope asked %d times; want 200 and no ask", w.Code, reached, other.scopeAsks)
	}
}
