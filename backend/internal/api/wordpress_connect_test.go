package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// * "Connect to Pulse" in the WordPress plugin end to end, against a real Postgres (the sites, the roles, the team's
// * limit, the connections, the audit log) and miniredis (the requests, the codes, GETDEL, the limits), through the
// * same mount the server uses. Each test names the rule of the design (§) or the review (S) it proves:
// * an internal note, an internal note
// * DB-backed: self-skips without TEST_DATABASE_URL. Every test name is in
// * ci/selectors/test/integration/internal/api/wordpress-connect.txt.

type wpEnv struct {
	db     *database.Client
	mr     *miniredis.Miniredis
	router *gin.Engine
	flags  *featurestest.Fake
	w      *WordPressConnect
	org    string
	admin  string
	member string
}

func newWPEnv(t *testing.T) *wpEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	e := &wpEnv{db: db, mr: mr, org: dbtesting.SeedOrg(t, db), admin: uuid.NewString(), member: uuid.NewString()}
	dbtesting.SeedBuiltinRoles(t, db, e.org)
	dbtesting.SeedOrgMemberAs(t, db, e.org, e.admin, "admin")
	dbtesting.SeedOrgMemberAs(t, db, e.org, e.member, "member")
	dbtesting.SetOrgPlan(t, db, e.org, "business")
	e.cleanupOrg(t, e.org)

	cfg := &config.Config{JWTSecret: wpTestSecret, FrontendURL: wpTestFrontend, Env: "test", RateLimitRequestsPerMin: 1000}
	e.flags = featurestest.New()
	e.flags.SetFor(features.SetupFlow, e.org)
	resolver := permissions.NewResolver(db)
	e.w = &WordPressConnect{DB: db, Redis: rdb, Flags: e.flags, Perms: resolver, FrontendURL: wpTestFrontend}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, e.flags), SecurityHeadersMiddleware())
	mountWordPressConnect(r, cfg, e.w)
	// * The site's connections (B8), on the chain the protected group gives them in main.go.
	prot := r.Group("/api/v1")
	prot.Use(AuthMiddleware(cfg, nil), RequireAuth(), ResolveTeam(db), RequireTeam(), CSRFMiddleware(), RequireJSONContentType())
	requirePerm := func(p permissions.Permission) gin.HandlerFunc { return RequirePermission(db, resolver, p) }
	prot.GET("/sites/:id/connections", requirePerm(permissions.IntegrationsManage), ListSiteConnectionsHandler(db))
	prot.DELETE("/sites/:id/connections/:connection_id", requirePerm(permissions.IntegrationsManage), DeleteSiteConnectionHandler(db))
	e.router = r
	return e
}

// cleanupOrg removes what the flows write for a team: its sites (their connections go with them) and its audit rows.
func (e *wpEnv) cleanupOrg(t *testing.T, org string) {
	t.Cleanup(func() {
		_, _ = e.db.DB().Exec(`DELETE FROM sites WHERE organization_id = $1`, org)
		_, _ = e.db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
	})
}

