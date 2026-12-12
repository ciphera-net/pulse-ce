package api

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// * Client registration and redirect rules of the MCP authorization server.
// * Threat model an internal note:
// * T1 (DCR impersonation), T6 (open redirect), T22 (CIMD SSRF).

func TestMCPRedirectMatchingIsExactExceptLoopbackPort(t *testing.T) {
	reg := []string{"https://claude.ai/api/mcp/auth_callback", "http://127.0.0.1/callback", "http://localhost/callback"}
	allow := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"http://127.0.0.1/callback",
		"http://127.0.0.1:53682/callback", // RFC 8252 §7.3: any port
		"http://localhost:8787/callback",
	}
	for _, u := range allow {
		if !redirectAllowed(reg, u) {
			t.Errorf("refused %s", u)
		}
	}
	// * T6: each of these must be refused — never matched by prefix.
	refuse := []string{
		"https://claude.ai/api/mcp/auth_callback/extra",
		"https://claude.ai/api/mcp/auth_callback?x=1",
		"https://claude.ai/api/mcp/auth_callback#f",
		"https://user@claude.ai/api/mcp/auth_callback",
		"https://claude.ai.evil.com/api/mcp/auth_callback",
		"https://claude.ai:8443/api/mcp/auth_callback",
		"http://claude.ai/api/mcp/auth_callback",
		"http://127.0.0.1.evil.com/callback",
		"http://127.0.0.1:9/other",
		"http://[::1]:9/callback", // a DIFFERENT loopback host than any registered
		"http://127.0.0.1:9/callback?x=1",
		"javascript:alert(1)",
		"",
	}
	for _, u := range refuse {
		if redirectAllowed(reg, u) {
			t.Errorf("accepted %q", u)
		}
	}
}

func TestMCPRedirectURIValidationRefusesUnsafeShapes(t *testing.T) {
	for _, u := range []string{"https://vscode.dev/redirect", "http://127.0.0.1:33418/", "http://[::1]/cb", "http://localhost/cb"} {
		if _, ok := validRedirectURI(u); !ok {
			t.Errorf("refused %s", u)
		}
	}
	for _, u := range []string{"http://example.com/cb", "cursor://anysphere/cb", "https://*.example.com/cb",
		"https://example.com/cb#x", "https://u:p@example.com/cb", "/relative", "https://" + strings.Repeat("a", 600) + ".com/"} {
		if _, ok := validRedirectURI(u); ok {
			t.Errorf("accepted %s", u)
		}
	}
}

