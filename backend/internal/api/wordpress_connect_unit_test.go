package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * "Connect to Pulse" in the WordPress plugin, the parts that need no database: the rules of authorize (§2.1, the
// * security review's S1 and S2), the card's two routes that read no session (§2.2, §2.5), the refusals of the
// * plugin's server calls before a credential is recognised, the outcome table (§2.3) and the kill switch (§2.13).
// * The flows that need Postgres are in wordpress_connect_test.go.

const (
	wpTestFrontend = "https://pulse.test"
	wpTestSecret   = "wp-connect-test-secret-0123456789abcdef"
	wpTestState    = "state-0123456789abcdefghijklmnopqrstuvwxyz"
)

var wpAddr atomic.Int64

// wpNextAddr is a fresh client address per request, so the per-address limits never trip where a test does not mean
// them to.
func wpNextAddr() string {
	n := wpAddr.Add(1)
	return fmt.Sprintf("10.%d.%d.%d:4000", (n>>16)&0xff, (n>>8)&0xff, n&0xff)
}

func wpPKCE(seed string) (verifier, challenge string) {
	verifier = "verifier-" + seed + strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func wpReturnFor(host string) string {
	return "https://" + host + "/wp-admin/admin.php?page=pulse-analytics"
}

// wpUnitEnv is the surface mounted the way the server mounts it, over miniredis and with no database.
type wpUnitEnv struct {
	router *gin.Engine
	mr     *miniredis.Miniredis
	flags  *featurestest.Fake
}

func newWPUnitEnv(t *testing.T) *wpUnitEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	// * No retries: a test that stops Redis wants the first failure, not seconds of backoff.
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	flags := featurestest.New()
	cfg := &config.Config{JWTSecret: wpTestSecret, FrontendURL: wpTestFrontend, Env: "test", RateLimitRequestsPerMin: 1000}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, flags), SecurityHeadersMiddleware())
	mountWordPressConnect(r, cfg, &WordPressConnect{Redis: rdb, Flags: flags, FrontendURL: wpTestFrontend})
	return &wpUnitEnv{router: r, mr: mr, flags: flags}
}

