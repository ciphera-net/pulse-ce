package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The public share surface after PUL-34 (public_share.go, public_share_routes.go, routes.go). These tests
// replay the REAL list (PublicShareRouteList, with the stats paths read from cmd/server/main.go) behind the
// real gate, with a fake site store, and assert the privacy properties by behaviour:
//
//   - a customer's share link is served exactly the five endpoints it always was and the dashboard's layout,
//     whatever pages its owner ticks (Phase 1), public-scoped;
//   - every endpoint the 16-08-2026 audit retired from the anonymous surface is served to the demo site only;
//   - the demo site alone is full-fidelity;
//   - nothing on the surface is a Visitors, settings, team, billing, import, export, report or write route;
//   - a route on the public group that skips the gate gets no site (fail closed).

const (
	shareTestDemo       = "5e2c1a3b-0d4f-4e6a-9b7c-8d1e2f3a4b50"
	shareTestCustomer   = "6f3d2b4c-1e5a-4f7b-8c9d-9e2f3a4b5c61"
	shareTestCustAll    = "7a4e3c5d-2f6b-4a8c-9dae-af3a4b5c6d72"
	shareTestPrivate    = "8b5f4d6e-3a7c-4b9d-8ebf-ba4b5c6d7e83"
	shareTestProtected  = "9c6a5e7f-4b8d-4cae-9fca-cb5c6d7e8f94"
	shareTestMissing    = "0d7b6f8a-5c9e-4dbf-8adb-dc6d7e8f9aa5"
	shareTestOtherParam = "1e8c7a9b-6dae-4eca-9bec-ed7e8f9aabb6"
)

type fakeShareSites map[string]*database.Site

func (f fakeShareSites) GetSiteByID(_ context.Context, id string) (*database.Site, error) {
	return f[id], nil
}

func shareTestSites() fakeShareSites {
	return fakeShareSites{
		shareTestDemo:      {ID: shareTestDemo, IsDemo: true, SharePages: []string{SharePageDashboard}},
		shareTestCustomer:  {ID: shareTestCustomer, IsPublic: true, SharePages: []string{SharePageDashboard}},
		shareTestCustAll:   {ID: shareTestCustAll, IsPublic: true, SharePages: AllSharePages},
		shareTestPrivate:   {ID: shareTestPrivate, IsPublic: false, SharePages: []string{SharePageDashboard}},
		shareTestProtected: {ID: shareTestProtected, IsPublic: true, HasPassword: true, PasswordHash: sql.NullString{String: "x", Valid: true}, SharePages: []string{SharePageDashboard}},
	}
}

