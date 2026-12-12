package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

// * The MCP authorization server end to end, against a real Postgres (the
// * grants, the row locks, the trigger) and a real Redis protocol (miniredis:
// * pending requests, codes, GETDEL, the retry cache), through the SAME
// * router mount production uses (MountMCPSurface). Each test names the
// * threat-model row it proves: an internal note
// * DB-backed: self-skips without TEST_DATABASE_URL.

const (
	oauthTestBase     = "https://pulse-api.test"
	oauthTestFrontend = "https://pulse.test"
	oauthTestSecret   = "mcp-oauth-test-secret-0123456789abcdef"
	oauthTestRedirect = "http://127.0.0.1/callback"
)

type oauthEnv struct {
	db       *database.Client
	mr       *miniredis.Miniredis
	router   *gin.Engine
	org      string
	admin    string
	member   string
	sites    []*database.Site
	clientID string // a DCR client registered through /oauth/register
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	e := &oauthEnv{db: db, mr: mr, org: dbtesting.SeedOrg(t, db), admin: uuid.NewString(), member: uuid.NewString()}
	dbtesting.SeedBuiltinRoles(t, db, e.org)
	dbtesting.SeedOrgMemberAs(t, db, e.org, e.admin, "admin")
	dbtesting.SeedOrgMemberAs(t, db, e.org, e.member, "member")
	e.sites = []*database.Site{dbtesting.SeedSite(t, db, e.org), dbtesting.SeedSite(t, db, e.org)}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM mcp_grants WHERE organization_id = $1`, e.org)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, e.org)
		_, _ = db.DB().Exec(`DELETE FROM api_keys WHERE organization_id = $1`, e.org)
		_, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, e.org)
	})
	// * A plan with room for connections; the cap has its own test.
	if _, err := db.DB().Exec(`INSERT INTO organization_billing (organization_id, plan_id) VALUES ($1, 'business')
		ON CONFLICT (organization_id) DO UPDATE SET plan_id = 'business'`, e.org); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{JWTSecret: oauthTestSecret, FrontendURL: oauthTestFrontend,
		MCPPublicBaseURL: oauthTestBase, Env: "test", RateLimitRequestsPerMin: 1000}
	// * The mcp-disabled kill switch is clear: the surface is served.
	flags := featurestest.New()
	r := gin.New()
	r.Use(CORSMiddleware(cfg, flags))
	resolver := permissions.NewResolver(db)
	MountMCPSurface(r, cfg, flags, db, rdb, resolver, MCPDeps{Store: db, Keys: db, Redis: rdb, Quota: db, Usage: db,
		Docs: fakeDocs{}, Version: "test"}, nil)
	pub := r.Group("/api/public/v1")
	pub.Use(APIKeyAuthMiddleware(db))
	pub.GET("/me", APIKeyMeHandler(db))
	e.router = r

	// * A DCR client, registered the way VS Code would.
	w := e.do(t, http.MethodPost, "/oauth/register", "", "application/json",
		`{"client_name":"Weekly report bot","redirect_uris":["`+oauthTestRedirect+`"],"token_endpoint_auth_method":"none"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", w.Code, w.Body)
	}
	var reg map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &reg)
	e.clientID = reg["client_id"].(string)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM mcp_clients WHERE client_id = $1`, e.clientID) })
	return e
}

// * session mints a Ciphera ID session JWT for a user in the env's org, the
// * shape AuthMiddleware verifies (aud ciphera:pulse).
func (e *oauthEnv) session(t *testing.T, userID, role string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": userID, "org_id": e.org, "role": role,
		"aud": []string{"ciphera:id", "ciphera:pulse"}, "exp": time.Now().Add(15 * time.Minute).Unix(),
	}).SignedString([]byte(oauthTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (e *oauthEnv) do(t *testing.T, method, path, bearer, ctype, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// PULSE-94 Phase 7: header mode is the only mode — approve, connected-apps
	// list and disconnect all resolve their team from X-Pulse-Team now, never
	// a JWT claim (ResolveTeam, team_resolution.go). This suite has exactly
	// one team, e.org, so set it by default; hdr below can still override it
	// for a test that needs to.
	req.Header.Set("X-Pulse-Team", e.org)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.RemoteAddr = "203.0.113.7:4000"
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func pkcePair() (verifier, challenge string) {
	verifier = strings.Repeat("v", 20) + uuid.NewString() // 56 unreserved chars
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// * authorize runs GET /oauth/authorize and returns the pending request id.
func (e *oauthEnv) authorize(t *testing.T, challenge, state string) string {
	t.Helper()
	q := url.Values{"client_id": {e.clientID}, "redirect_uri": {oauthTestRedirect}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {state},
		"scope": {"pulse:read"}, "resource": {oauthTestBase + "/mcp"}}
	w := e.do(t, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", "", "", nil)
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, oauthTestFrontend+"/connect?request=") {
		t.Fatalf("authorize: %d %q %s", w.Code, loc, w.Body)
	}
	return strings.TrimPrefix(loc, oauthTestFrontend+"/connect?request=")
}

// * approve posts the consent and returns the redirect's query.
func (e *oauthEnv) approve(t *testing.T, reqID, bearer, body string) (*httptest.ResponseRecorder, url.Values) {
	t.Helper()
	w := e.do(t, http.MethodPost, "/api/v1/connect/requests/"+reqID+"/approve", bearer, "application/json", body, nil)
	if w.Code != http.StatusOK {
		return w, nil
	}
	var out struct{ Redirect string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	u, err := url.Parse(out.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	return w, u.Query()
}

func (e *oauthEnv) token(t *testing.T, form url.Values) (*httptest.ResponseRecorder, mcpTokenResponse) {
	t.Helper()
	w := e.do(t, http.MethodPost, "/oauth/token", "", "application/x-www-form-urlencoded", form.Encode(), nil)
	var tr mcpTokenResponse
	_ = json.Unmarshal(w.Body.Bytes(), &tr)
	return w, tr
}

// * connect runs the whole flow and returns the issued tokens.
func (e *oauthEnv) connect(t *testing.T, scope string) mcpTokenResponse {
	t.Helper()
	v, ch := pkcePair()
	id := e.authorize(t, ch, "st-1")
	w, q := e.approve(t, id, e.session(t, e.admin, "admin"), scope)
	if q == nil {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	tw, tr := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {v},
		"redirect_uri": {oauthTestRedirect}, "client_id": {e.clientID}, "resource": {oauthTestBase + "/mcp"}})
	if tw.Code != http.StatusOK || tr.AccessToken == "" || tr.RefreshToken == "" {
		t.Fatalf("token: %d %s", tw.Code, tw.Body)
	}
	return tr
}

// * mcpList calls tools/list at /mcp with a bearer and returns the status.
func (e *oauthEnv) mcpList(t *testing.T, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, "/mcp", bearer, "application/json",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, map[string]string{"Accept": "application/json, text/event-stream"})
}

func (e *oauthEnv) auditCount(t *testing.T, action, reason string) int {
	t.Helper()
	var n int
	q := `SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = $2`
	args := []any{e.org, action}
	if reason != "" {
		q += ` AND payload->>'reason' = $3`
		args = append(args, reason)
	}
	_ = e.db.DB().QueryRow(q, args...).Scan(&n)
	return n
}

// ---------- discovery ----------

func TestMCPOAuthDiscoveryDocuments(t *testing.T) {
	e := newOAuthEnv(t)
	w := e.do(t, http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "", "", "", map[string]string{"Origin": "https://inspector.example"})
	var prm map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &prm)
	if w.Code != 200 || prm["resource"] != oauthTestBase+"/mcp" || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("PRM: %d %v %v", w.Code, prm, w.Header())
	}
	if as, _ := prm["authorization_servers"].([]any); len(as) != 1 || as[0] != oauthTestBase {
		t.Errorf("authorization_servers is mandatory under MCP: %v", prm)
	}
	w = e.do(t, http.MethodGet, "/.well-known/oauth-authorization-server", "", "", "", nil)
	var as map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &as)
	for k, want := range map[string]any{"issuer": oauthTestBase, "client_id_metadata_document_supported": true,
		"authorization_response_iss_parameter_supported": true} {
		if as[k] != want {
			t.Errorf("AS metadata %s = %v", k, as[k])
		}
	}
	for _, k := range []string{"code_challenge_methods_supported", "token_endpoint_auth_methods_supported"} {
		if v, _ := as[k].([]any); len(v) != 1 {
			t.Errorf("AS metadata %s = %v", k, as[k])
		}
	}
	// * The 401 names the metadata document (the probe regexp requires it).
	w = e.mcpList(t, "")
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), `resource_metadata="`+oauthTestBase+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Errorf("unauthenticated /mcp: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
}

