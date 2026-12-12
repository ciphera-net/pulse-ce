package api

// GET /api/v1/public/demo (PUL-34 E12): the demo site's public view, registered directly on the public group in
// cmd/server/main.go. It is outside the route list, so public_share_routes_test.go never sees it; these tests mount it on
// the group the way main.go does, and read main.go to pin that it is mounted once.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

const publicDemoTestSiteID = "5e2c1a3b-0d4f-4e6a-9b7c-8d1e2f3a4b50"

type fakePublicDemoStore struct {
	site *database.Site
	err  error
}

func (f fakePublicDemoStore) GetDemoSite(context.Context) (*database.Site, error) {
	return f.site, f.err
}

// publicDemoSite is a demo site with every field set, the tenant identifiers and the settings the public view must not carry among them.
func publicDemoSite() *database.Site {
	orgID := "22222222-2222-2222-2222-222222222222"
	first := time.Date(2025, 9, 22, 0, 0, 0, 0, time.UTC)
	last := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	return &database.Site{
		ID: publicDemoTestSiteID, UserID: "11111111-1111-1111-1111-111111111111", OrganizationID: &orgID,
		Domain: "haldencycles.example", DisplayDomain: "haldencycles.example", Name: "Halden Cycles", Slug: "haldencycles-example",
		Timezone: "Europe/Oslo", IsDemo: true, SharePages: []string{SharePageDashboard},
		ExcludedPaths: []string{"/admin"}, CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true,
		CollectGeoData: "full", CollectScreenResolution: true, CollectAudienceData: true, FilterBots: true,
		DataRetentionMonths: 13, FirstEventAt: &first, LastEventAt: &last,
		CreatedAt: first, UpdatedAt: last,
	}
}

// publicDemoRouter mounts the route the way main.go does: directly on the group NewPublicShareGroup builds, behind ReadReplicaMiddleware.
func publicDemoRouter(store PublicDemoSiteStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	public := NewPublicShareGroup(r, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	public.GET("/demo", ReadReplicaMiddleware(nil), PublicDemoSiteHandler(store))
	return r
}

func publicDemoGet(r *gin.Engine) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/public/demo", nil))
	return rec
}