// mainStatsPaths reads the member stats routes from cmd/server/main.go, the list DemoStatsRoutes turns into
// demo routes. A source read because main.go builds that list inline.
func mainStatsPaths(t *testing.T) []string {
	t.Helper()
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	var out []string
	for _, m := range regexp.MustCompile(`api\.StatsRoute\("([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		out = append(out, m[1])
	}
	if len(out) < 20 {
		t.Fatalf("found %d StatsRoute paths in main.go; the source read is broken", len(out))
	}
	return out
}

// shareProbe stands in for every real handler: it reaches the site the way they do (verifySiteOwnership,
// which on the public surface returns what the gate admitted) and reports how the read would be served.
func shareProbe(c *gin.Context) {
	site := verifySiteOwnership(c, nil, c.Param("id"))
	if site == nil {
		return
	}
	c.JSON(http.StatusOK, gin.H{"site": site.ID, "full": isPublicFullFidelity(c), "scoped": isPublicScopedRead(c)})
}

// productionShareList is PublicShareRouteList with every handler replaced by the probe.
func productionShareList(t *testing.T) []PublicShareRoute {
	t.Helper()
	var stats []StatsRouteEntry
	for _, p := range mainStatsPaths(t) {
		stats = append(stats, StatsRoute(p, shareProbe))
	}
	list := PublicShareRouteList((*database.Client)(nil), &config.Config{}, nil, nil, stats, shareProbe)
	for i := range list {
		list[i].Handler = shareProbe
	}
	return list
}

func shareTestRouter(t *testing.T) (*gin.Engine, []PublicShareRoute) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := NewPublicShareGroup(r, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	list := productionShareList(t)
	registerPublicShareRoutes(g, (*redis.Client)(nil), &config.Config{}, (*database.Client)(nil), shareTestSites(), list)
	return r, list
}

func fillShareParams(path, siteID string) string {
	p := strings.ReplaceAll(path, ":id", siteID)
	for _, param := range []string{":funnelID", ":monitorId", ":checkId"} {
		p = strings.ReplaceAll(p, param, shareTestOtherParam)
	}
	p = strings.ReplaceAll(p, ":eventName", "signup")
	return strings.ReplaceAll(p, ":propName", "plan")
}

type shareProbeResult struct {
	Site   string `json:"site"`
	Full   bool   `json:"full"`
	Scoped bool   `json:"scoped"`
}

func shareGet(t *testing.T, r *gin.Engine, path string) (int, shareProbeResult) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/public"+path, nil))
	var res shareProbeResult
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("GET %s: decode %q: %v", path, rec.Body.String(), err)
		}
	}
	return rec.Code, res
}

// TestCustomerShareLinksAreServedExactlyTheirFiveEndpoints is the mutation-proof half of the old "exactly
// five routes" test: flipping any DemoRoute to a ShareRoute, or adding a ShareRoute, fails here.
func TestCustomerShareLinksAreServedExactlyTheirFiveEndpoints(t *testing.T) {
	var got []string
	for _, r := range productionShareList(t) {
		if !r.DemoOnly {
			got = append(got, r.Path)
		}
	}
	sort.Strings(got)
	want := slices.Clone(ShareRoutesCustomerEndpoints)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("routes a customer's share link may be served:\n got  %v\n want %v\n"+
			"Widening a customer's link is a privacy decision taken page by page (D10), not a routing edit.", got, want)
	}
}

// TestRetiredEndpointsServeTheDemoOnly names the endpoints the 16-08-2026 audit took off the anonymous
// surface (they reconstructed one visitor's session) and asserts each is served to the demo site, at full
// fidelity, and to no customer, even one whose owner shares every page.
func TestRetiredEndpointsServeTheDemoOnly(t *testing.T) {
	r, list := shareTestRouter(t)
	registered := map[string]bool{}
	for _, rt := range list {
		registered[rt.Path] = true
	}
	retired := []string{
		"/sites/:id/journeys/flow", "/sites/:id/journeys/entry-points",
		"/sites/:id/cities", "/sites/:id/regions", "/sites/:id/screen-resolutions",
		"/sites/:id/languages", "/sites/:id/timezones",
		"/sites/:id/goals/stats", "/sites/:id/goals/:eventName/properties", "/sites/:id/goals/:eventName/properties/:propName",
		"/sites/:id/funnels/:funnelID/stats", "/sites/:id/funnels/:funnelID/breakdown", "/sites/:id/funnels/:funnelID/trends",
		"/sites/:id/entry-pages", "/sites/:id/exit-pages", "/sites/:id/browsers", "/sites/:id/os", "/sites/:id/devices",
		"/sites/:id/countries", "/sites/:id/campaigns", "/sites/:id/channels", "/sites/:id/pages", "/sites/:id/referrers",
		"/sites/:id/realtime/pages",
	}
	for _, path := range retired {
		if !registered[path] {
			t.Errorf("%s is not on the public surface at all; the demo is the real product, so it should be (as a DemoRoute)", path)
			continue
		}
		if code, _ := shareGet(t, r, fillShareParams(path, shareTestCustAll)); code != http.StatusNotFound {
			t.Errorf("%s answered %d to a customer's link that shares every page, want 404: retired endpoints serve the demo only", path, code)
		}
		code, res := shareGet(t, r, fillShareParams(path, shareTestDemo))
		if code != http.StatusOK || res.Site != shareTestDemo || !res.Full || res.Scoped {
			t.Errorf("%s for the demo site: %d %+v, want 200, full fidelity, not public-scoped", path, code, res)
		}
	}
}

// TestEveryDemoRouteServesTheDemoAtFullFidelityAndNoCustomer walks the whole list.
func TestEveryDemoRouteServesTheDemoAtFullFidelityAndNoCustomer(t *testing.T) {
	r, list := shareTestRouter(t)
	for _, rt := range list {
		demoCode, demo := shareGet(t, r, fillShareParams(rt.Path, shareTestDemo))
		if demoCode != http.StatusOK || !demo.Full || demo.Scoped {
			t.Errorf("%s for the demo site: %d %+v, want 200 at full fidelity", rt.Path, demoCode, demo)
		}
		custCode, cust := shareGet(t, r, fillShareParams(rt.Path, shareTestCustAll))
		switch {
		case rt.DemoOnly && custCode != http.StatusNotFound:
			t.Errorf("%s (DemoOnly) answered %d to a customer's link, want 404", rt.Path, custCode)
		case !rt.DemoOnly && (custCode != http.StatusOK || cust.Full || !cust.Scoped):
			t.Errorf("%s for a customer's link: %d %+v, want 200, public-scoped, not full fidelity", rt.Path, custCode, cust)
		}
	}
}

// TestTheGateAnswersEachCase covers the gate's refusals on a customer endpoint.
func TestTheGateAnswersEachCase(t *testing.T) {
	r, _ := shareTestRouter(t)
	cases := []struct {
		name, path string
		want       int
	}{
		{"a public site's dashboard", "/sites/" + shareTestCustomer + "/dashboard", http.StatusOK},
		{"a public site's page preview", "/sites/" + shareTestCustomer + "/page-preview", http.StatusOK},
		{"a private site", "/sites/" + shareTestPrivate + "/dashboard", http.StatusForbidden},
		{"a password-protected site without the session cookie", "/sites/" + shareTestProtected + "/dashboard", http.StatusUnauthorized},
		{"a site that does not exist", "/sites/" + shareTestMissing + "/dashboard", http.StatusNotFound},
		{"an id that is not a UUID", "/sites/abc/dashboard", http.StatusBadRequest},
		{"a demo-only route for a customer's link", "/sites/" + shareTestCustomer + "/funnels", http.StatusNotFound},
		{"the site record for a customer's link (demo only in Phase 1)", "/sites/" + shareTestCustomer, http.StatusNotFound},
	}
	for _, tc := range cases {
		if code, _ := shareGet(t, r, tc.path); code != tc.want {
			t.Errorf("%s: GET %s answered %d, want %d", tc.name, tc.path, code, tc.want)
		}
	}
}

// TestPublicShareSurfaceHasNoVisitorSettingsOrWriteRoute walks the routes gin registered.
func TestPublicShareSurfaceHasNoVisitorSettingsOrWriteRoute(t *testing.T) {
	r, _ := shareTestRouter(t)
	forbidden := []string{"visitor", "settings", "/team", "billing", "import", "export", "report", "api-keys", "reset", "auth-url", "verify"}
	for _, ri := range r.Routes() {
		if ri.Method != http.MethodGet {
			t.Errorf("%s %s: the share surface is GET only", ri.Method, ri.Path)
		}
		for _, f := range forbidden {
			if strings.Contains(ri.Path, f) {
				t.Errorf("%s %s is on the public share surface; %q routes never are", ri.Method, ri.Path, f)
			}
		}
	}
}

// TestEveryPublicRouteNamesAKnownPage: a route with a page no share list can hold would be unreachable for
// customers and unauditable.
func TestEveryPublicRouteNamesAKnownPage(t *testing.T) {
	for _, rt := range productionShareList(t) {
		if rt.Page != SharePageAny && !slices.Contains(AllSharePages, rt.Page) {
			t.Errorf("%s names page %q, which is not in AllSharePages", rt.Path, rt.Page)
		}
	}
}

// TestARoutePastTheGateIsTheOnlyWayIn: a handler on the public group that skipped the gate gets no site.
func TestARoutePastTheGateIsTheOnlyWayIn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := NewPublicShareGroup(r, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	g.GET("/sites/:id/ungated", shareProbe)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/public/sites/"+shareTestCustomer+"/ungated", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("an ungated route on the public group answered %d, want 403 (fail closed)", rec.Code)
	}
}
