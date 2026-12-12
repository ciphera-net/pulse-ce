package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/gin-gonic/gin"
)

// * The engagement beacon reaches this service from a tracked customer's browser,
// * cross-origin, on a domain we have never seen before. Two things have to be true
// * for that to work, and they are declared in two different files: the path must be
// * a registered POST route (cmd/server/main.go) and it must be in the permissive-CORS
// * set (CORSMiddleware, derived from IngestPaths). Get one without the other and the
// * endpoint answers 200 to curl while every real beacon is dropped by the browser —
// * no server-side error, no log line, just a metric that quietly stops arriving.
// *
// * These tests exist because that failure is invisible from the server. They were
// * added with the 26-08-2026 rename of the engagement beacon off "/api/v1/metrics",
// * which a bare EasyPrivacy substring rule blocks in every uBlock Origin / Brave
// * browser. Before that change this endpoint had no test coverage at all.

func corsTestConfig() *config.Config {
	return &config.Config{
		FrontendURL: "https://pulse.ciphera.net",
		CORSOrigin:  "https://pulse.ciphera.net",
	}
}

// * A customer domain the allowlist has never heard of — the whole point of the
// * permissive set is that this origin still gets an Access-Control-Allow-Origin.
const strangerOrigin = "https://stranger.example"

func corsRouterFor(t *testing.T, path string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORSMiddleware(corsTestConfig(), features.Off()))
	r.POST(path, func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

// TestIngestPathsReceivePermissiveCORS asserts every declared ingest path echoes an
// unknown customer origin. A path added to IngestPaths but dropped from the permissive
// set — or a "cleanup" that re-hardcodes the map and forgets the newer path — fails here.
func TestIngestPathsReceivePermissiveCORS(t *testing.T) {
	for _, path := range IngestPaths {
		t.Run(path, func(t *testing.T) {
			r := corsRouterFor(t, path)

			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set("Origin", strangerOrigin)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != strangerOrigin {
				t.Errorf("Access-Control-Allow-Origin = %q, want %q — a browser on that "+
					"site would drop this response and the beacon would be lost silently", got, strangerOrigin)
			}
		})
	}
}

// TestNonIngestPathDoesNotReceivePermissiveCORS is the control. Without it the test
// above would still pass if CORSMiddleware echoed every origin on every path, which
// would mean the permissive set had stopped being a set at all.
func TestNonIngestPathDoesNotReceivePermissiveCORS(t *testing.T) {
	const authenticatedPath = "/api/v1/sites"
	for _, p := range IngestPaths {
		if p == authenticatedPath {
			t.Fatalf("%s is in IngestPaths — pick a different control path", authenticatedPath)
		}
	}

	r := corsRouterFor(t, authenticatedPath)
	req := httptest.NewRequest(http.MethodPost, authenticatedPath, strings.NewReader("{}"))
	req.Header.Set("Origin", strangerOrigin)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got == strangerOrigin {
		t.Errorf("Access-Control-Allow-Origin = %q on a non-ingest path — the permissive "+
			"set is leaking to authenticated routes", got)
	}
}

// TestEngagementPathsAreDistinct guards the reason the second path exists. Renaming it
// back onto the blocked substring, or pointing both constants at one value, would undo
// the fix while every other test still passed.
func TestEngagementPathsAreDistinct(t *testing.T) {
	if PathIngestEngagement == PathIngestMetrics {
		t.Fatal("the engagement path is identical to the legacy one — the filter-list collision is back")
	}
	// * EasyPrivacy carries the bare substring rule "/api/v1/metrics"; anything
	// * containing it is blocked client-side regardless of domain.
	if strings.Contains(PathIngestEngagement, "/api/v1/metrics") {
		t.Errorf("PathIngestEngagement = %q contains the blocked substring %q",
			PathIngestEngagement, "/api/v1/metrics")
	}
	if PathIngestMetrics != "/api/v1/metrics" {
		t.Errorf("PathIngestMetrics = %q — the legacy path must keep its exact value; "+
			"edge-cached scripts, version-pinned tags and WordPress proxy installs still post there",
			PathIngestMetrics)
	}
}

// TestEngagementPathsAreDeclaredAsIngest pins the membership the other tests read from.
// Dropping a path out of IngestPaths costs it permissive CORS and the boot check at once,
// and would otherwise make TestIngestPathsReceivePermissiveCORS pass by iterating a
// shorter list rather than by the code being right.
func TestEngagementPathsAreDeclaredAsIngest(t *testing.T) {
	declared := make(map[string]bool, len(IngestPaths))
	for _, p := range IngestPaths {
		declared[p] = true
	}
	for _, p := range append([]string{PathIngestEvents}, EngagementPaths...) {
		if !declared[p] {
			t.Errorf("%q is not in IngestPaths — it loses permissive CORS and the boot assertion", p)
		}
	}
}

func TestAssertIngestRoutesRegistered(t *testing.T) {
	allRegistered := func() gin.RoutesInfo {
		var routes gin.RoutesInfo
		for _, p := range IngestPaths {
			routes = append(routes, gin.RouteInfo{Method: http.MethodPost, Path: p})
		}
		return append(routes, gin.RouteInfo{Method: http.MethodGet, Path: PathScriptSettings})
	}

	t.Run("passes when every ingest path is a POST route and the settings path a GET route", func(t *testing.T) {
		if err := AssertIngestRoutesRegistered(allRegistered()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("fails when an ingest path is missing", func(t *testing.T) {
		full := allRegistered()
		for i := range full {
			partial := append(gin.RoutesInfo{}, full[:i]...)
			partial = append(partial, full[i+1:]...)

			err := AssertIngestRoutesRegistered(partial)
			if err == nil {
				t.Fatalf("dropping %s produced no error — the boot guard would not catch it", full[i].Path)
			}
			if !strings.Contains(err.Error(), full[i].Path) {
				t.Errorf("error %q does not name the missing path %q", err, full[i].Path)
			}
		}
	})

	t.Run("a GET route does not satisfy a POST ingest path", func(t *testing.T) {
		var routes gin.RoutesInfo
		for _, p := range IngestPaths {
			routes = append(routes, gin.RouteInfo{Method: http.MethodGet, Path: p})
		}
		if err := AssertIngestRoutesRegistered(routes); err == nil {
			t.Fatal("GET-only registration satisfied the assertion — the beacon POSTs would 404")
		}
	})
}

// TestEngagementPathsShareValidationContract runs the same requests against both
// engagement paths and requires identical outcomes. The two paths exist only to dodge a
// filter-list rule; the moment they behave differently, one set of visitors is being
// measured differently from another for a reason no one intended.
//
// db is nil throughout: every case here is rejected or short-circuited by validation
// before the handler reaches storage, which is exactly the boundary being pinned.
func TestEngagementPathsShareValidationContract(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"malformed json", `{`, http.StatusBadRequest},
		{"missing event_id", `{"duration":12}`, http.StatusBadRequest},
		{"event_id not a uuid", `{"event_id":"not-a-uuid","duration":12}`, http.StatusBadRequest},
		{"oversized event_id", `{"event_id":"` + strings.Repeat("a", MaxEventIDLen+1) + `","duration":12}`, http.StatusBadRequest},
		{"absent duration is accepted and ignored", `{"event_id":"550e8400-e29b-41d4-a716-446655440000"}`, http.StatusOK},
		{"zero duration is accepted and ignored", `{"event_id":"550e8400-e29b-41d4-a716-446655440000","duration":0}`, http.StatusOK},
		{"negative duration is accepted and ignored", `{"event_id":"550e8400-e29b-41d4-a716-446655440000","duration":-5}`, http.StatusOK},
		{"duration beyond a day is accepted and ignored", `{"event_id":"550e8400-e29b-41d4-a716-446655440000","duration":86401}`, http.StatusOK},
	}

	gin.SetMode(gin.TestMode)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen := map[string]int{}
			for _, path := range EngagementPaths {
				r := gin.New()
				r.POST(path, UpdateMetricsHandler(nil))

				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)

				if rec.Code != tc.want {
					t.Errorf("%s: status = %d, want %d", path, rec.Code, tc.want)
				}
				seen[path] = rec.Code
			}

			first := seen[EngagementPaths[0]]
			for _, path := range EngagementPaths[1:] {
				if seen[path] != first {
					t.Errorf("%s returned %d but %s returned %d — the engagement paths have diverged",
						path, seen[path], EngagementPaths[0], first)
				}
			}
		})
	}
}
