package safehttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"code.dny.dev/ssrf"
)

// --- SSRF range coverage -----------------------------------------------------
//
// These tests assert the denial decision directly against a production-default
// ssrf.New() guard (exactly what NewClient() wires into net.Dialer.Control),
// so they are independent of the HTTP pipeline AND of the guard library's
// internal representation: if a dependency bump ever stopped denying one of
// these ranges, this test fails rather than shipping the regression to prod.

// deniedTargets enumerates one representative IP:port for every range the
// backend must refuse to dial. network is the protocol the stdlib dialer
// would use for that address family.
var deniedTargets = []struct {
	name    string
	network string
	addr    string
}{
	// IPv4 special-purpose ranges.
	{"unspecified 0.0.0.0", "tcp4", "0.0.0.0:80"},
	{"this-network 0.0.0.0/8", "tcp4", "0.1.2.3:80"},
	{"private 10/8", "tcp4", "10.0.0.1:80"},
	{"CGNAT 100.64/10", "tcp4", "100.64.0.1:80"},
	{"loopback 127/8", "tcp4", "127.0.0.1:80"},
	{"loopback resolver 127.0.0.53", "tcp4", "127.0.0.53:80"},
	{"link-local metadata 169.254.169.254", "tcp4", "169.254.169.254:80"},
	{"link-local 169.254/16", "tcp4", "169.254.0.1:80"},
	{"private 172.16/12", "tcp4", "172.16.0.1:80"},
	{"IETF protocol 192.0.0/24", "tcp4", "192.0.0.1:80"},
	{"TEST-NET-1 192.0.2/24", "tcp4", "192.0.2.1:80"},
	{"6to4 relay 192.88.99/24", "tcp4", "192.88.99.1:80"},
	{"private 192.168/16", "tcp4", "192.168.1.1:80"},
	{"benchmarking 198.18/15", "tcp4", "198.18.0.1:80"},
	{"TEST-NET-2 198.51.100/24", "tcp4", "198.51.100.1:80"},
	{"TEST-NET-3 203.0.113/24", "tcp4", "203.0.113.1:80"},
	{"multicast 224/4", "tcp4", "224.0.0.1:80"},
	{"reserved 240/4", "tcp4", "240.0.0.1:80"},
	{"limited broadcast", "tcp4", "255.255.255.255:80"},

	// IPv6 special-purpose ranges (everything outside 2000::/3, plus carve-outs).
	{"IPv6 loopback ::1", "tcp6", "[::1]:80"},
	{"IPv6 unspecified ::", "tcp6", "[::]:80"},
	{"IPv6 ULA fc00::/7", "tcp6", "[fc00::1]:80"},
	{"IPv6 ULA fd00::/8", "tcp6", "[fd00::1]:80"},
	{"IPv6 link-local fe80::/10", "tcp6", "[fe80::1]:80"},
	{"IPv6 documentation 2001:db8::/32", "tcp6", "[2001:db8::1]:80"},
	{"IPv6 6to4 2002::/16", "tcp6", "[2002::1]:80"},
	{"IPv6 documentation 3fff::/20", "tcp6", "[3fff::1]:80"},
	{"IPv6 multicast ff00::/8", "tcp6", "[ff02::1]:80"},
	{"NAT64 64:ff9b::/96 wrapping 127.0.0.1", "tcp6", "[64:ff9b::7f00:1]:80"},

	// The IPv4-mapped IPv6 bypass class — the reason the guard validates
	// netip.Addr rather than string-parsing hosts.
	{"IPv4-mapped metadata ::ffff:169.254.169.254", "tcp6", "[::ffff:169.254.169.254]:80"},
	{"IPv4-mapped loopback ::ffff:127.0.0.1", "tcp6", "[::ffff:127.0.0.1]:80"},
}

func TestGuardDeniesPrivateAndSpecialRanges(t *testing.T) {
	guard := ssrf.New() // exactly the production configuration
	for _, tc := range deniedTargets {
		t.Run(tc.name, func(t *testing.T) {
			if err := guard.Safe(tc.network, tc.addr, nil); err == nil {
				t.Fatalf("guard permitted %s (%s) but it must be denied", tc.addr, tc.network)
			}
		})
	}
}

// TestGuardUnmapsIPv4MappedMetadata is the explicit, named proof that the
// ::ffff: form of the metadata endpoint cannot slip past as global unicast.
// It asserts at the netip.Addr level so it is independent of any host:port
// string parsing.
func TestGuardUnmapsIPv4MappedMetadata(t *testing.T) {
	guard := ssrf.New()
	mapped := netip.MustParseAddr("::ffff:169.254.169.254")
	if !mapped.Is6() {
		t.Fatalf("expected %s to be an IPv6 (4-in-6) address", mapped)
	}
	if err := guard.SafeAddr(mapped); err == nil {
		t.Fatalf("guard permitted IPv4-mapped metadata address %s; unmap check regressed", mapped)
	}
}

