package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// mockSiteLister returns a fixed set of sites regardless of the organization
// asked for, so a handler that forgets to filter by scope is caught rather than
// accidentally covered by the fixture.
type mockSiteLister struct {
	sites []*database.Site
	err   error
	asked string
}

func (m *mockSiteLister) ListSitesByOrganizationID(_ context.Context, orgID string) ([]*database.Site, error) {
	m.asked = orgID
	return m.sites, m.err
}

// mockOrgNameReader stands in for PublicOrgNameReader. An empty (nil) rows
// map is the default — the same "not copied yet" state GetOrganizationsByIDs'
// own doc describes — so a bare mock leaves organization.name null exactly as
// it was before PULSE-92 wired this read.
type mockOrgNameReader struct {
	rows map[string]database.OrganizationDirectoryRow
	err  error
}

func (m *mockOrgNameReader) GetOrganizationsByIDs(_ context.Context, _ []string) (map[string]database.OrganizationDirectoryRow, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.rows, nil
}

func siteFixture(id, slug string, orgID string) *database.Site {
	lastEvent := time.Now().Add(-2 * time.Minute)
	return &database.Site{
		ID:             id,
		UserID:         "11111111-1111-1111-1111-111111111111",
		OrganizationID: &orgID,
		Domain:         slug + ".example.com",
		Name:           slug,
		Slug:           slug,
		Timezone:       "Europe/Brussels",
		IsPublic:       true,
		LastEventAt:    &lastEvent,
		CreatedAt:      time.Now().Add(-30 * 24 * time.Hour),
	}
}

// publicV1Router builds the route shape main.go uses, so the handler runs
// behind the real authentication middleware rather than against a hand-set
// context. Authorization on this surface is spread across the middleware and
// the handler, and testing the handler alone would not exercise it.
func publicV1Router(store APIKeyStore, path string, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(store))
	g.GET(path, handler)
	return r
}

func callAuthed(t *testing.T, r *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	token, _, _, _ := apikey.Generate(apikey.PrefixLive)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// * /me is the only endpoint that can tell a legitimate owner why their key was
// * refused, so it has to say enough to be useful — and nothing more. The key
// * record it reads from carries created_by_user_id, which is exactly the class
// * of identifier this surface was audited to remove.
func TestMeDescribesTheKeyWithoutLeakingIdentity(t *testing.T) {
	key := liveKey()
	key.Name = "Grafana dashboard"
	key.KeyLast4 = "chju"
	key.CreatedByUserID = "11111111-1111-1111-1111-111111111111"

	rec := callAuthed(t, publicV1Router(&mockAPIKeyStore{key: key}, "/me", APIKeyMeHandler(&mockOrgNameReader{})), "/api/public/v1/me")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var env publicv1.MeEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if env.Data.Key.Name != "Grafana dashboard" {
		t.Errorf("key name = %q", env.Data.Key.Name)
	}
	if env.Data.Key.Last4 != "chju" {
		t.Errorf("key last4 = %q", env.Data.Key.Last4)
	}
	if env.Data.Organization.ID != testOrgA {
		t.Errorf("organization id = %q", env.Data.Organization.ID)
	}
	// * Never used means null, not the zero time. A UI reading a zero time
	// * claims the key was last used in the year 1.
	if env.Data.Key.LastUsedAt != nil {
		t.Errorf("an unused key reported last_used_at = %v", env.Data.Key.LastUsedAt)
	}

	// * The walk is over decoded JSON rather than the struct, so a leak
	// * introduced by a json tag is caught the same as one introduced by a
	// * field.
	assertNoForbiddenKeys(t, rec.Body.Bytes(), "/me")
}

// * THE scope assertion for this endpoint. A key naming one site must not be
// * able to enumerate its organization's other sites — that is the whole
// * meaning of per-site scoping, and the failure mode is silent: every site
// * comes back with a 200 and nothing looks wrong.
func TestListSitesReturnsOnlyScopedSites(t *testing.T) {
	key := liveKey() // scoped to testSiteA only
	lister := &mockSiteLister{sites: []*database.Site{
		siteFixture(testSiteA, "granted", testOrgA),
		siteFixture(testSiteB, "not-granted", testOrgA),
	}}

	rec := callAuthed(t,
		publicV1Router(&mockAPIKeyStore{key: key}, "/sites", APIKeyListSitesHandler(lister)),
		"/api/public/v1/sites")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var env publicv1.SitesEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if len(env.Data) != 1 {
		t.Fatalf("returned %d sites %+v, want only the one the key is scoped to", len(env.Data), env.Data)
	}
	if env.Data[0].ID != testSiteA {
		t.Errorf("returned site %s, want %s", env.Data[0].ID, testSiteA)
	}
	if env.Data[0].Slug != "granted" {
		t.Errorf("slug = %q; the CLI resolves names locally and needs it", env.Data[0].Slug)
	}
	if env.Data[0].LastEventAt == nil {
		t.Error("last_event_at missing; it answers 'is this site reporting?'")
	}

	assertNoForbiddenKeys(t, rec.Body.Bytes(), "/sites")
}

// * The org-wide case, which must not accidentally become the only case: if
// * the scope filter were dropped, the test above would fail but this one would
// * still pass, so both are needed to pin the behaviour from either side.
func TestListSitesOrgWideKeySeesEverySiteInItsOrg(t *testing.T) {
	key := liveKey()
	key.ScopeAllSites = true
	key.SiteIDs = nil

	lister := &mockSiteLister{sites: []*database.Site{
		siteFixture(testSiteA, "one", testOrgA),
		siteFixture(testSiteB, "two", testOrgA),
	}}

	rec := callAuthed(t,
		publicV1Router(&mockAPIKeyStore{key: key}, "/sites", APIKeyListSitesHandler(lister)),
		"/api/public/v1/sites")

	var env publicv1.SitesEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(env.Data) != 2 {
		t.Errorf("org-wide key saw %d of 2 sites", len(env.Data))
	}
}

// * The listing is scoped by the KEY's organization, never by anything the
// * caller supplies. A query parameter that could redirect it would be a
// * cross-tenant read with a 200.
func TestListSitesIgnoresCallerSuppliedOrganization(t *testing.T) {
	key := liveKey()
	key.ScopeAllSites = true
	lister := &mockSiteLister{sites: []*database.Site{siteFixture(testSiteA, "one", testOrgA)}}

	callAuthed(t,
		publicV1Router(&mockAPIKeyStore{key: key}, "/sites", APIKeyListSitesHandler(lister)),
		"/api/public/v1/sites?organization_id="+testOrgB+"&org="+testOrgB)

	if lister.asked != testOrgA {
		t.Errorf("listed sites for organization %q, want the key's own %q", lister.asked, testOrgA)
	}
}

// * An organization with no readable sites must serialize as [], not null. A
// * client that ranges over the result without a nil check is the normal case,
// * and null is how a JSON client gets a type error instead of an empty list.
func TestListSitesEmptyIsAnArrayNotNull(t *testing.T) {
	lister := &mockSiteLister{sites: nil}
	rec := callAuthed(t,
		publicV1Router(&mockAPIKeyStore{key: liveKey()}, "/sites", APIKeyListSitesHandler(lister)),
		"/api/public/v1/sites")

	if got := rec.Body.String(); !strings.Contains(got, `"data":[]`) {
		t.Errorf("empty result serialized as %s, want data:[]", got)
	}
}

// * A failed lookup must surface as an error, not as an empty list. Returning
// * [] on a database failure tells a customer their organization has no sites,
// * which is a wrong answer delivered with a 200 — the silent-failure mode the
// * engineering principles rule out.
func TestListSitesSurfacesLookupFailure(t *testing.T) {
	lister := &mockSiteLister{err: context.DeadlineExceeded}
	rec := callAuthed(t,
		publicV1Router(&mockAPIKeyStore{key: liveKey()}, "/sites", APIKeyListSitesHandler(lister)),
		"/api/public/v1/sites")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; an empty list would report 'no sites' for a failed query", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"type":"server_error"`) {
		t.Errorf("error body %s does not use the documented shape", rec.Body.String())
	}
}

