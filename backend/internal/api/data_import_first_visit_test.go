package api

// A new import waits for the site's first visit, for a team with the setup flow's beta (data_import_first_visit.go).
// The decision, the refusal and the guard over every create or start call need no database; the route tests run
// against a real Postgres, as every other import route test does, and self-skip without one (dbtesting.OpenDB).

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// firstVisitRefusalBody is the refusal, byte for byte: 409's body carries the stable code and the approved sentence,
// written out here so that a change to either is a change to this test.
const firstVisitRefusalBody = `{"code":"first_visit_required","error":"Add the script first. After the first visit, you can bring in this site's history from another analytics tool."}`

const (
	fvTeam      = "6f1d2a7e-0000-4000-8000-000000000001"
	fvOtherTeam = "6f1d2a7e-0000-4000-8000-000000000002"
)

// The decision: refused only for a team with the setup flow's beta AND a site Pulse has counted no visit from. The
// flag is evaluated for the site's team and nobody else, as SetupFlowTeams evaluates it.
func TestNewImportWaitsForFirstVisitDecision(t *testing.T) {
	if features.SetupFlow != "setup-flow" {
		t.Fatalf("the setup flow's beta is %q; want setup-flow, the name the dashboard and the list of betas use", features.SetupFlow)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	team, other := fvTeam, fvOtherTeam
	site := func(org *string, first, last *time.Time) *database.Site {
		return &database.Site{ID: "site", OrganizationID: org, FirstEventAt: first, LastEventAt: last}
	}
	beta := featurestest.New()
	beta.SetFor(features.SetupFlow, team)
	noBeta := featurestest.New()
	otherBeta := featurestest.New()
	otherBeta.SetFor(features.SetupFlow, other)

	for _, c := range []struct {
		name  string
		flags features.Flags
		site  *database.Site
		want  bool
	}{
		{"beta, never visited", beta, site(&team, nil, nil), true},
		// * InstallStatusAt reads a site with only one of the two stamps as never visited, and so does the gate.
		{"beta, first stamp alone", beta, site(&team, at(time.Hour), nil), true},
		{"beta, visited a minute ago", beta, site(&team, at(time.Minute), at(time.Minute)), false},
		// * A site that went quiet has still had its first visit.
		{"beta, visited once, quiet for a month", beta, site(&team, at(60*24*time.Hour), at(30*24*time.Hour)), false},
		{"no beta, never visited", noBeta, site(&team, nil, nil), false},
		{"another team's beta, never visited", otherBeta, site(&team, nil, nil), false},
		{"no flags", nil, site(&team, nil, nil), false},
		{"a site with no team", beta, site(nil, nil, nil), false},
		{"no site", beta, nil, false},
	} {
		if got := importWaitsForFirstVisit(c.flags, c.site, now); got != c.want {
			t.Errorf("%s: waits = %v, want %v", c.name, got, c.want)
		}
	}
	probe := featurestest.New()
	probe.SetFor(features.SetupFlow, team)
	importWaitsForFirstVisit(probe, site(&team, nil, nil), now)
	if seen := probe.Seen(); len(seen) != 1 || seen[0] != (features.Subject{OrganizationID: team}) {
		t.Errorf("the beta was evaluated for %+v; want the site's team alone", seen)
	}
	// * Until the rules have loaded no team has a beta, so nothing waits.
	beta.SetReady(false)
	if importWaitsForFirstVisit(beta, site(&team, nil, nil), now) {
		t.Error("a new import waits before the rules have loaded")
	}
}

// The refusal: 409 with the stable code and the approved sentence, and nothing at all when the import does not wait.
func TestNewImportWaitsForFirstVisitRefusal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	team := fvTeam
	flags := featurestest.New()
	flags.SetFor(features.SetupFlow, team)
	h := &dataImportRoutes{flags: flags, now: time.Now}
	serve := func(site *database.Site) (*httptest.ResponseRecorder, bool) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		refused := h.refuseBeforeFirstVisit(c, site)
		return w, refused
	}
	w, refused := serve(&database.Site{ID: "site", OrganizationID: &team})
	if !refused || w.Code != http.StatusConflict || w.Body.String() != firstVisitRefusalBody {
		t.Fatalf("never visited = %v %d %s; want 409 %s", refused, w.Code, w.Body.String(), firstVisitRefusalBody)
	}
	seen := time.Now().Add(-time.Hour)
	w, refused = serve(&database.Site{ID: "site", OrganizationID: &team, FirstEventAt: &seen, LastEventAt: &seen})
	if refused || w.Body.Len() != 0 {
		t.Fatalf("visited = %v %d %q; want nothing written", refused, w.Code, w.Body.String())
	}
}