// * T1 / D-TM5: a self-registered name may not impersonate a verified or
// * reserved one — through homoglyphs, spacing, case or digits — unless every
// * redirect is on that vendor's own domain or on loopback (the code then lands
// * on the machine that started the flow, never with a remote phisher).
func TestMCPDCRReservedNamesAreRefused(t *testing.T) {
	phisher := []string{"https://phish.example/cb"}
	for _, name := range []string{"Claude", "Сlaude" /* Cyrillic С */, "C l a u d e", "C1aude", "PULSE analytics",
		"Ciphera helper", "ChatGРТ" /* Cyrillic Р, Т */, "ｃｌａｕｄｅ" /* fullwidth */, "Le Chat", "open-ai bot", "Cursor",
		"Ćlaude" /* precomposed accent */, "Cla\u0301ude" /* combining accent */, "ChätGPT", "Cürsor"} {
		if ok, _ := reservedNameAllowed(name, phisher); ok {
			t.Errorf("%q with a foreign https redirect was allowed", name)
		}
	}
	local := []string{"http://127.0.0.1/cb"}
	for _, name := range []string{"Weekly report bot", "Visual Studio Code", "My dashboard", "Analytics digest"} {
		if ok, w := reservedNameAllowed(name, local); !ok {
			t.Errorf("%q refused (matched %q)", name, w)
		}
	}
	// * Cursor's CLI registers exactly this when a customer pastes the URL (M4,
	// * measured on staging): allowed, shown Unverified with the loopback warning.
	for _, redirects := range [][]string{{"http://localhost:8787/callback"}, {"http://127.0.0.1/cb", "http://[::1]:9000/cb"},
		{"https://www.cursor.com/agents/mcp/oauth/callback", "http://localhost:8787/callback"}} {
		if ok, w := reservedNameAllowed("Cursor", redirects); !ok {
			t.Errorf("Cursor with %v refused (matched %q)", redirects, w)
		}
	}
	// * …but loopback does not launder a foreign redirect, and https is required off loopback.
	for _, redirects := range [][]string{{"http://localhost:8787/callback", "https://phish.example/cb"},
		{"http://cursor.com/cb"}, {"http://localhost.phish.example/cb"}} {
		if ok, _ := reservedNameAllowed("Cursor", redirects); ok {
			t.Errorf("Cursor with %v was allowed", redirects)
		}
	}
	// * Our own names: allowed only on loopback or on Docker's gateway, which puts
	// * the server's name in its client name (measured 15-11-2026). Any other
	// * host is refused, our own domains included.
	for _, name := range []string{"Pulse", "Ciphera helper", "PULSE analytics"} {
		if ok, w := reservedNameAllowed(name, local); !ok {
			t.Errorf("%q with a loopback redirect was refused (matched %q)", name, w)
		}
	}
	if ok, w := reservedNameAllowed("MCP Gateway - pulse-analytics", []string{"https://mcp.docker.com/oauth/callback"}); !ok {
		t.Errorf("Docker's gateway registration was refused (matched %q)", w)
	}
	for _, redirects := range [][]string{{"https://mcp.docker.com.phish.example/cb"}, {"https://docker.com/cb"},
		{"http://mcp.docker.com/oauth/callback"}, {"https://mcp.docker.com/oauth/callback", "https://phish.example/cb"},
		{"https://ciphera.net/cb"}} {
		if ok, _ := reservedNameAllowed("MCP Gateway - pulse-analytics", redirects); ok {
			t.Errorf("a Pulse name with %v was allowed", redirects)
		}
	}
	// * A vendor's own client, redirecting only to its own domain, keeps its name —
	// * Copilot Studio and Le Chat register through DCR.
	if ok, _ := reservedNameAllowed("Microsoft Copilot Studio", []string{"https://global.consent.azure-apim.net/redirect"}); !ok {
		t.Error("Copilot Studio on its own redirect domain was refused")
	}
	if ok, _ := reservedNameAllowed("Le Chat", []string{"https://chat.mistral.ai/oauth/callback"}); !ok {
		t.Error("Le Chat on its own redirect domain was refused")
	}
	if ok, _ := reservedNameAllowed("Le Chat", []string{"https://chat.mistral.ai/cb", "https://evil.example/cb"}); ok {
		t.Error("one foreign redirect must be enough to refuse a reserved name")
	}
	if ok, _ := reservedNameAllowed("Pulse", []string{"https://pulse.ciphera.net/cb"}); ok {
		t.Error("a Pulse name on a host other than loopback or Docker's gateway must be refused")
	}
}

func TestMCPCIMDAllowlistIsExactAndDecidedWithoutIO(t *testing.T) {
	for _, u := range []string{"https://claude.ai/oauth/claude-code-client-metadata", "https://chatgpt.com/oauth/client.json",
		"https://vscode.dev/oauth/client-metadata.json" /* VS Code 1.136.1, measured M4 */} {
		if !cimdClientURL(u) {
			t.Errorf("refused %s", u)
		}
	}
	for _, u := range []string{"https://claude.ai.evil.com/x", "https://evil.com/claude.ai", "http://claude.ai/x",
		"https://claude.ai/", "https://claude.ai", "https://claude.ai:443/x", "https://claude.ai/x?y=1",
		"https://claude.ai/x#f", "https://u@claude.ai/x", "https://api.claude.ai/x", "https://127.0.0.1/x",
		"https://vscode.dev.evil.com/oauth/client-metadata.json", "https://insiders.vscode.dev/x", "http://vscode.dev/x"} {
		if cimdClientURL(u) {
			t.Errorf("accepted %s", u)
		}
	}
}

// * cimdTestServer serves a TLS endpoint the fetcher reaches as claude.ai,
// * and counts every dial — "refused with no dial" is a measured claim.
func cimdTestServer(t *testing.T, h http.HandlerFunc) (*CIMDFetcher, *int64) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	var dials int64
	d := &net.Dialer{Timeout: time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			atomic.AddInt64(&dials, 1)
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // the test server's cert is not claude.ai's
	}
	c := &http.Client{Transport: tr, Timeout: cimdTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &CIMDFetcher{client: c, now: time.Now}, &dials
}

