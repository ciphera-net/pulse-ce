package api

// GA4's connect, property, hostname and confirm routes and its public OAuth callback (PULSE-140, M5-b,
// M5-c, M5-d, M5-i; design §3.12m5), against a real Postgres and the REAL GA4 adapter reading a fake
// Google (OAuth, Admin API, Data API) that answers from the adapter's own testdata. Integration tests:
// they self-skip without TEST_DATABASE_URL, except the route-registration test, which needs none.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/ga4"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/encryption"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

const (
	ga4TestSecret   = "ga4-route-test-jwt-secret-0123456789"
	ga4FrontendURL  = "https://app.pulse.example.test"
	ga4PulseAppURL  = "https://api.pulse.example.test"
	ga4TestdataRoot = "../dataimport/source/ga4/testdata"
)

// fakeGoogleAPI is Google for the routes: the token endpoint (exchange and refresh), userinfo, the
// Admin API's account summaries, streams and property, and the Data API's compatibility check and
// runReport (the plan's probes, the hostnames report).
type fakeGoogleAPI struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// exchange is the code exchange's fixture (googleoauth testdata) and status.
	exchange       string
	exchangeStatus int
	sub, email     string
	summaries      string
	// reportFixture/reportStatus, when set, answer every runReport (an error, an empty probe).
	reportFixture string
	reportStatus  int
	revoked       []string
	exchanges     int
}

func newFakeGoogleAPI(t *testing.T) *fakeGoogleAPI {
	t.Helper()
	g := &fakeGoogleAPI{t: t, exchange: "token_exchange.json", exchangeStatus: 200, sub: "109876543210987654321", email: "owner@example.test",
		summaries: "account_summaries_page1.json"}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGoogleAPI) file(dir, name string) []byte {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		g.t.Errorf("fixture %s: %v", name, err)
	}
	return b
}

func (g *fakeGoogleAPI) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	oauthDir := "../googleoauth/testdata"
	switch p := r.URL.Path; {
	case p == "/oauth/token":
		form, _ := url.ParseQuery(string(body))
		if form.Get("grant_type") == "authorization_code" {
			g.exchanges++
			w.WriteHeader(g.exchangeStatus)
			_, _ = w.Write(g.file(oauthDir, g.exchange))
			return
		}
		_, _ = w.Write(g.file(oauthDir, "token_refresh.json"))
	case p == "/oauth/revoke":
		form, _ := url.ParseQuery(string(body))
		g.revoked = append(g.revoked, form.Get("token"))
		_, _ = w.Write([]byte(`{}`))
	case p == "/oauth/userinfo":
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": g.sub, "email": g.email, "email_verified": true})
	case p == "/admin/accountSummaries":
		if r.URL.Query().Get("pageToken") != "" {
			_, _ = w.Write(g.file(ga4TestdataRoot, "account_summaries_page2.json"))
			return
		}
		_, _ = w.Write(g.file(ga4TestdataRoot, g.summaries))
	case strings.HasSuffix(p, "/dataStreams"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/admin/properties/"), "/dataStreams")
		_, _ = w.Write(g.file(ga4TestdataRoot, "data_streams_"+id+".json"))
	case strings.HasPrefix(p, "/admin/properties/"):
		_, _ = w.Write(g.file(ga4TestdataRoot, "property_"+strings.TrimPrefix(p, "/admin/properties/")+".json"))
	case strings.HasSuffix(p, ":checkCompatibility"):
		_, _ = w.Write([]byte(`{}`))
	case strings.HasSuffix(p, ":runReport"):
		var req struct {
			Dimensions []struct{ Name string } `json:"dimensions"`
			Metrics    []struct{ Name string } `json:"metrics"`
		}
		_ = json.Unmarshal(body, &req)
		if g.reportFixture != "" {
			w.WriteHeader(g.reportStatus)
			_, _ = w.Write(g.file(ga4TestdataRoot, g.reportFixture))
			return
		}
		fixture := map[string]string{"yearMonth": "report_probe_yearmonth.json", "date": "report_probe_date.json",
			"hostName": "report_hostnames.json", "eventName": "report_event_names.json"}[req.Dimensions[0].Name]
		if req.Dimensions[0].Name == "eventName" && len(req.Metrics) == 4 {
			fixture = "report_plan_totals.json"
		}
		_, _ = w.Write(g.file(ga4TestdataRoot, fixture))
	default:
		http.NotFound(w, r)
	}
}

// takeRevoked returns and clears the tokens revoked since the last call.
func (g *fakeGoogleAPI) takeRevoked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.revoked
	g.revoked = nil
	return out
}

func (g *fakeGoogleAPI) adapter(db *database.Client) *ga4.Adapter {
	oauth := googleoauth.NewWithEndpoints("cid.apps.googleusercontent.com", "secret", googleoauth.Endpoints{
		Auth: "https://accounts.google.com/o/oauth2/v2/auth", Token: g.srv.URL + "/oauth/token",
		Revoke: g.srv.URL + "/oauth/revoke", UserInfo: g.srv.URL + "/oauth/userinfo",
	}, g.srv.Client())
	return ga4.NewWithEndpoints(db, oauth, ga4.Endpoints{Admin: g.srv.URL + "/admin", Data: g.srv.URL + "/data"}, g.srv.Client())
}

type ga4Fixture struct {
	*uploadFixture
	google *fakeGoogleAPI
	cfg    *config.Config
	// flags holds the ga4-import beta: open for the fixture's organisation unless a test changes it.
	flags    *featurestest.Fake
	registry *dataimport.Registry
	asAdmin  *gin.Engine
	asMember *gin.Engine
	public   *gin.Engine
}

func ga4Config() *config.Config {
	return &config.Config{EncryptionKey: pullTestKey, JWTSecret: ga4TestSecret,
		FrontendURL: ga4FrontendURL, PulseAppURL: ga4PulseAppURL, GA4GoogleClientID: "cid.apps.googleusercontent.com", GA4GoogleClientSecret: "secret",
		// * Search Console's client, set to prove GA4 never uses it.
		GoogleClientID: "gsc-cid.apps.googleusercontent.com", GoogleClientSecret: "gsc-secret"}
}