// ---------- the flow ----------

func TestMCPOAuthConnectReadAndUsage(t *testing.T) {
	e := newOAuthEnv(t)
	tr := e.connect(t, `{"scope_all_sites":false,"site_ids":["`+e.sites[0].ID+`"]}`)
	if tr.TokenType != "Bearer" || tr.Scope != "pulse:read" || tr.ExpiresIn < 3500 {
		t.Errorf("token response: %+v", tr)
	}
	if w := e.mcpList(t, tr.AccessToken); w.Code != 200 {
		t.Fatalf("/mcp with the access token: %d %s", w.Code, w.Body)
	}
	// * list_sites through the grant sees exactly the one site (scope).
	w := e.do(t, http.MethodPost, "/mcp", tr.AccessToken, "application/json",
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_sites","arguments":{}}}`,
		map[string]string{"Accept": "application/json, text/event-stream"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), e.sites[0].ID) || strings.Contains(w.Body.String(), e.sites[1].ID) ||
		!strings.Contains(w.Body.String(), `"credential":"connection"`) {
		t.Fatalf("list_sites via grant: %s", w.Body)
	}
	// * T26: creation is audited; the usage row is attributed to the grant.
	if e.auditCount(t, "mcp_connection_created", "") != 1 {
		t.Error("connection creation not audited")
	}
	// * The usage row is written off the request path (recordMCPUsage, a goroutine with its own 3 s), so it is waited
	// * for, up to 5 s, never slept for: a fixed 300 ms failed main's pipeline once on a loaded runner.
	var n int
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		if err := e.db.DB().QueryRow(`SELECT COUNT(*) FROM api_key_usage u JOIN mcp_grants g ON g.id = u.mcp_grant_id
			WHERE g.organization_id = $1 AND u.tool = 'list_sites' AND u.api_key_id IS NULL`, e.org).Scan(&n); err != nil {
			t.Fatalf("count the grant's usage rows: %v", err)
		}
		if n > 0 || time.Now().After(deadline) {
			break
		}
	}
	if n != 1 {
		t.Errorf("grant usage rows = %d, want 1", n)
	}
	// * T11: a pulse_at_ token is not a REST credential.
	if w := e.do(t, http.MethodGet, "/api/public/v1/me", tr.AccessToken, "", "", nil); w.Code != 401 {
		t.Errorf("pulse_at_ at REST /me: %d", w.Code)
	}
	// * …and a session JWT is not an /mcp credential.
	if w := e.mcpList(t, e.session(t, e.admin, "admin")); w.Code != 401 {
		t.Errorf("session JWT at /mcp: %d", w.Code)
	}
}

