// Package safehttp provides the single SSRF-guarded HTTP client for every
// pulse-backend feature that fetches an attacker-influenced URL (framework
// detection today; any future server-side fetch of a customer resource).
//
// The dangerous operation — a server-side GET of a URL derived from customer
// input — must go through ONE audited egress boundary, not per-feature
// hand-rolled IP checks. The guard is code.dny.dev/ssrf wired into
// net.Dialer.Control: it validates the literal IP:port immediately before
// every connect, after DNS resolution, once per candidate address. That
// placement closes the resolve-then-connect TOCTOU gap and re-checks every
// redirect hop automatically, because the same transport dials each one.
//
// Default policy (ssrf.New() with no options): public unicast IPs only —
// denying loopback, RFC1918, CGNAT 100.64/10, link-local (incl. cloud
// metadata), NAT64 64:ff9b::/96, IPv4-mapped IPv6, ULA, documentation,
// benchmarking, reserved and multicast ranges — on tcp4/tcp6 to ports 80/443
// only. See TestGuardDeniesPrivateAndSpecialRanges for the enumerated proof.
package safehttp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"code.dny.dev/ssrf"
)

const (
	// maxRedirects caps redirect depth. A homepage has no legitimate reason to
	// bounce more than a couple of times; a long chain is a red flag.
	maxRedirects = 3

	// Layered timeouts — no single one is sufficient on its own. Callers bound
	// the total request with their context deadline and the client Timeout.
	dialTimeout           = 3 * time.Second
	tlsHandshakeTimeout   = 5 * time.Second
	responseHeaderTimeout = 5 * time.Second
)

// ErrTooManyRedirects is returned when a fetch exceeds maxRedirects hops.
var ErrTooManyRedirects = errors.New("safehttp: too many redirects")

// ErrDisallowedScheme is returned when a redirect target's scheme is not
// http or https (e.g. a 302 to file:// or gopher://).
var ErrDisallowedScheme = errors.New("safehttp: disallowed URL scheme")

// NewClient returns an *http.Client whose transport will only ever connect to
// public unicast addresses on ports 80/443 (the default policy of
// code.dny.dev/ssrf). timeout bounds the whole request including body read.
//
// guardOpts are applied to the underlying dial guard. Production callers pass
// NONE — the safe defaults are the whole point. The options exist so tests can
// allow loopback (so an httptest server is reachable) without weakening the
// production configuration. Never pass loosening options outside tests.
func NewClient(timeout time.Duration, guardOpts ...ssrf.Option) *http.Client {
	return NewClientWithHeaderTimeout(timeout, responseHeaderTimeout, guardOpts...)
}

// NewClientWithHeaderTimeout is NewClient with the wait for the response's headers set by the
// caller instead of the 5 s default: for a server that legitimately computes its whole answer before
// it sends a byte (a customer's Matomo archiving a month of reports on a cold cache, PULSE-117), which
// the default would cut off every time however long timeout allowed. The SSRF guard, the dial and TLS
// timeouts, the redirect rules and the missing proxy are exactly NewClient's: this changes one wait,
// never what the client may connect to. headerTimeout must not exceed timeout, which still bounds the
// whole request; a non-positive headerTimeout is the default.
func NewClientWithHeaderTimeout(timeout, headerTimeout time.Duration, guardOpts ...ssrf.Option) *http.Client {
	if headerTimeout <= 0 {
		headerTimeout = responseHeaderTimeout
	}
	dialer := NewDialer(dialTimeout, guardOpts...)

	transport := &http.Transport{
		// Explicitly no proxy. With ProxyFromEnvironment, an HTTP(S)_PROXY in
		// the environment would make the dialer connect to the proxy's IP and
		// tunnel to the real target — the guard would then only see the proxy
		// address, a complete bypass of every IP check.
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		// One connection per fetch: hosts rarely repeat within a request, and
		// this keeps each dial (and thus each guard check) independent.
		DisableKeepAlives: true,
	}

	return &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: checkRedirect,
	}
}

// NewDialer returns the guarded dialer NewClient is built on, for a caller
// that needs its own transport (its own timeouts, its own redirect policy) but
// must keep this package's egress policy: the uptime checker, whose monitor
// timeout bounds a whole check and which decides every redirect hop itself.
// Such a caller must also leave its transport's Proxy nil, for the reason given
// on the transport in NewClientWithHeaderTimeout.
//
// timeout bounds each connect; 0 leaves it to the request's context.
// guardOpts are for tests only, exactly as for NewClient.
func NewDialer(timeout time.Duration, guardOpts ...ssrf.Option) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		// Control runs after DNS resolution and immediately before connect,
		// once per resolved candidate IP, with the literal IP:port about to be
		// dialed. Validating here (rather than pre-resolving the name
		// ourselves) closes the resolve-then-connect TOCTOU gap and re-checks
		// every redirect hop automatically.
		Control: ssrf.New(guardOpts...).Safe,
	}
}

// checkRedirect caps redirect depth and enforces the http/https scheme
// allowlist on each hop. The IP- and port-level re-validation is handled by
// the guarded transport at dial time, not here — which is exactly why a
// redirect must never be followed by a different client.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return ErrTooManyRedirects
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("%w: %q", ErrDisallowedScheme, req.URL.Scheme)
	}
	return nil
}
