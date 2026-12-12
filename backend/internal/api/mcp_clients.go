package api

import (
	"net"
	"net/url"
	"strings"
	"unicode"

	"github.com/ciphera/pulse-backend/internal/database"
	"golang.org/x/text/unicode/norm"
)

// * The MCP authorization server's clients (design §3.4, D2): allowlisted CIMD
// * documents (claude.ai, chatgpt.com), constrained dynamic registration, and
// * clients pre-registered HERE, in code, so their redirect URIs change only by
// * reviewed PR.

// * mcpPreregisteredClients is the fixed client table. Cursor's documented
// * path is a static client id (design §3.4); its id goes in the setup docs.
// * ⚠️ The redirect URIs are the design's research values and are re-measured
// * against a real Cursor in M4 — a wrong one fails that client closed.
var mcpPreregisteredClients = map[string]database.MCPClient{
	"pulse-analytics-cursor": {
		ClientID:   "pulse-analytics-cursor",
		Kind:       database.MCPClientPreregistered,
		ClientName: "Cursor",
		RedirectURIs: []string{
			"https://www.cursor.com/agents/mcp/oauth/callback",
			"http://localhost:8787/callback",
		},
		Verified: true,
	},
}

// * mcpCIMDHosts is the CIMD allowlist: a client_id URL is fetched ONLY when
// * its host is exactly one of these (D-TM1). The allowlist is the control
// * that makes the fetcher safe — an attacker cannot name a host — so it is
// * exact-match, never a suffix, and widening it means revisiting D-TM1.
// *
// * vscode.dev joined on 24-09-2026 (M4, revisited in the threat model §7):
// * a real VS Code 1.136.1 connects with client_id
// * https://vscode.dev/oauth/client-metadata.json — CIMD, not the DCR its docs
// * describe — and was refused as an unknown client. It is another exact,
// * vendor-operated host; the fetcher's other controls are unchanged.
var mcpCIMDHosts = map[string]bool{"claude.ai": true, "chatgpt.com": true, "vscode.dev": true}

const (
	mcpDCRMaxRedirects   = 5
	mcpMaxRedirectLength = 512
	mcpMaxClientName     = 100
)

// * isLoopbackHost is the loopback set RFC 8252 §7.3 matches port-agnostically.
func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// * validRedirectURI accepts an absolute https URL, or http on a loopback
// * host — nothing else (MCP authorization, "Communication Security"): no
// * custom schemes, no fragment, no userinfo, no wildcard.
func validRedirectURI(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > mcpMaxRedirectLength || strings.ContainsAny(raw, " \t\r\n*") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return nil, false
	}
	switch u.Scheme {
	case "https":
		return u, true
	case "http":
		return u, isLoopbackHost(u.Hostname())
	}
	return nil, false
}

// * redirectAllowed matches a presented redirect_uri against a client's
// * registered list: exact string match, except that for an http LOOPBACK
// * registration the PORT may differ (RFC 8252 §7.3 — a native client binds
// * an ephemeral port). Host, path and query must still match exactly, so
// * http://127.0.0.1.evil.com/ and https://claude.ai.evil.com/ never match.
func redirectAllowed(registered []string, presented string) bool {
	for _, r := range registered {
		if r == presented {
			return true
		}
	}
	p, ok := validRedirectURI(presented)
	if !ok || p.Scheme != "http" || !isLoopbackHost(p.Hostname()) {
		return false
	}
	for _, r := range registered {
		ru, err := url.Parse(r)
		if err != nil || ru.Scheme != "http" || !isLoopbackHost(ru.Hostname()) {
			continue
		}
		if strings.EqualFold(ru.Hostname(), p.Hostname()) && ru.Path == p.Path && ru.RawQuery == p.RawQuery {
			return true
		}
	}
	return false
}

// * allLoopback reports that every redirect URI of a client is a loopback
// * address — the case the consent screen must warn about (MCP authorization
// * security considerations, "Localhost Redirect URI Risks": any local
// * process can claim the port).
func allLoopback(uris []string) bool {
	if len(uris) == 0 {
		return false
	}
	for _, r := range uris {
		u, err := url.Parse(r)
		if err != nil || !isLoopbackHost(u.Hostname()) {
			return false
		}
	}
	return true
}

