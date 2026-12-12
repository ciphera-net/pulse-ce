package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// * The M4 client capture (mcp_capture.go): what each MCP client sent is
// * logged, and NOTHING secret ever is (threat model T23).

// * captureLogs swaps the default slog handler for a JSON one writing to a
// * buffer, and returns a reader of the parsed lines.
func captureLogs(t *testing.T) func(msg string) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func(msg string) []map[string]any {
		var out []map[string]any
		sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil && (msg == "" || m["msg"] == msg) {
				out = append(out, m)
			}
		}
		return out
	}
}

func findLine(lines []map[string]any, kv map[string]any) map[string]any {
next:
	for _, l := range lines {
		for k, v := range kv {
			if l[k] != v {
				continue next
			}
		}
		return l
	}
	return nil
}

// * DB-backed (named TestMCPOAuth* so CI's DB selection runs it).
func TestMCPOAuthCaptureLogsWhatClientsSentAndNoSecret(t *testing.T) {
	e := newOAuthEnv(t)
	logs := captureLogs(t)
	resource := oauthTestBase + "/mcp"

	// * a registration with keys the AS ignores — which clients send what is the point
	w := e.do(t, http.MethodPost, "/oauth/register", "", "application/json",
		`{"client_name":"Capture probe","redirect_uris":["http://127.0.0.1/cb?leak=REGQUERYVALUE"],"token_endpoint_auth_method":"none","logo_uri":"https://x.test/l.png","software_id":"probe-1"}`,
		map[string]string{"User-Agent": "capture-test/1.0"})
	if w.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", w.Code, w.Body)
	}

	// * the whole flow, with recognisable secrets in every secret-bearing field
	const state = "STATESECRETVALUE"
	v, ch := pkcePair()
	id := e.authorize(t, ch, state)
	_, q := e.approve(t, id, e.session(t, e.admin, "admin"), `{"scope_all_sites":true,"site_ids":[]}`)
	code := q.Get("code")
	tw, tr := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {v},
		"redirect_uri": {oauthTestRedirect}, "client_id": {e.clientID}, "resource": {resource}})
	if tw.Code != http.StatusOK {
		t.Fatalf("token: %d %s — the capture must hand the handler its body back intact", tw.Code, tw.Body)
	}
	rw, rr := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tr.RefreshToken}, "client_id": {e.clientID}})
	if rw.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", rw.Code, rw.Body)
	}
	// * a refused exchange: the code is spent (and the replay revokes)
	e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {v},
		"redirect_uri": {oauthTestRedirect}, "client_id": {e.clientID}})
	// * a resource that is not ours, sent back to the client
	_, ch2 := pkcePair()
	bad := url.Values{"client_id": {e.clientID}, "redirect_uri": {oauthTestRedirect}, "response_type": {"code"},
		"code_challenge": {ch2}, "code_challenge_method": {"S256"}, "state": {"s2"}, "resource": {"https://evil.example/mcp"}}
	e.do(t, http.MethodGet, "/oauth/authorize?"+bad.Encode(), "", "", "", map[string]string{"Origin": "https://evil.test"})
	// * resourceOK accepts the canonical URI with a trailing slash: recorded as its own shape
	slash := url.Values{"client_id": {e.clientID}, "redirect_uri": {oauthTestRedirect}, "response_type": {"code"},
		"code_challenge": {ch2}, "code_challenge_method": {"S256"}, "state": {"s3"}, "resource": {resource + "/"}}
	e.do(t, http.MethodGet, "/oauth/authorize?"+slash.Encode(), "", "", "", nil)
	e.do(t, http.MethodPost, "/oauth/revoke", "", "application/x-www-form-urlencoded",
		url.Values{"token": {rr.RefreshToken}, "client_id": {e.clientID}}.Encode(), nil)

	// * Hostile URL shapes, each refused by the handler AFTER the capture ran
	// * (the M4 review): an opaque redirect at registration, an unparseable one
	// * at authorize, and a resource carrying a query.
	e.do(t, http.MethodPost, "/oauth/register", "", "application/json",
		`{"client_name":"Opaque probe","redirect_uris":["https:REGOPAQUESECRET@x.test"],"token_endpoint_auth_method":"none"}`, nil)
	_, ch3 := pkcePair()
	e.do(t, http.MethodGet, "/oauth/authorize?"+url.Values{"client_id": {e.clientID}, "response_type": {"code"},
		"redirect_uri": {"http://127.0.0.1:bad/cb?code=AUTHZPARSESECRET"}, "code_challenge": {ch3},
		"code_challenge_method": {"S256"}, "state": {"s4"}, "resource": {resource}}.Encode(), "", "", "", nil)
	e.do(t, http.MethodGet, "/oauth/authorize?"+url.Values{"client_id": {e.clientID}, "redirect_uri": {oauthTestRedirect},
		"response_type": {"code"}, "code_challenge": {ch3}, "code_challenge_method": {"S256"}, "state": {"s5"},
		"resource": {"https://other.example/mcp?t=RESOURCEQUERYSECRET"}}.Encode(), "", "", "", nil)

	all := logs("")
	raw, _ := json.Marshal(all)
	for name, secret := range map[string]string{"state": state, "code_challenge": ch, "code_verifier": v, "code": code,
		"access token": tr.AccessToken, "refresh token": tr.RefreshToken, "rotated refresh token": rr.RefreshToken,
		"rotated access token": rr.AccessToken, "a redirect URI's query": "REGQUERYVALUE",
		"an opaque redirect's content": "REGOPAQUESECRET", "an unparseable redirect's query": "AUTHZPARSESECRET",
		"a resource's query": "RESOURCEQUERYSECRET"} {
		if secret != "" && strings.Contains(string(raw), secret) {
			t.Errorf("the %s reached a log line", name)
		}
	}

	lines := logs("mcp oauth request")
	if l := findLine(lines, map[string]any{"endpoint": "register", "client_name": "Capture probe"}); l == nil {
		t.Errorf("no register line: %v", lines)
	} else {
		if l["outcome"] != "ok" || l["user_agent"] != "capture-test/1.0" || l["software_id"] != "probe-1" {
			t.Errorf("register line: %v", l)
		}
		keys, _ := json.Marshal(l["keys"])
		if !strings.Contains(string(keys), `"logo_uri"`) || !strings.Contains(string(keys), `"software_id"`) {
			t.Errorf("register keys not recorded: %s", keys)
		}
	}
	if findLine(lines, map[string]any{"endpoint": "authorize", "outcome": "consent", "resource": "canonical",
		"client_id": e.clientID, "code_challenge_method": "S256", "scope": "pulse:read"}) == nil {
		t.Errorf("no consent authorize line: %v", lines)
	}
	if l := findLine(lines, map[string]any{"endpoint": "authorize", "outcome": "invalid_target", "resource": "other"}); l == nil ||
		l["origin"] != "https://evil.test" || !strings.Contains(string(mustJSON(l["resource_value"])), "https://evil.example/mcp") {
		t.Errorf("no invalid_target line with the resource it named and the Origin: %v", l)
	}
	if findLine(lines, map[string]any{"endpoint": "authorize", "outcome": "consent", "resource": "canonical_slash"}) == nil {
		t.Errorf("the trailing-slash resource was not recorded as its own shape: %v", lines)
	}
	if findLine(lines, map[string]any{"endpoint": "token", "outcome": "ok", "grant_type": "authorization_code",
		"has_code_verifier": true, "resource": "canonical"}) == nil {
		t.Errorf("no code-exchange line: %v", lines)
	}
	if findLine(lines, map[string]any{"endpoint": "token", "outcome": "ok", "grant_type": "refresh_token", "resource": "absent"}) == nil {
		t.Errorf("no refresh line: %v", lines)
	}
	if findLine(lines, map[string]any{"endpoint": "token", "outcome": "invalid_grant", "grant_type": "authorization_code", "resource": "absent"}) == nil {
		t.Errorf("the refused replay was not recorded with its error: %v", lines)
	}
	if findLine(lines, map[string]any{"endpoint": "revoke", "outcome": "ok", "client_id": e.clientID}) == nil {
		t.Errorf("no revoke line: %v", lines)
	}
	// * the hostile shapes are still recorded — as their shapes
	if l := findLine(lines, map[string]any{"endpoint": "register", "client_name": "Opaque probe"}); l == nil ||
		string(mustJSON(l["redirect_uris"])) != `["https:(opaque)"]` {
		t.Errorf("the opaque redirect was not recorded as its shape: %v", l)
	}
	if findLine(lines, map[string]any{"endpoint": "authorize", "redirect_uri": "(unparseable)"}) == nil {
		t.Errorf("the unparseable redirect was not recorded as its shape: %v", lines)
	}
	withQuery := false
	for _, l := range lines {
		if l["endpoint"] == "authorize" && string(mustJSON(l["resource_value"])) == `["https://other.example/mcp"]` {
			withQuery = true
		}
	}
	if !withQuery {
		t.Errorf("the resource with a query was not recorded without it: %v", lines)
	}
}