// 🔑 Every call in the API that creates an import or starts one sits in a function that asks for the site's first
// visit, and no other function asks. A new create or start path written without the gate fails here, before any route
// test is written for it, and so does a read route that starts asking. A reconnect (ReconnectDataImport*) is not on
// the list: it creates and starts nothing new.
func TestNewImportWaitsForFirstVisitAtEveryCreateOrStart(t *testing.T) {
	creates := map[string]bool{"CreateDataImport": true, "CreateUploadDataImport": true, "ConfirmSelected": true,
		"Confirm": true, "StoreDataImportPlan": true}
	gates := map[string]bool{"refuseBeforeFirstVisit": true, "importWaitsForFirstVisit": true}
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var found, asking, ungated []string
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var creating, gated bool
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch f := call.Fun.(type) {
				case *ast.SelectorExpr:
					creating = creating || creates[f.Sel.Name]
					gated = gated || gates[f.Sel.Name]
				case *ast.Ident:
					gated = gated || gates[f.Name]
				}
				return true
			})
			where := name + ": " + fn.Name.Name
			// * The gate's own file defines it; it is not a route.
			if gated && name != "data_import_first_visit.go" {
				asking = append(asking, where)
			}
			if !creating {
				continue
			}
			found = append(found, where)
			if !gated {
				ungated = append(ungated, where)
			}
		}
	}
	sort.Strings(found)
	sort.Strings(asking)
	// * The four functions that create or start an import today: if this list moves, the gate's list in
	// * data_import_first_visit.go moves with it.
	want := []string{"data_import_ga4.go: serve", "data_import_pull.go: confirmProperty", "data_import_pull.go: connectMatomo",
		"data_import_uploads.go: createUpload"}
	if strings.Join(found, "\n") != strings.Join(want, "\n") {
		t.Errorf("the functions that create or start an import are\n  %s\nwant\n  %s", strings.Join(found, "\n  "), strings.Join(want, "\n  "))
	}
	if len(ungated) > 0 {
		t.Errorf("these create or start an import without asking for the site's first visit:\n  %s", strings.Join(ungated, "\n  "))
	}
	// * The functions that ask: those four, and GA4's sign-in URL, which sends a new import to Google. A read, a
	// * preview, a batch, a status or a delete that asked would refuse a site that has an import of its own.
	wantAsking := []string{"data_import_ga4.go: ga4AuthURL", "data_import_ga4.go: serve", "data_import_pull.go: confirmProperty",
		"data_import_pull.go: connectMatomo", "data_import_uploads.go: createUpload"}
	if strings.Join(asking, "\n") != strings.Join(wantAsking, "\n") {
		t.Errorf("the functions that ask for the site's first visit are\n  %s\nwant\n  %s", strings.Join(asking, "\n  "), strings.Join(wantAsking, "\n  "))
	}
}