// * T6 + T14: errors before the redirect is validated are JSON and never
// * redirect; errors after it go back with state and iss.
func TestMCPOAuthAuthorizeErrors(t *testing.T) {
	e := newOAuthEnv(t)
	_, ch := pkcePair()
	base := url.Values{"client_id": {e.clientID}, "redirect_uri": {oauthTestRedirect}, "response_type": {"code"},
		"code_challenge": {ch}, "code_challenge_method": {"S256"}, "state": {"xyz"}}
	with := func(k, v string) string {
		q := url.Values{}
		for kk, vv := range base {
			q[kk] = vv
		}
		q.Set(k, v)
		return "/oauth/authorize?" + q.Encode()
	}
	for _, bad := range []string{"https://claude.ai.evil.com/cb", "http://127.0.0.1.evil.com/callback",
		oauthTestRedirect + "/extra", oauthTestRedirect + "?x=1", "https://evil.example/cb"} {
		w := e.do(t, http.MethodGet, with("redirect_uri", bad), "", "", "", nil)
		if w.Code != 400 || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "invalid_request") {
			t.Errorf("redirect %s: %d loc=%q", bad, w.Code, w.Header().Get("Location"))
		}
	}
	if w := e.do(t, http.MethodGet, with("client_id", "dcr_aaaaaaaaaaaaaaaaaaaaaaaaaa"), "", "", "", nil); w.Code != 400 || w.Header().Get("Location") != "" {
		t.Errorf("unknown client: %d", w.Code)
	}
	for name, path := range map[string]string{
		"plain PKCE":   with("code_challenge_method", "plain"),
		"no challenge": with("code_challenge", ""),
		"token flow":   with("response_type", "token"),
		"wrong target": with("resource", "https://evil.example/mcp"),
	} {
		w := e.do(t, http.MethodGet, path, "", "", "", nil)
		loc, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != 302 || loc == nil || !strings.HasPrefix(loc.String(), oauthTestRedirect) ||
			loc.Query().Get("error") == "" || loc.Query().Get("state") != "xyz" || loc.Query().Get("iss") != oauthTestBase {
			t.Errorf("%s: %d %q", name, w.Code, w.Header().Get("Location"))
		}
	}
	// * A repeated parameter is refused as JSON.
	if w := e.do(t, http.MethodGet, with("state", "a")+"&state=b", "", "", "", nil); w.Code != 400 || w.Header().Get("Location") != "" {
		t.Errorf("repeated param: %d", w.Code)
	}
	// * An oversized state is an error AFTER the redirect was validated, so it
	// * goes back to the client with its exact state and iss (RFC 6749 §4.1.2.1).
	long := strings.Repeat("s", mcpMaxState+1)
	w := e.do(t, http.MethodGet, with("state", long), "", "", "", nil)
	loc, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != 302 || loc == nil || loc.Query().Get("error") != "invalid_request" || loc.Query().Get("state") != long ||
		loc.Query().Get("iss") != oauthTestBase {
		t.Errorf("oversized state: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// * T24: a request refused before its client is known still spends a limit —
// * per IP for the token endpoint's malformed path, the revoke limit for
// * revoke — and malformed traffic never throttles well-formed traffic.
func TestMCPOAuthMalformedRequestsAreRateLimited(t *testing.T) {
	e := newOAuthEnv(t)
	var last *httptest.ResponseRecorder
	for i := 0; i < limTokenMalformed.limit+1; i++ {
		last = e.do(t, http.MethodPost, "/oauth/token", "", "", "", nil) // no Content-Type, no body
	}
	if last.Code != http.StatusTooManyRequests || last.Header().Get("Retry-After") == "" {
		t.Errorf("malformed token requests: last = %d", last.Code)
	}
	// * A well-formed request from the same address is judged on its merits.
	w := e.do(t, http.MethodPost, "/oauth/token", "", "application/x-www-form-urlencoded",
		url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"pulse_rt_nope"}, "client_id": {e.clientID}}.Encode(), nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_grant") {
		t.Errorf("well-formed request after malformed ones: %d %s", w.Code, w.Body)
	}
	for i := 0; i < limRevoke.limit+1; i++ {
		last = e.do(t, http.MethodPost, "/oauth/revoke", "", "", "", nil)
	}
	if last.Code != http.StatusTooManyRequests {
		t.Errorf("malformed revoke requests: last = %d", last.Code)
	}
}

