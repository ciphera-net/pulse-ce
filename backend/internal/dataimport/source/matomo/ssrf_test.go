package matomo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/safehttp"
)

// The SSRF test plan (§3.12m10, nine cases). Every case drives Connect — or FetchStep, the report
// call's transport — against a real address or a real httptest server, with the adapter's PRODUCTION
// client wherever the case allows it: what is proved is the guard, not a mock of it. Where a case needs
// a reachable first hop, the client is production safehttp loosened to exactly one loopback address.

// Case 1 and 2: a private, loopback, CGNAT, link-local (the cloud metadata address named) or special
// IPv6 address is refused at the dial with matomo_private_address, before a byte is sent.
func TestDataImportMatomoSSRFPrivateAddresses(t *testing.T) {
	a := New(nil) // * the production client: no loosening option
	for _, host := range []string{"10.0.0.1", "172.16.0.1", "192.168.1.1", "127.0.0.1", "169.254.169.254", "100.64.0.1",
		"[::1]", "[fc00::1]", "[fe80::1]", "[::ffff:127.0.0.1]", "[64:ff9b::7f00:1]", "[::ffff:169.254.169.254]"} {
		_, err := a.Connect(context.Background(), "https://"+host+"/", []byte(fakeToken))
		if terminalCode(err) != CodePrivateAddress || !errors.Is(err, ssrf.ErrProhibitedIP) {
			t.Errorf("%s: %v, want matomo_private_address from the guard", host, err)
		}
	}
}

// Case 3: a NAME that resolves to a private address is refused at the dial too — the guard checks the
// literal address being connected, after resolution, so a name (or a rebinding one) cannot carry a
// request inside. Proved for BOTH call sites: the connect probe, and the report call a worker makes
// from a stored base URL, which builds its own client from the same guarded constructor.
func TestDataImportMatomoSSRFANameResolvingInsideIsRefusedAtBothCallSites(t *testing.T) {
	a := New(&fakeSites{site: everythingSite()})
	if _, err := a.Connect(context.Background(), "https://localhost/", []byte(fakeToken)); terminalCode(err) != CodePrivateAddress {
		t.Fatalf("connect to localhost: %v", err)
	}
	opts, _ := json.Marshal(options{BaseURL: "https://localhost"})
	job := dataimport.Job{SiteID: "s", PropertyID: "1", Options: opts, Credential: []byte(fakeToken)}
	_, err := a.FetchStep(context.Background(), job, dataimport.Step{Report: Report, Start: "2026-09-01", End: "2026-09-30"}, 0)
	if err == nil || !errors.Is(err, ssrf.ErrProhibitedIP) {
		t.Fatalf("a report call to localhost: %v, want the guard's refusal", err)
	}
	if terminalCode(err) != "" {
		t.Fatalf("a refused report call must be retried (it ends as source_unavailable), not %q", terminalCode(err))
	}
	if _, err := a.ListProperties(context.Background(), job); !errors.Is(err, ssrf.ErrProhibitedIP) {
		t.Fatalf("a property listing to localhost: %v", err)
	}
}

// oneHop is a TLS server the test client may reach (it alone), redirecting as `route` says.
func oneHop(t *testing.T, route func(w http.ResponseWriter, r *http.Request, self string)) (*httptest.Server, *Adapter) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { route(w, r, srv.URL) }))
	t.Cleanup(srv.Close)
	a := New(nil)
	a.client = loopbackClient(srv)
	hopURLs.Store(a, srv.URL)
	return srv, a
}

