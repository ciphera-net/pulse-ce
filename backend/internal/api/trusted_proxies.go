package api

import (
	_ "embed"
	"strings"
)

// * Bunny CDN edge server lists — embedded at build time so Gin's trusted-proxy
// * configuration works without a runtime dependency on Bunny's API.
// *
// * Pulse specifically: the event ingestion path uses StoreClientIPMiddleware,
// * which reads the ingress-sanitised X-Forwarded-For chain rather than
// * c.ClientIP(). getClientIP() still falls back to c.ClientIP() when the
// * context key is missing, as do rate limiter fallbacks and admin endpoints,
// * so trusted-proxy config remains load-bearing for those paths. Raw IP is
// * never persisted — all storage paths go through privacy.HashIdentifier.
// *
// * KNOWN GAP: since the move to Kubernetes the immediate peer is always the
// * in-cluster ingress, never a Bunny edge, so this list no longer matches
// * RemoteAddr and c.ClientIP() returns the ingress address instead of walking
// * X-Forwarded-For. That makes the fallback paths inaccurate (not unsafe —
// * an ingress address is never attacker-chosen). Fixing it means trusting the
// * ingress here as well, which is a behaviour change for every c.ClientIP()
// * caller and is deliberately left to its own change.
// *
// * Refresh by re-running:
// *   curl -s https://api.bunny.net/system/edgeserverlist/plain      > internal/api/bunny_edges_v4.txt
// *   curl -s https://api.bunny.net/system/edgeserverlist/IPv6/plain > internal/api/bunny_edges_v6.txt

//go:embed bunny_edges_v4.txt
var bunnyEdgesV4Raw string

//go:embed bunny_edges_v6.txt
var bunnyEdgesV6Raw string

// * BunnyTrustedProxies returns Bunny's edge IPs so Gin's c.ClientIP()
// * extracts the real client IP from X-Forwarded-For when a request comes
// * through Bunny. The extracted IP is used transiently in memory and
// * (where stored) is always hashed via privacy.HashIdentifier first per
// * the no-IP-storage policy.
func BunnyTrustedProxies() []string {
	return parseEdgeList(bunnyEdgesV4Raw, bunnyEdgesV6Raw)
}

// * parseEdgeList splits newline-separated IP lists, trims whitespace,
// * and skips empty lines. Extracted for testability.
func parseEdgeList(lists ...string) []string {
	var out []string
	for _, list := range lists {
		for _, line := range strings.Split(list, "\n") {
			ip := strings.TrimSpace(line)
			if ip == "" {
				continue
			}
			out = append(out, ip)
		}
	}
	return out
}