// * captureURL keeps scheme, host, port and path of an absolute hierarchical
// * URL, and only the SHAPE of anything else (threat model T23; the M4 review).
func TestCaptureURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"http://127.0.0.1:33418/", "http://127.0.0.1:33418/"},
		{"http://user:PW@127.0.0.1/cb?q=SECRET#frag", "http://127.0.0.1/cb"},
		{"https://claude.ai/api/mcp/auth_callback?", "https://claude.ai/api/mcp/auth_callback"},
		{"cursor://anysphere.cursor-mcp/oauth/callback", "cursor://anysphere.cursor-mcp/oauth/callback"},
		{"com.example.app:/oauth2redirect?code=SECRET", "com.example.app:/oauth2redirect"},
		{"https:SECRET@x.test", "https:(opaque)"},
		{"urn:ietf:wg:oauth:2.0:SECRET", "urn:(opaque)"},
		{"mailto:SECRET@x.test", "mailto:(opaque)"},
		{"http://127.0.0.1:bad/cb?code=SECRET", "(unparseable)"},
		{"https://host/%zz?leak=SECRET", "(unparseable)"},
		{"SECRET@host/path", "(relative)"},
		{"/cb?code=SECRET", "(relative)"},
	} {
		got := captureURL(c.in)
		if got != c.want {
			t.Errorf("captureURL(%q) = %q, want %q", c.in, got, c.want)
		}
		if strings.Contains(got, "SECRET") || strings.Contains(got, "PW") {
			t.Errorf("captureURL(%q) kept a secret: %q", c.in, got)
		}
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// * initialize and tools/list through the real /mcp chain with the SDK's client.
func TestMCPCaptureSessionsLogsProtocolAndClient(t *testing.T) {
	logs := captureLogs(t)
	env := newMCPEnv(t)
	s := env.session(t)
	if _, err := s.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	// * The SDK's client speaks 2026-07-28, which has NO initialize: the version
	// * and the client's name travel on every request, so tools/list carries them.
	lines := logs("mcp session")
	list := findLine(lines, map[string]any{"method": "tools/list", "principal": PrincipalAPIKey, "client_name": "pulse-test"})
	if list == nil || list["protocol_version"] != "2026-07-28" || list["protocol_version_header"] != "2026-07-28" {
		t.Fatalf("no 2026-07-28 tools/list line with the version and the client: %v", lines)
	}
	// * A legacy client's initialize: the version it asked for, the one it got, its name.
	rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"legacy-client","version":"9.1"}}}`, nil)
	init := findLine(logs("mcp session"), map[string]any{"method": "initialize", "client_name": "legacy-client", "client_version": "9.1"})
	if init == nil || init["protocol_version_requested"] != "2025-06-18" || init["protocol_version"] != "2025-06-18" {
		t.Fatalf("no legacy initialize line with both versions: %v", logs("mcp session"))
	}
	if strings.Contains(string(mustJSON(lines)), env.token) {
		t.Fatal("the API key reached a log line")
	}
	// * tool calls are counted by metrics, not logged
	callTool(t, s, "list_sites", map[string]any{})
	for _, l := range logs("mcp session") {
		if l["method"] == "tools/call" {
			t.Fatalf("a tool call was logged: %v", l)
		}
	}
}

func TestMCPCaptureOriginRefusalIsLogged(t *testing.T) {
	logs := captureLogs(t)
	env := newMCPEnv(t)
	req, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://chat.example")
	req.Header.Set("Authorization", "Bearer "+env.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("an Origin must still be refused: %d", res.StatusCode)
	}
	l := findLine(logs("mcp request with a browser origin refused"), map[string]any{"origin": "https://chat.example"})
	if l == nil {
		t.Fatal("the refusal was not logged")
	}
	if strings.Contains(string(mustJSON(l)), env.token) {
		t.Fatal("the bearer reached the log line")
	}
}

func TestCaptureOutcome(t *testing.T) {
	const consent = "https://pulse.test/connect?"
	for _, c := range []struct {
		status int
		loc    string
		body   string
		want   string
	}{
		{302, "https://pulse.test/connect?request=abc", "", "consent"},
		{302, "http://127.0.0.1/cb?error=invalid_target&state=s&iss=x", "", "invalid_target"},
		{302, "http://127.0.0.1/cb?code=c&state=s", "", "redirect"},
		{400, "", `{"error":"invalid_grant","error_description":"x"}`, "invalid_grant"},
		{429, "", `not json`, "http_429"},
		{200, "", `{"access_token":"pulse_at_x"}`, "ok"},
	} {
		if got := captureOutcome(c.status, c.loc, []byte(c.body), consent); got != c.want {
			t.Errorf("%d %q %q: got %q, want %q", c.status, c.loc, c.body, got, c.want)
		}
	}
}

// * A 200 body (a token response) is never held; a 4xx body is, bounded.
func TestCaptureWriterHoldsOnlyRefusals(t *testing.T) {
	for _, c := range []struct {
		status int
		held   bool
	}{{200, false}, {302, false}, {400, true}} {
		r := gin.New()
		var held []byte
		r.GET("/x", func(ctx *gin.Context) {
			w := &captureWriter{ResponseWriter: ctx.Writer}
			ctx.Writer = w
			ctx.Data(c.status, "application/json", bytes.Repeat([]byte("a"), 2000))
			held = w.buf
		})
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
		if (len(held) > 0) != c.held || len(held) > mcpCaptureBodyMax {
			t.Errorf("status %d: held %d bytes", c.status, len(held))
		}
	}
}

// * peekBody hands the handler the same bytes, and an oversized body stays
// * oversized so the handler's own limit still refuses it.
func TestPeekBodyGivesTheHandlerTheSameStream(t *testing.T) {
	for _, size := range []int{10, 64, 65, 500} {
		body := strings.Repeat("b", size)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		got := peekBody(c, 64)
		if (got != nil) != (size <= 64) {
			t.Errorf("size %d: peeked=%v", size, got != nil)
		}
		rest, _ := io.ReadAll(c.Request.Body)
		if string(rest) != body {
			t.Errorf("size %d: the handler read %d bytes, want %d", size, len(rest), size)
		}
	}
}
