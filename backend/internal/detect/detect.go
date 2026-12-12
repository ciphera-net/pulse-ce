package detect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/safehttp"
)

type Result struct {
	Framework  string `json:"framework"`
	Confidence string `json:"confidence"`
	Version    string `json:"version,omitempty"`
}

const (
	// maxBodyBytes caps a homepage read. Fingerprints live in the <head> and
	// early <body>, so 512 KiB is ample without buffering a large document.
	maxBodyBytes = 512 * 1024

	// requestTimeout bounds the whole fetch including body read.
	requestTimeout = 5 * time.Second

	// sniffLen is how many leading bytes http.DetectContentType inspects.
	sniffLen = 512
)

// ErrInvalidDomain is returned when the input is not a bare hostname (a
// scheme, path, port, userinfo, or whitespace smuggled into the domain would
// change the URL's meaning).
var ErrInvalidDomain = errors.New("detect: invalid domain")

// defaultClient is the shared SSRF-guarded client (public unicast only, ports
// 80/443, dial-time validation — see internal/safehttp). It is safe for
// concurrent use and reused across requests.
var defaultClient = safehttp.NewClient(requestTimeout)

var metaGeneratorRe = regexp.MustCompile(`(?i)<meta[^>]+name=["']generator["'][^>]+content=["']([^"']+)["']`)

// DetectFramework fetches https://<domain> through the SSRF-guarded client and
// fingerprints the response. domain must be a bare hostname; everything about
// the response (resolved IPs, redirect chain, size, content type) is treated
// as hostile and bounded.
func DetectFramework(ctx context.Context, domain string) (*Result, error) {
	return detectFrameworkWithClient(ctx, defaultClient, domain)
}

// detectFrameworkWithClient is the test seam: tests inject a client whose
// guard additionally allows loopback so httptest servers are reachable. The
// fingerprinting logic is identical.
func detectFrameworkWithClient(ctx context.Context, client *http.Client, domain string) (*Result, error) {
	host, err := normalizeDomain(domain)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+host, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "PulseBot/1.0 (+https://pulse.ciphera.net)")
	req.Header.Set("Accept", "text/html")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	return fingerprintResponse(resp)
}

// fingerprintResponse reads a bounded amount of the response and runs the
// framework matchers over headers and body. It never trusts the declared
// Content-Type: only sniffed-textual documents are fingerprinted.
func fingerprintResponse(resp *http.Response) (*Result, error) {
	html, textLike, err := readTextBody(resp)
	if err != nil {
		return nil, err
	}
	if !textLike {
		return nil, nil
	}
	return fingerprint(resp.Header, html), nil
}

// readTextBody reads at most maxBodyBytes of the response and reports whether
// they are a textual document. It never trusts the declared Content-Type: a
// hostile server can label anything text/html, so the bytes decide, and any
// other sniffed type is treated as nothing to read.
func readTextBody(resp *http.Response) (body string, textLike bool, err error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", false, fmt.Errorf("read body: %w", err)
	}
	if !isTextLike(raw) {
		return "", false, nil
	}
	return string(raw), true, nil
}

// fingerprint runs the framework matchers over the response's headers and its
// text, first match wins.
func fingerprint(h http.Header, html string) *Result {
	if r := checkHeaders(h); r != nil {
		return r
	}
	if r := checkMetaGenerator(html); r != nil {
		return r
	}
	if r := checkHTMLAnchors(html); r != nil {
		return r
	}
	if r := checkAssetPaths(html); r != nil {
		return r
	}
	if r := checkInlineScripts(html); r != nil {
		return r
	}
	if r := checkCDNDomains(html); r != nil {
		return r
	}
	return nil
}

func checkHeaders(h http.Header) *Result {
	xpb := strings.ToLower(h.Get("X-Powered-By"))
	if strings.Contains(xpb, "next.js") {
		return &Result{Framework: "nextjs", Confidence: "high"}
	}
	if h.Get("X-Wix-Request-Id") != "" || h.Get("X-Wix-Renderer-Server") != "" {
		return &Result{Framework: "wix", Confidence: "high"}
	}
	if h.Get("X-Drupal-Cache") != "" || h.Get("X-Drupal-Dynamic-Cache") != "" {
		return &Result{Framework: "drupal", Confidence: "high"}
	}
	if h.Get("X-Ghost-Cache-Status") != "" {
		return &Result{Framework: "ghost", Confidence: "high"}
	}
	if strings.Contains(h.Get("X-Pingback"), "xmlrpc.php") {
		return &Result{Framework: "wordpress", Confidence: "high"}
	}
	link := h.Get("Link")
	if strings.Contains(link, "api.w.org") {
		return &Result{Framework: "wordpress", Confidence: "high"}
	}
	if strings.Contains(strings.ToLower(h.Get("X-ServedBy")), "squarespace") {
		return &Result{Framework: "squarespace", Confidence: "high"}
	}
	if strings.Contains(xpb, "shopify") || strings.Contains(strings.ToLower(h.Get("Powered-By")), "shopify") {
		return &Result{Framework: "shopify", Confidence: "high"}
	}
	return nil
}