// TestPublicDemoAnswersTheSameBodyAsThePublicSiteRoute: the page that learns the demo's id here and then reads the site
// record by id gets one answer both ways, byte for byte, with the id inside.
//
// MUTATION CHECK: answer with anything but NewPublicSiteView(site) (a hand-built map, or the full row) and the bytes differ.
func TestPublicDemoAnswersTheSameBodyAsThePublicSiteRoute(t *testing.T) {
	site := publicDemoSite()

	// GET /public/sites/:id through the real gate and the real handler, for the same row.
	gin.SetMode(gin.TestMode)
	byID := gin.New()
	g := NewPublicShareGroup(byID, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	registerPublicShareRoutes(g, (*redis.Client)(nil), &config.Config{}, (*database.Client)(nil), fakeShareSites{site.ID: site},
		[]PublicShareRoute{DemoRoute("/sites/:id", SharePageAny, PublicSiteHandler())})
	want := httptest.NewRecorder()
	byID.ServeHTTP(want, httptest.NewRequest(http.MethodGet, "/api/v1/public/sites/"+site.ID, nil))
	if want.Code != http.StatusOK {
		t.Fatalf("setup: GET /public/sites/<id> answered %d %s", want.Code, want.Body.String())
	}

	got := publicDemoGet(publicDemoRouter(fakePublicDemoStore{site: site}))
	if got.Code != http.StatusOK {
		t.Fatalf("GET /public/demo answered %d %s, want 200", got.Code, got.Body.String())
	}
	if !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Errorf("GET /public/demo and GET /public/sites/<id> differ:\n demo  %s\n by id %s", got.Body.String(), want.Body.String())
	}

	var view PublicSiteView
	if err := json.Unmarshal(got.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.ID != site.ID || !view.IsDemo || view.Name != "Halden Cycles" || view.Timezone != "Europe/Oslo" {
		t.Errorf("the view is %+v, want the demo site's id, flag, name and zone", view)
	}
	if !slices.Equal(view.SharePages, AllSharePages) {
		t.Errorf("share_pages = %v, want every page %v (the demo shares them all, whatever its row says)", view.SharePages, AllSharePages)
	}
	if view.FirstEventAt == nil || view.LastEventAt == nil {
		t.Error("first_event_at / last_event_at are missing; the page draws its data window from them")
	}
}

// TestPublicDemoCarriesNoTenantIdentifierOrSetting: the public view is what a page draws a site from, and nothing that
// configures it or names its owner.
func TestPublicDemoCarriesNoTenantIdentifierOrSetting(t *testing.T) {
	rec := publicDemoGet(publicDemoRouter(fakePublicDemoStore{site: publicDemoSite()}))
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if leaked := findForbiddenKeys(t, decoded, ""); len(leaked) > 0 {
		t.Errorf("the demo view leaked tenant identifiers at: %s", strings.Join(leaked, ", "))
	}
	for _, key := range []string{"slug", "excluded_paths", "password_hash", "has_password", "page_rules", "data_retention_months", "updated_at"} {
		if _, ok := decoded[key]; ok {
			t.Errorf("the demo view carries %q, a setting or an internal field the public view leaves out", key)
		}
	}
	for _, key := range requiredPublicSiteKeys {
		if _, ok := decoded[key]; !ok {
			t.Errorf("the demo view is missing %q, which the pages render", key)
		}
	}
}

// TestPublicDemoAnswers404ForEverySiteTheGateWouldNotAdmitAsTheDemo: one answer for none, a row that is not the demo, a
// soft-deleted one and a password-protected one. Each case changes one thing of an otherwise good site, so a check
// that is missing is the one case that fails.
//
// MUTATION CHECK: drop `|| site.HasPassword` (or any of the other clauses) from the handler's refusal and its case
// answers 200 with the site.
func TestPublicDemoAnswers404ForEverySiteTheGateWouldNotAdmitAsTheDemo(t *testing.T) {
	deleted := time.Now()
	withPassword := publicDemoSite()
	withPassword.HasPassword = true
	withPassword.PasswordHash = sql.NullString{String: "x", Valid: true}
	notDemo := publicDemoSite()
	notDemo.IsDemo = false
	notDemo.IsPublic = true
	softDeleted := publicDemoSite()
	softDeleted.DeletedAt = &deleted

	for name, site := range map[string]*database.Site{
		"no demo site":               nil,
		"a row that is not the demo": notDemo,
		"a soft-deleted demo":        softDeleted,
		"a password-protected demo":  withPassword,
	} {
		rec := publicDemoGet(publicDemoRouter(fakePublicDemoStore{site: site}))
		if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"error":"No demo site"}` {
			t.Errorf("%s: %d %s, want 404 {\"error\":\"No demo site\"}", name, rec.Code, rec.Body.String())
		}
	}
}

func TestPublicDemoAnswers500WithoutTheErrorWhenTheStoreFails(t *testing.T) {
	rec := publicDemoGet(publicDemoRouter(fakePublicDemoStore{err: errors.New("pq: password authentication failed for user pulse_app")}))
	if rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != `{"error":"Failed to get demo site"}` {
		t.Errorf("a failing store: %d %s, want 500 {\"error\":\"Failed to get demo site\"}", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "pulse_app") {
		t.Error("the store's error text reached the response")
	}
}

// TestPublicDemoIsAGroupRouteWithTheGroupsCacheAndRefusesWrites: it inherits the group's `private, no-cache` header and
// is GET only.
func TestPublicDemoIsAGroupRouteWithTheGroupsCacheAndRefusesWrites(t *testing.T) {
	r := publicDemoRouter(fakePublicDemoStore{site: publicDemoSite()})
	rec := publicDemoGet(r)
	if got, want := rec.Header().Get("Cache-Control"), "private, no-cache"; got != want {
		t.Errorf("Cache-Control = %q, want the group's %q", got, want)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/public/demo", nil))
		if w.Code == http.StatusOK {
			t.Errorf("%s /public/demo answered 200", method)
		}
	}
}

// TestMainRegistersThePublicDemoRouteOnceOnThePublicGroup reads cmd/server/main.go: the route is registered directly on
// the public group, once, behind ReadReplicaMiddleware, with the handler over the database client, and nothing else in
// main.go registers a /demo path on any group. A second registration of one path panics gin at boot; a missing or
// misplaced one is only seen on production, so the source is read.
//
// MUTATION CHECK: delete the line from main.go (zero registrations), or copy it (two), and this fails.
func TestMainRegistersThePublicDemoRouteOnceOnThePublicGroup(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	text := string(src)
	registrations := regexp.MustCompile(`(?m)^\s*public\.GET\("/demo",.*$`).FindAllString(text, -1)
	if len(registrations) != 1 {
		t.Fatalf("main.go registers GET /demo on the public group %d times, want exactly 1", len(registrations))
	}
	line := registrations[0]
	if !strings.Contains(line, "api.ReadReplicaMiddleware(db)") || !strings.Contains(line, "api.PublicDemoSiteHandler(db)") {
		t.Errorf("the registration is %q, want ReadReplicaMiddleware(db) then PublicDemoSiteHandler(db)", strings.TrimSpace(line))
	}
	if strings.Index(line, "api.ReadReplicaMiddleware(db)") > strings.Index(line, "api.PublicDemoSiteHandler(db)") {
		t.Errorf("the middleware must come before the handler: %q", strings.TrimSpace(line))
	}
	// Any other way of putting a demo path on a router or group is a second registration this test would not count.
	if n := len(regexp.MustCompile(`\.(GET|POST|PUT|PATCH|DELETE|Any|Handle)\("/demo"`).FindAllString(text, -1)); n != 1 {
		t.Errorf("main.go has %d registrations of a path \"/demo\" on any router or group, want only the public one", n)
	}
	// It sits inside the public group's block, after the group is built.
	groupAt := strings.Index(text, `public := api.NewPublicShareGroup(`)
	routeAt := strings.Index(text, line)
	listAt := strings.Index(text, `api.RegisterPublicShareRoutes(public,`)
	if groupAt < 0 || routeAt < groupAt || (listAt >= 0 && routeAt > listAt) {
		t.Errorf("the /demo registration is not between the public group's construction (%d) and the share route list (%d): %d", groupAt, listAt, routeAt)
	}
}