// * T2, T4, T5: the pending request, the Bearer-only rule, the permission.
func TestMCPOAuthConsentRules(t *testing.T) {
	e := newOAuthEnv(t)
	_, ch := pkcePair()
	id := e.authorize(t, ch, "s")
	adminTok := e.session(t, e.admin, "admin")

	// * The consent view: unverified DCR name, the redirect host, the loopback warning.
	w := e.do(t, http.MethodGet, "/api/v1/connect/requests/"+id, e.session(t, e.member, "member"), "", "", nil)
	var view map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &view)
	if w.Code != 200 || view["client_verified"] != false || view["redirect_host"] != "127.0.0.1" || view["loopback_only"] != true {
		t.Fatalf("consent view: %d %v", w.Code, view)
	}
	if _, leaks := view["user_id"]; leaks {
		t.Error("the consent view must not say who started the request")
	}
	// * A self-registered client gets no brand (so no logo): the key is present and null.
	if b, ok := view["client_brand"]; !ok || b != nil {
		t.Errorf("DCR client_brand = %v (present %v), want null", b, ok)
	}
	// * The pre-registered Cursor client carries its brand, from its id — its
	// * localhost redirect alone says nothing about who it is.
	_, cch := pkcePair()
	cq := url.Values{"client_id": {"pulse-analytics-cursor"}, "redirect_uri": {"http://localhost:8787/callback"}, "response_type": {"code"},
		"code_challenge": {cch}, "code_challenge_method": {"S256"}, "state": {"c"}}
	cw0 := e.do(t, http.MethodGet, "/oauth/authorize?"+cq.Encode(), "", "", "", nil)
	cid := strings.TrimPrefix(cw0.Header().Get("Location"), oauthTestFrontend+"/connect?request=")
	var cview map[string]any
	cw1 := e.do(t, http.MethodGet, "/api/v1/connect/requests/"+cid, adminTok, "", "", nil)
	_ = json.Unmarshal(cw1.Body.Bytes(), &cview)
	if cw1.Code != 200 || cview["client_brand"] != "cursor" || cview["client_verified"] != true {
		t.Errorf("Cursor consent view: %d %v", cw1.Code, cview)
	}

	// * T4: a cookie-authenticated approve is refused.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/connect/requests/"+id+"/approve", strings.NewReader(`{"scope_all_sites":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "access_token", Value: adminTok})
	cw := httptest.NewRecorder()
	e.router.ServeHTTP(cw, req)
	if cw.Code != http.StatusUnauthorized {
		t.Errorf("cookie approve: %d %s", cw.Code, cw.Body)
	}
	// * T5: a member (no integrations.manage) cannot approve; another org's site is refused.
	if w, _ := e.approve(t, id, e.session(t, e.member, "member"), `{"scope_all_sites":true}`); w.Code != http.StatusForbidden {
		t.Errorf("member approve: %d %s", w.Code, w.Body)
	}
	other := dbtesting.SeedSite(t, e.db, dbtesting.SeedOrg(t, e.db))
	if w, _ := e.approve(t, id, adminTok, `{"scope_all_sites":false,"site_ids":["`+other.ID+`"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("foreign site: %d %s", w.Code, w.Body)
	}
	if w, _ := e.approve(t, id, adminTok, `{"scope_all_sites":false,"site_ids":[]}`); w.Code != http.StatusBadRequest {
		t.Errorf("no sites: %d", w.Code)
	}
	// * T2: approve once; a second approve and a deny both find nothing.
	if w, q := e.approve(t, id, adminTok, `{"scope_all_sites":true}`); q == nil || q.Get("iss") != oauthTestBase || q.Get("state") != "s" {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if w, _ := e.approve(t, id, adminTok, `{"scope_all_sites":true}`); w.Code != http.StatusNotFound {
		t.Errorf("second approve: %d", w.Code)
	}
	if w := e.do(t, http.MethodPost, "/api/v1/connect/requests/"+id+"/deny", adminTok, "application/json", `{}`, nil); w.Code != http.StatusNotFound {
		t.Errorf("deny after approve: %d", w.Code)
	}
	// * Deny: any signed-in user, access_denied with iss.
	id2 := e.authorize(t, ch, "d")
	w = e.do(t, http.MethodPost, "/api/v1/connect/requests/"+id2+"/deny", e.session(t, e.member, "member"), "application/json", `{}`, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "access_denied") || !strings.Contains(w.Body.String(), "iss=") {
		t.Errorf("deny: %d %s", w.Code, w.Body)
	}
	if w := e.do(t, http.MethodGet, "/api/v1/connect/requests/"+id2, adminTok, "", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("request after deny: %d", w.Code)
	}
	// * An expired request.
	id3 := e.authorize(t, ch, "x")
	e.mr.FastForward(11 * time.Minute)
	if w := e.do(t, http.MethodGet, "/api/v1/connect/requests/"+id3, adminTok, "", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("expired request: %d", w.Code)
	}
}

// * T7, T8: the code is bound, single-use, burned before the verifier is
// * compared, and a replay revokes what the first redemption produced.
func TestMCPOAuthCodeRedemption(t *testing.T) {
	e := newOAuthEnv(t)
	adminTok := e.session(t, e.admin, "admin")
	code := func() (string, string) {
		v, ch := pkcePair()
		_, q := e.approve(t, e.authorize(t, ch, "s"), adminTok, `{"scope_all_sites":true}`)
		return q.Get("code"), v
	}
	form := func(c, v string, mod func(url.Values)) url.Values {
		f := url.Values{"grant_type": {"authorization_code"}, "code": {c}, "code_verifier": {v},
			"redirect_uri": {oauthTestRedirect}, "client_id": {e.clientID}}
		if mod != nil {
			mod(f)
		}
		return f
	}
	for name, mod := range map[string]func(url.Values){
		"wrong verifier": func(f url.Values) { f.Set("code_verifier", strings.Repeat("w", 50)) },
		"wrong redirect": func(f url.Values) { f.Set("redirect_uri", "http://127.0.0.1/other") },
		"wrong client":   func(f url.Values) { f.Set("client_id", "dcr_bbbbbbbbbbbbbbbbbbbbbbbbbb") },
	} {
		c, v := code()
		if w, _ := e.token(t, form(c, v, mod)); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_grant") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		// * The failed attempt burned the code: the right verifier now fails too.
		if w, _ := e.token(t, form(c, v, nil)); w.Code != 400 {
			t.Errorf("%s: code survived a failed attempt: %d", name, w.Code)
		}
	}
	c, v := code()
	if w, _ := e.token(t, form(c, v, func(f url.Values) { f.Set("resource", "https://evil.example/mcp") })); !strings.Contains(w.Body.String(), "invalid_target") {
		t.Errorf("wrong resource: %s", w.Body)
	}

	// * Replay: the second redemption fails AND the first's tokens die.
	c, v = code()
	w1, tr := e.token(t, form(c, v, nil))
	if w1.Code != 200 {
		t.Fatalf("first redemption: %d %s", w1.Code, w1.Body)
	}
	if w, _ := e.token(t, form(c, v, nil)); w.Code != 400 {
		t.Errorf("replay: %d", w.Code)
	}
	if w := e.mcpList(t, tr.AccessToken); w.Code != 401 {
		t.Errorf("access token survived a code replay: %d", w.Code)
	}
	if e.auditCount(t, "mcp_connection_revoked", "code_replay") != 1 {
		t.Error("code replay not audited")
	}
}

// * T9, T9a, T12: rotation, the benign retry answered with the SAME pair,
// * reuse revokes, and /oauth/revoke kills the live access token.
func TestMCPOAuthRefreshAndRevoke(t *testing.T) {
	e := newOAuthEnv(t)
	tr := e.connect(t, `{"scope_all_sites":true}`)
	refresh := func(rt string) (*httptest.ResponseRecorder, mcpTokenResponse) {
		return e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {e.clientID}})
	}
	w, tr2 := refresh(tr.RefreshToken)
	if w.Code != 200 || tr2.RefreshToken == tr.RefreshToken {
		t.Fatalf("rotate: %d %s", w.Code, w.Body)
	}
	// * A retry within 30 s: the same pair, byte for byte.
	w, tr3 := refresh(tr.RefreshToken)
	if w.Code != 200 || tr3.AccessToken != tr2.AccessToken || tr3.RefreshToken != tr2.RefreshToken {
		t.Fatalf("retry was not answered with the same pair: %d %+v vs %+v", w.Code, tr3, tr2)
	}
	if w := e.mcpList(t, tr2.AccessToken); w.Code != 200 {
		t.Errorf("rotated access token: %d", w.Code)
	}
	// * The retry cache gone (Redis restart): the fallback still yields a usable pair.
	e.mr.FlushAll()
	w, tr4 := refresh(tr.RefreshToken)
	if w.Code != 200 || tr4.RefreshToken == tr2.RefreshToken {
		t.Fatalf("retry without cache: %d %s", w.Code, w.Body)
	}
	if w := e.mcpList(t, tr2.AccessToken); w.Code != 401 {
		t.Error("the superseded access token still works")
	}
	if w := e.mcpList(t, tr4.AccessToken); w.Code != 200 {
		t.Errorf("fallback pair unusable: %d", w.Code)
	}
	// * T12: revoking the refresh token disconnects: the access token dies now.
	w = e.do(t, http.MethodPost, "/oauth/revoke", "", "application/x-www-form-urlencoded",
		url.Values{"token": {tr4.RefreshToken}, "client_id": {e.clientID}}.Encode(), nil)
	if w.Code != 200 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if w := e.mcpList(t, tr4.AccessToken); w.Code != 401 {
		t.Error("access token survived /oauth/revoke")
	}
	if e.auditCount(t, "mcp_connection_revoked", "client") != 1 {
		t.Error("client revoke not audited")
	}
	// * Foreign or unknown tokens: 200, nothing changes.
	w = e.do(t, http.MethodPost, "/oauth/revoke", "", "application/x-www-form-urlencoded",
		url.Values{"token": {"pulse_rt_nope"}, "client_id": {e.clientID}}.Encode(), nil)
	if w.Code != 200 {
		t.Errorf("unknown token revoke: %d", w.Code)
	}

	// * T9: reuse outside the window revokes a fresh connection.
	tr5 := e.connect(t, `{"scope_all_sites":true}`)
	if w, _ := refresh(tr5.RefreshToken); w.Code != 200 {
		t.Fatal(w.Body)
	}
	_, _ = e.db.DB().Exec(`UPDATE mcp_tokens SET rotated_at = NOW() - INTERVAL '31 seconds' WHERE rotated_at IS NOT NULL`)
	if w, _ := refresh(tr5.RefreshToken); w.Code != 400 {
		t.Errorf("late reuse: %d", w.Code)
	}
	if e.auditCount(t, "mcp_connection_revoked", "refresh_reuse") != 1 {
		t.Error("refresh reuse not audited")
	}
}

// * T16, D-TM4: the approver demoted → the next /mcp call is 401 and the
// * connection is revoked; the same on member removal (the lifecycle hook).
func TestMCPOAuthLostPermissionRevokesOnNextCall(t *testing.T) {
	e := newOAuthEnv(t)
	tr := e.connect(t, `{"scope_all_sites":true}`)
	var memberRole string
	_ = e.db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'member'`, e.org).Scan(&memberRole)
	if _, err := e.db.DB().Exec(`UPDATE organization_members SET role_id = $1 WHERE organization_id = $2 AND user_id = $3`,
		memberRole, e.org, e.admin); err != nil {
		t.Fatal(err)
	}
	if w := e.mcpList(t, tr.AccessToken); w.Code != 401 {
		t.Fatalf("demoted approver: %d", w.Code)
	}
	var reason string
	_ = e.db.DB().QueryRow(`SELECT revoked_reason FROM mcp_grants WHERE organization_id = $1`, e.org).Scan(&reason)
	if reason != "permission_lost" {
		t.Errorf("revoked_reason = %q", reason)
	}
	// * The 401 is the SAME bare answer as for an unknown token (T15).
	unknown := e.mcpList(t, "pulse_at_aaaaaaaaaaaaaaaaaaaaaaaaaa_aaaaaa")
	if w := e.mcpList(t, tr.AccessToken); w.Body.String() != unknown.Body.String() {
		t.Errorf("revoked vs unknown bodies differ: %q vs %q", w.Body, unknown.Body)
	}
}