func newGA4Fixture(t *testing.T) *ga4Fixture {
	t.Helper()
	f := &ga4Fixture{uploadFixture: newUploadFixture(t), google: newFakeGoogleAPI(t), cfg: ga4Config(), flags: featurestest.New()}
	f.flags.SetFor(features.GA4Import, f.org)
	if _, err := f.db.DB().Exec(`UPDATE sites SET domain = 'site.example', timezone = 'Europe/Brussels' WHERE id = $1`, f.site.ID); err != nil {
		t.Fatal(err)
	}
	f.site.Domain = "site.example"
	f.registry = dataimport.NewRegistry(f.google.adapter(f.db))
	f.asAdmin = f.ga4Router(t, f.admin)
	f.asMember = f.ga4Router(t, f.viewer)
	f.public = gin.New()
	if !MountGA4Callback(f.public.Group("/api/v1/integrations"), f.cfg, f.flags, f.db, nil, permissions.NewResolver(f.db), f.registry) {
		t.Fatal("the callback did not mount")
	}
	t.Cleanup(func() {
		_, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id IN (SELECT id FROM data_imports WHERE site_id = $1)`, f.site.ID)
	})
	return f
}

func (f *ga4Fixture) ga4Router(t *testing.T, user string) *gin.Engine {
	t.Helper()
	roleID, err := f.db.GetMemberRoleID(context.Background(), f.org, user)
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(BodyLimitMiddleware())
	g := r.Group("/api/v1")
	g.Use(func(c *gin.Context) {
		c.Set("organizationID", f.org)
		c.Set("userID", user)
		if roleID != "" {
			c.Set(ctxRoleID, roleID)
		}
		c.Next()
	})
	g.Use(RequireJSONContentType())
	if !MountDataImportSurface(g, f.cfg, f.flags, f.db, nil, permissions.NewResolver(f.db), f.registry) {
		t.Fatal("the surface did not mount")
	}
	return r
}

// authURL starts a connect (or, with importID, a reconnect) and returns the state it minted.
func (f *ga4Fixture) authURL(t *testing.T, importID string) string {
	t.Helper()
	body := map[string]any{}
	if importID != "" {
		body["import_id"] = importID
	}
	w := send(f.asAdmin, http.MethodPost, f.path("/ga4/auth-url"), body)
	if w.Code != http.StatusOK {
		t.Fatalf("auth-url = %d %s", w.Code, w.Body.String())
	}
	u, err := url.Parse(uploadBody(t, w)["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("state")
}

// callback is Google's redirect back; it returns the Location and the ga4= code in it.
func (f *ga4Fixture) callback(t *testing.T, query string) (string, string) {
	t.Helper()
	w := httptest.NewRecorder()
	f.public.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/integrations/ga4/callback?"+query, nil))
	if w.Code != http.StatusFound {
		t.Fatalf("callback = %d %s", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	return loc, u.Query().Get("ga4")
}

func (f *ga4Fixture) settingsURL(code string) string {
	return ga4FrontendURL + "/sites/" + f.site.ID + "/settings?tab=import&ga4=" + code
}

func (f *ga4Fixture) connectGA4(t *testing.T) *database.DataImport {
	t.Helper()
	state := f.authURL(t, "")
	if loc, _ := f.callback(t, "code=4%2F0Acode&state="+url.QueryEscape(state)); loc != f.settingsURL("connected") {
		t.Fatalf("connect landed on %s", loc)
	}
	imp, err := f.db.GetSiteDataImport(context.Background(), f.site.ID)
	if err != nil || imp == nil {
		t.Fatalf("no import after connect: %v", err)
	}
	return imp
}

// 🔴 M5-i, OPS-27: GA4's routes are a per-organisation beta (ga4-import). For a team outside it the
// connect, property, hostname and plan-preview routes are the router's own 404, byte for byte, before
// the rate limiter or the permission check runs; for the enrolled team they serve; another team's
// enrolment does not leak. The data-import-disabled kill switch closes all of them, the callback
// included, and without GA4's Google client (development only) none is registered.
func TestDataImportGA4RoutesAreABeta(t *testing.T) {
	gin.SetMode(gin.TestMode)
	member := []struct{ method, path, probe string }{
		{http.MethodPost, "/api/v1/sites/:id/data-imports/ga4/auth-url", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/ga4/auth-url"},
		{http.MethodPost, "/api/v1/sites/:id/data-imports/:importId/ga4/property", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002/ga4/property"},
		{http.MethodPost, "/api/v1/sites/:id/data-imports/:importId/ga4/plan-preview", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002/ga4/plan-preview"},
		{http.MethodPost, "/api/v1/sites/:id/data-imports/:importId/ga4/hostnames", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002/ga4/hostnames"},
	}
	callback := struct{ method, path, probe string }{http.MethodGet, "/api/v1/integrations/ga4/callback", "/api/v1/integrations/ga4/callback?code=x&state=y"}
	// * org is the team ResolveTeam would have authorised; the member chain is not mounted here.
	mount := func(cfg *config.Config, flags features.Flags, org string) *gin.Engine {
		r := gin.New()
		registry := dataimport.NewRegistry(ga4.New(nil, googleoauth.New("cid", "secret")))
		g := r.Group("/api/v1")
		g.Use(func(c *gin.Context) { c.Set("organizationID", org); c.Set("userID", "user-1"); c.Next() })
		MountDataImportSurface(g, cfg, flags, nil, nil, nil, registry)
		MountGA4Callback(r.Group("/api/v1/integrations"), cfg, flags, nil, nil, nil, registry)
		return r
	}
	serve := func(r *gin.Engine, method, probe string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, probe, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	beta := featurestest.New()
	beta.SetFor(features.GA4Import, "org-in")
	control := serve(gin.New(), http.MethodGet, "/api/v1/sites/x/never-existed")
	unmounted := func(t *testing.T, w *httptest.ResponseRecorder, what string) {
		t.Helper()
		if w.Code != http.StatusNotFound || w.Body.String() != control.Body.String() ||
			w.Header().Get("Content-Type") != control.Header().Get("Content-Type") {
			t.Errorf("%s: %d %q (%s), want the router's 404", what, w.Code, w.Body.String(), w.Header().Get("Content-Type"))
		}
	}

	outside := mount(ga4Config(), beta, "org-out")
	for _, route := range member {
		unmounted(t, serve(outside, route.method, route.probe), "a team outside the beta, "+route.method+" "+route.path)
	}
	// * The enrolled team passes the beta. Past it, a POST runs into the rate limiter and the permission
	// * check, which need the database this test does not have, so only the beta's own verdict is read
	// * here; the fixture-based tests below run each route against a real database.
	seen := len(beta.Seen())
	in := mount(ga4Config(), beta, "org-in")
	func() {
		defer func() { _ = recover() }()
		serve(in, member[0].method, member[0].probe)
	}()
	if got := beta.Seen(); len(got) != seen+1 || got[seen].OrganizationID != "org-in" || got[seen].UserID != "user-1" {
		t.Errorf("the beta was evaluated for %+v, want the request's team and person", got[seen:])
	}

	engaged := featurestest.New()
	engaged.SetFor(features.GA4Import, "org-in")
	engaged.Set(features.DataImportDisabled, true)
	stopped := mount(ga4Config(), engaged, "org-in")
	for _, route := range append(member, callback) {
		unmounted(t, serve(stopped, route.method, route.probe), "data-import-disabled engaged, "+route.method+" "+route.path)
	}

	registered := func(r *gin.Engine) map[string]bool {
		out := map[string]bool{}
		for _, ri := range r.Routes() {
			out[ri.Method+" "+ri.Path] = true
		}
		return out
	}
	withClient := registered(in)
	noClient := ga4Config()
	noClient.GA4GoogleClientID, noClient.GA4GoogleClientSecret = "", ""
	without := registered(mount(noClient, beta, "org-in"))
	for _, route := range append(member, callback) {
		if !withClient[route.method+" "+route.path] {
			t.Errorf("with GA4's client: %s %s is not registered", route.method, route.path)
		}
		if without[route.method+" "+route.path] {
			t.Errorf("without GA4's client: %s %s is registered", route.method, route.path)
		}
	}
	// * The shared confirm serves a GA4 import whatever the beta says (the adapter stays registered, so a
	// * started import can finish); only GA4's own routes are a beta.
	if !without["POST /api/v1/sites/:id/data-imports/:importId/confirm"] {
		t.Error("the shared confirm route is missing without GA4")
	}
}

// The sources listing names GA4 only to a team in the ga4-import beta (M5-i), and another team's
// enrolment does not leak into it.
func TestDataImportGA4SourcesListingFollowsTheBeta(t *testing.T) {
	f := newGA4Fixture(t)
	listed := func(r *gin.Engine) bool {
		body := uploadBody(t, send(r, http.MethodGet, f.path("/sources"), nil))
		for _, s := range body["sources"].([]any) {
			if m := s.(map[string]any); m["source"] == sourceid.GA4 {
				return m["kind"] == "oauth"
			}
		}
		return false
	}
	if !listed(f.asMember) {
		t.Fatal("GA4 is not listed for a team in the beta")
	}
	f.flags.SetFor(features.GA4Import, "another-org")
	if listed(f.asMember) {
		t.Fatal("GA4 is listed for a team outside the beta")
	}
	f.flags.SetFor(features.GA4Import)
	if listed(f.asMember) {
		t.Fatal("GA4 is listed with the beta closed to everyone")
	}
}

// 🔴 A callback for a team the beta no longer includes (closed between the consent and Google's
// redirect) answers the router's 404 before any code is exchanged, so a grant Google issued is never
// stored for it.
func TestDataImportGA4CallbackOutsideTheBetaStoresNothing(t *testing.T) {
	f := newGA4Fixture(t)
	state := f.authURL(t, "")
	f.flags.SetFor(features.GA4Import)
	w := httptest.NewRecorder()
	f.public.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/api/v1/integrations/ga4/callback?code=4%2F0Acode&state="+url.QueryEscape(state), nil))
	control := httptest.NewRecorder()
	gin.New().ServeHTTP(control, httptest.NewRequest(http.MethodGet, "/api/v1/integrations/never-existed", nil))
	if w.Code != http.StatusNotFound || w.Body.String() != control.Body.String() {
		t.Fatalf("callback outside the beta = %d %q, want the router's 404", w.Code, w.Body.String())
	}
	if imp, err := f.db.GetSiteDataImport(context.Background(), f.site.ID); err != nil || imp != nil {
		t.Fatalf("an import exists after a callback outside the beta: %+v %v", imp, err)
	}
}

// 🔑 M5-b: the consent URL and the state it carries.
func TestDataImportGA4AuthURL(t *testing.T) {
	f := newGA4Fixture(t)
	w := send(f.asAdmin, http.MethodPost, f.path("/ga4/auth-url"), map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("auth-url = %d %s", w.Code, w.Body.String())
	}
	u, _ := url.Parse(uploadBody(t, w)["url"].(string))
	q := u.Query()
	if q.Get("redirect_uri") != ga4PulseAppURL+"/api/v1/integrations/ga4/callback" ||
		q.Get("scope") != "https://www.googleapis.com/auth/analytics.readonly openid email" ||
		q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("client_id") != "cid.apps.googleusercontent.com" {
		t.Fatalf("consent URL %s", u)
	}
	var claims ga4ImportState
	tok, err := jwt.ParseWithClaims(q.Get("state"), &claims, func(*jwt.Token) (any, error) { return []byte(ga4TestSecret), nil },
		jwt.WithAudience(AudienceGA4ImportState))
	if err != nil || !tok.Valid || claims.SiteID != f.site.ID || claims.OrgID != f.org || claims.UserID != f.admin || claims.ImportID != "" {
		t.Fatalf("state %+v %v", claims, err)
	}
	if left := time.Until(claims.ExpiresAt.Time); left < 9*time.Minute || left > 10*time.Minute {
		t.Fatalf("the state lives %v", left)
	}
	if w := send(f.asMember, http.MethodPost, f.path("/ga4/auth-url"), map[string]any{}); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage = %d", w.Code)
	}
	imp := f.connectGA4(t)
	w = send(f.asAdmin, http.MethodPost, f.path("/ga4/auth-url"), map[string]any{})
	if body := uploadBody(t, w); w.Code != http.StatusConflict || body["code"] != "import_exists" {
		t.Fatalf("a second connect = %d %v", w.Code, body)
	}
	state := f.authURL(t, imp.ID)
	claims = ga4ImportState{}
	if _, err := jwt.ParseWithClaims(state, &claims, func(*jwt.Token) (any, error) { return []byte(ga4TestSecret), nil },
		jwt.WithAudience(AudienceGA4ImportState)); err != nil || claims.ImportID != imp.ID {
		t.Fatalf("a reconnect's state %+v %v", claims, err)
	}
	if w := send(f.asAdmin, http.MethodPost, f.path("/ga4/auth-url"), map[string]any{"import_id": "00000000-0000-0000-0000-000000000009"}); w.Code != http.StatusNotFound {
		t.Fatalf("an unknown import = %d", w.Code)
	}
}

// 🔑 M5-b: the callback creates the import from the verified state alone, seals the refresh token,
// keeps the account for display, and audits WITHOUT the address.
func TestDataImportGA4CallbackConnects(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	if imp.Source != sourceid.GA4 || imp.Kind != sourceid.KindOAuth || imp.Status != database.DataImportAwaitingProperty ||
		imp.ConnectedByUserID == nil || *imp.ConnectedByUserID != f.admin || imp.SourceAccountLabel == nil || *imp.SourceAccountLabel != "owner@example.test" {
		t.Fatalf("import %+v", imp)
	}
	opts := ga4.DecodeOptions(imp.SourceOptions)
	if opts.GoogleSub != "109876543210987654321" || opts.GoogleEmail != "owner@example.test" {
		t.Fatalf("options %s", imp.SourceOptions)
	}
	plain, err := encryption.Decrypt(imp.EncryptedCredential, []byte(pullTestKey))
	if err != nil {
		t.Fatal(err)
	}
	var cred map[string]any
	if json.Unmarshal(plain, &cred) != nil || cred["refresh_token"] != "1//09synthetic-refresh-token" || cred["access_token"] == "" {
		t.Fatalf("sealed %s", plain)
	}
	audits := f.audits(t, "data_import_connected")
	if len(audits) != 1 || strings.Contains(audits[0], "@") || strings.Contains(audits[0], "owner") {
		t.Fatalf("data_import_connected = %v", audits)
	}
	// * The status the member routes serve names the account (the signed-in line), and only there.
	status := uploadBody(t, send(f.asMember, http.MethodGet, f.path("/"+imp.ID), nil))
	if status["google_email"] != "owner@example.test" || status["wait_until"] != nil {
		t.Fatalf("status %v", status)
	}
}

func TestDataImportGA4CallbackRefusals(t *testing.T) {
	f := newGA4Fixture(t)
	root := ga4FrontendURL + "/?ga4=invalid_state"
	sign := func(method jwt.SigningMethod, aud string, exp time.Time) string {
		s, err := jwt.NewWithClaims(method, ga4ImportState{SiteID: f.site.ID, OrgID: f.org, UserID: f.admin,
			RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{aud}, ExpiresAt: jwt.NewNumericDate(exp)}}).SignedString([]byte(ga4TestSecret))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, state := range map[string]string{
		"garbage": "not-a-jwt",
		// * 🔴 Another of Pulse's own HS256 mints over the same secret must not pass as this one.
		"the GSC state's audience":   sign(jwt.SigningMethodHS256, AudienceGSCState, time.Now().Add(time.Minute)),
		"a login session's audience": sign(jwt.SigningMethodHS256, AudienceSession, time.Now().Add(time.Minute)),
		"expired":                    sign(jwt.SigningMethodHS256, AudienceGA4ImportState, time.Now().Add(-time.Minute)),
		// * 🔴 The method guard: only the HS256 Pulse mints, not another algorithm over the same secret.
		"HS512": sign(jwt.SigningMethodHS512, AudienceGA4ImportState, time.Now().Add(time.Minute)),
	} {
		if loc, _ := f.callback(t, "code=c&state="+url.QueryEscape(state)); loc != root {
			t.Errorf("%s: landed on %s", name, loc)
		}
	}
	valid := url.QueryEscape(f.authURL(t, ""))
	f.google.takeRevoked()
	// * 🔑 A refused grant is REVOKED at Google (GA4 has its own client, ruling 29-09-2026): the
	// * refresh token when there is one, else the access token. No grant, nothing to revoke.
	for name, c := range map[string]struct {
		query, exchange string
		status          int
		want            string
		revoked         []string
	}{
		"cancelled consent":           {"error=access_denied&state=" + valid, "token_exchange.json", 200, "denied", nil},
		"another Google error":        {"error=admin_policy_enforced&state=" + valid, "token_exchange.json", 200, "error", nil},
		"no code":                     {"state=" + valid, "token_exchange.json", 200, "error", nil},
		"no refresh token":            {"code=c&state=" + valid, "token_exchange_no_refresh.json", 200, "no_refresh_token", []string{"ya29.a0AfB_synthetic-access-token-no-refresh"}},
		"analytics.readonly unticked": {"code=c&state=" + valid, "token_exchange_no_analytics_scope.json", 200, "denied", []string{"1//09synthetic-refresh-token-partial"}},
		"an exchange Google refuses":  {"code=c&state=" + valid, "invalid_grant.json", 400, "error", nil},
	} {
		f.google.exchange, f.google.exchangeStatus = c.exchange, c.status
		if loc, code := f.callback(t, c.query); code != c.want || loc != f.settingsURL(c.want) {
			t.Errorf("%s: landed on %s", name, loc)
		}
		if got := f.google.takeRevoked(); !reflect.DeepEqual(got, c.revoked) {
			t.Errorf("%s: revoked %v, want %v", name, got, c.revoked)
		}
		if imp, _ := f.db.GetSiteDataImport(context.Background(), f.site.ID); imp != nil {
			t.Fatalf("%s created an import", name)
		}
	}
	f.google.exchange, f.google.exchangeStatus = "token_exchange.json", 200
	// * A member who lost integrations.manage while on Google's screen connects nothing.
	if _, err := f.db.DB().Exec(`UPDATE organization_roles SET permissions = '{}' WHERE id = (SELECT role_id FROM organization_members WHERE user_id = $1)`, f.admin); err != nil {
		t.Fatal(err)
	}
	// * A fresh resolver: the one mounted has cached the role's permissions.
	f.public = gin.New()
	MountGA4Callback(f.public.Group("/api/v1/integrations"), f.cfg, f.flags, f.db, nil, permissions.NewResolver(f.db), f.registry)
	if _, code := f.callback(t, "code=c&state="+valid); code != "forbidden" {
		t.Fatalf("a member who lost the permission: %s", code)
	}
	if got := f.google.takeRevoked(); !reflect.DeepEqual(got, []string{"1//09synthetic-refresh-token"}) {
		t.Fatalf("forbidden: revoked %v, want the new grant", got)
	}
}

// 🔑 M5-b: a reconnect stores the credential on THE SAME ROW, flags an account change in the audit, and
// never puts the address in it.
func TestDataImportGA4Reconnect(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	if err := f.db.FailDataImport(context.Background(), imp.ID, dataimport.CodeReconnectRequired); err != nil {
		t.Fatal(err)
	}
	// * The same Google account: account_changed false.
	if loc, _ := f.callback(t, "code=c&state="+url.QueryEscape(f.authURL(t, imp.ID))); loc != f.settingsURL("reconnected") {
		t.Fatalf("reconnect landed on %s", loc)
	}
	// * Another account.
	f.google.sub, f.google.email = "200000000000000000002", "someone.else@example.test"
	if loc, _ := f.callback(t, "code=c&state="+url.QueryEscape(f.authURL(t, imp.ID))); loc != f.settingsURL("reconnected") {
		t.Fatalf("reconnect landed on %s", loc)
	}
	audits := f.audits(t, "data_import_reconnected")
	if len(audits) != 2 {
		t.Fatalf("audits %v", audits)
	}
	changed := 0
	for _, a := range audits {
		if strings.Contains(a, "@") || strings.Contains(a, "someone") || strings.Contains(a, "owner") {
			t.Fatalf("an address in the audit: %s", a)
		}
		if strings.Contains(a, `"account_changed": true`) {
			changed++
		} else if !strings.Contains(a, `"account_changed": false`) {
			t.Fatalf("no account_changed: %s", a)
		}
	}
	if changed != 1 {
		t.Fatalf("account_changed true in %d of %v", changed, audits)
	}
	after, _ := f.db.GetDataImport(context.Background(), imp.ID)
	if after.ID != imp.ID || after.Status != database.DataImportAwaitingProperty || ga4.DecodeOptions(after.SourceOptions).GoogleSub != "200000000000000000002" ||
		*after.SourceAccountLabel != "someone.else@example.test" {
		t.Fatalf("after reconnect %+v %s", after, after.SourceOptions)
	}
	var n int
	_ = f.db.DB().QueryRow(`SELECT count(*) FROM data_imports WHERE site_id = $1`, f.site.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("%d rows: a reconnect must reuse its row", n)
	}
}

// A reconnect of a PLANNED import keeps its streams and hostnames and takes the new account; an account
// that cannot see the import's property stores nothing.
func TestDataImportGA4ReconnectOfAPlannedImport(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), map[string]any{"property_id": "properties/556606761",
		"stream_ids": []string{"11223344"}, "hostnames": []string{"site.example", "www.site.example"}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", w.Code, w.Body.String())
	}
	f.google.sub, f.google.email = "300000000000000000003", "third@example.test"
	if _, code := f.callback(t, "code=c&state="+url.QueryEscape(f.authURL(t, imp.ID))); code != "reconnected" {
		t.Fatalf("reconnect: %s", code)
	}
	after, _ := f.db.GetDataImport(context.Background(), imp.ID)
	opts := ga4.DecodeOptions(after.SourceOptions)
	if opts.GoogleSub != "300000000000000000003" || opts.GoogleEmail != "third@example.test" || len(opts.StreamIDs) != 1 || len(opts.Hostnames) != 2 {
		t.Fatalf("planned options after reconnect %s", after.SourceOptions)
	}
	before := after.EncryptedCredential
	f.google.summaries = "account_summaries_page2.json" // an account that sees only the Blog property
	f.google.takeRevoked()
	// * The SAME account (sub 3) reconnecting: the import's own stored credential holds that grant, so
	// * the new tokens are discarded, not revoked (reference counting, ruling 29-09-2026).
	if _, code := f.callback(t, "code=c&state="+url.QueryEscape(f.authURL(t, imp.ID))); code != "property_not_found" {
		t.Fatalf("an account that cannot see the property: %s", code)
	}
	if got := f.google.takeRevoked(); len(got) != 0 {
		t.Fatalf("property_not_found with the import's own account: revoked %v, want nothing", got)
	}
	// * Another account nobody holds: its new grant is revoked; the stored one is left as it was.
	f.google.sub, f.google.email = "400000000000000000004", "fourth@example.test"
	if _, code := f.callback(t, "code=c&state="+url.QueryEscape(f.authURL(t, imp.ID))); code != "property_not_found" {
		t.Fatalf("another account that cannot see the property: %s", code)
	}
	if got := f.google.takeRevoked(); !reflect.DeepEqual(got, []string{"1//09synthetic-refresh-token"}) {
		t.Fatalf("property_not_found with an unheld account: revoked %v, want the new grant", got)
	}
	again, _ := f.db.GetDataImport(context.Background(), imp.ID)
	if string(again.EncryptedCredential) != string(before) {
		t.Fatal("a refused reconnect replaced the credential")
	}
}

// 🔑 Ruling 29-09-2026 (replaces M5-c's picker): the SERVER resolves the property; then M5-d's
// hostnames with their shares, and the confirm carrying streams and hostnames into source_options.
func (f *ga4Fixture) resolve(t *testing.T, id string) (int, map[string]any) {
	t.Helper()
	w := send(f.asAdmin, http.MethodPost, f.path("/"+id+"/ga4/property"), map[string]any{})
	return w.Code, uploadBody(t, w)
}

func TestDataImportGA4PropertyHostnamesAndConfirm(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	code, body := f.resolve(t, imp.ID)
	if code != http.StatusOK || body["property_id"] != "properties/556606761" || body["name"] != "Ciphera Test" || body["stream_host"] != "www.site.example" {
		t.Fatalf("resolve = %d %v", code, body)
	}
	// * The matched property's WEB stream ids: what confirm requires (the Android stream is not one).
	if ids, _ := body["stream_ids"].([]any); len(ids) != 1 || ids[0] != "11223344" {
		t.Fatalf("stream_ids %v", body["stream_ids"])
	}
	if w := send(f.asMember, http.MethodPost, f.path("/"+imp.ID+"/ga4/property"), map[string]any{}); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage = %d", w.Code)
	}
	if after, _ := f.db.GetDataImport(context.Background(), imp.ID); after.Status != database.DataImportAwaitingProperty {
		t.Fatalf("resolving moved the import to %s", after.Status)
	}

	w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/ga4/hostnames"), map[string]any{"property_id": "properties/556606761"})
	if w.Code != http.StatusOK {
		t.Fatalf("hostnames = %d %s", w.Code, w.Body.String())
	}
	var hosts struct {
		Hostnames []struct {
			Host      string  `json:"host"`
			Pageviews int64   `json:"pageviews"`
			Share     float64 `json:"share"`
			Suggested bool    `json:"suggested"`
		} `json:"hostnames"`
		TotalPageviews int64 `json:"total_pageviews"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &hosts)
	if len(hosts.Hostnames) != 4 || hosts.TotalPageviews != 1000 || hosts.Hostnames[0].Host != "www.site.example" || hosts.Hostnames[0].Share != 0.8 ||
		!hosts.Hostnames[0].Suggested || !hosts.Hostnames[1].Suggested || hosts.Hostnames[2].Suggested {
		t.Fatalf("hostnames %s", w.Body.String())
	}
	if w := send(f.asMember, http.MethodPost, f.path("/"+imp.ID+"/ga4/hostnames"), map[string]any{"property_id": "properties/556606761"}); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage = %d", w.Code)
	}

	for name, c := range map[string]struct {
		body   map[string]any
		status int
		code   string
	}{
		"no streams or hostnames": {map[string]any{"property_id": "properties/556606761"}, 400, "invalid_request"},
		"an app stream":           {map[string]any{"property_id": "properties/556606761", "stream_ids": []string{"55667788"}, "hostnames": []string{"site.example"}}, 422, "stream_not_found"},
		// * 🔴 D9: a property the server did not resolve is refused, whatever the account can see.
		"another visible property": {map[string]any{"property_id": "properties/333000333", "stream_ids": []string{"44332211"},
			"hostnames": []string{"site.example"}}, 422, "property_mismatch"},
		"a property with no web stream": {map[string]any{"property_id": "properties/222000222", "stream_ids": []string{"99887766"},
			"hostnames": []string{"site.example"}}, 422, "property_mismatch"},
		// * Only the site's own domain and its www. variant (ruling 30-09-2026).
		"another website's hostname": {map[string]any{"property_id": "properties/556606761", "stream_ids": []string{"11223344"},
			"hostnames": []string{"site.example", "status-mirror.example.org"}}, 400, "invalid_selection"},
	} {
		w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), c.body)
		if body := uploadBody(t, w); w.Code != c.status || body["code"] != c.code {
			t.Errorf("%s: %d %v", name, w.Code, body)
		}
	}
	w = send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), map[string]any{"property_id": "properties/556606761",
		"stream_ids": []string{"11223344"}, "hostnames": []string{"site.example", "www.site.example"}, "event_map": map[string]any{"click": "outbound_link"}})
	status := uploadBody(t, w)
	if w.Code != http.StatusOK || status["status"] != "pending" || status["source_timezone"] != "Europe/Brussels" || status["range_start"] != "2026-01-05" {
		t.Fatalf("confirm = %d %v", w.Code, status)
	}
	planned, _ := f.db.GetDataImport(context.Background(), imp.ID)
	opts := ga4.DecodeOptions(planned.SourceOptions)
	if len(opts.StreamIDs) != 1 || opts.StreamIDs[0] != "11223344" || len(opts.Hostnames) != 2 || opts.GoogleSub == "" {
		t.Fatalf("stored options %s", planned.SourceOptions)
	}
	if !strings.Contains(string(planned.Flags), `"event_map"`) {
		t.Fatalf("flags %s", planned.Flags)
	}
}

