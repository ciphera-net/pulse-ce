//go:build community

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestCommunityServerOwns pins the Community Edition's routing table: every prefix the server registers on its router
// goes to the router, everything else (the dashboard's pages and its own /api routes, the tracker script, /metrics) to
// the dashboard, and a prefix matches whole path segments only.
func TestCommunityServerOwns(t *testing.T) {
	for path, want := range map[string]bool{
		"/api/v1/sites": true, "/api/v1/auth/setup/status": true, "/api/v1/events": true, "/api/v1/ce/update": true,
		"/api/v1": true, "/api/public/v1/me": true, "/api/tools/site-lookup": true, "/api/audit": true,
		"/mcp": true, "/oauth/authorize": true, "/oauth/token": true,
		"/.well-known/oauth-authorization-server": true, "/.well-known/oauth-protected-resource/mcp": true,
		"/health": true, "/health/ready": true,

		"/": false, "/login": false, "/sites/new": false, "/share/abc": false, "/script.js": false,
		"/assets/flags/be.svg": false, "/_next/static/chunks/main.js": false, "/sw.js": false,
		"/api/auth/refresh": false, "/api/client-errors": false, "/api/favicon": false,
		"/metrics": false, "/mcp-privacy": false, "/api/v10/x": false, "/api/v1x": false, "/healthz": false,
		"/oauthorize": false, "/api/auditor": false,
	} {
		if got := serverOwns(path); got != want {
			t.Errorf("serverOwns(%q) = %v, want %v", path, got, want)
		}
	}
}

// dashboardSaw is what the stub dashboard echoes back: the request as it arrived behind the front door.
type dashboardSaw struct {
	Method, Path, Query, Host, Body    string
	Proto, ForwardedHost, ForwardedFor string
}

func stubDashboard(t *testing.T) *httptest.Server {
	t.Helper()
	dash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Dashboard", "yes")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/nope" {
			w.WriteHeader(http.StatusNotFound)
		}
		_ = json.NewEncoder(w).Encode(dashboardSaw{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Host: r.Host, Body: string(body),
			Proto: r.Header.Get("X-Forwarded-Proto"), ForwardedHost: r.Header.Get("X-Forwarded-Host"),
			ForwardedFor: r.Header.Get("X-Forwarded-For"),
		})
	}))
	t.Cleanup(dash.Close)
	return dash
}

// stubRouter stands in for the gin router: it names itself and the path.
var stubRouter = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Router", "yes")
	_, _ = io.WriteString(w, "router "+r.Method+" "+r.URL.Path)
})

func frontDoorServer(t *testing.T, dashboardURL string, trusted ...string) *httptest.Server {
	t.Helper()
	cfg := &config.Config{DashboardInternalURL: dashboardURL, TrustedProxies: trusted}
	srv := httptest.NewServer((&cloudServices{}).frontDoor(stubRouter, cfg))
	t.Cleanup(srv.Close)
	return srv
}

func doFrontDoor(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestCommunityFrontDoor(t *testing.T) {
	dash := stubDashboard(t)
	door := frontDoorServer(t, dash.URL, "127.0.0.0/8") // * the test's own client connects from loopback

	t.Run("the server's own paths reach the router", func(t *testing.T) {
		for _, p := range []string{"/api/v1/sites", "/api/public/v1/me", "/mcp", "/oauth/token", "/health"} {
			resp, body := doFrontDoor(t, mustRequest(t, http.MethodGet, door.URL+p, ""))
			if body != "router GET "+p || resp.Header.Get("X-Router") != "yes" || resp.Header.Get("X-Dashboard") != "" {
				t.Errorf("GET %s answered %q (router header %q, dashboard header %q), want the router's answer",
					p, body, resp.Header.Get("X-Router"), resp.Header.Get("X-Dashboard"))
			}
		}
	})

	t.Run("a page reaches the dashboard as the visitor asked for it", func(t *testing.T) {
		req := mustRequest(t, http.MethodGet, door.URL+"/login?next=%2Fsites&x=1", "")
		req.Host = "analytics.example.com"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "analytics.example.com")
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		resp, body := doFrontDoor(t, req)
		saw := decodeSaw(t, resp, body)
		want := dashboardSaw{Method: "GET", Path: "/login", Query: "next=%2Fsites&x=1", Host: "analytics.example.com",
			Proto: "https", ForwardedHost: "analytics.example.com", ForwardedFor: "203.0.113.7, 127.0.0.1"}
		if saw != want {
			t.Errorf("the dashboard saw\n  %+v\nwant\n  %+v", saw, want)
		}
	})

	t.Run("the dashboard's own api routes, a body and its status come through", func(t *testing.T) {
		resp, body := doFrontDoor(t, mustRequest(t, http.MethodPost, door.URL+"/api/client-errors", `{"m":"x"}`))
		if saw := decodeSaw(t, resp, body); saw.Method != "POST" || saw.Path != "/api/client-errors" || saw.Body != `{"m":"x"}` {
			t.Errorf("POST /api/client-errors reached the dashboard as %+v", saw)
		}
		resp, _ = doFrontDoor(t, mustRequest(t, http.MethodGet, door.URL+"/nope", ""))
		if resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-Dashboard") != "yes" {
			t.Errorf("GET /nope: status %d, dashboard header %q; want the dashboard's own 404", resp.StatusCode, resp.Header.Get("X-Dashboard"))
		}
	})

	t.Run("metrics are not published", func(t *testing.T) {
		resp, body := doFrontDoor(t, mustRequest(t, http.MethodGet, door.URL+"/metrics", ""))
		if resp.Header.Get("X-Router") != "" || decodeSaw(t, resp, body).Path != "/metrics" {
			t.Errorf("GET /metrics reached the router; it must fall to the dashboard")
		}
	})
}