// firstVisitRouter is the import surface as user, mounted as routerAs and pullRouter mount it, with flags the test
// holds (the setup flow's beta is switched on and off between requests).
func (f *uploadFixture) firstVisitRouter(t *testing.T, user string, flags features.Flags, registry *dataimport.Registry) *gin.Engine {
	t.Helper()
	roleID, err := f.db.GetMemberRoleID(context.Background(), f.org, user)
	if err != nil {
		t.Fatalf("resolve role id for %s in %s: %v", user, f.org, err)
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
	if !MountDataImportSurface(g, &config.Config{EncryptionKey: pullTestKey}, flags, f.db, nil, permissions.NewResolver(f.db), registry) {
		t.Fatal("the surface did not mount")
	}
	return r
}

// markVisited stamps the site's first visit as ingest does (sites.first_event_at and last_event_at).
func (f *uploadFixture) markVisited(t *testing.T) {
	t.Helper()
	if _, err := f.db.DB().Exec(`UPDATE sites SET first_event_at = now(), last_event_at = now() WHERE id = $1`, f.site.ID); err != nil {
		t.Fatal(err)
	}
}

// siteImport is the site's live import, nil when there is none.
func (f *uploadFixture) siteImport(t *testing.T) *database.DataImport {
	t.Helper()
	imp, err := f.db.GetSiteDataImport(context.Background(), f.site.ID)
	if err != nil {
		t.Fatal(err)
	}
	return imp
}

func wantFirstVisitRefusal(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusConflict || w.Body.String() != firstVisitRefusalBody {
		t.Fatalf("%s = %d %s; want 409 %s", what, w.Code, w.Body.String(), firstVisitRefusalBody)
	}
}

func wantStatus(t *testing.T, what string, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("%s = %d %s; want %d", what, w.Code, w.Body.String(), status)
	}
}

// An upload: the create waits for the first visit with the beta, and only the create. The reads, the batches of an
// upload that exists, its status and its delete do not.
func TestNewImportWaitsForFirstVisitUpload(t *testing.T) {
	f := newUploadFixture(t)
	flags := featurestest.New()
	r := f.firstVisitRouter(t, f.admin, flags, dataimport.NewRegistry())

	// * Beta, never visited: refused, and nothing stored or audited.
	flags.SetFor(features.SetupFlow, f.org)
	wantFirstVisitRefusal(t, "create, beta, never visited", sendCtx(uploadSetupCtx(), r, http.MethodPost, f.path(""), createBody()))
	if imp := f.siteImport(t); imp != nil {
		t.Fatalf("a refused create stored an import: %+v", imp)
	}
	if got := f.audits(t, "data_import_started"); len(got) != 0 {
		t.Fatalf("a refused create was audited: %v", got)
	}
	// * The reads do not wait.
	wantStatus(t, "sources, beta, never visited", send(r, http.MethodGet, f.path("/sources"), nil), http.StatusOK)
	wantStatus(t, "upload-window, beta, never visited", send(r, http.MethodGet, f.path("/upload-window?source=plausible"), nil), http.StatusOK)

	// * No beta, never visited: as before.
	flags.SetFor(features.SetupFlow)
	w := sendCtx(uploadSetupCtx(), r, http.MethodPost, f.path(""), createBody())
	wantStatus(t, "create, no beta, never visited", w, http.StatusCreated)
	id := uploadBody(t, w)["id"].(string)

	// * Beta again: the upload that exists takes its batches, answers its status and can be deleted.
	flags.SetFor(features.SetupFlow, f.org)
	w = send(r, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, dailyRows(ago(60), ago(59))))
	wantStatus(t, "a batch of an upload that exists, beta, never visited", w, http.StatusOK)
	if body := uploadBody(t, w); body["status"] != "running" {
		t.Fatalf("the batch = %v", body)
	}
	wantStatus(t, "status, beta, never visited", send(r, http.MethodGet, f.path("/"+id), nil), http.StatusOK)
	wantStatus(t, "delete, beta, never visited", send(r, http.MethodDelete, f.path("/"+id), nil), http.StatusNoContent)

	// * Beta, visited: as before.
	f.markVisited(t)
	wantStatus(t, "create, beta, visited", sendCtx(uploadSetupCtx(), r, http.MethodPost, f.path(""), createBody()), http.StatusCreated)
}