// The status object's wait_until: when a quota-waiting import resumes, null otherwise.
func TestDataImportGA4StatusCarriesWaitUntil(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	if w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), map[string]any{"property_id": "properties/556606761",
		"stream_ids": []string{"11223344"}, "hostnames": []string{"site.example"}}); w.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", w.Code, w.Body.String())
	}
	until := time.Date(2026, 3, 10, 14, 0, 0, 0, time.UTC)
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET status = 'running' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.MarkDataImportWaiting(context.Background(), imp.ID, until, dataimport.CodeQuotaWaiting); err != nil {
		t.Fatal(err)
	}
	status := uploadBody(t, send(f.asMember, http.MethodGet, f.path("/"+imp.ID), nil))
	if status["status"] != "waiting" || status["error_code"] != "quota_waiting" || status["wait_until"] != "2026-03-10T14:00:00Z" {
		t.Fatalf("status %v", status)
	}
}

// 🔴 google_email appears on the member status route ONLY: never in an audit payload (the callback
// tests read every payload), never on a Warden or /internal/admin surface. This pins, statically, every
// non-test file of the API that may name it.
func TestDataImportGoogleEmailIsNamedOnlyWhereTheCustomerSeesIt(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"data_import_uploads.go": true, "data_import_ga4.go": true}
	// * A GA4 import's address lives in its source options (ga4.Options.GoogleEmail) and its
	// * source_account_label; Search Console's own google_email column is another integration's.
	pattern := regexp.MustCompile(`SourceAccountLabel|\bga4\.(DecodeOptions|Options)\b`)
	tag := regexp.MustCompile("json:\"google_email\"")
	found := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if tag.Match(b) && name != "data_import_uploads.go" {
			t.Errorf("%s serialises google_email: only the member status object may", name)
		}
		if pattern.Match(b) {
			found[name] = true
			if !allowed[name] {
				t.Errorf("%s names the Google account's address: only the member status (data_import_uploads.go) and the GA4 routes may", name)
			}
			if strings.Contains(name, "admin") || strings.Contains(name, "warden") || strings.Contains(name, "internal") {
				t.Errorf("%s is an operator surface and names the address", name)
			}
		}
	}
	// * Control: the walk is not blind.
	if !found["data_import_uploads.go"] || !found["data_import_ga4.go"] {
		t.Fatalf("the scan found %v: it is not reading the files it guards", found)
	}
	// * The audit writer takes no address: every data-import audit call passes the payload map only.
	b, _ := os.ReadFile("data_import_ga4.go")
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, "auditDataImport(") && (pattern.MatchString(line) || strings.Contains(strings.ToLower(line), "email") ||
			strings.Contains(line, "label") || strings.Contains(line, "identity") || strings.Contains(line, "who")) {
			t.Errorf("an audit call names the address: %s", strings.TrimSpace(line))
		}
	}
}