func wpServe(r http.Handler, method, target, body, ctype string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	req.RemoteAddr = wpNextAddr()
	for k, v := range hdr {
		if k == "RemoteAddr" {
			req.RemoteAddr = v
			continue
		}
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// wpAuthorizeQuery is a valid authorize query for host, with any parameter replaced or dropped ("" drops it).
func wpAuthorizeQuery(host string, over map[string]string) string {
	_, ch := wpPKCE("q")
	q := url.Values{"site": {"https://" + host}, "return": {wpReturnFor(host)}, "state": {wpTestState},
		"code_challenge": {ch}, "code_challenge_method": {"S256"}, "v": {"1.5.0"}}
	for k, v := range over {
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	return q.Encode()
}

// wpLocation runs authorize and returns where it sends the browser; every answer must be a 302.
func wpLocation(t *testing.T, r http.Handler, rawQuery string) string {
	t.Helper()
	w := wpServe(r, http.MethodGet, wpAuthorizePath+"?"+rawQuery, "", "", nil)
	if w.Code != http.StatusFound {
		t.Fatalf("authorize answered %d, not a redirect: %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q", got)
	}
	return w.Header().Get("Location")
}

const wpCardPrefix = wpTestFrontend + "/connect?wordpress="

// ---------- the return address (S1) and the site's host ----------

// Every rule of §2.1's return address, each with a case that must fail, and the cases that must pass.
//
// MUST FAIL ON: a subdomain accepted (the review's S1, "the tree" rule); the query compared loosely; an encoded path
// decoded before it is checked; a user part, a fragment or port 0 accepted; the www. twin refused.
func TestWordPressConnectReturnAddressRules(t *testing.T) {
	site := "https://example.com"
	accept := []string{
		"https://example.com/wp-admin/admin.php?page=pulse-analytics",
		"http://example.com/wp-admin/admin.php?page=pulse-analytics",       // an http admin is allowed (S17)
		"https://www.example.com/wp-admin/admin.php?page=pulse-analytics",  // the www. twin
		"https://EXAMPLE.com/wp-admin/admin.php?page=pulse-analytics",      // host case
		"https://example.com:8443/wp-admin/admin.php?page=pulse-analytics", // the port is not compared
		"https://example.com./wp-admin/admin.php?page=pulse-analytics",     // a trailing dot
		"https://example.com/blog/wp-admin/admin.php?page=pulse-analytics", // WordPress in a subdirectory
	}
	refuse := map[string]string{
		"a subdomain":                "https://evil.example.com/wp-admin/admin.php?page=pulse-analytics",
		"another host":               "https://attacker.example/wp-admin/admin.php?page=pulse-analytics",
		"a second page parameter":    "https://example.com/wp-admin/admin.php?page=pulse-analytics&page=x",
		"another parameter":          "https://example.com/wp-admin/admin.php?page=pulse-analytics&x=1",
		"another page":               "https://example.com/wp-admin/admin.php?page=other",
		"no query":                   "https://example.com/wp-admin/admin.php",
		"an encoded dot dot":         "https://example.com/%2e%2e/wp-admin/admin.php?page=pulse-analytics",
		"an encoded character":       "https://example.com/wp%2Dadmin/admin.php?page=pulse-analytics",
		"a dot dot":                  "https://example.com/x/../wp-admin/admin.php?page=pulse-analytics",
		"a double slash":             "https://example.com//wp-admin/admin.php?page=pulse-analytics",
		"a backslash":                `https://example.com/x\wp-admin/admin.php?page=pulse-analytics`,
		"a space":                    "https://example.com/x y/wp-admin/admin.php?page=pulse-analytics",
		"a control character":        "https://example.com/x\x01/wp-admin/admin.php?page=pulse-analytics",
		"a user part":                "https://user@example.com/wp-admin/admin.php?page=pulse-analytics",
		"an empty user part":         "https://@example.com/wp-admin/admin.php?page=pulse-analytics",
		"a user and a password":      "https://a:b@example.com/wp-admin/admin.php?page=pulse-analytics",
		"a fragment":                 "https://example.com/wp-admin/admin.php?page=pulse-analytics#x",
		"an empty fragment":          "https://example.com/wp-admin/admin.php?page=pulse-analytics#",
		"javascript:":                "javascript:alert(1)//example.com/wp-admin/admin.php?page=pulse-analytics",
		"data:":                      "data:text/html,https://example.com/wp-admin/admin.php?page=pulse-analytics",
		"no scheme":                  "//example.com/wp-admin/admin.php?page=pulse-analytics",
		"an ftp scheme":              "ftp://example.com/wp-admin/admin.php?page=pulse-analytics",
		"an upper-case scheme":       "HTTPS://example.com/wp-admin/admin.php?page=pulse-analytics",
		"port 0":                     "https://example.com:0/wp-admin/admin.php?page=pulse-analytics",
		"port 65536":                 "https://example.com:65536/wp-admin/admin.php?page=pulse-analytics",
		"an empty port":              "https://example.com:/wp-admin/admin.php?page=pulse-analytics",
		"a port with a leading zero": "https://example.com:0443/wp-admin/admin.php?page=pulse-analytics",
		"another path":               "https://example.com/wp-login.php?page=pulse-analytics",
		"a path that only ends so":   "https://example.com/x/wp-admin/admin.php.bak?page=pulse-analytics",
		"a long path":                "https://example.com/" + strings.Repeat("a", 512) + "/wp-admin/admin.php?page=pulse-analytics",
		"no host":                    "https:///wp-admin/admin.php?page=pulse-analytics",
		"a backslash in the host":    `https://example.com\@evil.com/wp-admin/admin.php?page=pulse-analytics`,
		"an encoded host":            "https://ex%61mple.com/wp-admin/admin.php?page=pulse-analytics",
		"two www":                    "https://www.www.example.com/wp-admin/admin.php?page=pulse-analytics",
	}
	for _, ret := range accept {
		q := wpAuthorizeQuery("example.com", map[string]string{"site": site, "return": ret})
		if _, ok := parseWPAuthorize(q); !ok {
			t.Errorf("refused %q, which must be accepted", ret)
		}
	}
	for what, ret := range refuse {
		q := wpAuthorizeQuery("example.com", map[string]string{"site": site, "return": ret})
		if _, ok := parseWPAuthorize(q); ok {
			t.Errorf("%s (%q) was accepted", what, ret)
		}
	}
}

// The site's host: public when Pulse can register it, not_public (with a display host) for a host that is well formed
// and never counted, invalid otherwise. Nothing is resolved.
func TestWordPressConnectSiteHost(t *testing.T) {
	cases := []struct {
		site, ret, host string
		public, ok      bool
	}{
		{"https://example.com", "https://example.com", "example.com", true, true},
		{"example.com", "https://example.com", "example.com", true, true},
		{"https://www.Example.com/blog", "https://www.example.com", "example.com", true, true},
		{"https://müller.de", "https://xn--mller-kva.de", "xn--mller-kva.de", true, true},
		// * The not-public cases of the design's test list.
		{"http://intranet", "http://intranet", "intranet", false, true},
		{"http://localhost:8080", "http://localhost:8080", "localhost", false, true},
		{"https://printer.local", "https://printer.local", "printer.local", false, true},
		{"http://127.0.0.1", "http://127.0.0.1", "127.0.0.1", false, true},
		{"http://[::1]:8080", "http://[::1]:8080", "[::1]", false, true},
		{"https://example.123", "https://example.123", "example.123", false, true},
		{"https://router.home.arpa", "https://router.home.arpa", "router.home.arpa", false, true},
		// * Not hosts at all.
		{"https://exa mple.com", "https://example.com", "", false, false},
		{"ftp://example.com", "https://example.com", "", false, false},
		{"https://[fe80::1%25en0]", "https://[fe80::1%25en0]", "", false, false},
		{"https://under_score.local", "https://under_score.local", "", false, false},
	}
	for _, tc := range cases {
		p, ok := parseWPAuthorize(wpAuthorizeQuery("x", map[string]string{"site": tc.site,
			"return": tc.ret + "/wp-admin/admin.php?page=pulse-analytics"}))
		if ok != tc.ok || (ok && (p.Host != tc.host || p.Public != tc.public)) {
			t.Errorf("site %q: ok %v host %q public %v; want ok %v host %q public %v", tc.site, ok, p.Host, p.Public,
				tc.ok, tc.host, tc.public)
		}
	}
}

// Each other parameter rule of §2.1.
func TestWordPressConnectAuthorizeParameterRules(t *testing.T) {
	if _, ok := parseWPAuthorize(wpAuthorizeQuery("example.com", nil)); !ok {
		t.Fatal("the valid query was refused: every case below proves nothing")
	}
	_, ch := wpPKCE("x")
	refuse := map[string]string{
		"no site":            wpAuthorizeQuery("example.com", map[string]string{"site": ""}),
		"no return":          wpAuthorizeQuery("example.com", map[string]string{"return": ""}),
		"no state":           wpAuthorizeQuery("example.com", map[string]string{"state": ""}),
		"a short state":      wpAuthorizeQuery("example.com", map[string]string{"state": strings.Repeat("s", 31)}),
		"a long state":       wpAuthorizeQuery("example.com", map[string]string{"state": strings.Repeat("s", 129)}),
		"a state with a dot": wpAuthorizeQuery("example.com", map[string]string{"state": strings.Repeat("s", 40) + "."}),
		"no challenge":       wpAuthorizeQuery("example.com", map[string]string{"code_challenge": ""}),
		"a short challenge":  wpAuthorizeQuery("example.com", map[string]string{"code_challenge": ch[:42]}),
		"a padded challenge": wpAuthorizeQuery("example.com", map[string]string{"code_challenge": ch[:42] + "="}),
		"plain":              wpAuthorizeQuery("example.com", map[string]string{"code_challenge_method": "plain"}),
		"s256 in lower case": wpAuthorizeQuery("example.com", map[string]string{"code_challenge_method": "s256"}),
		"no method":          wpAuthorizeQuery("example.com", map[string]string{"code_challenge_method": ""}),
		"a version of text":  wpAuthorizeQuery("example.com", map[string]string{"v": "1.5.0-beta"}),
		"a site of 301":      wpAuthorizeQuery("example.com", map[string]string{"site": "https://" + strings.Repeat("a", 293) + ".com"}),
		"a return of 1025": wpAuthorizeQuery("example.com", map[string]string{"return": "https://example.com/" +
			strings.Repeat("a", 1025-len("https://example.com/wp-admin/admin.php?page=pulse-analytics")) + "/wp-admin/admin.php?page=pulse-analytics"}),
		"a state twice":   wpAuthorizeQuery("example.com", nil) + "&state=" + wpTestState,
		"a site twice":    wpAuthorizeQuery("example.com", nil) + "&site=https://example.com",
		"a version twice": wpAuthorizeQuery("example.com", nil) + "&v=1.5.0",
		"a query of 4097": wpAuthorizeQuery("example.com", map[string]string{"x": strings.Repeat("a", 4096)}),
		"a bad escape":    wpAuthorizeQuery("example.com", nil) + "&x=%zz",
	}
	for what, q := range refuse {
		if _, ok := parseWPAuthorize(q); ok {
			t.Errorf("%s was accepted", what)
		}
	}
	// * An unknown parameter is ignored, and the version is optional.
	if _, ok := parseWPAuthorize(wpAuthorizeQuery("example.com", map[string]string{"x": "1", "v": ""})); !ok {
		t.Error("an unknown parameter or a missing version failed the request")
	}
}

// 🔑 S2: no input to authorize produces a Location outside the app's address, whatever it carries: a valid request
// (the card), an invalid one, a stopped surface, a Redis that does not answer, a tripped limit. In particular it never
// sends the browser to the return address, not even a valid one.
//
// MUST FAIL ON: any error path that redirects to `return` (the review's S2), or a base taken from anywhere but
// FRONTEND_URL.
func TestWordPressConnectAuthorizeNeverLeavesPulse(t *testing.T) {
	env := newWPUnitEnv(t)
	queries := []string{
		wpAuthorizeQuery("example.com", nil),
		wpAuthorizeQuery("localhost", map[string]string{"site": "http://localhost", "return": "http://localhost/wp-admin/admin.php?page=pulse-analytics"}),
		wpAuthorizeQuery("example.com", map[string]string{"return": "https://evil.example/wp-admin/admin.php?page=pulse-analytics"}),
		wpAuthorizeQuery("example.com", map[string]string{"return": "javascript:alert(document.domain)"}),
		wpAuthorizeQuery("example.com", map[string]string{"return": "//evil.example/x"}),
		wpAuthorizeQuery("example.com", map[string]string{"return": `https://example.com\@evil.example/wp-admin/admin.php?page=pulse-analytics`}),
		wpAuthorizeQuery("example.com", map[string]string{"state": ""}),
		wpAuthorizeQuery("example.com", map[string]string{"code_challenge_method": "plain"}),
		"return=https%3A%2F%2Fevil.example%2F",
		"redirect_uri=https%3A%2F%2Fevil.example%2F&return=https%3A%2F%2Fevil.example%2F",
		"",
		"%%%",
	}
	check := func(state string) {
		for _, q := range queries {
			loc := wpLocation(t, env.router, q)
			rest, ok := strings.CutPrefix(loc, wpCardPrefix)
			if !ok || strings.ContainsAny(rest, "/:?&#@\\.") {
				t.Errorf("%s: %q sends the browser to %q", state, q, loc)
			}
		}
	}
	check("served")
	env.flags.Set(features.WordPressConnectDisabled, true)
	check("switch engaged")
	env.flags.Set(features.WordPressConnectDisabled, false)
	env.mr.Close()
	check("Redis down")
}

// The three Location values, and what each is for.
func TestWordPressConnectAuthorizeAnswers(t *testing.T) {
	env := newWPUnitEnv(t)
	loc := wpLocation(t, env.router, wpAuthorizeQuery("example.com", nil))
	id, ok := strings.CutPrefix(loc, wpCardPrefix)
	if !ok || !validRequestID(id) {
		t.Fatalf("a valid request lands on %q, want the card with a request id", loc)
	}
	raw, err := env.mr.Get(wpPendingKey(id))
	if err != nil {
		t.Fatalf("the request was not parked: %v", err)
	}
	var p wpPending
	if err := json.Unmarshal([]byte(raw), &p); err != nil || p.Host != "example.com" || !p.Public ||
		p.Return != wpReturnFor("example.com") || p.State != wpTestState || p.PluginVersion != "1.5.0" {
		t.Errorf("parked %+v (%v)", p, err)
	}
	if ttl := env.mr.TTL(wpPendingKey(id)); ttl != 30*time.Minute {
		t.Errorf("the request lives %v, want 30 minutes", ttl)
	}
	if got := wpLocation(t, env.router, wpAuthorizeQuery("example.com", map[string]string{"state": "short"})); got != wpCardPrefix+"invalid" {
		t.Errorf("an invalid request lands on %q", got)
	}
	env.flags.Set(features.WordPressConnectDisabled, true)
	if got := wpLocation(t, env.router, wpAuthorizeQuery("example.com", nil)); got != wpCardPrefix+"unavailable" {
		t.Errorf("with the switch engaged: %q", got)
	}
	env.flags.Set(features.WordPressConnectDisabled, false)
	// * 30 a minute from one address; the 31st is the unavailable card, and other addresses are not affected.
	for i := 0; i < 30; i++ {
		w := wpServe(env.router, http.MethodGet, wpAuthorizePath+"?"+wpAuthorizeQuery("example.com", nil), "", "",
			map[string]string{"RemoteAddr": "198.51.100.9:1"})
		if !strings.HasPrefix(w.Header().Get("Location"), wpCardPrefix) || strings.HasSuffix(w.Header().Get("Location"), "unavailable") {
			t.Fatalf("request %d from one address: %q", i+1, w.Header().Get("Location"))
		}
	}
	w := wpServe(env.router, http.MethodGet, wpAuthorizePath+"?"+wpAuthorizeQuery("example.com", nil), "", "",
		map[string]string{"RemoteAddr": "198.51.100.9:1"})
	if got := w.Header().Get("Location"); got != wpCardPrefix+"unavailable" {
		t.Errorf("the 31st from one address: %q", got)
	}
	if got := wpLocation(t, env.router, wpAuthorizeQuery("example.com", nil)); got == wpCardPrefix+"unavailable" {
		t.Error("another address was limited too")
	}
	env.mr.Close()
	if got := wpLocation(t, env.router, wpAuthorizeQuery("example.com", nil)); got != wpCardPrefix+"unavailable" {
		t.Errorf("with Redis down: %q", got)
	}
}

// ---------- preview and cancel (§2.2, §2.5) ----------

func wpParkFor(t *testing.T, env *wpUnitEnv, query string) string {
	t.Helper()
	id, ok := strings.CutPrefix(wpLocation(t, env.router, query), wpCardPrefix)
	if !ok || !validRequestID(id) {
		t.Fatalf("not parked: %q", id)
	}
	return id
}

func TestWordPressConnectPreview(t *testing.T) {
	env := newWPUnitEnv(t)
	id := wpParkFor(t, env, wpAuthorizeQuery("www.example.com", map[string]string{"site": "https://www.example.com",
		"return": "https://www.example.com:8443/wp-admin/admin.php?page=pulse-analytics"}))
	w := wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+id+"/preview", "", "", nil)
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || got["host"] != "example.com" || got["return_host"] != "www.example.com:8443" ||
		got["public"] != true || len(got) != 4 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	if exp, err := time.Parse(time.RFC3339, got["expires_at"].(string)); err != nil || time.Until(exp) < 29*time.Minute {
		t.Errorf("expires_at %v (%v)", got["expires_at"], err)
	}

	// * Not public: the signed-out card is the "Not a public address" one.
	np := wpParkFor(t, env, wpAuthorizeQuery("x", map[string]string{"site": "http://localhost:8080",
		"return": "http://localhost:8080/wp-admin/admin.php?page=pulse-analytics"}))
	w = wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+np+"/preview", "", "", nil)
	if !strings.Contains(w.Body.String(), `"public":false`) || !strings.Contains(w.Body.String(), `"host":"localhost"`) ||
		!strings.Contains(w.Body.String(), `"return_host":"localhost:8080"`) {
		t.Errorf("not public preview: %s", w.Body)
	}

	// * Unknown, malformed and expired ids are one answer.
	expired := wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+strings.Repeat("a", 26)+"/preview", "", "", nil)
	for _, probe := range []string{"x", strings.Repeat("a", 27), "AAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		w := wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+probe+"/preview", "", "", nil)
		if w.Code != http.StatusNotFound || w.Body.String() != expired.Body.String() {
			t.Errorf("id %q: %d %s", probe, w.Code, w.Body)
		}
	}
	env.mr.FastForward(31 * time.Minute)
	if w := wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+id+"/preview", "", "", nil); w.Code != http.StatusNotFound ||
		!strings.Contains(w.Body.String(), `"error":"request_expired"`) || w.Body.String() != expired.Body.String() {
		t.Errorf("an expired request: %d %s", w.Code, w.Body)
	}
	// * 120 a minute per address.
	for i := 0; i < 120; i++ {
		wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+np+"/preview", "", "", map[string]string{"RemoteAddr": "198.51.100.10:1"})
	}
	w = wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+np+"/preview", "", "", map[string]string{"RemoteAddr": "198.51.100.10:1"})
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"error":"rate_limited"`) {
		t.Errorf("the 121st preview: %d %s", w.Code, w.Body)
	}
	env.mr.Close()
	if w := wpServe(env.router, http.MethodGet, wpRequestsPath+"/"+id+"/preview", "", "", nil); w.Code != http.StatusServiceUnavailable ||
		!strings.Contains(w.Body.String(), `"error":"unavailable"`) {
		t.Errorf("with Redis down: %d %s", w.Code, w.Body)
	}
}

func TestWordPressConnectCancel(t *testing.T) {
	env := newWPUnitEnv(t)
	cancel := func(id, body string) *httptest.ResponseRecorder {
		return wpServe(env.router, http.MethodPost, wpRequestsPath+"/"+id+"/cancel", body, "application/json", nil)
	}
	redirectOf := func(w *httptest.ResponseRecorder) string {
		var out struct{ Redirect string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.Redirect
	}
	for _, tc := range []struct{ body, reason string }{
		{`{"reason":"cancelled"}`, "cancelled"},
		{`{"reason":"taken"}`, "taken"},
		{`{"reason":"limit"}`, "limit"},
		{`{"reason":"pending_deletion"}`, "pending_deletion"},
		{`{"reason":"no_permission"}`, "no_permission"},
		{`{"reason":"not_available"}`, "not_available"},
		{`{"reason":"https://evil.example"}`, "cancelled"},
		{`{}`, "cancelled"},
		{`not json`, "cancelled"},
	} {
		id := wpParkFor(t, env, wpAuthorizeQuery("example.com", nil))
		w := cancel(id, tc.body)
		want := wpReturnFor("example.com") + "&pulse_error=" + tc.reason + "&pulse_state=" + wpTestState
		if w.Code != http.StatusOK || redirectOf(w) != want {
			t.Errorf("body %s: %d %s, want %s", tc.body, w.Code, w.Body, want)
		}
		// * The request is spent.
		if again := cancel(id, tc.body); again.Code != http.StatusNotFound {
			t.Errorf("a second cancel: %d %s", again.Code, again.Body)
		}
	}
	// * A request parked as not public always answers not_public.
	np := wpParkFor(t, env, wpAuthorizeQuery("x", map[string]string{"site": "http://intranet",
		"return": "http://intranet/wp-admin/admin.php?page=pulse-analytics"}))
	if w := cancel(np, `{"reason":"cancelled"}`); !strings.HasSuffix(redirectOf(w), "&pulse_error=not_public&pulse_state="+wpTestState) {
		t.Errorf("not public: %s", w.Body)
	}
	// * JSON only.
	id := wpParkFor(t, env, wpAuthorizeQuery("example.com", nil))
	if w := wpServe(env.router, http.MethodPost, wpRequestsPath+"/"+id+"/cancel", `reason=taken`, "application/x-www-form-urlencoded", nil); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("a form body: %d", w.Code)
	}
	// * 30 a minute per address.
	for i := 0; i < 30; i++ {
		wpServe(env.router, http.MethodPost, wpRequestsPath+"/"+strings.Repeat("b", 26)+"/cancel", `{}`, "application/json", map[string]string{"RemoteAddr": "198.51.100.11:1"})
	}
	if w := wpServe(env.router, http.MethodPost, wpRequestsPath+"/"+id+"/cancel", `{}`, "application/json", map[string]string{"RemoteAddr": "198.51.100.11:1"}); w.Code != http.StatusTooManyRequests {
		t.Errorf("the 31st cancel: %d", w.Code)
	}
	env.mr.Close()
	if w := cancel(id, `{}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("with Redis down: %d %s", w.Code, w.Body)
	}
}