// * T17, D-TM9: a soft-deleted site is not readable by a connection.
func TestMCPOAuthSoftDeletedSiteIsNotFound(t *testing.T) {
	e := newOAuthEnv(t)
	tr := e.connect(t, `{"scope_all_sites":true}`)
	call := func() string {
		w := e.do(t, http.MethodPost, "/mcp", tr.AccessToken, "application/json",
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_install_snippet","arguments":{"site_id":"`+e.sites[0].ID+`"}}}`,
			map[string]string{"Accept": "application/json, text/event-stream"})
		return w.Body.String()
	}
	if b := call(); strings.Contains(b, "site_not_found") {
		t.Fatalf("live site refused: %s", b)
	}
	_, _ = e.db.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, e.sites[0].ID)
	if b := call(); !strings.Contains(b, "site_not_found") {
		t.Errorf("soft-deleted site readable: %s", b)
	}
}

// * PULSE-52 (ruling 24-09-2026): each person may hold
// * plans.MaxMCPConnectionsPerMember connections per workspace, apart from the
// * plan's API keys. On Personal (one key) the key can still be made with
// * three apps connected; a person's next app is refused with the server's
// * words; a reconnection needs no slot; another person has their own.
func TestMCPOAuthConnectionCapIsPerPerson(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	_, _ = e.db.DB().Exec(`UPDATE organization_billing SET plan_id = 'free' WHERE organization_id = $1`, e.org) // one key
	max := plans.MaxMCPConnectionsPerMember

	apps := []string{e.clientID}
	for i := 1; i <= max; i++ {
		w := e.do(t, http.MethodPost, "/oauth/register", "", "application/json",
			fmt.Sprintf(`{"client_name":"Report bot %d","redirect_uris":["%s"],"token_endpoint_auth_method":"none"}`, i, oauthTestRedirect), nil)
		var reg struct {
			ClientID string `json:"client_id"`
		}
		if json.Unmarshal(w.Body.Bytes(), &reg) != nil || w.Code != http.StatusCreated {
			t.Fatalf("register %d: %d %s", i, w.Code, w.Body)
		}
		t.Cleanup(func() { _, _ = e.db.DB().Exec(`DELETE FROM mcp_clients WHERE client_id = $1`, reg.ClientID) })
		apps = append(apps, reg.ClientID)
	}
	type started struct{ reqID, verifier string }
	start := func(client string) started {
		t.Helper()
		v, ch := pkcePair()
		q := url.Values{"client_id": {client}, "redirect_uri": {oauthTestRedirect}, "response_type": {"code"},
			"code_challenge": {ch}, "code_challenge_method": {"S256"}, "state": {"s"}, "scope": {"pulse:read"},
			"resource": {oauthTestBase + "/mcp"}}
		w := e.do(t, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", "", "", nil)
		if w.Code != http.StatusFound {
			t.Fatalf("authorize %s: %d %s", client, w.Code, w.Body)
		}
		return started{strings.TrimPrefix(w.Header().Get("Location"), oauthTestFrontend+"/connect?request="), v}
	}
	redeem := func(client string, s started, code string) *httptest.ResponseRecorder {
		t.Helper()
		w, _ := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {s.verifier},
			"redirect_uri": {oauthTestRedirect}, "client_id": {client}, "resource": {oauthTestBase + "/mcp"}})
		return w
	}
	connectAs := func(client, user string) *httptest.ResponseRecorder {
		t.Helper()
		s := start(client)
		w, q := e.approve(t, s.reqID, e.session(t, user, "admin"), `{"scope_all_sites":true}`)
		if q == nil {
			return w
		}
		return redeem(client, s, q.Get("code"))
	}

	for i := 0; i < max; i++ {
		if w := connectAs(apps[i], e.admin); w.Code != http.StatusOK {
			t.Fatalf("app %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	// * keys count keys only: Personal's one key, with three apps connected
	keyRouter := gin.New()
	keyRouter.Use(setOrg(e.org))
	keyRouter.POST("/api-keys", CreateAPIKeyHandler(e.db))
	role := seedRoleWithPermissions(t, e.db, e.org, []string{"analytics.export"})
	mint := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api-keys", strings.NewReader(
			`{"name":"ci key","role_id":"`+role+`","expires_in_days":30,"scope_all_sites":true}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		keyRouter.ServeHTTP(w, req)
		return w
	}
	if w := mint(); w.Code != http.StatusCreated {
		t.Fatalf("the plan's one key with %d apps connected: %d %s", max, w.Code, w.Body)
	}
	if w := mint(); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "allows 1 active API keys") ||
		strings.Contains(w.Body.String(), "connected apps") {
		t.Errorf("a second key: %d %s, want the keys-only refusal", w.Code, w.Body)
	}

	// * the person's next app: refused at approve, with the words /connect shows
	s := start(apps[max])
	w, _ := e.approve(t, s.reqID, e.session(t, e.admin, "admin"), `{"scope_all_sites":true}`)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "credential_limit_reached") ||
		!strings.Contains(w.Body.String(), fmt.Sprintf("up to %d apps", max)) {
		t.Errorf("over the bound: %d %s", w.Code, w.Body)
	}
	// * a reconnection of an app already held needs no slot
	if w := connectAs(apps[0], e.admin); w.Code != http.StatusOK {
		t.Errorf("a reconnection at the bound: %d %s", w.Code, w.Body)
	}
	if n, _ := e.db.CountLiveMCPGrantsForMember(ctx, e.org, e.admin); n != max {
		t.Errorf("live = %d, want %d", n, max)
	}
	// * another admin in the workspace has their own bound
	other := uuid.NewString()
	dbtesting.SeedOrgMemberAs(t, e.db, e.org, other, "admin")
	if w := connectAs(apps[max], other); w.Code != http.StatusOK {
		t.Errorf("another person: %d %s", w.Code, w.Body)
	}

	// * The race approve cannot see: approved at max-1, redeemed after another
	// * app took the last slot. The redemption is refused, nothing is written.
	_, _ = e.db.DB().Exec(`UPDATE mcp_grants SET revoked_at = NOW(), revoked_reason = 'user'
		WHERE organization_id = $1 AND user_id = $2 AND client_id = $3`, e.org, e.admin, apps[2])
	late := start(apps[max])
	_, q := e.approve(t, late.reqID, e.session(t, e.admin, "admin"), `{"scope_all_sites":true}`)
	if q == nil {
		t.Fatal("approve at max-1 was refused")
	}
	if w := connectAs(apps[2], e.admin); w.Code != http.StatusOK {
		t.Fatalf("the slot-taking app: %d %s", w.Code, w.Body)
	}
	if w := redeem(apps[max], late, q.Get("code")); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "invalid_grant") || !strings.Contains(w.Body.String(), fmt.Sprintf("up to %d apps", max)) {
		t.Errorf("the late redemption: %d %s", w.Code, w.Body)
	}
	if n, _ := e.db.CountLiveMCPGrantsForMember(ctx, e.org, e.admin); n != max {
		t.Errorf("live after the race = %d, want %d", n, max)
	}
}

// * Connected apps: list with server-decided status, disconnect, audit.
func TestMCPOAuthConnectedApps(t *testing.T) {
	e := newOAuthEnv(t)
	tr := e.connect(t, `{"scope_all_sites":true}`)
	adminTok := e.session(t, e.admin, "admin")
	w := e.do(t, http.MethodGet, "/api/v1/connected-apps", adminTok, "", "", nil)
	var list struct {
		Connections []connectedAppView `json:"connections"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if w.Code != 200 || len(list.Connections) != 1 || list.Connections[0].Status != "connected" ||
		list.Connections[0].ClientName != "Weekly report bot" || list.Connections[0].RedirectHost != "127.0.0.1" {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := e.do(t, http.MethodGet, "/api/v1/connected-apps", e.session(t, e.member, "member"), "", "", nil); w.Code != http.StatusForbidden {
		t.Errorf("member list: %d", w.Code)
	}
	id := list.Connections[0].ID
	if w := e.do(t, http.MethodDelete, "/api/v1/connected-apps/"+id, adminTok, "", "", nil); w.Code != http.StatusNoContent {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body)
	}
	if w := e.mcpList(t, tr.AccessToken); w.Code != 401 {
		t.Error("access token survived disconnect")
	}
	if e.auditCount(t, "mcp_connection_revoked", "user") != 1 {
		t.Error("disconnect not audited")
	}
	if w := e.do(t, http.MethodDelete, "/api/v1/connected-apps/"+id, adminTok, "", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("second disconnect: %d", w.Code)
	}
}

// * T1 through the endpoint, T21, T24.
func TestMCPOAuthRegisterGuards(t *testing.T) {
	e := newOAuthEnv(t)
	reg := func(body string, hdr map[string]string) *httptest.ResponseRecorder {
		return e.do(t, http.MethodPost, "/oauth/register", "", "application/json", body, hdr)
	}
	for _, name := range []string{"Сlaude", "C l a u d e", "Cursor"} {
		if w := reg(`{"client_name":"`+name+`","redirect_uris":["https://phish.example/cb"]}`, nil); w.Code != 400 {
			t.Errorf("%q with a foreign redirect registered: %d", name, w.Code)
		}
	}
	if w := reg(`{"client_name":"PULSE analytics","redirect_uris":["https://phish.example/cb"]}`, nil); w.Code != 400 {
		t.Errorf("a Pulse name registered with a foreign redirect: %d", w.Code)
	}
	// * What Docker's MCP gateway sends for a catalog entry named pulse-analytics
	// * (docker/mcp-gateway, measured on production 15-11-2026 as a 400 before the
	// * guard allowed its host).
	if w := reg(`{"client_name":"MCP Gateway - pulse-analytics","redirect_uris":["https://mcp.docker.com/oauth/callback"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"],"client_uri":"https://github.com/docker/mcp-gateway","software_id":"mcp-gateway","software_version":"1.0.0","contacts":["support@docker.com"]}`, nil); w.Code != http.StatusCreated {
		t.Errorf("Docker's gateway registration was refused: %d %s", w.Code, w.Body)
	} else {
		var reg map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &reg)
		t.Cleanup(func() { _, _ = e.db.DB().Exec(`DELETE FROM mcp_clients WHERE client_id = $1`, reg["client_id"]) })
	}
	// * What Cursor's CLI sends when a customer pastes the URL (M4, measured).
	w := reg(`{"client_name":"Cursor","redirect_uris":["http://localhost:8787/callback"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none"}`, nil)
	if w.Code != http.StatusCreated {
		t.Errorf("Cursor's own DCR registration was refused: %d %s", w.Code, w.Body)
	} else {
		var reg map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &reg)
		t.Cleanup(func() { _, _ = e.db.DB().Exec(`DELETE FROM mcp_clients WHERE client_id = $1`, reg["client_id"]) })
	}
	for name, body := range map[string]string{
		"confidential":  `{"client_name":"x","redirect_uris":["https://x.example/cb"],"token_endpoint_auth_method":"client_secret_basic"}`,
		"custom scheme": `{"client_name":"x","redirect_uris":["myapp://cb"]}`,
		"no redirects":  `{"client_name":"x","redirect_uris":[]}`,
		"implicit":      `{"client_name":"x","redirect_uris":["https://x.example/cb"],"grant_types":["implicit"]}`,
		"too big":       `{"client_name":"` + strings.Repeat("x", 9<<10) + `","redirect_uris":["https://x.example/cb"]}`,
	} {
		if w := reg(body, nil); w.Code != 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	// * T21: a browser cannot call it.
	if w := reg(`{"client_name":"x","redirect_uris":["https://x.example/cb"]}`, map[string]string{"Origin": "https://evil.example"}); w.Code != 400 ||
		w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("browser register: %d %v", w.Code, w.Header())
	}
	// * T24: the per-IP limit answers 429 with Retry-After.
	var last *httptest.ResponseRecorder
	for i := 0; i < limRegister.limit+1; i++ {
		last = reg(`{"client_name":"bot","redirect_uris":["https://x.example/cb"]}`, nil)
	}
	if last.Code != http.StatusTooManyRequests || last.Header().Get("Retry-After") == "" {
		t.Errorf("rate limit: %d", last.Code)
	}
}