func checkMetaGenerator(html string) *Result {
	matches := metaGeneratorRe.FindStringSubmatch(html)
	if len(matches) < 2 {
		return nil
	}
	content := strings.ToLower(matches[1])
	generators := []struct{ prefix, framework string }{
		{"wordpress", "wordpress"},
		{"drupal", "drupal"},
		{"joomla", "joomla"},
		{"hugo", "hugo"},
		{"jekyll", "jekyll"},
		{"ghost", "ghost"},
		{"webflow", "webflow"},
		{"framer", "framer"},
		{"gatsby", "gatsby"},
		{"astro", "astro"},
		{"wix", "wix"},
	}
	for _, g := range generators {
		if strings.Contains(content, g.prefix) {
			version := ""
			parts := strings.Fields(matches[1])
			if len(parts) > 1 {
				version = parts[len(parts)-1]
			}
			return &Result{Framework: g.framework, Confidence: "high", Version: version}
		}
	}
	return nil
}

func checkHTMLAnchors(html string) *Result {
	if strings.Contains(html, "data-wf-site") {
		return &Result{Framework: "webflow", Confidence: "high"}
	}
	if strings.Contains(html, "ng-version=") {
		return &Result{Framework: "angular", Confidence: "high"}
	}
	if strings.Contains(html, `id="___gatsby"`) {
		return &Result{Framework: "gatsby", Confidence: "high"}
	}
	if strings.Contains(html, `id="__nuxt"`) {
		return &Result{Framework: "nuxt", Confidence: "high"}
	}
	if strings.Contains(html, "<astro-island") {
		return &Result{Framework: "astro", Confidence: "high"}
	}
	if strings.Contains(html, `class="framer-body"`) {
		return &Result{Framework: "framer", Confidence: "high"}
	}
	return nil
}

func checkAssetPaths(html string) *Result {
	if strings.Contains(html, "/_next/static/") {
		return &Result{Framework: "nextjs", Confidence: "high"}
	}
	if strings.Contains(html, "/_nuxt/") {
		return &Result{Framework: "nuxt", Confidence: "high"}
	}
	if strings.Contains(html, "/_astro/") {
		return &Result{Framework: "astro", Confidence: "high"}
	}
	if strings.Contains(html, "/wp-content/") || strings.Contains(html, "/wp-includes/") {
		return &Result{Framework: "wordpress", Confidence: "high"}
	}
	return nil
}

func checkInlineScripts(html string) *Result {
	if strings.Contains(html, "__NEXT_DATA__") {
		return &Result{Framework: "nextjs", Confidence: "high"}
	}
	if strings.Contains(html, "__NUXT__") || strings.Contains(html, "$nuxt") {
		return &Result{Framework: "nuxt", Confidence: "high"}
	}
	if strings.Contains(html, "__remixContext") {
		return &Result{Framework: "remix", Confidence: "high"}
	}
	if strings.Contains(html, "window.Shopify") {
		return &Result{Framework: "shopify", Confidence: "high"}
	}
	if strings.Contains(html, "window.Webflow") {
		return &Result{Framework: "webflow", Confidence: "high"}
	}
	return nil
}

func checkCDNDomains(html string) *Result {
	if strings.Contains(html, "cdn.shopify.com") {
		return &Result{Framework: "shopify", Confidence: "high"}
	}
	if strings.Contains(html, "static.squarespace.com") || strings.Contains(html, "static1.squarespace.com") {
		return &Result{Framework: "squarespace", Confidence: "high"}
	}
	if strings.Contains(html, "static.parastorage.com") {
		return &Result{Framework: "wix", Confidence: "high"}
	}
	if strings.Contains(html, "framerusercontent.com") {
		return &Result{Framework: "framer", Confidence: "high"}
	}
	return nil
}

// normalizeDomain lowercases and validates that domain is a bare hostname.
// Anything that would change the constructed URL's meaning — a scheme, path,
// query, fragment, port, userinfo, backslash, or whitespace — is rejected.
// The IP-level policy (which addresses the host may resolve to) is enforced
// at dial time by the safehttp guard, not here; a public IP literal is
// therefore acceptable input.
func normalizeDomain(domain string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(domain))
	if host == "" || len(host) > 253 {
		return "", fmt.Errorf("%w: %q", ErrInvalidDomain, domain)
	}
	if strings.ContainsAny(host, "/\\@:?#% \t\r\n") {
		return "", fmt.Errorf("%w: %q", ErrInvalidDomain, domain)
	}
	u, err := url.Parse("https://" + host)
	if err != nil || u.Hostname() != host || u.Port() != "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: %q", ErrInvalidDomain, domain)
	}
	return host, nil
}

// isTextLike reports whether the sniffed content type of body is a textual
// document (text/* or XML). The declared Content-Type header is deliberately
// ignored — only the bytes decide.
func isTextLike(body []byte) bool {
	n := len(body)
	if n > sniffLen {
		n = sniffLen
	}
	ct := http.DetectContentType(body[:n])
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.TrimSpace(ct)
	return strings.HasPrefix(ct, "text/") || ct == "application/xml"
}