// The two stops (ruling 29-09-2026): no property, or several, with the web-stream HOSTS found as the
// detail; the import stays awaiting_property so "Use another account" can fix it.
func TestDataImportGA4PropertyResolutionStops(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	f.google.summaries = "account_summaries_page2.json" // only the Blog property
	code, body := f.resolve(t, imp.ID)
	if code != http.StatusUnprocessableEntity || body["code"] != "no_matching_property" || body["detail"] != "Web data streams found: blog.other.example" {
		t.Fatalf("no match = %d %v", code, body)
	}
	f.google.summaries = "account_summaries_two_matching.json"
	code, body = f.resolve(t, imp.ID)
	if code != http.StatusUnprocessableEntity || body["code"] != "several_matching_properties" ||
		body["detail"] != "2 properties have a web data stream for site.example, www.site.example" {
		t.Fatalf("several = %d %v", code, body)
	}
	for _, d := range []any{body["detail"], body["error"]} {
		if s, _ := d.(string); strings.Contains(s, "Ciphera") || strings.Contains(s, "@") {
			t.Fatalf("a property name or an address in %q", s)
		}
	}
	if after, _ := f.db.GetDataImport(context.Background(), imp.ID); after.Status != database.DataImportAwaitingProperty {
		t.Fatalf("a stop moved the import to %s", after.Status)
	}
	// * The confirm re-resolves: with two matches, even the right id is refused.
	w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), map[string]any{"property_id": "properties/556606761",
		"stream_ids": []string{"11223344"}, "hostnames": []string{"site.example"}})
	if body := uploadBody(t, w); w.Code != http.StatusUnprocessableEntity || body["code"] != "several_matching_properties" {
		t.Fatalf("confirm with two matches = %d %v", w.Code, body)
	}
}

