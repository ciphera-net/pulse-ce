//go:build community

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"github.com/ciphera/pulse-backend/internal/config"
)

// serverPaths are the paths the server answers itself on the Community Edition's one listener. Every other path is
// the dashboard's: its pages, its own /api/auth/refresh, /api/client-errors and /api/favicon, /script.js and /assets.
// Each entry is matched as whole path segments (/mcp and /mcp/..., never /mcp-anything). /metrics is deliberately
// absent: an install does not publish its Prometheus metrics, so the path reaches the dashboard and its 404.
var serverPaths = []string{"/api/v1", "/api/public", "/api/tools", "/api/audit", "/mcp", "/oauth", "/.well-known", "/health"}

// serverOwns reports whether the server answers path itself.
func serverOwns(path string) bool {
	for _, p := range serverPaths {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// forwardedHeaders are the headers a reverse proxy in front of the install sets for the visitor's request. They reach
// the dashboard only from a peer in TRUSTED_PROXIES, the same networks the server itself takes a visitor's address
// from (main.go, SetTrustedProxies).
var forwardedHeaders = []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}

// frontDoor is the Community Edition's one public listener (plan §20, item 1). The image runs the server and the
// dashboard side by side, and only the server listens publicly: it answers its own paths (serverPaths) and passes
// every other request to the dashboard at DASHBOARD_INTERNAL_URL (default http://127.0.0.1:3000). So one container
// serves one port, which is what a one-click platform routes a domain to, and event ingestion never passes through
// Node. The dashboard sits ABOVE the router, not behind a NoRoute handler: the router's global middleware (security
// headers, CORS, the 1 MB body limit, the request log) is the API's and must not wrap the dashboard's pages, which
// set their own headers. With DASHBOARD_INTERNAL_URL=off (another proxy routes the paths) it is the router alone.
func (*cloudServices) frontDoor(router http.Handler, cfg *config.Config) http.Handler {
	if cfg.DashboardInternalURL == "" {
		slog.Info("front door off: DASHBOARD_INTERNAL_URL is off, so the server answers only its own paths")
		return router
	}
	target, err := url.Parse(cfg.DashboardInternalURL)
	if err != nil || target.Host == "" {
		// * config.applyCommunity accepts only an origin, so this is a programming error, never an operator's.
		slog.Error("front door: DASHBOARD_INTERNAL_URL is not an origin", "value", cfg.DashboardInternalURL, "error", err)
		os.Exit(1)
	}
	trusted := make([]netip.Prefix, 0, len(cfg.TrustedProxies))
	for _, p := range cfg.TrustedProxies {
		if prefix, err := netip.ParsePrefix(p); err == nil {
			trusted = append(trusted, prefix)
		}
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// * The dashboard builds its absolute addresses (redirects, metadata) from the visitor's host, not
			// * 127.0.0.1:3000.
			pr.Out.Host = pr.In.Host
			peer, ok := peerAddr(pr.In.RemoteAddr)
			// * Rewrite starts from a request without X-Forwarded-*: a trusted proxy's are carried over (its
			// * X-Forwarded-Proto is how the dashboard knows the visitor came over HTTPS), anyone else's dropped.
			if ok && trustedPeer(trusted, peer) {
				for _, h := range forwardedHeaders {
					if v := pr.In.Header.Values(h); len(v) > 0 {
						pr.Out.Header[h] = v
					}
				}
			}
			// * And this hop adds its peer to X-Forwarded-For, as every proxy in a chain does.
			if ok {
				if prior := pr.Out.Header.Values("X-Forwarded-For"); len(prior) > 0 {
					pr.Out.Header.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+peer.String())
				} else {
					pr.Out.Header.Set("X-Forwarded-For", peer.String())
				}
			}
		},
		// * Each write is passed on at once: the dashboard streams its pages (React server components). Go does so
		// * already for a response of unknown length, as those are; -1 covers one that declares its length.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// * While the dashboard starts (the image starts it beside the server) or after it stopped (the image then
			// * exits and the platform restarts it). A visitor who left mid-response is not an error.
			if !errors.Is(err, context.Canceled) {
				slog.Warn("front door: the dashboard did not answer", "path", r.URL.Path, "error", err)
			}
			http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
		},
	}
	slog.Info("front door on: the server answers its own paths and passes the rest to the dashboard",
		"dashboard", cfg.DashboardInternalURL, "server_paths", strings.Join(serverPaths, " "))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverOwns(r.URL.Path) {
			router.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// peerAddr is the address of the connection's other end, from http.Request.RemoteAddr ("ip:port").
func peerAddr(remoteAddr string) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap(), true
}

func trustedPeer(trusted []netip.Prefix, peer netip.Addr) bool {
	for _, p := range trusted {
		if p.Contains(peer) {
			return true
		}
	}
	return false
}