// Case 4: a redirect into a private range is refused AT THE REDIRECT HOP — to the metadata address, to
// another loopback address, and at the end of a public → public → private chain (every hop re-checked)
// — and a fourth hop is too many.
func TestDataImportMatomoSSRFRedirects(t *testing.T) {
	for name, target := range map[string]string{
		"metadata":          "https://169.254.169.254/latest/meta-data/",
		"loopback admin":    "https://127.1.2.3/admin",
		"loopback v6":       "https://[::1]/admin",
		"private via chain": "chain",
	} {
		_, a := oneHop(t, func(w http.ResponseWriter, r *http.Request, self string) {
			switch {
			case target != "chain":
				http.Redirect(w, r, target, http.StatusFound)
			case r.URL.Query().Get("hop") == "":
				http.Redirect(w, r, self+"/index.php?module=API&method=API.getMatomoVersion&format=JSON&hop=2", http.StatusFound)
			default:
				http.Redirect(w, r, "https://10.0.0.1/index.php", http.StatusFound)
			}
		})
		_, err := a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken))
		if terminalCode(err) != CodePrivateAddress || !errors.Is(err, ssrf.ErrProhibitedIP) {
			t.Errorf("%s: %v, want matomo_private_address at the redirect hop", name, err)
		}
	}

	_, a := oneHop(t, func(w http.ResponseWriter, r *http.Request, self string) {
		http.Redirect(w, r, self+r.URL.Path+"?"+r.URL.RawQuery+"&x=1", http.StatusFound)
	})
	_, err := a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken))
	if terminalCode(err) != CodeNotMatomo || !errors.Is(err, safehttp.ErrTooManyRedirects) {
		t.Fatalf("an endless public chain: %v, want matomo_not_matomo from ErrTooManyRedirects", err)
	}
}

// baseOf is the address of the one server the adapter's test client may reach.
func baseOf(t *testing.T, a *Adapter) string {
	t.Helper()
	u, ok := hopURLs.Load(a)
	if !ok {
		t.Fatal("no server for this adapter")
	}
	return u.(string)
}

// hopURLs maps each oneHop adapter to its server's URL.
var hopURLs sync.Map

// Case 5: a port other than 80 and 443 on an otherwise public host is refused by the guard with
// matomo_bad_port — proving Connect passes no loosening option — directly, and as a redirect target.
func TestDataImportMatomoSSRFPorts(t *testing.T) {
	a := New(nil)
	for _, port := range []string{"8080", "8443", "22"} {
		_, err := a.Connect(context.Background(), "https://1.1.1.1:"+port+"/", []byte(fakeToken))
		if terminalCode(err) != CodeBadPort || !errors.Is(err, ssrf.ErrProhibitedPort) {
			t.Errorf(":%s: %v, want matomo_bad_port from the guard", port, err)
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://1.1.1.1:8443/index.php", http.StatusFound)
	}))
	defer srv.Close()
	b := New(nil)
	b.client = portGuardedLoopback(srv)
	if _, err := b.Connect(context.Background(), srv.URL, []byte(fakeToken)); terminalCode(err) != CodeBadPort {
		t.Fatalf("a redirect to :8443: %v, want matomo_bad_port", err)
	}
}

// portGuardedLoopback reaches exactly srv's address and port, and keeps the production port rule for
// every other address: the one loosening is the test server itself.
func portGuardedLoopback(srv *httptest.Server) httpClientFunc {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	return func(timeout, headerTimeout time.Duration) *http.Client {
		c := loopbackClient(srv)(timeout, headerTimeout)
		base := c.Transport.(*http.Transport).DialContext
		c.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, p, _ := net.SplitHostPort(addr)
			if !(host == "127.0.0.1" && p == port) && p != "443" && p != "80" {
				return nil, ssrf.ErrProhibitedPort
			}
			return base(ctx, network, addr)
		}
		return c
	}
}