func TestMCPCIMDFetcherControls(t *testing.T) {
	const id = "https://claude.ai/oauth/client.json"
	good := `{"client_id":"` + id + `","client_name":"Claude","redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`
	serve := func(status int, ctype, body string, hdr map[string]string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range hdr {
				w.Header().Set(k, v)
			}
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}

	f, dials := cimdTestServer(t, serve(200, "application/json", good, map[string]string{"Cache-Control": "max-age=600"}))
	c, err := f.Fetch(context.Background(), id)
	if err != nil || c.ClientName != "Claude" || !c.Verified || c.CacheUntil == nil || c.CacheUntil.Sub(*c.FetchedAt) != 10*time.Minute {
		t.Fatalf("valid document: %+v %v", c, err)
	}
	// * Another host: refused before any dial.
	before := atomic.LoadInt64(dials)
	if _, err := f.Fetch(context.Background(), "https://evil.example/client.json"); err == nil || atomic.LoadInt64(dials) != before {
		t.Errorf("non-allowlisted host dialled or accepted: err=%v dials=%d→%d", err, before, atomic.LoadInt64(dials))
	}

	cases := map[string]http.HandlerFunc{
		"redirect":      serve(302, "application/json", good, map[string]string{"Location": "https://claude.ai/other"}),
		"server error":  serve(500, "application/json", good, nil),
		"not json type": serve(200, "text/html", good, nil),
		"too large":     serve(200, "application/json", `{"client_id":"`+id+`","client_name":"`+strings.Repeat("x", 6<<10)+`","redirect_uris":["https://claude.ai/cb"]}`, nil),
		"id mismatch":   serve(200, "application/json", `{"client_id":"https://claude.ai/other","client_name":"Claude","redirect_uris":["https://claude.ai/cb"]}`, nil),
		"no name":       serve(200, "application/json", `{"client_id":"`+id+`","redirect_uris":["https://claude.ai/cb"]}`, nil),
		"no redirects":  serve(200, "application/json", `{"client_id":"`+id+`","client_name":"Claude"}`, nil),
		"bad redirect":  serve(200, "application/json", `{"client_id":"`+id+`","client_name":"Claude","redirect_uris":["cursor://x/cb"]}`, nil),
		"malformed":     serve(200, "application/json", `{"client_id":`, nil),
	}
	for name, h := range cases {
		f, _ := cimdTestServer(t, h)
		if c, err := f.Fetch(context.Background(), id); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
}

func TestMCPCIMDCacheTTL(t *testing.T) {
	for cc, want := range map[string]time.Duration{
		"":                       cimdDefaultTTL,
		"max-age=60":             time.Minute,
		"public, max-age=999999": cimdMaxCache,
		"no-store":               0,
		"no-cache, max-age=60":   0,
		"max-age=abc":            cimdDefaultTTL,
	} {
		if got := cimdCacheTTL(cc); got != want {
			t.Errorf("%q → %v, want %v", cc, got, want)
		}
	}
}

// * A logo is drawn only for an identity Pulse verified; nothing a client says
// * about itself earns one.
func TestMCPClientBrandComesOnlyFromAVerifiedIdentity(t *testing.T) {
	for _, c := range []struct {
		id       string
		verified bool
		want     string
	}{
		{"https://claude.ai/oauth/claude-code-client-metadata", true, "claude"},
		{"https://chatgpt.com/oauth/client.json", true, "chatgpt"},
		{"https://vscode.dev/oauth/client-metadata.json", true, "vscode"},
		{"pulse-analytics-cursor", true, "cursor"},
		{"https://vscode.dev/oauth/client-metadata.json", false, ""},
		{"https://claude.ai/oauth/claude-code-client-metadata", false, ""}, // never unverified
		{"dcr_aaaaaaaaaaaaaaaaaaaaaaaaaa", true, ""},                       // a verified flag alone is not an identity
		{"https://claude.ai.evil.com/x", true, ""},
		{"https://claude.ai/", true, ""},
	} {
		got := mcpClientBrand(c.id, c.verified)
		if (got == nil) != (c.want == "") || (got != nil && *got != c.want) {
			t.Errorf("mcpClientBrand(%q, %v) = %v, want %q", c.id, c.verified, got, c.want)
		}
	}
}
