package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// DemoSiteReadOnly (demo_site_readonly.go) behind a fake store: every method and depth, the two read-only POSTs,
// ordinary sites, ids that are not uuids, every spelling of the demo's id, and a lookup that fails. The replay over the
// real route set, and the pin on where main.go installs it, are in cmd/server/demo_site_readonly_test.go.

const (
	demoReadOnlyDemoID     = "5e2c1a3b-0d4f-4e6a-9b7c-8d1e2f3a4b50"
	demoReadOnlyOrdinaryID = "6f3d2b4c-1e5a-4f7b-8c9d-9e2f3a4b5c61"
	demoReadOnlyGoalID     = "7a4e3c5d-2f6b-4a8c-9dae-af3a4b5c6d72"
)

// fakeDemoSiteStore answers IsDemoSite from a map (an id it does not hold is not the demo site, as in the database)
// and records every id it was asked about.
type fakeDemoSiteStore struct {
	demo  map[string]bool
	err   error
	asked []string
}

func newFakeDemoSiteStore() *fakeDemoSiteStore {
	return &fakeDemoSiteStore{demo: map[string]bool{demoReadOnlyDemoID: true, demoReadOnlyOrdinaryID: false}}
}

func (f *fakeDemoSiteStore) IsDemoSite(_ context.Context, siteID string) (bool, error) {
	f.asked = append(f.asked, siteID)
	if f.err != nil {
		return false, f.err
	}
	return f.demo[siteID], nil
}

var (
	demoReadOnlyReads  = []string{http.MethodGet, http.MethodHead, http.MethodOptions}
	demoReadOnlyWrites = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	// demoReadOnlyRoutes are the routes the test engine registers for every method: the site itself, a deeper path, a
	// deeper one with a second parameter, the two allowlisted POSTs, and a path that only STARTS like one of them.
	demoReadOnlyRoutes = []string{
		"/sites/:id", "/sites/:id/reset", "/sites/:id/goals/:goalId",
		"/sites/:id/realtime/ticket", "/sites/:id/funnels/preview", "/sites/:id/funnels/preview/extra",
	}
)

// demoReadOnlyRouter registers a stub on every route above, for every method, behind the middleware as main.go
// mounts it (a group under /api/v1), plus two routes the fence must not touch: a create (no :id) and a path whose
// first segment only starts like /sites.
func demoReadOnlyRouter(store DemoSiteStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1")
	g.Use(DemoSiteReadOnly(store))
	reached := func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"reached": true}) }
	for _, m := range append(append([]string{}, demoReadOnlyReads...), demoReadOnlyWrites...) {
		for _, p := range demoReadOnlyRoutes {
			g.Handle(m, p, reached)
		}
		g.Handle(m, "/sites", reached)
		g.Handle(m, "/sites-archive/:id/x", reached)
	}
	return r
}

// demoReadOnlyPath fills a route's :id and :goalId.
func demoReadOnlyPath(route, id string) string {
	p := strings.ReplaceAll(route, ":id", url.PathEscape(id))
	return "/api/v1" + strings.ReplaceAll(p, ":goalId", demoReadOnlyGoalID)
}

func demoReadOnlyDo(r *gin.Engine, method, path string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var body map[string]any
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &body)
	}
	return w.Code, body
}

// demoReadOnlyIsAllowlistedPost: the two POSTs the demo's team keeps.
func demoReadOnlyIsAllowlistedPost(method, route string) bool {
	return method == http.MethodPost && (route == "/sites/:id/realtime/ticket" || route == "/sites/:id/funnels/preview")
}

func TestDemoSiteReadOnlyRefusesEveryWriteToTheDemoSite(t *testing.T) {
	store := newFakeDemoSiteStore()
	r := demoReadOnlyRouter(store)
	refused := 0
	for _, route := range demoReadOnlyRoutes {
		for _, method := range demoReadOnlyWrites {
			if demoReadOnlyIsAllowlistedPost(method, route) {
				continue
			}
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath(route, demoReadOnlyDemoID))
			if code != http.StatusForbidden || body["error"] != "The demo site is read-only" || body["code"] != "DEMO_SITE_READ_ONLY" {
				t.Errorf("%s %s on the demo site: %d %v, want 403 with the read-only message and code", method, route, code, body)
			}
			if _, reached := body["reached"]; reached {
				t.Errorf("%s %s on the demo site reached its handler", method, route)
			}
			refused++
		}
	}
	// * 6 routes x 4 write methods, less the two allowlisted POSTs.
	if refused != 22 {
		t.Fatalf("checked %d refused writes, want 22: the test stopped covering what it says", refused)
	}
}