// * T23: /oauth/authorize's query values never reach the request log.
func TestMCPOAuthAuthorizeQueryIsNotLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	r := gin.New()
	r.Use(RequestLoggerMiddleware())
	r.GET("/oauth/authorize", func(c *gin.Context) { c.Status(302) })
	r.GET("/sites", func(c *gin.Context) { c.Status(200) })
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?state=SECRETSTATE&code_challenge=CHALLENGEVALUE&redirect_uri=http%3A%2F%2F127.0.0.1%2Fcb", nil)
	r.ServeHTTP(httptest.NewRecorder(), req)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/sites?page=2", nil))
	out := buf.String()
	for _, v := range []string{"SECRETSTATE", "CHALLENGEVALUE", "127.0.0.1"} {
		if strings.Contains(out, v) {
			t.Errorf("logged %s: %s", v, out)
		}
	}
	if !strings.Contains(out, "state=[REDACTED]") || !strings.Contains(out, "/sites?page=2") {
		t.Errorf("log line shape changed: %s", out)
	}
}

// * mcpSurfaceRoutes is every route MountMCPSurface registers (MountMCP, MountMCPOAuth and the
// * consent API). TestMCPSurfaceIsOneFlag fails on a route in either place and not the other, so a
// * route added to the surface cannot escape the check below.
var mcpSurfaceRoutes = []struct{ method, path, probe string }{
	{http.MethodPost, "/mcp", "/mcp"},
	{http.MethodGet, "/mcp", "/mcp"},
	{http.MethodDelete, "/mcp", "/mcp"},
	{http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource/mcp"},
	{http.MethodGet, "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource"},
	{http.MethodGet, "/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server"},
	{http.MethodGet, "/oauth/authorize", "/oauth/authorize?state=s&code_challenge=c&redirect_uri=http%3A%2F%2F127.0.0.1%2Fcb"},
	{http.MethodPost, "/oauth/token", "/oauth/token"},
	{http.MethodPost, "/oauth/register", "/oauth/register"},
	{http.MethodPost, "/oauth/revoke", "/oauth/revoke"},
	{http.MethodGet, "/api/v1/connect/requests/:id", "/api/v1/connect/requests/x"},
	{http.MethodPost, "/api/v1/connect/requests/:id/deny", "/api/v1/connect/requests/x/deny"},
	{http.MethodPost, "/api/v1/connect/requests/:id/approve", "/api/v1/connect/requests/x/approve"},
	{http.MethodGet, "/api/v1/connected-apps", "/api/v1/connected-apps"},
	{http.MethodDelete, "/api/v1/connected-apps/:id", "/api/v1/connected-apps/x"},
}

// * mcpSurfaceRouter mounts the surface the way the server does, with nothing behind it (a nil
// * database, Redis and resolver): enough to show what the gate answers, and what a served surface
// * answers without credentials. The headers every real response carries are set before routing,
// * by middleware that also runs for an unmatched path.
func mcpSurfaceRouter(flags features.Flags) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{FrontendURL: oauthTestFrontend, MCPPublicBaseURL: oauthTestBase}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, flags), SecurityHeadersMiddleware())
	MountMCPSurface(r, cfg, flags, nil, nil, nil, MCPDeps{}, nil)
	return r
}