// * redirectHost is what the consent screen shows: the host the approval is
// * sent to, without scheme, path or port.
func redirectHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// * cimdClientURL reports whether a client_id is a CIMD URL Pulse will fetch:
// * https, an allowlisted host exactly, the default port, a real path, and no
// * query, fragment or userinfo. Decided with NO network I/O (D-TM1).
func cimdClientURL(clientID string) bool {
	u, err := url.Parse(clientID)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return false
	}
	if !mcpCIMDHosts[u.Host] {
		return false
	}
	return u.Path != "" && u.Path != "/" && u.String() == clientID
}

// * mcpClientBrand names the mark the consent page and Connected apps draw for
// * a client (the logos decision, 24-09-2026), or nil for none.
// * Derived ONLY from an identity Pulse verified — the exact CIMD host it
// * fetched the document from, or a client pre-registered in code — never from
// * anything a client says about itself: a self-registered client named
// * "Claude" (which D-TM5 already refuses) must still get no logo, only the
// * monogram. The redirect host is no substitute: Claude Code redirects to
// * 127.0.0.1. The frontend maps a brand to an asset on Pulse's own CDN.
func mcpClientBrand(clientID string, verified bool) *string {
	if !verified {
		return nil
	}
	brand := ""
	switch {
	case clientID == "pulse-analytics-cursor":
		brand = "cursor"
	case cimdClientURL(clientID):
		switch u, _ := url.Parse(clientID); u.Host {
		case "claude.ai":
			brand = "claude"
		case "chatgpt.com":
			brand = "chatgpt"
		case "vscode.dev":
			brand = "vscode"
		}
	}
	if brand == "" {
		return nil
	}
	return &brand
}

// ---------- DCR name guard (threat model T1, D-TM5) ----------

// * mcpReservedNames maps a name nobody may register through DCR to the
// * domains that vendor's OWN redirect URIs live on. A DCR client may carry a
// * reserved name only when EVERY redirect URI it registers is on one of those
// * domains: a phisher cannot receive a code on microsoft.com, so "Copilot"
// * pointing there is Copilot, while "Copilot" pointing at 127.0.0.1 or any
// * other host is refused. (D-TM5 as written refused these names outright;
// * that would refuse Copilot Studio and Le Chat, which the design connects
// * through DCR. Recorded in the design's §14, M3.)
// * pulse and ciphera map to the gateways that put the SERVER's name in their
// * client name: Docker's MCP gateway registers "MCP Gateway - pulse-analytics"
// * with https://mcp.docker.com/oauth/callback (docker/mcp-gateway,
// * pkg/oauthdiscovery), so with no domain at all Docker could never sign in
// * (measured on production 15-11-2026: 400 reserved name). A loopback
// * redirect is allowed under the rule below. Any other host is refused, so a
// * remote site still cannot show a victim a client called "Pulse".
var mcpReservedNames = map[string][]string{
	"claude":    {"claude.ai", "claude.com", "anthropic.com"},
	"anthropic": {"claude.ai", "claude.com", "anthropic.com"},
	"chatgpt":   {"chatgpt.com", "openai.com"},
	"openai":    {"chatgpt.com", "openai.com"},
	"cursor":    {"cursor.com", "cursor.sh"},
	"copilot":   {"microsoft.com", "azure-apim.net", "botframework.com", "vscode.dev", "github.com"},
	"microsoft": {"microsoft.com", "azure-apim.net", "botframework.com", "vscode.dev", "github.com"},
	"mistral":   {"mistral.ai"},
	"lechat":    {"mistral.ai"},
	"pulse":     {"mcp.docker.com"},
	"ciphera":   {"mcp.docker.com"},
}