// Case 6: an unbounded stream and a lying Content-Length are cut off by the cap, never hung on or
// read whole — for the 1 MiB version probe and the 32 MiB report call — and a parseable prefix at the
// cap is never taken as data.
func TestDataImportMatomoSSRFHugeAndLyingAnswers(t *testing.T) {
	stream := func(w http.ResponseWriter, prefix string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, prefix)
		chunk := []byte(strings.Repeat(" ", 64<<10))
		for i := 0; i < 1024; i++ { // * 64 MiB: past both caps, and finite so the test ends either way
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
	_, a := oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) { stream(w, `{"value":"5.14.0"}`) })
	if _, err := a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken)); terminalCode(err) != CodeNotMatomo || !errors.Is(err, errTooLarge) {
		t.Fatalf("an endless version answer: %v, want matomo_not_matomo from the cap", err)
	}
	_, a = oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Length", "20")
		_, _ = io.WriteString(w, `{"value":"5.14.0"}`+strings.Repeat("x", 4096))
	})
	if _, err := a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken)); err == nil {
		t.Fatal("a Content-Length lie was accepted")
	}

	var served atomic.Int64
	_, a = oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.Method == http.MethodGet {
			writeJSON(w, 401, `{"result":"error","message":"x"}`)
			return
		}
		served.Add(1)
		// * A valid JSON document of the answer's shape, padded past the cap with whitespace: a reader
		// * that decoded what fits would take it.
		stream(w, `[]`)
	})
	a.sites = &fakeSites{site: everythingSite()}
	opts, _ := json.Marshal(options{BaseURL: baseOf(t, a)})
	job := dataimport.Job{SiteID: "s", PropertyID: "1", Options: opts, Credential: []byte(fakeToken)}
	start := time.Now()
	_, err := a.FetchStep(context.Background(), job, dataimport.Step{Report: Report, Start: "2026-09-19", End: "2026-09-19"}, 0)
	if err == nil || !errors.Is(err, errTooLarge) || terminalCode(err) != "" {
		t.Fatalf("an endless report answer: %v, want a transient errTooLarge", err)
	}
	if time.Since(start) > 30*time.Second {
		t.Fatalf("the cap took %v", time.Since(start))
	}
}

// Case 7: each layered timeout holds on its own — a TLS handshake that never completes, headers that
// never come, a body that trickles — and the report client's own budget is the one the design gives it.
func TestDataImportMatomoSSRFSlowServers(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out real timeouts (about 20 s)")
	}
	// * A TCP peer that accepts and never speaks TLS: tlsHandshakeTimeout (5 s).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	a := New(nil)
	a.client = loopbackClient(nil)
	start := time.Now()
	_, err = a.Connect(context.Background(), "https://"+ln.Addr().String(), []byte(fakeToken))
	if el := time.Since(start); terminalCode(err) != CodeNotMatomo || el < 4*time.Second || el > 9*time.Second {
		t.Fatalf("a stalled handshake: %v after %v, want matomo_not_matomo after about 5 s", err, el)
	}

	// * Headers that never come: responseHeaderTimeout (5 s on the connect client).
	release := make(chan struct{})
	defer close(release)
	_, a = oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
	})
	start = time.Now()
	_, err = a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken))
	if el := time.Since(start); terminalCode(err) != CodeNotMatomo || el < 4*time.Second || el > 9*time.Second {
		t.Fatalf("stalled headers: %v after %v, want matomo_not_matomo after about 5 s", err, el)
	}

	// * A body of one byte a second: the connect client's whole-request timeout (10 s).
	_, a = oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		for i := 0; i < 30; i++ {
			if _, err := w.Write([]byte(" ")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Second)
		}
	})
	start = time.Now()
	_, err = a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken))
	if el := time.Since(start); terminalCode(err) != CodeNotMatomo || el < 9*time.Second || el > 15*time.Second {
		t.Fatalf("a trickling body: %v after %v, want matomo_not_matomo after about 10 s", err, el)
	}
}

// Case 7, the configured budgets: the connect client keeps safehttp's 5 s header wait inside its 10 s
// request; the report client waits up to 90 s for headers (a cold month archives before it answers)
// inside 100 s, under the worker's 2-minute step. Read off the production constructor itself.
func TestDataImportMatomoClientBudgets(t *testing.T) {
	c := productionClient(connectTimeout, 0)
	if c.Timeout != 10*time.Second || c.Transport.(*http.Transport).ResponseHeaderTimeout != 5*time.Second ||
		c.Transport.(*http.Transport).TLSHandshakeTimeout != 5*time.Second || c.Transport.(*http.Transport).Proxy != nil {
		t.Fatalf("connect client: %v, header %v", c.Timeout, c.Transport.(*http.Transport).ResponseHeaderTimeout)
	}
	r := productionClient(reportTimeout, reportHeaderTimeout)
	if r.Timeout != 100*time.Second || r.Transport.(*http.Transport).ResponseHeaderTimeout != 90*time.Second ||
		r.Transport.(*http.Transport).TLSHandshakeTimeout != 5*time.Second || reportTimeout >= 2*time.Minute {
		t.Fatalf("report client: %v, header %v", r.Timeout, r.Transport.(*http.Transport).ResponseHeaderTimeout)
	}
}