// ---------- the plugin's server calls, before a credential is recognised ----------

func TestWordPressConnectTokenRefusalsBeforeACode(t *testing.T) {
	env := newWPUnitEnv(t)
	code, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	v, _ := wpPKCE("t")
	form := func(over map[string]string) string {
		f := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {v}, "return": {wpReturnFor("example.com")}}
		for k, val := range over {
			if val == "" {
				f.Del(k)
			} else {
				f.Set(k, val)
			}
		}
		return f.Encode()
	}
	post := func(body, ctype string, hdr map[string]string) (int, string) {
		w := wpServe(env.router, http.MethodPost, wpTokenPath, body, ctype, hdr)
		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("the token route answered with CORS headers")
		}
		var out map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out["error"]
	}
	mcpCode, _, _ := apikey.GenerateMCP(apikey.PrefixMCPCode)
	// * The last character changed: a code that already ends in "a" (one in 32) gets "b", or it would still parse.
	badSum := code[:len(code)-1] + "a"
	if strings.HasSuffix(code, "a") {
		badSum = code[:len(code)-1] + "b"
	}
	status, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	cases := []struct {
		what, body, ctype string
		hdr               map[string]string
		wantStatus        int
		wantError         string
	}{
		{"an Origin header", form(nil), "application/x-www-form-urlencoded", map[string]string{"Origin": wpTestFrontend}, 400, "invalid_request"},
		{"a JSON body", `{"code":"x"}`, "application/json", nil, 400, "invalid_request"},
		{"a repeated field", form(nil) + "&code=" + code, "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"another grant", form(map[string]string{"grant_type": "refresh_token"}), "application/x-www-form-urlencoded", nil, 400, "unsupported_grant_type"},
		{"no grant", form(map[string]string{"grant_type": ""}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"no code", form(map[string]string{"code": ""}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"an MCP code", form(map[string]string{"code": mcpCode}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"a status token as the code", form(map[string]string{"code": status}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"a code with a bad checksum", form(map[string]string{"code": badSum}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"a short verifier", form(map[string]string{"code_verifier": "short"}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		{"no return", form(map[string]string{"return": ""}), "application/x-www-form-urlencoded", nil, 400, "invalid_request"},
		// * A well-formed code nobody issued.
		{"an unknown code", form(nil), "application/x-www-form-urlencoded", nil, 400, "invalid_grant"},
	}
	for _, tc := range cases {
		if s, e := post(tc.body, tc.ctype, tc.hdr); s != tc.wantStatus || e != tc.wantError {
			t.Errorf("%s: %d %q, want %d %q", tc.what, s, e, tc.wantStatus, tc.wantError)
		}
	}
	// * token_malformed: 60 a minute per address, spent only by a refusal before a code parses.
	addr := map[string]string{"RemoteAddr": "198.51.100.12:1"}
	for i := 0; i < 60; i++ {
		post(form(map[string]string{"code": "junk"}), "application/x-www-form-urlencoded", addr)
	}
	if s, e := post(form(map[string]string{"code": "junk"}), "application/x-www-form-urlencoded", addr); s != http.StatusTooManyRequests || e != "rate_limited" {
		t.Errorf("the 61st malformed swap from one address: %d %q", s, e)
	}
	// * token_unknown: 60 a minute per address, spent by a well-formed code Pulse does not hold (S10). Every code here
	// * is a fresh one with a token limit of its own, as anyone can mint them, so only the address's limit can refuse
	// * the 61st.
	//
	// MUST FAIL ON: an unknown code that spends no limit of its address; the address's limit applied to a code Pulse
	// holds.
	unknownAddr := map[string]string{"RemoteAddr": "198.51.100.15:1"}
	for i := 0; i < 60; i++ {
		fresh, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
		if s, e := post(form(map[string]string{"code": fresh}), "application/x-www-form-urlencoded", unknownAddr); s != http.StatusBadRequest || e != "invalid_grant" {
			t.Fatalf("unknown code %d from one address: %d %q", i+1, s, e)
		}
	}
	fresh, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	if s, e := post(form(map[string]string{"code": fresh}), "application/x-www-form-urlencoded", unknownAddr); s != http.StatusTooManyRequests || e != "rate_limited" {
		t.Errorf("the 61st unknown code from one address: %d %q", s, e)
	}
	// * …while a code Pulse holds, sent from that same address, is never refused by it: many sites behind one hosting
	// * address never share a limit on a valid call. Its challenge is another verifier's, so it ends in invalid_grant
	// * after the code was found and spent.
	held, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	_, otherChallenge := wpPKCE("another")
	stored, _ := json.Marshal(wpCode{SiteID: "site", OrgID: "org", UserID: "user", Host: "example.com",
		Return: wpReturnFor("example.com"), CodeChallenge: otherChallenge})
	if err := env.mr.Set(wpCodeKey(mcpDigest(held)), string(stored)); err != nil {
		t.Fatal(err)
	}
	if s, e := post(form(map[string]string{"code": held}), "application/x-www-form-urlencoded", unknownAddr); s != http.StatusBadRequest || e != "invalid_grant" {
		t.Errorf("a code Pulse holds, from an address past its limit: %d %q", s, e)
	}
	if env.mr.Exists(wpCodeKey(mcpDigest(held))) {
		t.Error("the code Pulse holds was not spent: the request never reached it")
	}
	// * token: 5 a minute per code.
	other, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	for i := 0; i < 5; i++ {
		post(form(map[string]string{"code": other}), "application/x-www-form-urlencoded", nil)
	}
	if s, e := post(form(map[string]string{"code": other}), "application/x-www-form-urlencoded", nil); s != http.StatusTooManyRequests || e != "rate_limited" {
		t.Errorf("the 6th swap of one code: %d %q", s, e)
	}
}

// Malformed status tokens: one answer, byte for byte, spending the address's limit (60 a minute).
func TestWordPressConnectStatusRefusalsBeforeAToken(t *testing.T) {
	env := newWPUnitEnv(t)
	mcp, _, _ := apikey.GenerateMCP(apikey.PrefixMCPAccess)
	code, _, _ := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	key, _, _, _ := apikey.Generate(apikey.PrefixLive)
	var first rawAnswer
	for i, auth := range []string{"", "Bearer", "Bearer ", "Basic abc", "Bearer pulse_ws_short_abcdef", "Bearer " + mcp,
		"Bearer " + code, "Bearer " + key} {
		hdr := map[string]string{}
		if auth != "" {
			hdr["Authorization"] = auth
		}
		w := wpServe(env.router, http.MethodGet, wpStatusPath, "", "", hdr)
		got := rawAnswer{w.Code, fmt.Sprint(w.Header()), w.Body.String()}
		if i == 0 {
			first = got
			if got.status != http.StatusUnauthorized || !strings.Contains(got.body, `"error":"invalid_token"`) {
				t.Fatalf("no token: %s", got)
			}
			continue
		}
		if got != first {
			t.Errorf("%q answers differently from no token:\n got  %s\n want %s", auth, got, first)
		}
	}
	if w := wpServe(env.router, http.MethodGet, wpStatusPath, "", "", map[string]string{"Origin": wpTestFrontend}); w.Code != http.StatusBadRequest ||
		w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("a browser: %d %v", w.Code, w.Header())
	}
	addr := map[string]string{"RemoteAddr": "198.51.100.13:1", "Authorization": "Bearer junk"}
	for i := 0; i < 60; i++ {
		wpServe(env.router, http.MethodGet, wpStatusPath, "", "", addr)
	}
	if w := wpServe(env.router, http.MethodGet, wpStatusPath, "", "", addr); w.Code != http.StatusTooManyRequests {
		t.Errorf("the 61st unknown token from one address: %d", w.Code)
	}
}

func TestWordPressConnectRevokeRefusals(t *testing.T) {
	env := newWPUnitEnv(t)
	for _, hdr := range []map[string]string{nil, {"Authorization": "Bearer junk"}, {"Authorization": "Bearer pulse_ws_short_abcdef"},
		{"Origin": wpTestFrontend, "Authorization": "Bearer junk"}} {
		if w := wpServe(env.router, http.MethodPost, wpRevokePath, "", "", hdr); w.Code != http.StatusBadRequest ||
			!strings.Contains(w.Body.String(), `"error":"invalid_request"`) {
			t.Errorf("%v: %d %s", hdr, w.Code, w.Body)
		}
	}
	addr := map[string]string{"RemoteAddr": "198.51.100.14:1"}
	for i := 0; i < 120; i++ {
		wpServe(env.router, http.MethodPost, wpRevokePath, "", "", addr)
	}
	if w := wpServe(env.router, http.MethodPost, wpRevokePath, "", "", addr); w.Code != http.StatusTooManyRequests {
		t.Errorf("the 121st revoke from one address: %d", w.Code)
	}
}

// ---------- the request log ----------

// The request id opens the preview and the cancel with no session, and the approval to anyone signed in, for 30
// minutes (S4, S22), so the request log never carries it, on any of the four routes that name it. Their route words
// stay readable.
//
// MUST FAIL ON: the connect request root off tokenPathRoots.
func TestWordPressConnectRequestIDNeverLogged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	cfg := &config.Config{JWTSecret: wpTestSecret, FrontendURL: wpTestFrontend, Env: "test", RateLimitRequestsPerMin: 1000}
	r := gin.New()
	r.Use(RequestLoggerMiddleware())
	mountWordPressConnect(r, cfg, &WordPressConnect{Redis: rdb, Flags: featurestest.New(), FrontendURL: wpTestFrontend})

	id, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range []struct{ method, suffix string }{
		{http.MethodGet, "/preview"},
		{http.MethodPost, "/cancel"},
		{http.MethodGet, ""},
		{http.MethodPost, "/approve"},
	} {
		buf.Reset()
		wpServe(r, rt.method, wpRequestsPath+"/"+id+rt.suffix, `{}`, "application/json", nil)
		line := buf.String()
		if strings.Contains(line, id) {
			t.Errorf("%s %s: the request log carries the request id: %q", rt.method, rt.suffix, line)
		}
		if want := " " + wpRequestsPath + "/[REDACTED]" + rt.suffix + " "; !strings.Contains(line, want) {
			t.Errorf("%s %s: logged %q, want a line with %q", rt.method, rt.suffix, line, want)
		}
	}
	// * PrivacyLogger prints by the same rule.
	if got := privacyLogPath(wpRequestsPath + "/" + id + "/preview"); got != wpRequestsPath+"/[REDACTED]/preview" {
		t.Errorf("privacyLogPath = %q", got)
	}
}

// ---------- the outcome (§2.3) ----------

// One case per row of §2.3's table, and the rows' order: the first that applies.
//
// MUST FAIL ON: the beta read after the team; "yours" for a site the role does not cover; "limit" for a person
// without sites.create.
func TestWordPressConnectOutcomeTable(t *testing.T) {
	ok := wpOutcomeInputs{BetaOn: true, HasTeam: true}
	with := func(f func(*wpOutcomeInputs)) wpOutcomeInputs { in := ok; f(&in); return in }
	cases := []struct {
		name string
		in   wpOutcomeInputs
		want string
	}{
		{"1 the beta is off", with(func(in *wpOutcomeInputs) { in.BetaOn = false; in.NotPublic = true; in.HasTeam = false }), "not_available"},
		{"2 parked as not public", with(func(in *wpOutcomeInputs) { in.NotPublic = true; in.HasTeam = false }), "not_public"},
		{"3 no team", with(func(in *wpOutcomeInputs) { in.HasTeam = false; in.Holder = database.AddressYours }), "no_team"},
		{"4 in the bin", with(func(in *wpOutcomeInputs) { in.Holder = database.AddressPendingYours; in.CanCreate = true }), "pending_deletion"},
		{"5 another team's", with(func(in *wpOutcomeInputs) { in.Holder = database.AddressTaken; in.CanManage = true }), "taken"},
		{"5 a site the role does not cover", with(func(in *wpOutcomeInputs) { in.Holder = database.AddressYours; in.CanManage = true }), "taken"},
		{"6 yours", with(func(in *wpOutcomeInputs) { in.Holder = database.AddressYours; in.SeesSite = true; in.CanManage = true }), "yours"},
		{"7 new", with(func(in *wpOutcomeInputs) { in.CanCreate = true }), "new"},
		{"8 at the limit", with(func(in *wpOutcomeInputs) { in.CanCreate = true; in.LimitReached = true }), "limit"},
		{"9 yours without integrations.manage", with(func(in *wpOutcomeInputs) { in.Holder = database.AddressYours; in.SeesSite = true; in.CanCreate = true }), "no_permission"},
		{"9 free without sites.create", with(func(in *wpOutcomeInputs) { in.CanManage = true; in.LimitReached = true }), "no_permission"},
	}
	for _, tc := range cases {
		if got := decideWPOutcome(tc.in); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// ---------- the switch, the routes, the metric ----------

// The surface's routes, and a probe for each.
var wpSurfaceRoutes = []struct{ method, path, probe string }{
	{http.MethodGet, wpAuthorizePath, wpAuthorizePath},
	{http.MethodPost, wpTokenPath, wpTokenPath},
	{http.MethodGet, wpStatusPath, wpStatusPath},
	{http.MethodPost, wpRevokePath, wpRevokePath},
	{http.MethodGet, wpRequestsPath + "/:id/preview", wpRequestsPath + "/x/preview"},
	{http.MethodPost, wpRequestsPath + "/:id/cancel", wpRequestsPath + "/x/cancel"},
	{http.MethodGet, wpRequestsPath + "/:id", wpRequestsPath + "/x"},
	{http.MethodPost, wpRequestsPath + "/:id/approve", wpRequestsPath + "/x/approve"},
}

// 🔑 ONE flag (§2.13). With wordpress-connect-disabled engaged, authorize sends the browser to Pulse's card (S18) and
// every other path of the surface answers byte for byte what a path that never existed answers. Released, it is
// served; until the rules load, it is served (the switch fails open). MCP's switch stops none of it.
//
// MUTATION CHECK: drop KillSwitchGate from mountWordPressConnect's group and every engaged probe goes red; add a route
// outside the group or outside the table and the first subtest does.
func TestWordPressConnectSurfaceIsOneFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	flags := featurestest.New()
	cfg := &config.Config{FrontendURL: wpTestFrontend, JWTSecret: wpTestSecret}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, flags), SecurityHeadersMiddleware())
	MountWordPressConnect(r, cfg, flags, nil, nil, nil, nil)

	t.Run("the table is the surface", func(t *testing.T) {
		registered := map[string]bool{}
		for _, ri := range r.Routes() {
			registered[ri.Method+" "+ri.Path] = true
		}
		for _, route := range wpSurfaceRoutes {
			if !registered[route.method+" "+route.path] {
				t.Errorf("%s %s is in the table and not registered", route.method, route.path)
			}
		}
		if len(registered) != len(wpSurfaceRoutes) {
			t.Errorf("the surface registers %d routes, the table lists %d: keep them in step", len(registered), len(wpSurfaceRoutes))
		}
	})

	served := func(t *testing.T, state string) {
		t.Helper()
		if a := serveRaw(r, http.MethodGet, wpRequestsPath+"/x/preview", nil); a.status != http.StatusNotFound ||
			!strings.Contains(a.body, `"request_expired"`) {
			t.Errorf("%s: preview %s", state, a)
		}
		if a := serveRaw(r, http.MethodGet, wpStatusPath, nil); a.status != http.StatusUnauthorized {
			t.Errorf("%s: status %s", state, a)
		}
		if a := serveRaw(r, http.MethodGet, wpRequestsPath+"/x", nil); a.status != http.StatusUnauthorized {
			t.Errorf("%s: the session read without a session %s", state, a)
		}
	}
	t.Run("served while the switch is clear", func(t *testing.T) { served(t, "clear") })

	flags.Set(features.MCPDisabled, true)
	t.Run("MCP's switch stops none of it", func(t *testing.T) { served(t, "mcp-disabled engaged") })
	flags.Set(features.MCPDisabled, false)

	flags.Set(features.WordPressConnectDisabled, true)
	t.Run("engaged: authorize lands on the card, every other path is the router's 404", func(t *testing.T) {
		for _, route := range wpSurfaceRoutes {
			if route.path == wpAuthorizePath {
				a := serveRaw(r, route.method, route.probe+"?"+wpAuthorizeQuery("example.com", nil), nil)
				if a.status != http.StatusFound || !strings.Contains(a.header, "Location:["+wpCardPrefix+"unavailable]") {
					t.Errorf("authorize with the switch engaged: %s", a)
				}
				continue
			}
			for _, hdr := range []map[string]string{nil, {"Origin": wpTestFrontend}, {"Authorization": "Bearer x"}} {
				assertAnswersAsUnmounted(t, r, route.method, route.probe, hdr)
			}
		}
	})

	flags.SetReady(false)
	t.Run("rules not loaded: served, the switch fails open", func(t *testing.T) { served(t, "rules not loaded") })
	flags.SetReady(true)
	flags.Set(features.WordPressConnectDisabled, false)
	t.Run("released: served again", func(t *testing.T) { served(t, "released") })
}

// Every limiter's trip lands in a warmed cell, and every outcome the code writes is warmed: an alert written against a
// cell that does not exist yet never fires.
func TestWordPressConnectLimitersHaveWarmCells(t *testing.T) {
	warmed := map[string]bool{}
	for step, outcomes := range metrics.WordPressConnectOutcomes {
		for _, o := range outcomes {
			warmed[step+"/"+o] = true
		}
	}
	for _, l := range wpLimiters {
		if !warmed[l.step+"/"+l.tripped] {
			t.Errorf("limiter %s trips into %s/%s, which is not warmed", l.name, l.step, l.tripped)
		}
	}
	// * The limits are the contract's (§2.14).
	want := map[string]int{"authorize": 30, "preview": 120, "cancel": 30, "token": 5, "token_malformed": 60,
		"token_unknown": 60, "status": 20, "status_unknown": 60, "revoke": 120}
	got := map[string]int{}
	for _, l := range wpLimiters {
		if l.window != time.Minute {
			t.Errorf("limiter %s has a window of %v", l.name, l.window)
		}
		got[l.name] = l.limit
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("limits %v, want %v", got, want)
	}
	// * The cells exist before any request, with exactly the two labels.
	ch := make(chan prometheus.Metric, 512)
	metrics.WordPressConnectTotal.Collect(ch)
	close(ch)
	seen := map[string]bool{}
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		labels := map[string]string{}
		var names []string
		for _, lp := range d.GetLabel() {
			labels[lp.GetName()] = lp.GetValue()
			names = append(names, lp.GetName())
		}
		sort.Strings(names)
		if !reflect.DeepEqual(names, []string{"outcome", "step"}) {
			t.Fatalf("labels %v, want exactly step and outcome", names)
		}
		seen[labels["step"]+"/"+labels["outcome"]] = true
	}
	for cell := range warmed {
		if !seen[cell] {
			t.Errorf("cell %s is not warmed", cell)
		}
	}
}
