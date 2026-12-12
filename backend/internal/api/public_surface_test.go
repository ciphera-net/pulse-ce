package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
)

func init() { gin.SetMode(gin.TestMode) }

// newTestShareGroup builds the anonymous group the SAME WAY cmd/server does — through
// the constructor — rather than by assembling middleware by hand.
//
// That distinction is the test's whole value. A test that installs
// PublicSurfaceMiddleware itself proves the middleware works and says nothing about
// whether the running server installs it; it would keep passing with the marker
// deleted from the production wiring. Going through NewPublicShareGroup means the
// only supported way to build the group is the thing under test.
func newTestShareGroup(r *gin.Engine) *gin.RouterGroup {
	return NewPublicShareGroup(r, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
}

// probeHandler stands in for any of the ~34 dashboard handlers: the only thing that
// matters about them here is that they all call ParseFilters and act on the result.
func probeHandler(c *gin.Context) {
	filters, ok := ParseFilters(c)
	if !ok {
		return // ParseFilters already wrote the response
	}
	c.JSON(http.StatusOK, gin.H{"filters": len(filters)})
}

// TestPublicSurfaceRefusesFilters is the direct regression on the measured leak.
//
// `filters=v2:city|is|Ravensburg` against the anonymous surface returned one
// person's session on production, and `country|is|SG` returned a distinguishable
// true zero. Neither is reachable once the parser refuses the parameter.
//
// The refusal must be a 400, not a silent drop: an ignored filter returns an
// unfiltered body to a caller who asked for a filtered one, which is a wrong answer
// wearing a 200.
func TestPublicSurfaceRefusesFilters(t *testing.T) {
	for _, tc := range []struct {
		name       string
		query      string
		wantStatus int
	}{
		{"the exact filter that isolated one visitor", "?filters=v2:city|is|Ravensburg", http.StatusBadRequest},
		{"a filter naming a country with no traffic", "?filters=v2:country|is|SG", http.StatusBadRequest},
		{"a legacy-format filter", "?filters=browser|is|Edge", http.StatusBadRequest},
		{"a multi-dimension filter", "?filters=v2:country|is|DE,browser|is|Edge", http.StatusBadRequest},
		{"no filter at all is still served", "", http.StatusOK},
		{"an empty filter parameter is still served", "?filters=", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			g := newTestShareGroup(r)
			g.GET("/probe", probeHandler)

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/public/probe"+tc.query, nil))

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantStatus == http.StatusBadRequest {
				var body map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal error body: %v", err)
				}
				if body["error"] == nil || body["detail"] == nil {
					t.Errorf("refusal must say what happened and why; got %s", w.Body.String())
				}
			}
		})
	}
}

// setMember stands in for verifySiteAccess/verifySiteOwnership having run and granted
// access by ORGANISATION MEMBERSHIP. The real handlers call one of those before
// ParseFilters; this test middleware records the same fact the real chain records.
func setMember(isMember bool) gin.HandlerFunc {
	return func(c *gin.Context) { markSiteMember(c, isMember); c.Next() }
}

// TestAuthenticatedSurfaceStillFilters is the other half of the pair, and without it
// the test above is satisfied by a parser that refuses every filter everywhere.
//
// Filtering is a real dashboard feature for members of the owning organization. The
// change is about WHO may filter, not about removing filtering. Note what makes a
// caller a member here: NOT merely arriving on the authenticated group, but having
// been granted access by membership (markSiteMember(true), which verifySiteAccess and
// verifySiteOwnership set on that grant). The authenticated group alone is not enough
// — that is the whole point of the cross-tenant fix.
func TestAuthenticatedSurfaceStillFilters(t *testing.T) {
	r := gin.New()
	g := r.Group("/api/v1") // no PublicSurfaceMiddleware: this is the authed group
	g.Use(setMember(true))  // granted by org membership
	g.GET("/probe", probeHandler)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/probe?filters=v2:city|is|Ravensburg", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("member filtering broke: status = %d, body %s", w.Code, w.Body.String())
	}
	var body struct {
		Filters int `json:"filters"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Filters != 1 {
		t.Errorf("parsed %d filters, want 1 — the member surface stopped filtering", body.Filters)
	}
}

// TestAuthenticatedNonMemberIsRefusedFilters is the cross-tenant (F3) case, on the
// authenticated group. verifySiteAccess grants a public site to a logged-in caller
// from ANY organization via its is_public fall-through; that grant is NOT a member
// grant (markSiteMember(false)). Before the fix, ParseFilters keyed off IsPublicSurface
// alone, which is false here, so the filter was honoured and the caller could pivot
// another tenant's public site to a single visitor — measured on funnels, the same
// shape on the dashboard. It must be refused.
//
// MUTATION CHECK: change ParseFilters' guard back to `if IsPublicSurface(c)` and this
// returns 200 with the filter honoured — red.
func TestAuthenticatedNonMemberIsRefusedFilters(t *testing.T) {
	r := gin.New()
	g := r.Group("/api/v1") // authenticated group, IsPublicSurface == false
	g.Use(setMember(false)) // access granted by is_public fall-through, not membership
	g.GET("/probe", probeHandler)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/probe?filters=v2:city|is|Ravensburg", nil))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("a non-member on the authed group was allowed to filter a public site (status %d) — the cross-tenant filter-pivot is open", w.Code)
	}
}

// TestAFutureRouteOnThePublicGroupInheritsTheRefusal is the point of the whole
// design, expressed as a test.
//
// The cheap fix for this class of defect is to strip `filters` where the four known
// public routes are registered. It fixes today and nothing else: the next handler
// added to the group inherits full-fidelity behaviour again, silently, and the audit
// that finds it is a year away. Because the marker is set by GROUP middleware, a
// route registered later — by someone who has never read public_surface.go — is
// covered by construction.
//
// MUTATION CHECK, stated honestly: moving PublicSurfaceMiddleware off the group
// kills this test — but it kills TestPublicSurfaceRefusesFilters too, because that
// one also registers an arbitrary route on the group rather than one of the four.
// So this test is not an independent detector; it is the named, readable statement
// of the property the other test happens to rely on. Kept for that reason, not
// because it catches something nothing else does.
func TestAFutureRouteOnThePublicGroupInheritsTheRefusal(t *testing.T) {
	r := gin.New()
	g := newTestShareGroup(r)

	// Registered with no knowledge of the share-surface rules, as a future one would be.
	g.GET("/sites/:id/some-new-breakdown", probeHandler)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/api/v1/public/sites/abc/some-new-breakdown?filters=v2:city|is|Ravensburg", nil))

	if w.Code != http.StatusBadRequest {
		t.Errorf("a route added to the public group later was served a filtered response (status %d) — the marker is not group-scoped",
			w.Code)
	}
}

// The tests that pinned the anonymous surface to five routes and named the retired endpoints
// (TestPublicShareSurfaceIsExactlyFiveRoutes, TestRetiredDashboardEndpointsAreNotOnThePublicSurface) became
// behaviour tests when the surface started declaring a page per route (PUL-34): see
// public_share_routes_test.go. A customer's link is still served exactly five endpoints, and every retired
// endpoint still answers 404 to it; only the demo site (synthetic data) is served the rest.