func (e *wpEnv) session(t *testing.T, userID string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": userID, "aud": []string{"ciphera:id", "ciphera:pulse"}, "exp": time.Now().Add(15 * time.Minute).Unix(),
	}).SignedString([]byte(wpTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// call sends one request. user "" sends no session; team "" sends no X-Pulse-Team.
func (e *wpEnv) call(t *testing.T, method, path, user, team, ctype, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	h := map[string]string{}
	for k, v := range hdr {
		h[k] = v
	}
	if user != "" {
		h["Authorization"] = "Bearer " + e.session(t, user)
	}
	if team != "" {
		h["X-Pulse-Team"] = team
	}
	return wpServe(e.router, method, path, body, ctype, h)
}

func wpHost() string { return "wp-" + uuid.NewString()[:12] + ".example.com" }

// authorize parks a request for host (its own admin page as the return) and returns its id and PKCE verifier.
func (e *wpEnv) authorize(t *testing.T, host string) (id, verifier string) {
	t.Helper()
	verifier, challenge := wpPKCE(uuid.NewString())
	q := url.Values{"site": {"https://" + host}, "return": {wpReturnFor(host)}, "state": {wpTestState},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "v": {"1.5.0"}}
	loc := wpLocation(t, e.router, q.Encode())
	id, ok := strings.CutPrefix(loc, wpCardPrefix)
	if !ok || !validRequestID(id) {
		t.Fatalf("authorize: %q", loc)
	}
	return id, verifier
}

func (e *wpEnv) read(t *testing.T, id, user, team string) (int, map[string]any) {
	t.Helper()
	w := e.call(t, http.MethodGet, wpRequestsPath+"/"+id, user, team, "", "", nil)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// approve posts the approval and returns the answer and, on a 200, the code its redirect carries.
func (e *wpEnv) approve(t *testing.T, id, user, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	w := e.call(t, http.MethodPost, wpRequestsPath+"/"+id+"/approve", user, e.org, "application/json", body, nil)
	if w.Code != http.StatusOK {
		return w, ""
	}
	var out struct {
		Redirect string `json:"redirect"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	m := regexp.MustCompile(`&pulse_code=(pulse_wc_[a-z2-7]{26}_[a-z2-7]{6})&pulse_state=`).FindStringSubmatch(out.Redirect)
	if m == nil {
		t.Fatalf("approve's redirect carries no code: %q", out.Redirect)
	}
	return w, m[1]
}

func (e *wpEnv) token(t *testing.T, code, verifier, ret string, hdr map[string]string) (*httptest.ResponseRecorder, map[string]string) {
	t.Helper()
	f := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "return": {ret}}
	w := wpServe(e.router, http.MethodPost, wpTokenPath, f.Encode(), "application/x-www-form-urlencoded", hdr)
	var out map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func (e *wpEnv) status(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()
	return wpServe(e.router, http.MethodGet, wpStatusPath, "", "", map[string]string{"Authorization": "Bearer " + token})
}

func (e *wpEnv) revoke(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()
	return wpServe(e.router, http.MethodPost, wpRevokePath, "", "", map[string]string{"Authorization": "Bearer " + token})
}

// connect runs the whole flow for host as the admin and returns the token's answer.
func (e *wpEnv) connect(t *testing.T, host, expect string) map[string]string {
	t.Helper()
	id, verifier := e.authorize(t, host)
	body := `{"expect":"new","timezone":"Europe/Brussels"}`
	if expect == "yours" {
		_, got := e.read(t, id, e.admin, e.org)
		body = fmt.Sprintf(`{"expect":"yours","site_id":%q}`, got["site_id"])
	}
	w, code := e.approve(t, id, e.admin, body)
	if code == "" {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	tw, out := e.token(t, code, verifier, wpReturnFor(host), nil)
	if tw.Code != http.StatusOK {
		t.Fatalf("token: %d %s", tw.Code, tw.Body)
	}
	return out
}

// seedSiteAt puts a site at host into org (in the bin when deleted) and returns its id.
func (e *wpEnv) seedSiteAt(t *testing.T, org, host string, deleted bool) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := e.db.DB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug, deleted_at)
		VALUES ($1, $2, $3, $4, $4, $5, CASE WHEN $6::boolean THEN NOW() END)`,
		id, uuid.NewString(), org, host, "wp-"+id, deleted); err != nil {
		t.Fatalf("seed site: %v", err)
	}
	t.Cleanup(func() { _, _ = e.db.DB().Exec(`DELETE FROM sites WHERE id = $1`, id) })
	return id
}

func (e *wpEnv) sitesAt(t *testing.T, host string) []string {
	t.Helper()
	rows, err := e.db.DB().Query(`SELECT id::text FROM sites WHERE domain = $1`, host)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

func (e *wpEnv) auditPayloads(t *testing.T, org, action string) []map[string]any {
	t.Helper()
	rows, err := e.db.DB().Query(`SELECT COALESCE(actor_id::text, ''), payload FROM org_audit_log
		WHERE org_id = $1 AND action = $2 ORDER BY occurred_at`, org, action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var actor string
		var raw []byte
		if err := rows.Scan(&actor, &raw); err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		_ = json.Unmarshal(raw, &m)
		m["_actor"] = actor
		out = append(out, m)
	}
	return out
}

func wpKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------- the whole flow ----------

// A new site, from "Connect to Pulse" to "Receiving visits" and the plugin's Disconnect, as the contract says each
// answer looks.
func TestWordPressConnectRoundTripNewSite(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	id, verifier := e.authorize(t, host)

	// * The signed-out card (§2.2).
	w := e.call(t, http.MethodGet, wpRequestsPath+"/"+id+"/preview", "", "", "", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"host":"`+host+`"`) || !strings.Contains(w.Body.String(), `"public":true`) {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	// * The signed-in card (§2.3).
	code, got := e.read(t, id, e.admin, e.org)
	team, _ := got["team"].(map[string]any)
	if code != http.StatusOK || got["outcome"] != "new" || got["host"] != host || got["return_host"] != host ||
		team["id"] != e.org || team["name"] != "Test Org" {
		t.Fatalf("read: %d %v", code, got)
	}
	if want := []string{"expires_at", "host", "outcome", "return_host", "team"}; !equalStringSlices(wpKeys(got), want) {
		t.Errorf("read's keys %v, want %v (site_id and limit only with their outcomes)", wpKeys(got), want)
	}

	// * Connect (§2.4).
	aw, wc := e.approve(t, id, e.admin, `{"expect":"new","timezone":"Europe/Brussels"}`)
	var approved struct {
		Redirect string `json:"redirect"`
		Created  bool   `json:"created"`
	}
	_ = json.Unmarshal(aw.Body.Bytes(), &approved)
	if want := wpReturnFor(host) + "&pulse_code=" + wc + "&pulse_state=" + wpTestState; approved.Redirect != want || !approved.Created {
		t.Fatalf("approve: %s, want the redirect %s and created", aw.Body, want)
	}
	if ttl := e.mr.TTL(wpCodeKey(mcpDigest(wc))); ttl != 10*time.Minute {
		t.Errorf("the code lives %v, want 10 minutes", ttl)
	}
	sites := e.sitesAt(t, host)
	if len(sites) != 1 {
		t.Fatalf("%d sites at %s", len(sites), host)
	}
	var name, tz string
	if err := e.db.DB().QueryRow(`SELECT name, timezone FROM sites WHERE id = $1`, sites[0]).Scan(&name, &tz); err != nil ||
		name != host || tz != "Europe/Brussels" {
		t.Errorf("the site is named %q in %q (%v), want the host and the browser's zone", name, tz, err)
	}
	created := e.auditPayloads(t, e.org, "site_created")
	if len(created) != 1 || created[0]["via"] != "wordpress" || created[0]["domain"] != host || created[0]["_actor"] != e.admin {
		t.Errorf("site_created rows: %v", created)
	}

	// * The plugin's swap (§2.6).
	tw, tok := e.token(t, wc, verifier, wpReturnFor(host), nil)
	var key string
	_ = e.db.DB().QueryRow(`SELECT site_key FROM sites WHERE id = $1`, sites[0]).Scan(&key)
	if tw.Code != http.StatusOK || tok["site_id"] != sites[0] || tok["domain"] != host || tok["site_key"] != key ||
		!regexp.MustCompile(`^pulse_ws_[a-z2-7]{26}_[a-z2-7]{6}$`).MatchString(tok["status_token"]) || len(tok) != 5 ||
		tw.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token: %d %s", tw.Code, tw.Body)
	}
	if _, err := uuid.Parse(tok["connection_id"]); err != nil {
		t.Errorf("connection_id %q", tok["connection_id"])
	}
	var stored []byte
	if err := e.db.DB().QueryRow(`SELECT token_hash FROM site_connections WHERE id = $1`, tok["connection_id"]).Scan(&stored); err != nil ||
		!bytes.Equal(stored, apikey.Hash(tok["status_token"])) {
		t.Errorf("the connection holds %x (%v), want the token's sha256", stored, err)
	}
	if n := e.countWhere(t, `SELECT count(*) FROM site_connections WHERE token_hash = $1`, []byte(tok["status_token"])); n != 0 {
		t.Error("the token itself is stored")
	}
	conn := e.auditPayloads(t, e.org, "wordpress_connected")
	if len(conn) != 1 || conn[0]["site_id"] != sites[0] || conn[0]["domain"] != host || conn[0]["connection_id"] != tok["connection_id"] ||
		conn[0]["_actor"] != e.admin || len(conn[0]) != 4 {
		t.Errorf("wordpress_connected rows: %v", conn)
	}

	// * Status (§2.7): three keys, and nothing else.
	sw := e.status(t, tok["status_token"])
	if sw.Code != http.StatusOK || sw.Body.String() != `{"first_event_at":null,"last_event_at":null,"status":"never_installed"}` {
		t.Fatalf("status: %d %s", sw.Code, sw.Body)
	}

	// * Disconnect from the plugin (§2.8), then the token is dead.
	if rw := e.revoke(t, tok["status_token"]); rw.Code != http.StatusOK || rw.Body.String() != `{}` {
		t.Fatalf("revoke: %d %s", rw.Code, rw.Body)
	}
	gone := e.auditPayloads(t, e.org, "wordpress_disconnected")
	if len(gone) != 1 || gone[0]["reason"] != "plugin" || gone[0]["connection_id"] != tok["connection_id"] || gone[0]["_actor"] != "" {
		t.Errorf("wordpress_disconnected rows: %v", gone)
	}
	if sw := e.status(t, tok["status_token"]); sw.Code != http.StatusUnauthorized {
		t.Errorf("status after revoke: %d %s", sw.Code, sw.Body)
	}
	// * The request was spent.
	if code, _ := e.read(t, id, e.admin, e.org); code != http.StatusNotFound {
		t.Errorf("reading a spent request: %d", code)
	}
}

func (e *wpEnv) countWhere(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.DB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// "Already one of your sites": no site is made, and the code names the team's own site.
func TestWordPressConnectRoundTripYours(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	siteID := e.seedSiteAt(t, e.org, host, false)
	id, verifier := e.authorize(t, host)
	code, got := e.read(t, id, e.admin, e.org)
	if code != http.StatusOK || got["outcome"] != "yours" || got["site_id"] != siteID {
		t.Fatalf("read: %d %v", code, got)
	}
	aw, wc := e.approve(t, id, e.admin, fmt.Sprintf(`{"expect":"yours","site_id":%q}`, siteID))
	if wc == "" || !strings.Contains(aw.Body.String(), `"created":false`) {
		t.Fatalf("approve: %d %s", aw.Code, aw.Body)
	}
	if n := len(e.sitesAt(t, host)); n != 1 {
		t.Errorf("%d sites at the host", n)
	}
	if rows := e.auditPayloads(t, e.org, "site_created"); len(rows) != 0 {
		t.Errorf("site_created written for an existing site: %v", rows)
	}
	_, tok := e.token(t, wc, verifier, wpReturnFor(host), nil)
	if tok["site_id"] != siteID {
		t.Errorf("token: %v", tok)
	}
}

// ---------- the outcome, one route call per row of §2.3 ----------

func TestWordPressConnectOutcomes(t *testing.T) {
	e := newWPEnv(t)
	readOutcome := func(t *testing.T, id, user, team string) map[string]any {
		t.Helper()
		code, got := e.read(t, id, user, team)
		if code != http.StatusOK {
			t.Fatalf("read: %d %v", code, got)
		}
		return got
	}

	t.Run("1 not_available: the beta is off for the team", func(t *testing.T) {
		e.flags.SetFor(features.SetupFlow, uuid.NewString())
		defer e.flags.SetFor(features.SetupFlow, e.org)
		id, _ := e.authorize(t, wpHost())
		if got := readOutcome(t, id, e.admin, e.org); got["outcome"] != "not_available" {
			t.Errorf("%v", got)
		}
	})
	t.Run("2 not_public", func(t *testing.T) {
		_, ch := wpPKCE("np")
		loc := wpLocation(t, e.router, url.Values{"site": {"http://localhost:8080"}, "return": {"http://localhost:8080/wp-admin/admin.php?page=pulse-analytics"},
			"state": {wpTestState}, "code_challenge": {ch}, "code_challenge_method": {"S256"}}.Encode())
		id := strings.TrimPrefix(loc, wpCardPrefix)
		if got := readOutcome(t, id, e.admin, e.org); got["outcome"] != "not_public" || got["host"] != "localhost" {
			t.Errorf("%v", got)
		}
	})
	t.Run("3 no_team: the session names no team", func(t *testing.T) {
		e.flags.Set(features.SetupFlow, true) // open to all, as after the release, so the row is reachable
		defer e.flags.Set(features.SetupFlow, false)
		id, _ := e.authorize(t, wpHost())
		got := readOutcome(t, id, e.admin, "")
		if got["outcome"] != "no_team" || got["team"] != nil {
			t.Errorf("%v", got)
		}
		if _, has := got["team"]; !has {
			t.Error("team is absent, want null")
		}
	})
	t.Run("4 pending_deletion", func(t *testing.T) {
		host := wpHost()
		e.seedSiteAt(t, e.org, host, true)
		id, _ := e.authorize(t, host)
		if got := readOutcome(t, id, e.admin, e.org); got["outcome"] != "pending_deletion" {
			t.Errorf("%v", got)
		}
	})
	t.Run("5 taken: another team's", func(t *testing.T) {
		host := wpHost()
		other := dbtesting.SeedOrg(t, e.db)
		e.cleanupOrg(t, other)
		e.seedSiteAt(t, other, "www."+host, false) // the www. twin holds the address too
		id, _ := e.authorize(t, host)
		if got := readOutcome(t, id, e.admin, e.org); got["outcome"] != "taken" || got["site_id"] != nil {
			t.Errorf("%v", got)
		}
	})
	t.Run("5 taken: a site the person's site-limited role does not cover", func(t *testing.T) {
		host := wpHost()
		e.seedSiteAt(t, e.org, host, false)
		granted := e.seedSiteAt(t, e.org, wpHost(), false)
		scoped := e.seedScopedMember(t, granted)
		id, _ := e.authorize(t, host)
		if got := readOutcome(t, id, scoped, e.org); got["outcome"] != "taken" || got["site_id"] != nil {
			t.Errorf("%v", got)
		}
		// * …and for the site the role does cover, it is the person's own.
		id2, _ := e.authorize(t, e.hostOf(t, granted))
		if got := readOutcome(t, id2, scoped, e.org); got["outcome"] != "yours" || got["site_id"] != granted {
			t.Errorf("the granted site: %v", got)
		}
	})
	t.Run("6 yours", func(t *testing.T) {
		host := wpHost()
		siteID := e.seedSiteAt(t, e.org, host, false)
		id, _ := e.authorize(t, host)
		got := readOutcome(t, id, e.admin, e.org)
		if got["outcome"] != "yours" || got["site_id"] != siteID {
			t.Errorf("%v", got)
		}
	})
	t.Run("7 new", func(t *testing.T) {
		id, _ := e.authorize(t, wpHost())
		if got := readOutcome(t, id, e.admin, e.org); got["outcome"] != "new" || got["limit"] != nil {
			t.Errorf("%v", got)
		}
	})
	t.Run("8 limit", func(t *testing.T) {
		small := dbtesting.SeedOrg(t, e.db)
		e.cleanupOrg(t, small)
		dbtesting.SeedBuiltinRoles(t, e.db, small)
		dbtesting.SeedOrgMemberAs(t, e.db, small, e.admin, "admin")
		dbtesting.SetOrgPlan(t, e.db, small, "free")
		e.flags.SetFor(features.SetupFlow, e.org, small)
		defer e.flags.SetFor(features.SetupFlow, e.org)
		for i := 0; i < plans.SiteLimit("free"); i++ {
			e.seedSiteAt(t, small, wpHost(), false)
		}
		id, _ := e.authorize(t, wpHost())
		got := readOutcome(t, id, e.admin, small)
		limit, _ := got["limit"].(map[string]any)
		if got["outcome"] != "limit" || limit["sites"] != float64(plans.SiteLimit("free")) || limit["agreed"] != false {
			t.Errorf("%v", got)
		}
	})
	t.Run("9 no_permission: yours without integrations.manage", func(t *testing.T) {
		host := wpHost()
		e.seedSiteAt(t, e.org, host, false)
		id, _ := e.authorize(t, host)
		if got := readOutcome(t, id, e.member, e.org); got["outcome"] != "no_permission" || got["site_id"] != nil {
			t.Errorf("%v", got)
		}
	})
	t.Run("9 no_permission: new without sites.create", func(t *testing.T) {
		id, _ := e.authorize(t, wpHost())
		if got := readOutcome(t, id, e.member, e.org); got["outcome"] != "no_permission" {
			t.Errorf("%v", got)
		}
	})
	t.Run("the read needs a Bearer session", func(t *testing.T) {
		id, _ := e.authorize(t, wpHost())
		if w := e.call(t, http.MethodGet, wpRequestsPath+"/"+id, "", e.org, "", "", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("no session: %d", w.Code)
		}
		w := e.call(t, http.MethodGet, wpRequestsPath+"/"+id, "", e.org, "", "", map[string]string{"Cookie": "access_token=" + e.session(t, e.admin)})
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "bearer_required") {
			t.Errorf("a cookie session: %d %s", w.Code, w.Body)
		}
	})
}

func (e *wpEnv) hostOf(t *testing.T, siteID string) string {
	t.Helper()
	var host string
	if err := e.db.DB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, siteID).Scan(&host); err != nil {
		t.Fatal(err)
	}
	return host
}

// seedScopedMember adds a member whose custom role holds both permissions but is limited to the granted site.
func (e *wpEnv) seedScopedMember(t *testing.T, granted string) string {
	t.Helper()
	roleID, user := uuid.NewString(), uuid.NewString()
	if _, err := e.db.DB().Exec(`
		INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, site_scoped, permissions, created_at, updated_at)
		VALUES ($1, $2, 'Scoped', $3, FALSE, TRUE, $4, NOW(), NOW())`,
		roleID, e.org, "scoped-"+roleID[:8], pq.Array([]string{string(permissions.SitesCreate), string(permissions.IntegrationsManage)})); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.DB().Exec(`INSERT INTO role_site_grants (organization_id, role_id, site_id) VALUES ($1, $2, $3)`, e.org, roleID, granted); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.DB().Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at) VALUES ($1, $2, $3, NOW())`,
		user, e.org, roleID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.db.DB().Exec(`DELETE FROM organization_members WHERE user_id = $1`, user)
		_, _ = e.db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, roleID)
	})
	return user
}

// ---------- the approval (§2.4, S13, S14) ----------

func approveError(w *httptest.ResponseRecorder) (string, map[string]any) {
	var out struct {
		Error   string         `json:"error"`
		Request map[string]any `json:"request"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out.Error, out.Request
}

// S13: what happens is what the card showed, in both directions, and nothing is created when it is not.
func TestWordPressConnectApproveOutcomeChanged(t *testing.T) {
	e := newWPEnv(t)

	t.Run("new on the card, the site added since", func(t *testing.T) {
		host := wpHost()
		id, _ := e.authorize(t, host)
		if _, got := e.read(t, id, e.admin, e.org); got["outcome"] != "new" {
			t.Fatalf("%v", got)
		}
		siteID := e.seedSiteAt(t, e.org, host, false)
		w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`)
		code, req := approveError(w)
		if w.Code != http.StatusConflict || code != "outcome_changed" || req["outcome"] != "yours" || req["site_id"] != siteID {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if n := len(e.sitesAt(t, host)); n != 1 {
			t.Errorf("%d sites at the host, want the one that was there", n)
		}
		// * Nothing was spent either: the person may press Connect again on the redrawn card.
		if _, wc := e.approve(t, id, e.admin, fmt.Sprintf(`{"expect":"yours","site_id":%q}`, siteID)); wc == "" {
			t.Error("the request was spent by the refused approval")
		}
	})
	t.Run("yours on the card, the site gone since", func(t *testing.T) {
		host := wpHost()
		siteID := e.seedSiteAt(t, e.org, host, false)
		id, _ := e.authorize(t, host)
		if _, err := e.db.DB().Exec(`DELETE FROM sites WHERE id = $1`, siteID); err != nil {
			t.Fatal(err)
		}
		w, _ := e.approve(t, id, e.admin, fmt.Sprintf(`{"expect":"yours","site_id":%q}`, siteID))
		if code, req := approveError(w); w.Code != http.StatusConflict || code != "outcome_changed" || req["outcome"] != "new" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if n := len(e.sitesAt(t, host)); n != 0 {
			t.Errorf("a site was made: %d", n)
		}
	})
	t.Run("yours on the card for another site", func(t *testing.T) {
		host := wpHost()
		e.seedSiteAt(t, e.org, host, false)
		id, _ := e.authorize(t, host)
		w, _ := e.approve(t, id, e.admin, fmt.Sprintf(`{"expect":"yours","site_id":%q}`, uuid.NewString()))
		if code, _ := approveError(w); w.Code != http.StatusConflict || code != "outcome_changed" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("taken since", func(t *testing.T) {
		host := wpHost()
		id, _ := e.authorize(t, host)
		other := dbtesting.SeedOrg(t, e.db)
		e.cleanupOrg(t, other)
		e.seedSiteAt(t, other, host, false)
		w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`)
		if code, req := approveError(w); w.Code != http.StatusConflict || code != "outcome_changed" || req["outcome"] != "taken" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("not public", func(t *testing.T) {
		_, ch := wpPKCE("np2")
		id := strings.TrimPrefix(wpLocation(t, e.router, url.Values{"site": {"http://intranet"},
			"return": {"http://intranet/wp-admin/admin.php?page=pulse-analytics"}, "state": {wpTestState},
			"code_challenge": {ch}, "code_challenge_method": {"S256"}}.Encode()), wpCardPrefix)
		w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`)
		if code, req := approveError(w); w.Code != http.StatusConflict || code != "outcome_changed" || req["outcome"] != "not_public" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
}

func TestWordPressConnectApproveRefusals(t *testing.T) {
	e := newWPEnv(t)
	id, _ := e.authorize(t, wpHost())
	for _, body := range []string{`{"expect":"maybe"}`, `{}`, `{"expect":"new","site_id":"` + uuid.NewString() + `"}`,
		`{"expect":"yours","site_id":"not-a-uuid"}`, `not json`, `{"expect":"new","pad":"` + strings.Repeat("x", 5000) + `"}`} {
		w, _ := e.approve(t, id, e.admin, body)
		if code, _ := approveError(w); w.Code != http.StatusBadRequest || code != "invalid_request" {
			t.Errorf("%.40s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := e.call(t, http.MethodPost, wpRequestsPath+"/"+id+"/approve", e.admin, e.org, "text/plain", `{"expect":"new"}`, nil); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("not JSON: %d", w.Code)
	}
	// * A member cannot connect, and the beta closed is its own refusal.
	if w, _ := e.approve(t, id, e.member, `{"expect":"new"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"error":"no_permission"`) {
		t.Errorf("a member: %d %s", w.Code, w.Body)
	}
	e.flags.SetFor(features.SetupFlow)
	if w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"error":"not_available"`) {
		t.Errorf("beta off: %d %s", w.Code, w.Body)
	}
	e.flags.SetFor(features.SetupFlow, e.org)
	// * A team the person is not in is refused by the team check, whatever the body says.
	other := dbtesting.SeedOrg(t, e.db)
	if w := e.call(t, http.MethodPost, wpRequestsPath+"/"+id+"/approve", e.admin, other, "application/json", `{"expect":"new"}`, nil); w.Code != http.StatusForbidden {
		t.Errorf("another team: %d %s", w.Code, w.Body)
	}
	// * No team at all: RequireTeam.
	if w := e.call(t, http.MethodPost, wpRequestsPath+"/"+id+"/approve", e.admin, "", "application/json", `{"expect":"new"}`, nil); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "TEAM_REQUIRED") {
		t.Errorf("no team: %d %s", w.Code, w.Body)
	}
	// * An unknown or expired request.
	if w, _ := e.approve(t, strings.Repeat("a", 26), e.admin, `{"expect":"new"}`); w.Code != http.StatusNotFound {
		t.Errorf("unknown: %d", w.Code)
	}
	e.mr.FastForward(31 * time.Minute)
	if w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "request_expired") {
		t.Errorf("expired: %d %s", w.Code, w.Body)
	}
}

// S14: two approvals of one request at once make one site and one code.
func TestWordPressConnectApproveRace(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	id, _ := e.authorize(t, host)
	const n = 6
	var wg sync.WaitGroup
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := e.call(t, http.MethodPost, wpRequestsPath+"/"+id+"/approve", e.admin, e.org, "application/json", `{"expect":"new"}`, nil)
			codes <- w.Code
		}()
	}
	wg.Wait()
	close(codes)
	ok := 0
	for c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict, http.StatusNotFound:
		default:
			t.Errorf("an approval answered %d", c)
		}
	}
	if ok != 1 {
		t.Errorf("%d approvals succeeded, want exactly one", ok)
	}
	if got := len(e.sitesAt(t, host)); got != 1 {
		t.Errorf("%d sites made, want one", got)
	}
	if keys := e.mr.Keys(); len(filterPrefix(keys, "pulse:wpconnect:code:")) != 1 {
		t.Errorf("codes stored: %v", filterPrefix(keys, "pulse:wpconnect:code:"))
	}
}

func filterPrefix(keys []string, prefix string) []string {
	var out []string
	for _, k := range keys {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

// S14: the request is gone after the site was made. The site stays; the next attempt reads "yours".
func TestWordPressConnectApproveRequestGoneAfterTheSite(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	id, _ := e.authorize(t, host)
	e.w.afterSiteCreated = func() { e.mr.Del(wpPendingKey(id)) }
	defer func() { e.w.afterSiteCreated = nil }()
	w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`)
	if code, _ := approveError(w); w.Code != http.StatusNotFound || code != "request_expired" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if n := len(e.sitesAt(t, host)); n != 1 {
		t.Fatalf("%d sites, want the one made before the request was found gone", n)
	}
	if len(filterPrefix(e.mr.Keys(), "pulse:wpconnect:code:")) != 0 {
		t.Error("a code was minted")
	}
	e.w.afterSiteCreated = nil
	again, _ := e.authorize(t, host)
	if _, got := e.read(t, again, e.admin, e.org); got["outcome"] != "yours" {
		t.Errorf("the next attempt reads %v", got)
	}
}

// A zone the server cannot resolve never fails the approval: the new site gets the default.
func TestWordPressConnectApproveTimezoneFallsBack(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	id, _ := e.authorize(t, host)
	if _, wc := e.approve(t, id, e.admin, `{"expect":"new","timezone":"Mars/Olympus_Mons"}`); wc == "" {
		t.Fatal("the approval failed on its zone")
	}
	var tz string
	if err := e.db.DB().QueryRow(`SELECT timezone FROM sites WHERE domain = $1`, host).Scan(&tz); err != nil || tz != defaultSiteTimezone {
		t.Errorf("timezone %q (%v), want the default", tz, err)
	}
	// * A browser's link name is stored as its canonical zone, as POST /sites stores it.
	host2 := wpHost()
	id2, _ := e.authorize(t, host2)
	if _, wc := e.approve(t, id2, e.admin, `{"expect":"new","timezone":"Asia/Calcutta"}`); wc == "" {
		t.Fatal("the approval failed")
	}
	if err := e.db.DB().QueryRow(`SELECT timezone FROM sites WHERE domain = $1`, host2).Scan(&tz); err != nil || tz != "Asia/Kolkata" {
		t.Errorf("timezone %q (%v), want Asia/Kolkata", tz, err)
	}
}

// Redis failures fail closed for approvals: nothing is created and nothing is answered but 503.
func TestWordPressConnectApproveFailsClosedWithoutRedis(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	id, verifier := e.authorize(t, host)
	e.mr.Close()
	w, _ := e.approve(t, id, e.admin, `{"expect":"new"}`)
	if code, _ := approveError(w); w.Code != http.StatusServiceUnavailable || code != "unavailable" {
		t.Errorf("approve: %d %s", w.Code, w.Body)
	}
	if n := len(e.sitesAt(t, host)); n != 0 {
		t.Errorf("%d sites made without Redis", n)
	}
	code, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	if tw, out := e.token(t, code, verifier, wpReturnFor(host), nil); tw.Code != http.StatusServiceUnavailable || out["error"] != "unavailable" {
		t.Errorf("token: %d %s", tw.Code, tw.Body)
	}
	if loc := wpLocation(t, e.router, wpAuthorizeQuery(host, nil)); loc != wpCardPrefix+"unavailable" {
		t.Errorf("authorize: %q", loc)
	}
}

// ---------- the swap (§2.6, S12) ----------

// The attack cases on the code: a wrong verifier burns it, a return one byte off is refused, a replay ends what the
// first swap made, an expired code is refused, a browser is refused (and burns nothing).
func TestWordPressConnectTokenAttacks(t *testing.T) {
	e := newWPEnv(t)
	fresh := func(t *testing.T) (host, verifier, code string) {
		t.Helper()
		host = wpHost()
		id, verifier := e.authorize(t, host)
		_, code = e.approve(t, id, e.admin, `{"expect":"new"}`)
		if code == "" {
			t.Fatal("no code")
		}
		return host, verifier, code
	}

	t.Run("a wrong verifier burns the code", func(t *testing.T) {
		host, verifier, code := fresh(t)
		wrong, _ := wpPKCE("wrong")
		if w, out := e.token(t, code, wrong, wpReturnFor(host), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("wrong verifier: %d %s", w.Code, w.Body)
		}
		if w, out := e.token(t, code, verifier, wpReturnFor(host), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("the right verifier after a wrong one: %d %s", w.Code, w.Body)
		}
		if n := e.countWhere(t, `SELECT count(*) FROM site_connections c JOIN sites s ON s.id = c.site_id WHERE s.domain = $1`, host); n != 0 {
			t.Errorf("%d connections made", n)
		}
	})
	t.Run("a return one byte off", func(t *testing.T) {
		for _, off := range []func(string) string{
			func(r string) string { return r + "&" },
			func(r string) string { return strings.Replace(r, "https:", "http:", 1) },
			func(r string) string { return strings.Replace(r, "pulse-analytics", "pulse-analyticz", 1) },
			func(r string) string { return strings.Replace(r, "/wp-admin", "/Wp-admin", 1) },
		} {
			host, verifier, code := fresh(t)
			ret := wpReturnFor(host)
			if w, out := e.token(t, code, verifier, off(ret), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
				t.Fatalf("%q: %d %s", off(ret), w.Code, w.Body)
			}
			// * …and the code is spent: the right return no longer swaps it.
			if w, _ := e.token(t, code, verifier, ret, nil); w.Code == http.StatusOK {
				t.Errorf("%q: the code survived a wrong return", off(ret))
			}
		}
	})
	t.Run("the return on another host", func(t *testing.T) {
		_, verifier, code := fresh(t)
		if w, out := e.token(t, code, verifier, wpReturnFor("attacker.example.com"), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("a replayed code ends the first connection", func(t *testing.T) {
		host, verifier, code := fresh(t)
		w, tok := e.token(t, code, verifier, wpReturnFor(host), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("first swap: %d %s", w.Code, w.Body)
		}
		if sw := e.status(t, tok["status_token"]); sw.Code != http.StatusOK {
			t.Fatalf("status before the replay: %d", sw.Code)
		}
		for i := 0; i < 2; i++ {
			if rw, out := e.token(t, code, verifier, wpReturnFor(host), nil); rw.Code != http.StatusBadRequest || out["error"] != "code_used" {
				t.Fatalf("replay %d: %d %s", i+1, rw.Code, rw.Body)
			}
		}
		if sw := e.status(t, tok["status_token"]); sw.Code != http.StatusUnauthorized {
			t.Errorf("status after the replay: %d", sw.Code)
		}
		var reason string
		_ = e.db.DB().QueryRow(`SELECT revoked_reason FROM site_connections WHERE id = $1`, tok["connection_id"]).Scan(&reason)
		if reason != "code_replay" {
			t.Errorf("revoked_reason %q", reason)
		}
		var rows int
		for _, r := range e.auditPayloads(t, e.org, "wordpress_disconnected") {
			if r["connection_id"] == tok["connection_id"] && r["reason"] == "code_replay" {
				rows++
			}
		}
		if rows != 1 {
			t.Errorf("%d code_replay audit rows", rows)
		}
	})
	t.Run("an expired code", func(t *testing.T) {
		host, verifier, code := fresh(t)
		e.mr.FastForward(11 * time.Minute)
		if w, out := e.token(t, code, verifier, wpReturnFor(host), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("a browser is refused, and burns nothing", func(t *testing.T) {
		host, verifier, code := fresh(t)
		if w, out := e.token(t, code, verifier, wpReturnFor(host), map[string]string{"Origin": wpTestFrontend}); w.Code != http.StatusBadRequest ||
			out["error"] != "invalid_request" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%d %s %v", w.Code, w.Body, w.Header())
		}
		if w, _ := e.token(t, code, verifier, wpReturnFor(host), nil); w.Code != http.StatusOK {
			t.Errorf("the code was burnt by a refused browser call: %d %s", w.Code, w.Body)
		}
	})
	t.Run("the site went to the bin after the approval", func(t *testing.T) {
		host, verifier, code := fresh(t)
		if _, err := e.db.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE domain = $1`, host); err != nil {
			t.Fatal(err)
		}
		if w, out := e.token(t, code, verifier, wpReturnFor(host), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("the site moved to another team after the approval", func(t *testing.T) {
		host, verifier, code := fresh(t)
		other := dbtesting.SeedOrg(t, e.db)
		e.cleanupOrg(t, other)
		if _, err := e.db.DB().Exec(`UPDATE sites SET organization_id = $1 WHERE domain = $2`, other, host); err != nil {
			t.Fatal(err)
		}
		if w, out := e.token(t, code, verifier, wpReturnFor(host), nil); w.Code != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
}

// The eleventh live connection of a site ends the oldest ('replaced'), with its audit row.
func TestWordPressConnectTheEleventhConnectionEndsTheOldest(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	siteID := e.seedSiteAt(t, e.org, host, false)
	oldest, oldestHash, _ := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	first, _, err := e.db.CreateSiteConnection(context.Background(), database.NewSiteConnection{Platform: "wordpress",
		SiteID: siteID, Host: host, TokenHash: oldestHash}, database.MaxLiveSiteConnections)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < database.MaxLiveSiteConnections-1; i++ {
		time.Sleep(2 * time.Millisecond)
		_, h, _ := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
		if _, _, err := e.db.CreateSiteConnection(context.Background(), database.NewSiteConnection{Platform: "wordpress",
			SiteID: siteID, Host: host, TokenHash: h}, database.MaxLiveSiteConnections); err != nil {
			t.Fatal(err)
		}
	}
	if sw := e.status(t, oldest); sw.Code != http.StatusOK {
		t.Fatalf("the oldest before the eleventh: %d", sw.Code)
	}
	tok := e.connect(t, host, "yours")
	if sw := e.status(t, tok["status_token"]); sw.Code != http.StatusOK {
		t.Errorf("the eleventh: %d", sw.Code)
	}
	if sw := e.status(t, oldest); sw.Code != http.StatusUnauthorized {
		t.Errorf("the oldest after the eleventh: %d", sw.Code)
	}
	var replaced int
	for _, r := range e.auditPayloads(t, e.org, "wordpress_disconnected") {
		if r["connection_id"] == first.ID && r["reason"] == "replaced" && r["_actor"] == "" {
			replaced++
		}
	}
	if replaced != 1 {
		t.Errorf("%d replaced audit rows for the oldest", replaced)
	}
}

// ---------- status (§2.7, S6, S7) ----------

// 🔑 S6: one 401, byte for byte (status, headers, body), for a token that does not parse, an unknown one, a revoked
// one and one whose site waits to be deleted.
//
// MUST FAIL ON: a different message, code or header for any of the four.
func TestWordPressConnectStatusRefusalsAreOne(t *testing.T) {
	e := newWPEnv(t)
	revoked := e.connect(t, wpHost(), "new")["status_token"]
	if rw := e.revoke(t, revoked); rw.Code != http.StatusOK {
		t.Fatal(rw.Body)
	}
	binHost := wpHost()
	inBin := e.connect(t, binHost, "new")["status_token"]
	if _, err := e.db.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE domain = $1`, binHost); err != nil {
		t.Fatal(err)
	}
	unknown, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	answers := map[string]rawAnswer{}
	for what, tok := range map[string]string{"malformed": "pulse_ws_nope", "unknown": unknown, "revoked": revoked, "in the bin": inBin} {
		w := e.status(t, tok)
		answers[what] = rawAnswer{w.Code, fmt.Sprint(w.Header()), w.Body.String()}
	}
	want := answers["malformed"]
	if want.status != http.StatusUnauthorized || want.body != `{"error":"invalid_token","message":"`+wpMsgToken+`"}` {
		t.Fatalf("the refusal: %s", want)
	}
	for what, got := range answers {
		if got != want {
			t.Errorf("%s answers differently:\n got  %s\n want %s", what, got, want)
		}
	}
	// * The site back from the bin: the same token answers again (a connection is kept, not ended, by the bin).
	if _, err := e.db.DB().Exec(`UPDATE sites SET deleted_at = NULL WHERE domain = $1`, binHost); err != nil {
		t.Fatal(err)
	}
	if w := e.status(t, inBin); w.Code != http.StatusOK {
		t.Errorf("restored: %d", w.Code)
	}
}

// The three statuses, each read from the site's own columns, and the answer's three keys only (S7, R188).
func TestWordPressConnectStatusAnswers(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	tok := e.connect(t, host, "new")
	read := func() map[string]any {
		t.Helper()
		w := e.status(t, tok["status_token"])
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != http.StatusOK || len(out) != 3 {
			t.Fatalf("status: %d %s", w.Code, w.Body)
		}
		return out
	}
	if got := read(); got["status"] != "never_installed" || got["first_event_at"] != nil || got["last_event_at"] != nil {
		t.Errorf("never installed: %v", got)
	}
	first := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	last := time.Now().Add(-1 * time.Hour).UTC().Truncate(time.Second)
	if _, err := e.db.DB().Exec(`UPDATE sites SET first_event_at = $1, last_event_at = $2 WHERE id = $3`, first, last, tok["site_id"]); err != nil {
		t.Fatal(err)
	}
	if got := read(); got["status"] != "active" || got["first_event_at"] != first.Format(time.RFC3339) || got["last_event_at"] != last.Format(time.RFC3339) {
		t.Errorf("active: %v", got)
	}
	if _, err := e.db.DB().Exec(`UPDATE sites SET last_event_at = NOW() - interval '9 days' WHERE id = $1`, tok["site_id"]); err != nil {
		t.Fatal(err)
	}
	if got := read(); got["status"] != "stalled" {
		t.Errorf("stalled: %v", got)
	}
	// * last_used_at: written by the first read, not by the next ones within the hour.
	var used1, used2 time.Time
	_ = e.db.DB().QueryRow(`SELECT last_used_at FROM site_connections WHERE id = $1`, tok["connection_id"]).Scan(&used1)
	read()
	_ = e.db.DB().QueryRow(`SELECT last_used_at FROM site_connections WHERE id = $1`, tok["connection_id"]).Scan(&used2)
	if used1.IsZero() || !used1.Equal(used2) {
		t.Errorf("last_used_at %v then %v", used1, used2)
	}
	// * A browser is refused.
	if w := wpServe(e.router, http.MethodGet, wpStatusPath, "", "", map[string]string{"Authorization": "Bearer " + tok["status_token"],
		"Origin": wpTestFrontend}); w.Code != http.StatusBadRequest {
		t.Errorf("a browser: %d", w.Code)
	}
}

// A token answers for its own site only: two sites, two tokens, two answers; and one token cannot end another site's
// connection from Pulse (B8).
func TestWordPressConnectTokenIsForItsOwnSite(t *testing.T) {
	e := newWPEnv(t)
	a, b := e.connect(t, wpHost(), "new"), e.connect(t, wpHost(), "new")
	if _, err := e.db.DB().Exec(`UPDATE sites SET first_event_at = NOW(), last_event_at = NOW() WHERE id = $1`, a["site_id"]); err != nil {
		t.Fatal(err)
	}
	if w := e.status(t, a["status_token"]); !strings.Contains(w.Body.String(), `"status":"active"`) {
		t.Errorf("site A: %s", w.Body)
	}
	if w := e.status(t, b["status_token"]); !strings.Contains(w.Body.String(), `"status":"never_installed"`) {
		t.Errorf("site B read A's status: %s", w.Body)
	}
	// * Ending A's connection through B's path does nothing.
	w := e.call(t, http.MethodDelete, "/api/v1/sites/"+b["site_id"]+"/connections/"+a["connection_id"], e.admin, e.org, "", "", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("A's connection through B: %d %s", w.Code, w.Body)
	}
	if w := e.status(t, a["status_token"]); w.Code != http.StatusOK {
		t.Errorf("A's token after: %d", w.Code)
	}
}

// Limits by credential, not by address (S10): 20 status reads a minute per token; another token from the same address
// is not limited.
func TestWordPressConnectStatusLimitIsPerToken(t *testing.T) {
	e := newWPEnv(t)
	a, b := e.connect(t, wpHost(), "new"), e.connect(t, wpHost(), "new")
	addr := "198.51.100.40:1"
	get := func(tok string) int {
		return wpServe(e.router, http.MethodGet, wpStatusPath, "", "", map[string]string{"Authorization": "Bearer " + tok, "RemoteAddr": addr}).Code
	}
	for i := 0; i < 20; i++ {
		if c := get(a["status_token"]); c != http.StatusOK {
			t.Fatalf("read %d: %d", i+1, c)
		}
	}
	if c := get(a["status_token"]); c != http.StatusTooManyRequests {
		t.Errorf("the 21st read of one token: %d", c)
	}
	if c := get(b["status_token"]); c != http.StatusOK {
		t.Errorf("another token from the same address: %d", c)
	}
}

// RFC 7009: a well-formed unknown token is 200 {}, and nothing is written.
func TestWordPressConnectRevokeUnknown(t *testing.T) {
	e := newWPEnv(t)
	unknown, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	if w := e.revoke(t, unknown); w.Code != http.StatusOK || w.Body.String() != `{}` || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if rows := e.auditPayloads(t, e.org, "wordpress_disconnected"); len(rows) != 0 {
		t.Errorf("audit rows for an unknown token: %v", rows)
	}
}

// ---------- a site's connections from Pulse (B8, R216) ----------

func TestWordPressConnectSiteConnectionsList(t *testing.T) {
	e := newWPEnv(t)
	host := wpHost()
	siteID := e.seedSiteAt(t, e.org, host, false)
	first := e.connect(t, host, "yours")
	time.Sleep(2 * time.Millisecond)
	second := e.connect(t, host, "yours")
	if rw := e.revoke(t, first["status_token"]); rw.Code != http.StatusOK {
		t.Fatal(rw.Body)
	}
	w := e.call(t, http.MethodGet, "/api/v1/sites/"+siteID+"/connections", e.admin, e.org, "", "", nil)
	var out struct {
		Connections []map[string]any `json:"connections"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != http.StatusOK || len(out.Connections) != 1 || out.Connections[0]["id"] != second["connection_id"] {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if got, want := wpKeys(out.Connections[0]), []string{"created_at", "host", "id", "last_used_at", "platform", "plugin_version"}; !equalStringSlices(got, want) {
		t.Errorf("a connection's keys %v, want %v", got, want)
	}
	if c := out.Connections[0]; c["platform"] != "wordpress" || c["host"] != host || c["plugin_version"] != "1.5.0" {
		t.Errorf("connection %v", c)
	}
	// * integrations.manage, and the session team's own site.
	if w := e.call(t, http.MethodGet, "/api/v1/sites/"+siteID+"/connections", e.member, e.org, "", "", nil); w.Code != http.StatusForbidden {
		t.Errorf("a member: %d", w.Code)
	}
	other := dbtesting.SeedOrg(t, e.db)
	e.cleanupOrg(t, other)
	theirs := e.seedSiteAt(t, other, wpHost(), false)
	if w := e.call(t, http.MethodGet, "/api/v1/sites/"+theirs+"/connections", e.admin, e.org, "", "", nil); w.Code != http.StatusForbidden {
		t.Errorf("another team's site: %d", w.Code)
	}
}

func TestWordPressConnectSiteConnectionDelete(t *testing.T) {
	e := newWPEnv(t)
	tok := e.connect(t, wpHost(), "new")
	path := "/api/v1/sites/" + tok["site_id"] + "/connections/" + tok["connection_id"]
	if w := e.call(t, http.MethodDelete, path, e.member, e.org, "", "", nil); w.Code != http.StatusForbidden {
		t.Errorf("a member: %d", w.Code)
	}
	if w := e.call(t, http.MethodDelete, path, e.admin, e.org, "", "", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w := e.status(t, tok["status_token"]); w.Code != http.StatusUnauthorized {
		t.Errorf("the token after the delete: %d", w.Code)
	}
	rows := e.auditPayloads(t, e.org, "wordpress_disconnected")
	if len(rows) != 1 || rows[0]["reason"] != "user" || rows[0]["_actor"] != e.admin || rows[0]["connection_id"] != tok["connection_id"] {
		t.Errorf("audit: %v", rows)
	}
	if w := e.call(t, http.MethodDelete, path, e.admin, e.org, "", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("a second delete: %d", w.Code)
	}
	if w := e.call(t, http.MethodDelete, "/api/v1/sites/"+tok["site_id"]+"/connections/not-a-uuid", e.admin, e.org, "", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("a malformed id: %d", w.Code)
	}
}

// ---------- logs (S11) ----------

// 🔑 S11: no log line of a full round trip, nor of its failures, names the host, the return, the state, the
// challenge, the verifier, the code or the token. The address-creation path shared with POST /sites logs no domain
// either (its two error lines lost the field).
//
// MUST FAIL ON: any of those values added to a log line on these routes, or "domain" put back on createSite's error
// lines.
func TestWordPressConnectLogsNoSecretsAndNoHost(t *testing.T) {
	var logged bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	e := newWPEnv(t)
	host := wpHost()
	id, verifier := e.authorize(t, host)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	_, code := e.approve(t, id, e.admin, `{"expect":"new","timezone":"Europe/Brussels"}`)
	_, tok := e.token(t, code, verifier, wpReturnFor(host), nil)
	e.status(t, tok["status_token"])
	e.token(t, code, verifier, wpReturnFor(host), nil) // a replay: logs nothing that names it
	e.revoke(t, tok["status_token"])
	e.status(t, tok["status_token"])

	// * createSite failing on the database (a cancelled request), from both doors.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, refusal := createSite(ctx, e.db, nil, newSite{orgID: e.org, userID: e.admin, domain: host + "-failing.example.com",
		name: "x", via: "wordpress"}); refusal == nil || refusal.kind != "error" {
		t.Fatalf("createSite on a cancelled context: %+v", refusal)
	}
	// * And the surface's own error lines (Redis gone).
	id2, _ := e.authorize(t, wpHost())
	e.mr.Close()
	e.approve(t, id2, e.admin, `{"expect":"new"}`)
	wpLocation(t, e.router, wpAuthorizeQuery(host, nil))

	out := logged.String()
	if !strings.Contains(out, "failed to check domain") || !strings.Contains(out, "wordpress connect: reading a request failed") {
		t.Fatalf("the log was not captured (%q): the checks below prove nothing", out)
	}
	for what, secret := range map[string]string{"the host": strings.TrimSuffix(host, ".example.com"), "the code": code,
		"the token": tok["status_token"], "the verifier": verifier, "the challenge": challenge, "the state": wpTestState,
		"the return": "wp-admin/admin.php"} {
		if secret == "" {
			t.Fatalf("%s is empty: the flow did not run", what)
		}
		if strings.Contains(out, secret) {
			t.Errorf("the log names %s:\n%s", what, out)
		}
	}
}