// 🔑 Ruling 29-09-2026 (reversing D7): GA4 connects with ITS OWN Google client, never Search
// Console's. GA4OAuthClient is what main registers the adapter with.
func TestDataImportGA4UsesItsOwnGoogleClient(t *testing.T) {
	c := GA4OAuthClient(ga4Config())
	u, err := url.Parse(c.AuthCodeURL("https://x.example/cb", "s", ga4Scopes))
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("client_id"); got != "cid.apps.googleusercontent.com" {
		t.Fatalf("GA4 connects as %q, not its own client", got)
	}
	if !c.Configured() || GA4OAuthClient(&config.Config{GoogleClientID: "gsc", GoogleClientSecret: "gsc"}).Configured() {
		t.Fatal("Search Console's client configured GA4")
	}
}

// 🔑 Reference counting in the callback (ruling 29-09-2026): a refused grant is revoked only when no
// live import — any site, any organization — holds a credential of the same Google account; otherwise
// the new tokens are discarded and the other import keeps its grant.
func TestDataImportGA4RefusalKeepsAGrantAnotherImportHolds(t *testing.T) {
	other := newGA4Fixture(t)
	other.connectGA4(t) // sub 109876543210987654321 now holds a live credential on another site
	// * sites.domain is unique: move the other site off the fixture's domain.
	if _, err := other.db.DB().Exec(`UPDATE sites SET domain = 'other-' || left(id::text, 8) || '.example' WHERE id = $1`, other.site.ID); err != nil {
		t.Fatal(err)
	}
	f := newGA4Fixture(t)
	valid := url.QueryEscape(f.authURL(t, ""))
	for name, c := range map[string]struct{ exchange, want string }{
		"no refresh token":            {"token_exchange_no_refresh.json", "no_refresh_token"},
		"analytics.readonly unticked": {"token_exchange_no_analytics_scope.json", "denied"},
	} {
		f.google.exchange = c.exchange
		f.google.takeRevoked()
		if _, code := f.callback(t, "code=c&state="+valid); code != c.want {
			t.Fatalf("%s: %s", name, code)
		}
		if got := f.google.takeRevoked(); len(got) != 0 {
			t.Errorf("%s: revoked %v while another import holds the account's grant", name, got)
		}
	}
	f.google.exchange = "token_exchange.json"
	if _, err := f.db.DB().Exec(`UPDATE organization_roles SET permissions = '{}' WHERE id = (SELECT role_id FROM organization_members WHERE user_id = $1)`, f.admin); err != nil {
		t.Fatal(err)
	}
	f.public = gin.New()
	MountGA4Callback(f.public.Group("/api/v1/integrations"), f.cfg, f.flags, f.db, nil, permissions.NewResolver(f.db), f.registry)
	f.google.takeRevoked()
	if _, code := f.callback(t, "code=c&state="+valid); code != "forbidden" {
		t.Fatalf("forbidden: %s", code)
	}
	if got := f.google.takeRevoked(); len(got) != 0 {
		t.Fatalf("forbidden: revoked %v while another import holds the account's grant", got)
	}
}