// Case 8: a scheme that is not https is refused by Connect's own parse, before safehttp is involved;
// a redirect to one from a valid https origin is refused by safehttp's redirect check — two paths.
func TestDataImportMatomoSSRFSchemes(t *testing.T) {
	a := New(nil)
	a.client = func(time.Duration, time.Duration) *http.Client {
		t.Fatal("a client was built for an address the parse must refuse")
		return nil
	}
	for _, u := range []string{"file:///etc/passwd", "gopher://example.com/", "ftp://example.com/", "http://example.com/"} {
		if _, err := a.Connect(context.Background(), u, []byte(fakeToken)); terminalCode(err) != CodeBadURL {
			t.Errorf("%s: %v, want bad_url", u, err)
		}
	}
	_, b := oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Location", "file:///etc/passwd")
		w.WriteHeader(http.StatusFound)
	})
	if _, err := b.Connect(context.Background(), baseOf(t, b), []byte(fakeToken)); terminalCode(err) != CodeNotMatomo || !errors.Is(err, safehttp.ErrDisallowedScheme) {
		t.Fatalf("a redirect to file://: %v, want matomo_not_matomo from ErrDisallowedScheme", err)
	}
}

// Case 9: a public server answering Matomo's version route with the right SHAPE but not a version is
// not Matomo; and a worker step against a server that answers like nothing Matomo does fails as a
// retryable error, never a crash.
func TestDataImportMatomoSSRFLookAlikes(t *testing.T) {
	_, a := oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		writeJSON(w, 200, `{"value":"not-a-version"}`)
	})
	if _, err := a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken)); terminalCode(err) != CodeNotMatomo {
		t.Fatalf("a look-alike version: %v", err)
	}
	for _, body := range []string{`{"value":"5.14.0"}`, `[{"nope":1}]`, `<html></html>`, `{"2026-09-19":{"nb_visits":"a lot"}}`} {
		_, b := oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) { writeJSON(w, 200, body) })
		b.sites = &fakeSites{site: everythingSite()}
		opts, _ := json.Marshal(options{BaseURL: baseOf(t, b)})
		job := dataimport.Job{SiteID: "s", PropertyID: "1", Options: opts, Credential: []byte(fakeToken)}
		_, err := b.FetchStep(context.Background(), job, dataimport.Step{Report: Report, Start: "2026-09-19", End: "2026-09-19"}, 0)
		if err == nil || terminalCode(err) != "" {
			t.Errorf("a step against %q: %v, want a retryable error", body, err)
		}
	}
}

// A token-bearing call NEVER follows a redirect: a 307 would re-send the body, token and all, to the
// redirect's target. The target must see nothing.
func TestDataImportMatomoATokenCallFollowsNoRedirect(t *testing.T) {
	var reached atomic.Int64
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1) }))
	defer target.Close()
	_, a := oneHop(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.Method == http.MethodGet {
			writeJSON(w, 401, `{"result":"error","message":"x"}`)
			return
		}
		http.Redirect(w, r, target.URL+"/index.php", http.StatusTemporaryRedirect)
	})
	if _, err := a.Connect(context.Background(), baseOf(t, a), []byte(fakeToken)); terminalCode(err) != CodeNotMatomo {
		t.Fatalf("a redirected token call: %v, want matomo_not_matomo", err)
	}
	if reached.Load() != 0 {
		t.Fatal("the redirect's target received the token call")
	}
}
