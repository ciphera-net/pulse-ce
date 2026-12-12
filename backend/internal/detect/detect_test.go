package detect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/safehttp"
)

// newTestClient mirrors the production client but additionally allows loopback
// on any port so httptest servers are reachable. Everything else keeps the
// production denial set. Never use this configuration outside tests.
func newTestClient() *http.Client {
	return safehttp.NewClient(5*time.Second,
		ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.0/8")),
		ssrf.WithAllowedV6Prefixes(netip.MustParsePrefix("::1/128")),
		ssrf.WithAnyPort(),
	)
}

// detectWithServer runs the fingerprinting pipeline against an httptest
// server. normalizeDomain rejects host:port (correctly — customer domains are
// bare hostnames), so this helper drives the internal fetch directly with the
// server's URL, mirroring detectFrameworkWithClient's post-validation body.
func detectWithServer(t *testing.T, srv *httptest.Server) (*Result, error) {
	t.Helper()
	client := newTestClient()

	req, err := http.NewRequestWithContext(context.Background(), "GET", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	return fingerprintResponse(resp)
}

// --- Domain input validation ---------------------------------------------------

func TestNormalizeDomainAccepts(t *testing.T) {
	cases := []struct{ in, want string }{
		{"example.com", "example.com"},
		{"EXAMPLE.com", "example.com"},
		{" example.com ", "example.com"},
		{"sub.example.co.uk", "sub.example.co.uk"},
		{"xn--bcher-kva.example", "xn--bcher-kva.example"},
	}
	for _, tc := range cases {
		got, err := normalizeDomain(tc.in)
		if err != nil {
			t.Fatalf("normalizeDomain(%q): unexpected error %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("normalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeDomainRejects(t *testing.T) {
	cases := []string{
		"",
		"example.com/path",
		"example.com/",
		"example.com:8080",
		"example.com:443",
		"user@example.com",
		"user:pass@example.com",
		"https://example.com",
		"example.com?q=1",
		"example.com#frag",
		"example.com%2f..",
		"example com",
		"example.com\r\nHost: evil",
		"exam\\ple.com",
		strings.Repeat("a", 254),
	}
	for _, in := range cases {
		if _, err := normalizeDomain(in); !errors.Is(err, ErrInvalidDomain) {
			t.Fatalf("normalizeDomain(%q): expected ErrInvalidDomain, got %v", in, err)
		}
	}
}

// TestDetectFrameworkRejectsInvalidDomainBeforeDial proves a hostile "domain"
// never reaches the network layer: the production client would fail on
// loopback anyway, but the validation error must be ErrInvalidDomain, not a
// dial error.
func TestDetectFrameworkRejectsInvalidDomainBeforeDial(t *testing.T) {
	if _, err := DetectFramework(context.Background(), "127.0.0.1:6379"); !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("expected ErrInvalidDomain, got %v", err)
	}
}

// --- SSRF pipeline (end to end through the guarded client) --------------------

// TestProductionDetectRefusesLoopbackLiteral proves the production path denies
// a loopback IP literal at dial time (the literal is a valid bare hostname, so
// it passes input validation and must be stopped by the guard).
func TestProductionDetectRefusesLoopbackLiteral(t *testing.T) {
	_, err := DetectFramework(context.Background(), "127.0.0.1")
	if err == nil {
		t.Fatal("DetectFramework fetched a loopback literal; the guard is not wired")
	}
	if !errors.Is(err, ssrf.ErrProhibitedIP) {
		t.Fatalf("expected ssrf.ErrProhibitedIP, got %v", err)
	}
}

// TestRedirectToPrivateIPBlocked proves the redirected dial is re-validated:
// a reachable (test-allowed loopback) server 302s to an RFC1918 address and
// the fetch must fail with the guard's denial.
func TestRedirectToPrivateIPBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.168.1.1/", http.StatusFound)
	}))
	defer srv.Close()

	_, err := detectWithServer(t, srv)
	if err == nil {
		t.Fatal("redirect to a private IP was followed")
	}
	if !errors.Is(err, ssrf.ErrProhibitedIP) {
		t.Fatalf("expected ssrf.ErrProhibitedIP, got %v", err)
	}
}

// --- Fingerprinting behavior through the pipeline ------------------------------

func TestDetectsNextJSFromInlineScript(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><html><head></head><body><script id="__NEXT_DATA__" type="application/json">{}</script></body></html>`)
	}))
	defer srv.Close()

	result, err := detectWithServer(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Framework != "nextjs" {
		t.Fatalf("expected nextjs, got %+v", result)
	}
}

func TestDetectsWordPressFromHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<https://example.com/wp-json/>; rel="https://api.w.org/"`)
		fmt.Fprint(w, `<!doctype html><html></html>`)
	}))
	defer srv.Close()

	result, err := detectWithServer(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Framework != "wordpress" {
		t.Fatalf("expected wordpress, got %+v", result)
	}
}

func TestDetectsGeneratorMetaWithVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><head><meta name="generator" content="Hugo 0.125.4"></head><body></body></html>`)
	}))
	defer srv.Close()

	result, err := detectWithServer(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Framework != "hugo" || result.Version != "0.125.4" {
		t.Fatalf("expected hugo 0.125.4, got %+v", result)
	}
}

func TestNoMatchReturnsNilNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><head><title>plain</title></head><body>hello</body></html>`)
	}))
	defer srv.Close()

	result, err := detectWithServer(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Fatalf("expected nil result for unrecognized page, got %+v", result)
	}
}

// TestBinaryBodyIsNotFingerprinted proves a non-textual response is treated as
// no-detection: a hostile server cannot get binary content substring-matched.
func TestBinaryBodyIsNotFingerprinted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html") // lying header must be ignored
		// PNG magic followed by a fingerprint string that must NOT match.
		w.Write([]byte("\x89PNG\r\n\x1a\n__NEXT_DATA__"))
	}))
	defer srv.Close()

	result, err := detectWithServer(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Fatalf("binary body was fingerprinted: %+v", result)
	}
}