// * mcpConfusables folds the lookalikes that NFKC leaves alone onto the Latin
// * letter they imitate (Cyrillic, Greek, a few digits/symbols). Not a full
// * Unicode confusables table — a guard against the cheap impersonations
// * ("Сlaude" with a Cyrillic С, "C1aude", "ChatGРТ"), applied after NFKC has
// * already folded fullwidth and compatibility forms.
var mcpConfusables = map[rune]rune{
	'а': 'a', 'в': 'b', 'с': 'c', 'е': 'e', 'һ': 'h', 'і': 'i', 'ј': 'j', 'к': 'k', 'м': 'm', 'н': 'h',
	'о': 'o', 'р': 'p', 'ѕ': 's', 'т': 't', 'у': 'y', 'х': 'x', 'ԁ': 'd', 'ԛ': 'q', 'ԝ': 'w', 'ӏ': 'l',
	'α': 'a', 'β': 'b', 'ε': 'e', 'ι': 'i', 'κ': 'k', 'ο': 'o', 'ρ': 'p', 'τ': 't', 'υ': 'u', 'χ': 'x',
	'ν': 'v', 'μ': 'u', 'η': 'n', 'ɑ': 'a', 'ɡ': 'g', 'ı': 'i', 'ł': 'l', 'ℓ': 'l',
	'0': 'o', '1': 'l', '3': 'e', '4': 'a', '5': 's', '7': 't', '@': 'a', '$': 's', '|': 'l', '!': 'i',
}

// * nameSkeleton reduces a display name to the letters a reader would see:
// * NFKD (compatibility forms folded AND accents split off their letters),
// * case-folded, lookalikes folded, and everything that is not a letter
// * removed (which drops the split-off accents) — so "C l a u d e",
// * "PULSE analytics", "Сlaude" and "Ćlaude" all expose the reserved word
// * inside them. NFKC kept "Ć" whole, and the letter filter then dropped the
// * whole letter, leaving "laude" (found by the M3 review, 24-09-2026).
func nameSkeleton(name string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(name) {
		r = unicode.ToLower(r)
		if m, ok := mcpConfusables[r]; ok {
			r = m
		}
		if r >= 'a' && r <= 'z' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// * reservedNameAllowed decides whether a DCR registration may carry name
// * given its redirect URIs. It returns the reserved word it matched when it
// * refuses, for the error message.
// *
// * A vendor's name is allowed when EVERY redirect is on that vendor's own
// * domain (https) OR on loopback. D-TM5 exists so a REMOTE phisher cannot show
// * a victim "Claude" and receive the code on its own site. A loopback redirect
// * delivers the code to the machine that started the flow, so it gives a
// * remote phisher nothing — only a program already running on the victim's
// * computer could receive it, and the consent screen still says Unverified and
// * warns about a program on this computer. Refusing it broke Cursor: its CLI
// * ignores a configured client id and registers "Cursor" with
// * http://localhost:8787/callback (measured on staging, M4, 24-09-2026), which
// * is exactly what a customer who pastes the URL gets. Pulse and Ciphera
// * follow the same rule, with Docker's gateway as their only https host
// * (ruling 15-11-2026, see mcpReservedNames).
func reservedNameAllowed(name string, redirects []string) (bool, string) {
	skel := nameSkeleton(name)
	for word, domains := range mcpReservedNames {
		if !strings.Contains(skel, word) {
			continue
		}
		if len(domains) == 0 || len(redirects) == 0 {
			return false, word
		}
		for _, r := range redirects {
			u, err := url.Parse(r)
			if err != nil {
				return false, word
			}
			vendor := u.Scheme == "https" && hostWithin(u.Hostname(), domains)
			local := u.Scheme == "http" && isLoopbackHost(u.Hostname())
			if !vendor && !local {
				return false, word
			}
		}
	}
	return true, ""
}

// * hostWithin reports host == d or host is a subdomain of d, for any d.
func hostWithin(host string, domains []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if net.ParseIP(host) != nil {
		return false
	}
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// * cleanClientName is the stored and displayed form of a self-chosen name:
// * invisible and control characters stripped (the visitor-string rule), runs
// * of whitespace collapsed, bounded.
func cleanClientName(name string) string {
	s := strings.Join(strings.Fields(CleanVisitorString(name)), " ")
	if r := []rune(s); len(r) > mcpMaxClientName {
		s = string(r[:mcpMaxClientName])
	}
	return s
}