// TestGuardAllowsPublicUnicast is the positive control: the guard must NOT
// deny legitimate public destinations on 80/443, or detection would resolve
// nothing.
func TestGuardAllowsPublicUnicast(t *testing.T) {
	guard := ssrf.New()
	allowed := []struct{ network, addr string }{
		{"tcp4", "1.1.1.1:443"},
		{"tcp4", "8.8.8.8:80"},
		{"tcp6", "[2606:4700:4700::1111]:443"},
	}
	for _, tc := range allowed {
		if err := guard.Safe(tc.network, tc.addr, nil); err != nil {
			t.Fatalf("guard denied public destination %s: %v", tc.addr, err)
		}
	}
}

// TestGuardRejectsNonWebPortsAndProtocols asserts the port and network floors:
// only tcp to 80/443 is permitted, so a redirect to an internal service on an
// odd port, or a non-tcp scheme, cannot get through even for a public IP.
func TestGuardRejectsNonWebPortsAndProtocols(t *testing.T) {
	guard := ssrf.New()
	cases := []struct{ network, addr string }{
		{"tcp4", "1.1.1.1:22"},   // SSH port
		{"tcp4", "1.1.1.1:6379"}, // Redis port
		{"udp4", "1.1.1.1:80"},   // non-tcp network
		{"udp6", "[2606:4700:4700::1111]:443"},
	}
	for _, tc := range cases {
		if err := guard.Safe(tc.network, tc.addr, nil); err == nil {
			t.Fatalf("guard permitted %s on %s but it must be denied", tc.addr, tc.network)
		}
	}
}

// --- Client pipeline ----------------------------------------------------------

// newTestClient returns a client whose guard additionally allows loopback on
// any port, so httptest servers (random high port on 127.0.0.1) are reachable.
// Everything else keeps the production denial set.
func newTestClient() *http.Client {
	return NewClient(5*time.Second,
		ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.0/8")),
		ssrf.WithAllowedV6Prefixes(netip.MustParsePrefix("::1/128")),
		ssrf.WithAnyPort(),
	)
}

// TestProductionClientRefusesLoopback proves NewClient with no options refuses
// an httptest loopback server: httptest binds a random HIGH port on 127.0.0.1,
// and the production guard must reject both the address and the port.
func TestProductionClientRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewClient(5 * time.Second) // production configuration
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("production client fetched a loopback URL; the guard is not wired")
	}
}

// TestRedirectToDeniedIPBlocked proves the guard re-checks every redirect hop:
// a reachable (test-allowed loopback) server 302s to a private RFC1918 target,
// and the redirected dial must fail with the guard's denial.
func TestRedirectToDeniedIPBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://10.255.255.1/", http.StatusFound)
	}))
	defer srv.Close()

	client := newTestClient()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("redirect to a private IP was followed; dial-time re-validation regressed")
	}
	if !errors.Is(err, ssrf.ErrProhibitedIP) {
		t.Fatalf("expected ssrf.ErrProhibitedIP on the redirected dial, got: %v", err)
	}
}

// TestRedirectSchemeAllowlist proves a redirect to a non-http(s) scheme is
// refused in CheckRedirect before any dial.
func TestRedirectSchemeAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "gopher://example.com/")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	client := newTestClient()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("redirect to gopher:// was followed")
	}
	if !errors.Is(err, ErrDisallowedScheme) {
		t.Fatalf("expected ErrDisallowedScheme, got: %v", err)
	}
}

// TestRedirectDepthCap proves the redirect loop is bounded.
func TestRedirectDepthCap(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+r.URL.Path+"x", http.StatusFound)
	}))
	defer srv.Close()

	client := newTestClient()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("unbounded redirect chain was followed")
	}
	if !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("expected ErrTooManyRedirects, got: %v", err)
	}
}

// TestHeaderTimeoutIsTheCallersAndNothingElseIs proves NewClientWithHeaderTimeout moves one wait and
// nothing else: a server that holds its headers past the default is cut off by NewClient and reached
// by a longer header timeout, while the production guard still refuses the same loopback server.
func TestHeaderTimeoutIsTheCallersAndNothingElseIs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	loopback := []ssrf.Option{
		ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.0/8")),
		ssrf.WithAnyPort(),
	}
	get := func(c *http.Client) error {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := get(NewClientWithHeaderTimeout(5*time.Second, 50*time.Millisecond, loopback...)); err == nil {
		t.Fatal("a 50 ms header timeout let a 300 ms header through")
	}
	if err := get(NewClientWithHeaderTimeout(5*time.Second, 2*time.Second, loopback...)); err != nil {
		t.Fatalf("a 2 s header timeout did not reach a 300 ms header: %v", err)
	}
	if err := get(NewClientWithHeaderTimeout(5*time.Second, 2*time.Second)); err == nil {
		t.Fatal("the production guard fetched a loopback URL through NewClientWithHeaderTimeout")
	}
	// * A non-positive header timeout is the default, never "no timeout".
	c := NewClientWithHeaderTimeout(5*time.Second, 0)
	if got := c.Transport.(*http.Transport).ResponseHeaderTimeout; got != responseHeaderTimeout {
		t.Fatalf("a zero header timeout became %v, want the default %v", got, responseHeaderTimeout)
	}
}