func TestDemoSiteReadOnlyPassesReadsToTheDemoSite(t *testing.T) {
	store := newFakeDemoSiteStore()
	r := demoReadOnlyRouter(store)
	for _, route := range demoReadOnlyRoutes {
		for _, method := range demoReadOnlyReads {
			if code, _ := demoReadOnlyDo(r, method, demoReadOnlyPath(route, demoReadOnlyDemoID)); code != http.StatusOK {
				t.Errorf("%s %s on the demo site: %d, want 200", method, route, code)
			}
		}
	}
	if len(store.asked) != 0 {
		t.Errorf("a read asked the store %v: reads must not cost a lookup", store.asked)
	}
}

func TestDemoSiteReadOnlyKeepsExactlyTwoPostsForTheDemoSite(t *testing.T) {
	want := []string{"/api/v1/sites/:id/funnels/preview", "/api/v1/sites/:id/realtime/ticket"}
	var got []string
	for k := range demoSiteReadOnlyPosts {
		got = append(got, k)
	}
	if len(got) != len(want) {
		t.Fatalf("the allowlist holds %v, want exactly %v: widening it is a decision about what the demo may be asked to change", got, want)
	}
	for _, w := range want {
		if !demoSiteReadOnlyPosts[w] {
			t.Errorf("the allowlist lacks %s", w)
		}
	}

	store := newFakeDemoSiteStore()
	r := demoReadOnlyRouter(store)
	for _, route := range []string{"/sites/:id/realtime/ticket", "/sites/:id/funnels/preview"} {
		if code, _ := demoReadOnlyDo(r, http.MethodPost, demoReadOnlyPath(route, demoReadOnlyDemoID)); code != http.StatusOK {
			t.Errorf("POST %s on the demo site: %d, want 200", route, code)
		}
		// * The allowlist is the method AND the route: the same path with another method is a write.
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if code, _ := demoReadOnlyDo(r, method, demoReadOnlyPath(route, demoReadOnlyDemoID)); code != http.StatusForbidden {
				t.Errorf("%s %s on the demo site: %d, want 403", method, route, code)
			}
		}
	}
	if len(store.asked) != 3*2 {
		// * Only the six refused writes looked the site up; the two allowlisted POSTs were matched before any lookup.
		t.Errorf("the store was asked %d times (%v), want 6: the allowlist is checked BEFORE any lookup", len(store.asked), store.asked)
	}
	// * Exact route, not prefix: a path that merely starts with an allowlisted one is a write.
	if code, _ := demoReadOnlyDo(r, http.MethodPost, demoReadOnlyPath("/sites/:id/funnels/preview/extra", demoReadOnlyDemoID)); code != http.StatusForbidden {
		t.Errorf("POST /sites/:id/funnels/preview/extra on the demo site: %d, want 403", code)
	}
}

func TestDemoSiteReadOnlyLeavesOrdinarySitesAlone(t *testing.T) {
	store := newFakeDemoSiteStore()
	r := demoReadOnlyRouter(store)
	for _, route := range demoReadOnlyRoutes {
		for _, method := range append(append([]string{}, demoReadOnlyReads...), demoReadOnlyWrites...) {
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath(route, demoReadOnlyOrdinaryID))
			if code != http.StatusOK || (method != http.MethodHead && body["reached"] != true) {
				t.Errorf("%s %s on an ordinary site: %d %v, want 200 from its handler", method, route, code, body)
			}
		}
	}

	// * Outside /sites/:id the fence does nothing, and does not look anything up: a create has no :id, and a first
	// * segment that only starts like "sites" is another path.
	store.asked = nil
	for _, method := range demoReadOnlyWrites {
		if code, _ := demoReadOnlyDo(r, method, "/api/v1/sites"); code != http.StatusOK {
			t.Errorf("%s /api/v1/sites: %d, want 200", method, code)
		}
		if code, _ := demoReadOnlyDo(r, method, "/api/v1/sites-archive/"+demoReadOnlyDemoID+"/x"); code != http.StatusOK {
			t.Errorf("%s /api/v1/sites-archive/:id/x with the demo's id: %d, want 200", method, code)
		}
	}
	if len(store.asked) != 0 {
		t.Errorf("a route outside /sites/:id asked the store %v", store.asked)
	}
}