// TestCommunityFrontDoorUntrustedPeer: a peer outside TRUSTED_PROXIES cannot tell the dashboard the visitor's scheme,
// host or address; the dashboard sees the connection as it is.
func TestCommunityFrontDoorUntrustedPeer(t *testing.T) {
	dash := stubDashboard(t)
	door := frontDoorServer(t, dash.URL, "10.0.0.0/8")
	req := mustRequest(t, http.MethodGet, door.URL+"/", "")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "elsewhere.example")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	resp, body := doFrontDoor(t, req)
	saw := decodeSaw(t, resp, body)
	if saw.Proto != "" || saw.ForwardedHost != "" || saw.ForwardedFor != "127.0.0.1" {
		t.Errorf("from an untrusted peer the dashboard saw proto %q, host %q, for %q; want none, none, the peer alone",
			saw.Proto, saw.ForwardedHost, saw.ForwardedFor)
	}
}

// TestCommunityFrontDoorStreams: the dashboard's first bytes reach the visitor before its response ends, as a streamed
// page needs (nothing between the two may buffer the response).
func TestCommunityFrontDoorStreams(t *testing.T) {
	release := make(chan struct{})
	dash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "second\n")
	}))
	t.Cleanup(dash.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	door := frontDoorServer(t, dash.URL, "127.0.0.0/8")
	resp, err := http.Get(door.URL + "/a-streamed-page")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if s != "first\n" {
			t.Fatalf("first line %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the dashboard's first bytes did not arrive before its response ended: the front door buffers")
	}
	close(release)
}

// TestCommunityFrontDoorDashboardDown: while the dashboard is not answering (starting, or stopped), its paths answer
// 502 and the server's own paths still work.
func TestCommunityFrontDoorDashboardDown(t *testing.T) {
	dash := httptest.NewServer(http.NotFoundHandler())
	dashURL := dash.URL
	dash.Close()
	door := frontDoorServer(t, dashURL, "127.0.0.0/8")
	if resp, _ := doFrontDoor(t, mustRequest(t, http.MethodGet, door.URL+"/", "")); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("GET / with no dashboard: %d, want 502", resp.StatusCode)
	}
	if _, body := doFrontDoor(t, mustRequest(t, http.MethodGet, door.URL+"/health", "")); body != "router GET /health" {
		t.Errorf("GET /health with no dashboard answered %q, want the router's", body)
	}
}

// TestCommunityFrontDoorOff: DASHBOARD_INTERNAL_URL=off (another proxy routes the paths) leaves the router alone on the
// port.
func TestCommunityFrontDoorOff(t *testing.T) {
	door := frontDoorServer(t, "")
	if _, body := doFrontDoor(t, mustRequest(t, http.MethodGet, door.URL+"/login", "")); body != "router GET /login" {
		t.Errorf("with the front door off, GET /login answered %q, want the router's", body)
	}
}

func mustRequest(t *testing.T, method, url, body string) *http.Request {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func decodeSaw(t *testing.T, resp *http.Response, body string) dashboardSaw {
	t.Helper()
	if resp.Header.Get("X-Dashboard") != "yes" {
		t.Fatalf("%s %s did not reach the dashboard (status %d): %q", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, body)
	}
	var saw dashboardSaw
	if err := json.Unmarshal([]byte(body), &saw); err != nil {
		t.Fatalf("the dashboard's echo: %v: %q", err, body)
	}
	return saw
}