// * Neither endpoint may set the session context keys. Restated here rather
// * than relying on the middleware's own test because these are the first
// * handlers on the surface that run without a :id param, and a handler is free
// * to call c.Set itself.
func TestPublicV1HandlersNeverSetSessionIdentity(t *testing.T) {
	forbidden := []string{"userID", "organizationID", "organizationRole"}

	cases := map[string]struct {
		path    string
		route   string
		handler gin.HandlerFunc
	}{
		"me":    {"/api/public/v1/me", "/me", APIKeyMeHandler(&mockOrgNameReader{})},
		"sites": {"/api/public/v1/sites", "/sites", APIKeyListSitesHandler(&mockSiteLister{})},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			present := map[string]any{}
			gin.SetMode(gin.TestMode)
			r := gin.New()
			g := r.Group("/api/public/v1")
			g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: liveKey()}))
			g.GET(tc.route, tc.handler, func(c *gin.Context) {
				for _, k := range forbidden {
					if v, ok := c.Get(k); ok {
						present[k] = v
					}
				}
			})

			callAuthed(t, r, tc.path)

			for _, k := range forbidden {
				if v, ok := present[k]; ok {
					t.Errorf("context key %q was set to %v — it lets a key reach EnsureMembership and RequirePermission Path 3", k, v)
				}
			}
		})
	}
}

func assertNoForbiddenKeys(t *testing.T, body []byte, label string) {
	t.Helper()
	var tree any
	if err := json.Unmarshal(body, &tree); err != nil {
		t.Fatalf("%s: decode: %v", label, err)
	}
	if found := findForbiddenKeys(t, tree, label); len(found) > 0 {
		t.Errorf("%s leaked tenant identifiers at %v", label, found)
	}
	// * created_by_user_id is not in forbiddenPublicKeys (which predates this
	// * surface), so it is asserted explicitly. It is a user identifier on a
	// * record this endpoint reads from directly.
	if strings.Contains(string(body), "created_by_user_id") {
		t.Errorf("%s exposes created_by_user_id: %s", label, body)
	}
}

// * /sites reports the timezone a query will actually resolve in, so the value
// * a client reads here is the value it can pass to its own date library.
// * Publishing the stored empty string would describe our storage rather than
// * our behaviour.
func TestListSitesReportsAResolvableTimezone(t *testing.T) {
	unset := siteFixture(testSiteA, "no-timezone", testOrgA)
	unset.Timezone = ""

	key := liveKey()
	rec := callAuthed(t,
		publicV1Router(&mockAPIKeyStore{key: key}, "/sites", APIKeyListSitesHandler(&mockSiteLister{sites: []*database.Site{unset}})),
		"/api/public/v1/sites")

	var env publicv1.SitesEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(env.Data) != 1 {
		t.Fatalf("got %d sites", len(env.Data))
	}
	if env.Data[0].Timezone != "UTC" {
		t.Errorf("timezone = %q, want UTC — an empty string is not a zone a client can use", env.Data[0].Timezone)
	}
}