func TestDemoSiteReadOnlyPassesAnIdThatIsNotAUUID(t *testing.T) {
	store := newFakeDemoSiteStore()
	r := demoReadOnlyRouter(store)
	for _, id := range []string{"not-a-uuid", "123", "..", "deleted", "5e2c1a3b-0d4f-4e6a-9b7c"} {
		for _, method := range demoReadOnlyWrites {
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath("/sites/:id/reset", id))
			if code != http.StatusOK || body["reached"] != true {
				t.Errorf("%s with the id %q: %d %v, want it passed to the handler, which answers it as it always did", method, id, code, body)
			}
		}
	}
}

// 🔑 The handlers trim :id and read it through uuid.Parse (RequireUUIDParam), so the fence looks the site up the
// same way: no spelling of the demo's id reaches a handler as an ordinary site.
func TestDemoSiteReadOnlyRecognisesEverySpellingOfTheDemoID(t *testing.T) {
	hex := strings.ReplaceAll(demoReadOnlyDemoID, "-", "")
	for name, id := range map[string]string{
		"upper case":      strings.ToUpper(demoReadOnlyDemoID),
		"braces":          "{" + demoReadOnlyDemoID + "}",
		"no hyphens":      hex,
		"a urn prefix":    "urn:uuid:" + demoReadOnlyDemoID,
		"surrounded":      "  " + demoReadOnlyDemoID + "\t",
		"upper, trimmed":  " " + strings.ToUpper(hex),
		"braces, trimmed": " {" + strings.ToUpper(demoReadOnlyDemoID) + "} ",
	} {
		store := newFakeDemoSiteStore()
		r := demoReadOnlyRouter(store)
		for _, method := range demoReadOnlyWrites {
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath("/sites/:id/reset", id))
			if code != http.StatusForbidden || body["code"] != "DEMO_SITE_READ_ONLY" {
				t.Errorf("%s with the demo's id as %s (%q): %d %v, want 403", method, name, id, code, body)
			}
		}
		for _, asked := range store.asked {
			if asked != demoReadOnlyDemoID {
				t.Errorf("with the demo's id as %s the store was asked %q, want the one stored form %q", name, asked, demoReadOnlyDemoID)
			}
		}
	}
}

func TestDemoSiteReadOnlyFailsClosedWhenTheLookupFails(t *testing.T) {
	store := newFakeDemoSiteStore()
	store.err = errors.New("connection refused: postgres-main:5432")
	r := demoReadOnlyRouter(store)
	for _, id := range []string{demoReadOnlyDemoID, demoReadOnlyOrdinaryID} {
		for _, method := range demoReadOnlyWrites {
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath("/sites/:id/reset", id))
			if code != http.StatusInternalServerError {
				t.Errorf("%s %s with a failing lookup: %d, want 500", method, id, code)
			}
			if _, reached := body["reached"]; reached {
				t.Errorf("%s %s with a failing lookup reached its handler: the write went through", method, id)
			}
			if msg, _ := body["error"].(string); strings.Contains(msg, "postgres") || strings.Contains(msg, "refused") {
				t.Errorf("the 500 leaks the lookup error: %q", msg)
			}
		}
	}
	// * Nothing that needs no lookup is affected by the database being down: reads and the two read-only POSTs.
	if code, _ := demoReadOnlyDo(r, http.MethodGet, demoReadOnlyPath("/sites/:id/reset", demoReadOnlyDemoID)); code != http.StatusOK {
		t.Errorf("a read with a failing lookup: %d, want 200", code)
	}
	if code, _ := demoReadOnlyDo(r, http.MethodPost, demoReadOnlyPath("/sites/:id/realtime/ticket", demoReadOnlyDemoID)); code != http.StatusOK {
		t.Errorf("an allowlisted POST with a failing lookup: %d, want 200", code)
	}
}