// 🔑 The confirm screen's READ-ONLY plan preview (state 5A): Confirm's guards and the adapter's own Plan,
// the totals from one report, and nothing stored.
func TestDataImportGA4PlanPreview(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	body := map[string]any{"property_id": "properties/556606761", "stream_ids": []string{"11223344"}, "hostnames": []string{"site.example", "www.site.example"}}
	before, _ := f.db.GetDataImport(context.Background(), imp.ID)
	audits := func() int {
		var n int
		_ = f.db.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = $1`, f.org).Scan(&n)
		return n
	}
	auditsBefore := audits()

	w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/ga4/plan-preview"), body)
	if w.Code != http.StatusOK {
		t.Fatalf("plan-preview = %d %s", w.Code, w.Body.String())
	}
	brussels, _ := time.LoadLocation("Europe/Brussels")
	end := time.Now().In(brussels).AddDate(0, 0, -1)
	endDay := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	days := int(endDay.Sub(time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)).Hours()/24) + 1
	want := `{"range_start":"2026-01-05","range_end":"` + endDay.Format(time.DateOnly) + `","days":` + strconv.Itoa(days) +
		`,"source_timezone":"Europe/Brussels","site_timezone":"Europe/Brussels","history_clipped":false,"native_start":null,` +
		`"totals":{"visitors":250,"visits":300,"pageviews":700,"events":52}}`
	if got := w.Body.String(); got != want {
		t.Fatalf("plan-preview\n got %s\nwant %s", got, want)
	}

	// * READ-ONLY: the row and the audit log are exactly as they were.
	after, _ := f.db.GetDataImport(context.Background(), imp.ID)
	if after.Status != before.Status || string(after.SourceOptions) != string(before.SourceOptions) || after.StepsTotal != nil ||
		after.RangeStart != nil || string(after.Flags) != string(before.Flags) || after.SourcePropertyID != nil || audits() != auditsBefore {
		t.Fatalf("the preview changed the import: %+v", after)
	}

	// * Preview and confirm run the same Plan: they cannot disagree.
	w = send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), body)
	status := uploadBody(t, w)
	if w.Code != http.StatusOK || status["range_start"] != "2026-01-05" || status["range_end"] != endDay.Format(time.DateOnly) {
		t.Fatalf("confirm = %d %v, preview said 2026-01-05 → %s", w.Code, status, endDay.Format(time.DateOnly))
	}
	if w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/ga4/plan-preview"), body); w.Code != http.StatusConflict {
		t.Fatalf("a preview after confirm = %d", w.Code)
	}
}

func TestDataImportGA4PlanPreviewRefusals(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t)
	path := f.path("/" + imp.ID + "/ga4/plan-preview")
	ok := map[string]any{"property_id": "properties/556606761", "stream_ids": []string{"11223344"}, "hostnames": []string{"site.example"}}
	if w := send(f.asMember, http.MethodPost, path, ok); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage = %d", w.Code)
	}
	for name, c := range map[string]struct {
		body       map[string]any
		fixture    string
		status     int
		wantStatus int
		wantCode   string
	}{
		"no streams":       {map[string]any{"property_id": "properties/556606761", "hostnames": []string{"site.example"}}, "", 0, 400, "invalid_request"},
		"another property": {map[string]any{"property_id": "properties/333000333", "stream_ids": []string{"44332211"}, "hostnames": []string{"site.example"}}, "", 0, 422, "property_mismatch"},
		"no data":          {ok, "report_probe_empty.json", 200, 422, "no_data_in_range"},
		"quota":            {ok, "error_quota_hour.json", 429, 503, "quota_waiting"},
		"a revoked grant":  {ok, "error_unauthenticated.json", 401, 422, "reconnect_required"},
	} {
		f.google.reportFixture, f.google.reportStatus = c.fixture, c.status
		w := send(f.asAdmin, http.MethodPost, path, c.body)
		got := uploadBody(t, w)
		if w.Code != c.wantStatus || got["code"] != c.wantCode {
			t.Errorf("%s: %d %v", name, w.Code, got)
		}
		if c.wantCode == "quota_waiting" && got["wait_until"] == nil {
			t.Errorf("quota: no wait_until in %v", got)
		}
	}
	f.google.reportFixture = ""
	if after, _ := f.db.GetDataImport(context.Background(), imp.ID); after.Status != database.DataImportAwaitingProperty {
		t.Fatalf("a refused preview moved the import to %s", after.Status)
	}
}