// Matomo: a new connect and a confirm (which starts the import) wait for the first visit with the beta. The property
// list, the events preview, a reconnect of the import that exists, its status and its delete do not, and a refused
// connect never calls Matomo.
func TestNewImportWaitsForFirstVisitMatomo(t *testing.T) {
	f := newPullFixture(t)
	// * The deletes below queue their tokens for revocation; registered after the fixture, this runs before its site
	// * is deleted.
	t.Cleanup(func() {
		_, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id IN (SELECT id FROM data_imports WHERE site_id = $1)`, f.site.ID)
	})
	flags := featurestest.New()
	f.asAdmin = f.firstVisitRouter(t, f.admin, flags, dataimport.NewRegistry(f.adapter))
	connect := map[string]any{"base_url": "https://matomo.example.test", "token": "the-token"}

	// * Beta, never visited: the connect is refused before Matomo is called, and nothing is stored.
	flags.SetFor(features.SetupFlow, f.org)
	w, _ := f.connect(t, connect)
	wantFirstVisitRefusal(t, "connect, beta, never visited", w)
	if f.adapter.connects != 0 {
		t.Fatalf("a refused connect called Matomo %d times", f.adapter.connects)
	}
	if imp := f.siteImport(t); imp != nil {
		t.Fatalf("a refused connect stored an import: %+v", imp)
	}

	// * No beta, never visited: as before.
	flags.SetFor(features.SetupFlow)
	w, body := f.connect(t, connect)
	wantStatus(t, "connect, no beta, never visited", w, http.StatusCreated)
	id := body["id"].(string)

	// * Beta: what the import that exists is asked does not wait, and its confirm does.
	flags.SetFor(features.SetupFlow, f.org)
	wantStatus(t, "properties, beta, never visited", send(f.asAdmin, http.MethodGet, f.path("/matomo/properties?import_id="+id), nil), http.StatusOK)
	wantStatus(t, "events-preview, beta, never visited",
		send(f.asAdmin, http.MethodPost, f.path("/"+id+"/events-preview"), map[string]any{"property_id": "1"}), http.StatusOK)
	reconnect := map[string]any{"base_url": "https://matomo.example.test", "token": "a-new-token", "import_id": id}
	w, _ = f.connect(t, reconnect)
	wantStatus(t, "reconnect, beta, never visited", w, http.StatusOK)
	wantStatus(t, "status, beta, never visited", send(f.asAdmin, http.MethodGet, f.path("/"+id), nil), http.StatusOK)
	wantFirstVisitRefusal(t, "confirm, beta, never visited",
		send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"}))
	if imp := f.siteImport(t); imp == nil || imp.Status != database.DataImportAwaitingProperty || imp.StepsTotal != nil {
		t.Fatalf("a refused confirm moved the import: %+v", imp)
	}
	if got := f.audits(t, "data_import_started"); len(got) != 0 {
		t.Fatalf("a refused confirm was audited: %v", got)
	}

	// * No beta, never visited: the confirm starts it, as before. Then it is deleted, with the beta.
	flags.SetFor(features.SetupFlow)
	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"})
	wantStatus(t, "confirm, no beta, never visited", w, http.StatusOK)
	if body := uploadBody(t, w); body["status"] != "pending" {
		t.Fatalf("confirm = %v", body)
	}
	flags.SetFor(features.SetupFlow, f.org)
	wantStatus(t, "delete, beta, never visited", send(f.asAdmin, http.MethodDelete, f.path("/"+id), nil), http.StatusNoContent)

	// * Beta, visited: a new connect and its confirm, as before.
	f.markVisited(t)
	w, body = f.connect(t, connect)
	wantStatus(t, "connect, beta, visited", w, http.StatusCreated)
	id = body["id"].(string)
	wantStatus(t, "confirm, beta, visited",
		send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"}), http.StatusOK)
	wantStatus(t, "delete, beta, visited", send(f.asAdmin, http.MethodDelete, f.path("/"+id), nil), http.StatusNoContent)
}

// exchangeCount is how many authorization codes the fake Google has exchanged.
func (g *fakeGoogleAPI) exchangeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.exchanges
}

// GA4, a new import: the sign-in URL is refused before the person is sent to Google, and a callback for a new import
// (its state minted before the beta reached the team) lands the Google window on first_visit_required without
// exchanging the code, so nothing is stored and nothing is revoked.
func TestNewImportWaitsForFirstVisitGA4Connect(t *testing.T) {
	f := newGA4Fixture(t)
	state := url.QueryEscape(f.authURL(t, "")) // * no beta, never visited: as before

	f.flags.SetFor(features.SetupFlow, f.org)
	wantFirstVisitRefusal(t, "auth-url, beta, never visited", send(f.asAdmin, http.MethodPost, f.path("/ga4/auth-url"), map[string]any{}))
	exchanged := f.google.exchangeCount()
	if loc, code := f.callback(t, "code=4%2F0Acode&state="+state); code != "first_visit_required" || loc != f.settingsURL("first_visit_required") {
		t.Fatalf("callback, beta, never visited, landed on %s", loc)
	}
	if n := f.google.exchangeCount(); n != exchanged {
		t.Fatalf("the callback exchanged %d codes for a new import that waits", n-exchanged)
	}
	if got := f.google.takeRevoked(); len(got) != 0 {
		t.Fatalf("the callback revoked %v", got)
	}
	if imp := f.siteImport(t); imp != nil {
		t.Fatalf("the callback stored an import: %+v", imp)
	}

	// * No beta, never visited: the same state connects, as before.
	f.flags.SetFor(features.SetupFlow)
	if loc, _ := f.callback(t, "code=4%2F0Acode&state="+state); loc != f.settingsURL("connected") {
		t.Fatalf("callback, no beta, never visited, landed on %s", loc)
	}

	// * Beta, visited: the sign-in URL and the callback, as before, once that import is deleted (with the beta: a
	// * delete does not wait).
	imp := f.siteImport(t)
	if imp == nil {
		t.Fatal("no import after the callback connected")
	}
	f.flags.SetFor(features.SetupFlow, f.org)
	wantStatus(t, "delete, beta, never visited", send(f.asAdmin, http.MethodDelete, f.path("/"+imp.ID), nil), http.StatusNoContent)
	f.markVisited(t)
	if loc, _ := f.callback(t, "code=4%2F0Acode&state="+url.QueryEscape(f.authURL(t, ""))); loc != f.settingsURL("connected") {
		t.Fatalf("callback, beta, visited, landed on %s", loc)
	}
}

// GA4, an import that exists: its reconnect (the sign-in URL and the callback), the property, the hostnames, the plan
// preview and its status do not wait; its confirm, which starts it, does.
func TestNewImportWaitsForFirstVisitGA4ExistingImport(t *testing.T) {
	f := newGA4Fixture(t)
	imp := f.connectGA4(t) // * no beta, never visited: as before
	f.flags.SetFor(features.SetupFlow, f.org)

	if _, code := f.callback(t, "code=c&state="+url.QueryEscape(f.authURL(t, imp.ID))); code != "reconnected" {
		t.Fatalf("a reconnect, beta, never visited, landed on %s", code)
	}
	if code, body := f.resolve(t, imp.ID); code != http.StatusOK {
		t.Fatalf("property, beta, never visited = %d %v", code, body)
	}
	property := map[string]any{"property_id": "properties/556606761"}
	wantStatus(t, "hostnames, beta, never visited", send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/ga4/hostnames"), property), http.StatusOK)
	choice := map[string]any{"property_id": "properties/556606761", "stream_ids": []string{"11223344"},
		"hostnames": []string{"site.example", "www.site.example"}}
	wantStatus(t, "plan-preview, beta, never visited", send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/ga4/plan-preview"), choice), http.StatusOK)
	wantStatus(t, "status, beta, never visited", send(f.asMember, http.MethodGet, f.path("/"+imp.ID), nil), http.StatusOK)
	wantFirstVisitRefusal(t, "confirm, beta, never visited", send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), choice))
	if after := f.siteImport(t); after == nil || after.Status != database.DataImportAwaitingProperty || after.StepsTotal != nil {
		t.Fatalf("a refused confirm moved the import: %+v", after)
	}

	// * Beta, visited: the confirm starts it, as before.
	f.markVisited(t)
	w := send(f.asAdmin, http.MethodPost, f.path("/"+imp.ID+"/confirm"), choice)
	wantStatus(t, "confirm, beta, visited", w, http.StatusOK)
	if body := uploadBody(t, w); body["status"] != "pending" {
		t.Fatalf("confirm = %v", body)
	}
}