// * T24a: ONE flag. With mcp-disabled engaged, every path of the surface is the router's 404 and
// * every discovery preflight gets the ordinary headers: byte for byte what a path that never
// * existed answers, so nothing fingerprints the surface and none of its handlers runs. Released,
// * the surface is back, and until the rules have loaded it is served (the switch fails open).
// *
// * MUTATION CHECK: drop KillSwitchGate from MountMCPSurface's group and every engaged subtest goes
// * red; make CORSMiddleware ignore the switch and the discovery preflight subtest does.
func TestMCPSurfaceIsOneFlag(t *testing.T) {
	flags := featurestest.New()
	r := mcpSurfaceRouter(flags)

	t.Run("the table is the surface", func(t *testing.T) {
		registered := map[string]bool{}
		for _, ri := range r.Routes() {
			registered[ri.Method+" "+ri.Path] = true
		}
		for _, route := range mcpSurfaceRoutes {
			if !registered[route.method+" "+route.path] {
				t.Errorf("%s %s is in the table and not registered", route.method, route.path)
			}
		}
		if len(registered) != len(mcpSurfaceRoutes) {
			t.Errorf("the surface registers %d routes, the table lists %d: keep them in step", len(registered), len(mcpSurfaceRoutes))
		}
	})

	t.Run("served while the switch is clear", func(t *testing.T) {
		// * The documents are readable from any origin, uncredentialed.
		pre := serveRaw(r, http.MethodOptions, "/.well-known/oauth-authorization-server", map[string]string{
			"Origin": "https://assistant.example", "Access-Control-Request-Method": "GET"})
		if pre.status != http.StatusNoContent || !strings.Contains(pre.header, "Access-Control-Allow-Origin:[*]") ||
			strings.Contains(pre.header, "Access-Control-Allow-Credentials") {
			t.Errorf("preflight of a discovery document: %s", pre)
		}
		doc := serveRaw(r, http.MethodGet, "/.well-known/oauth-authorization-server", map[string]string{"Origin": "https://assistant.example"})
		if doc.status != http.StatusOK || !strings.Contains(doc.body, `"issuer":"`+oauthTestBase+`"`) ||
			!strings.Contains(doc.header, "Access-Control-Allow-Origin:[*]") {
			t.Errorf("discovery document: %s", doc)
		}
		// * /mcp reaches its own authentication, which challenges with the metadata URL.
		mcp := serveRaw(r, http.MethodPost, "/mcp", nil)
		if mcp.status != http.StatusUnauthorized || !strings.Contains(mcp.header, "resource_metadata=") {
			t.Errorf("POST /mcp without credentials: %s", mcp)
		}
	})

	flags.Set(features.MCPDisabled, true)
	t.Run("engaged: every path is the router's 404", func(t *testing.T) {
		for _, route := range mcpSurfaceRoutes {
			for _, hdr := range []map[string]string{nil, {"Origin": "https://assistant.example"}, {"Authorization": "Bearer x"}} {
				assertAnswersAsUnmounted(t, r, route.method, route.probe, hdr)
			}
		}
	})
	t.Run("engaged: a discovery preflight gets the ordinary headers", func(t *testing.T) {
		for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
			hdr := map[string]string{"Origin": "https://assistant.example", "Access-Control-Request-Method": "GET"}
			// * An unmounted path's preflight is CORS's ordinary 204, not a 404.
			control := assertSameAsUnmounted(t, r, http.MethodOptions, p, hdr)
			if control.status != http.StatusNoContent || strings.Contains(control.header, "Access-Control-Allow-Origin:[*]") {
				t.Fatalf("the control preflight is not the ordinary answer: %s", control)
			}
			if get := serveRaw(r, http.MethodGet, p, hdr); strings.Contains(get.header, "Access-Control-Allow-Origin:[*]") {
				t.Errorf("GET %s with MCP off still answers with the any-origin header: %s", p, get)
			}
		}
	})

	// * Fail open: Unleash has not answered yet (a pod's first seconds, or a server that is down),
	// * and the engaged switch is not known. A surface that serves callers keeps serving.
	flags.SetReady(false)
	t.Run("rules not loaded: served, the switch fails open", func(t *testing.T) {
		if doc := serveRaw(r, http.MethodGet, "/.well-known/oauth-authorization-server", nil); doc.status != http.StatusOK {
			t.Errorf("discovery document before the rules loaded: %s", doc)
		}
		if mcp := serveRaw(r, http.MethodPost, "/mcp", nil); mcp.status != http.StatusUnauthorized {
			t.Errorf("POST /mcp before the rules loaded: %s", mcp)
		}
	})
	flags.SetReady(true)
	t.Run("rules loaded: engaged again", func(t *testing.T) {
		assertAnswersAsUnmounted(t, r, http.MethodGet, "/.well-known/oauth-authorization-server", nil)
		assertAnswersAsUnmounted(t, r, http.MethodPost, "/mcp", nil)
	})

	flags.Set(features.MCPDisabled, false)
	t.Run("released: served again", func(t *testing.T) {
		if doc := serveRaw(r, http.MethodGet, "/.well-known/oauth-authorization-server", nil); doc.status != http.StatusOK {
			t.Errorf("discovery document after the switch was released: %s", doc)
		}
		if mcp := serveRaw(r, http.MethodPost, "/mcp", nil); mcp.status != http.StatusUnauthorized {
			t.Errorf("POST /mcp after the switch was released: %s", mcp)
		}
	})
}

// * Every registered limiter's rate_limited cell exists before any request, so
// * the FIRST trip after a restart moves an increase() (a cell born at 1 does
// * not). The registry is what newMCPLimiter builds, so a new limiter is covered
// * without editing this test.
func TestMCPOAuthLimitersArePrewarmed(t *testing.T) {
	warmMCPOAuthMetrics()
	have := map[string]bool{}
	ch := make(chan prometheus.Metric, 4096)
	metrics.MCPOAuth.Collect(ch)
	close(ch)
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		l := map[string]string{}
		for _, p := range d.GetLabel() {
			l[p.GetName()] = p.GetValue()
		}
		if l["outcome"] == "rate_limited" && l["client_kind"] == "unknown" {
			have[l["endpoint"]] = true
		}
	}
	if len(mcpLimiters) < 6 {
		t.Fatalf("only %d limiters registered", len(mcpLimiters))
	}
	for _, lim := range mcpLimiters {
		if !have[lim.name] {
			t.Errorf("limiter %q has no pre-warmed rate_limited cell", lim.name)
		}
	}
}

// * Every allowlisted CIMD host has warm fetch cells before its first fetch,
// * so PulseMcpClientMetadataFailing sees the FIRST failure after a restart.
// * Read from mcpCIMDHosts, so a host added to the allowlist is covered
// * without editing this test (PULSE-53: vscode.dev was once missed).
func TestMCPOAuthCIMDHostsArePrewarmed(t *testing.T) {
	warmMCPOAuthMetrics()
	have := map[string]bool{}
	ch := make(chan prometheus.Metric, 4096)
	metrics.MCPCIMDFetch.Collect(ch)
	close(ch)
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		l := map[string]string{}
		for _, p := range d.GetLabel() {
			l[p.GetName()] = p.GetValue()
		}
		if l["outcome"] == "unreachable" {
			have[l["host"]] = true
		}
	}
	if len(mcpCIMDHosts) < 3 {
		t.Fatalf("only %d allowlisted hosts", len(mcpCIMDHosts))
	}
	for h := range mcpCIMDHosts {
		if !have[h] {
			t.Errorf("allowlisted host %q has no pre-warmed fetch cell", h)
		}
	}
}
