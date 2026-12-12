package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ciphera/pulse-backend/internal/apierror"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/sessionmark"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
)

// * memFallback is the in-memory rate limiter used when Redis is unavailable
var memFallback = ratelimit.NewMemoryRateLimiter()

// * atomicIncrScript atomically increments a key and sets expiry only on first increment.
// * This prevents keys from living forever if the server crashes between INCR and EXPIRE.
var atomicIncrScript = redis.NewScript(`
local count = redis.call("INCR", KEYS[1])
if count == 1 then
	redis.call("EXPIRE", KEYS[1], ARGV[1])
end
return count
`)

// pathInviteLookupPrefix is the public invite look-up, GET /api/v1/invite-links/:code.
const pathInviteLookupPrefix = "/api/v1/invite-links/"

// isInviteLookupPath reports whether path is the look-up of one code: the prefix and a single further segment.
func isInviteLookupPath(path string) bool {
	code, ok := strings.CutPrefix(path, pathInviteLookupPrefix)
	return ok && code != "" && !strings.Contains(code, "/")
}

// * CORS middleware — validates Origin against configured allowlist
// * Public ingestion paths (IngestPaths) use permissive CORS since any tracked
// * website needs to send events cross-origin
// *
// * flags carries the mcp-disabled kill switch: the MCP discovery documents get their
// * any-origin branch only while the MCP surface is served (see below).
func CORSMiddleware(cfg *config.Config, flags features.Flags) gin.HandlerFunc {
	if flags == nil {
		// * Not a degraded mode: without the switch this branch would keep answering the
		// * discovery paths with the any-origin headers of a served surface after MCP was
		// * killed, and nothing would say so.
		panic("api: CORSMiddleware needs the feature flags that carry " + features.MCPDisabled)
	}
	// * Build origin allowlist once at init
	allowedOrigins := map[string]bool{}
	if cfg.FrontendURL != "" {
		allowedOrigins[cfg.FrontendURL] = true
	}
	if cfg.CORSOrigin != "" {
		for _, o := range strings.Split(cfg.CORSOrigin, ",") {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				allowedOrigins[trimmed] = true
			}
		}
	}

	// * Public ingestion endpoints allow any origin (domain validated in handler)
	permissivePaths := make(map[string]bool, len(IngestPaths))
	for _, p := range IngestPaths {
		permissivePaths[p] = true
	}

	// * The sign-up page's look at a typed address (site_lookup.go) is asked from another origin, the
	// * identity service's. That one route answers that one list, and never with credentials.
	lookupOrigins := SiteLookupOrigins(cfg.SiteLookupOrigins)

	return func(c *gin.Context) {
		requestOrigin := c.Request.Header.Get("Origin")

		// * The MCP discovery documents are public and credential-free, and a
		// * browser-based MCP client must be able to read them (threat model
		// * T21): any origin, NEVER with credentials — "*" and
		// * Allow-Credentials together are refused by browsers, and a
		// * credentialed read of these would be wrong anyway.
		// * Only while the MCP surface is served: with the mcp-disabled kill
		// * switch engaged these paths must answer exactly like any other
		// * unmounted path (T24a) — a GET is the router's 404 and a preflight
		// * gets the ordinary headers (M3 review, 24-09-2026). The switch is read
		// * per request, once: KillSwitchGate on the route reads the same answer.
		if MCPMetadataPath(c.Request.URL.Path) && !killSwitchEngaged(c, flags, features.MCPDisabled, features.FailOpen) {
			h := c.Writer.Header()
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "MCP-Protocol-Version, Accept")
			h.Set("Access-Control-Max-Age", "86400")
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
			c.Next()
			return
		}

		// * A site's tracking-script settings (ScriptSettingsHandler), its maintenance notice (UptimeNoticeHandler, asked
		// * by notice.js on the site's pages) and its status page (PublicStatusPageHandler, asked from the page's own
		// * domain once one is connected): public, credential-free, and cacheable per site. So "*", never the
		// * caller's origin: an edge-cached answer would keep the first page's origin and every other page of the same
		// * site (www., a shop. subdomain) would be refused. Never with credentials, which "*" forbids and which these
		// * reads have no use for.
		if strings.HasPrefix(c.Request.URL.Path, PathScriptSettingsPrefix) || strings.HasPrefix(c.Request.URL.Path, PathUptimeNoticePrefix) ||
			strings.HasPrefix(c.Request.URL.Path, PathPublicStatusPagePrefix) {
			h := c.Writer.Header()
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			h.Set("Access-Control-Max-Age", "86400")
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
			c.Next()
			return
		}

		// * The site look-up of the sign-up page, and its picture (site_picture.go): its own origins, POST
		// * only, no credentials. An origin that is not on the list gets no Allow-Origin at all, so its
		// * browser refuses the answer; the dashboard's allow-list and the proxy fallback below do not apply.
		if c.Request.URL.Path == PathSiteLookup || c.Request.URL.Path == PathSiteLookupPicture {
			h := c.Writer.Header()
			h.Add("Vary", "Origin")
			if requestOrigin != "" && lookupOrigins[requestOrigin] {
				h.Set("Access-Control-Allow-Origin", requestOrigin)
			}
			h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Content-Type")
			h.Set("Access-Control-Max-Age", "86400")
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
			c.Next()
			return
		}

		// * The invite look-up (GET /api/v1/invite-links/:code, invite_links.go): the sign-up page asks it from the
		// * identity service's origin to start in invite mode. That origin, and only a listed one, gets the
		// * credential-free answer here. Every other origin, the dashboard's included, falls through to the general
		// * branch below exactly as before. GET only: the accept route (POST /:code/accept) has a further segment.
		if isInviteLookupPath(c.Request.URL.Path) && requestOrigin != "" && lookupOrigins[requestOrigin] && !allowedOrigins[requestOrigin] {
			h := c.Writer.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", requestOrigin)
			h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			h.Set("Access-Control-Max-Age", "86400")
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
			c.Next()
			return
		}

		var allowOrigin string
		if permissivePaths[c.Request.URL.Path] {
			// * Public ingestion: allow any origin (tracked websites send events cross-origin)
			if requestOrigin != "" {
				allowOrigin = requestOrigin
			} else {
				allowOrigin = "*"
			}
		} else if requestOrigin != "" && allowedOrigins[requestOrigin] {
			// * Origin matches allowlist
			allowOrigin = requestOrigin
		} else if requestOrigin == "" && cfg.FrontendURL != "" {
			// * Proxy stripped Origin (common in production) — fall back to FrontendURL
			allowOrigin = cfg.FrontendURL
		}
		if allowOrigin != "" {
			c.Writer.Header().Set("Access-Control-Allow-Origin", allowOrigin)
		}

		c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		// * X-Pulse-Team (PULSE-89, §6(b)) names the active team on every
		// * team-scoped dashboard call. It joins THIS branch's allow-list only —
		// * never the MCP-metadata branch above, which is a credential-free,
		// * any-origin surface with nothing to scope a team against.
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, Content-Encoding, X-CSRF-Token, Authorization, accept, origin, Cache-Control, X-Requested-With, X-Events-Count, X-Request-Id, X-Pulse-Team")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Max-Age", "86400")

		// * Handle preflight OPTIONS request
		if c.Request.Method == "OPTIONS" {
			// * IMPORTANT: Set Access-Control-Allow-Credentials for OPTIONS as well
			c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}

// * InternalAuthMiddleware authenticates the /internal/* service-to-service routes on
// * the X-Internal-Secret header, and records WHICH credential was presented.
// *
// * It replaces seven copies of the same check, one inside each handler, with no group
// * wrapping them. That shape fails OPEN per route: a new /internal endpoint whose
// * author forgets the check is simply unauthenticated, and nothing at the route
// * registration says otherwise. A group cannot be forgotten.
// *
// * SEC-14: authentication only. Authorisation is RequireInternalCaller on each
// * sub-group, because each caller's key opens only that caller's routes. Every
// * configured secret is compared, in constant time and with no early exit, so the
// * time taken does not say which slot matched. An unset secret matches nothing:
// * with none configured every request is refused, and a blank secret never widens
// * into "allow all".
func InternalAuthMiddleware(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		caller := identifyInternalCaller(cfg, c.GetHeader("X-Internal-Secret"))
		if caller == "" {
			metrics.InternalAuthTotal.WithLabelValues("none", "none", "unauthorized").Inc()
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Set(internalCallerKey, caller)
		c.Next()
	}
}

// * The /internal callers. The estate-wide INTERNAL_SECRET is NOT one of them: it
// * also opens erasure on id-backend, and since SEC-14 step 6 pulse-backend neither
// * holds nor accepts it. Each caller presents its own key.
const (
	InternalCallerWarden    = "warden"
	InternalCallerID        = "id"
	InternalCallerDittofeed = "dittofeed"

	internalCallerKey = "internal_caller"
)

func identifyInternalCaller(cfg *config.Config, provided string) string {
	candidates := [...]struct{ caller, secret string }{
		{InternalCallerWarden, cfg.InternalSecretWarden},
		{InternalCallerID, cfg.InternalSecretID},
		{InternalCallerDittofeed, cfg.InternalSecretDittofeed},
	}
	match := ""
	for _, k := range candidates {
		if k.secret == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(k.secret)) == 1 && match == "" {
			match = k.caller
		}
	}
	return match
}

// * RequireInternalCaller admits only the named caller to a group mounted under
// * InternalAuthMiddleware.
// * `group` labels the metric. A known caller on the wrong group gets 403, not 401:
// * it authenticated, and the refusal is about the route.
func RequireInternalCaller(group, allowed string) gin.HandlerFunc {
	return func(c *gin.Context) {
		caller := c.GetString(internalCallerKey)
		if caller != allowed {
			if caller == "" {
				caller = "none"
			}
			metrics.InternalAuthTotal.WithLabelValues(group, caller, "forbidden").Inc()
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		metrics.InternalAuthTotal.WithLabelValues(group, caller, "ok").Inc()
		c.Next()
	}
}

// * sanitizeLogPath strips query-string VALUES from a request path before it reaches
// * a log sink.
// *
// * gin.LogFormatterParams.Path carries the RAW query string, and the public
// * share-link flow accepts the site password as ?password=… (auth_helper.go), so
// * unmodified values were reaching stdout and therefore Loki — where they sit for
// * the whole retention window. Parameter NAMES are kept: they carry no secret and
// * are what makes a log line useful. Values are redacted unconditionally rather
// * than by denylist, so a sensitive parameter added later is covered by default.
func sanitizeLogPath(raw string) string {
	sep := strings.IndexByte(raw, '?')
	if sep < 0 {
		return raw
	}
	path, query := raw[:sep], raw[sep+1:]
	if query == "" {
		return path
	}
	params := strings.Split(query, "&")
	for i, param := range params {
		if eq := strings.IndexByte(param, '='); eq >= 0 {
			params[i] = param[:eq] + "=[REDACTED]"
		}
	}
	return path + "?" + strings.Join(params, "&")
}

// * privacyLogPath is a request's path and query as PrivacyLogger prints them: the token after a token root taken
// * out of the path, nothing of the query when the request names a token root (namesTokenRoot), and elsewhere the
// * parameters' names without their values.
func privacyLogPath(raw string) string {
	urlPath, rawQuery, _ := strings.Cut(raw, "?")
	if rawQuery != "" && namesTokenRoot(urlPath, rawQuery) {
		return redactTokenPath(urlPath) + "?" + tokenRouteQueryRedacted
	}
	return sanitizeLogPath(redactTokenPath(raw))
}

// * PrivacyLogger replaces gin.Logger() to ensure IPs and query-string values are never logged
func PrivacyLogger() gin.HandlerFunc {
	return gin.LoggerWithConfig(gin.LoggerConfig{
		Formatter: func(param gin.LogFormatterParams) string {
			// * MASK THE IP ADDRESS
			return fmt.Sprintf("[CIPHERA] %v | %3d | %13v | %15s | %-7s %s | %s\n",
				param.TimeStamp.Format("2006/01/02 - 15:04:05"),
				param.StatusCode,
				param.Latency,
				"[IP-REDACTED]", // Explicitly hide the IP
				param.Method,
				privacyLogPath(param.Path),
				param.ErrorMessage,
			)
		},
	})
}

// * StoreClientIPMiddleware captures the real client IP into the Gin context
// * before IPWiperMiddleware zeroes the sources. Rate limiters read this key
// * so they work correctly regardless of middleware ordering.
// *
// * Only headers the ingress rewrites for untrusted peers are consulted.
// * Traefik's forwardedHeaders.trustedIPs holds Bunny's edge ranges, so a
// * request arriving from anywhere else has its X-Forwarded-For and X-Real-Ip
// * replaced with that peer's real address and a forged value cannot survive.
// *
// * X-Bunny-Client-IP IS trusted, and is preferred over X-Forwarded-For. That rests on an
// * infrastructure guarantee, not on anything this process checks:
// *
// *   1. The `pulse-backend` Ingress carries `ingress-origin-auth-enforce`, a Traefik
// *      forwardAuth to the `origin-auth` service. Origin lockdown has been ENFORCING on all
// *      11 `apps` Ingresses since 01-08-2026 (runbook:
// *      Infra/Kubernetes/workloads/origin-auth/origin-auth-rollout.md). A request that did
// *      not come through Bunny is rejected with 403 BEFORE it reaches this process —
// *      verified live: POST to the `-sks` origin hostname returns 403.
// *   2. Bunny's edge rule SETS (overwrites) X-Bunny-Client-IP with its own determination of
// *      the client address, so a value supplied by the caller cannot survive the edge.
// *   3. NetworkPolicy `pulse-backend-ingress` admits pod traffic only from ns=ingress,
// *      ns=monitoring and id-backend, so there is no arbitrary in-cluster path around (1).
// *
// * This is strictly safer than the previous behaviour of reading X-Forwarded-For[0]: that is
// * the CLIENT-CONTROLLED end of the chain, and whether a caller-supplied XFF survives to
// * position 0 depends on Bunny's append-vs-replace behaviour. X-Bunny-Client-IP removes that
// * ambiguity. XFF remains the fallback for any path where the header is absent.
func StoreClientIPMiddleware() gin.HandlerFunc {
	if edition.IsCommunity() {
		return storeClientIPCommunity
	}
	return func(c *gin.Context) {
		ip := ""

		// * 0. X-Bunny-Client-IP — authoritative (see the guarantee above).
		if v := c.GetHeader("X-Bunny-Client-IP"); v != "" {
			ip = strings.TrimSpace(v)
		}

		// * 1. First IP in X-Forwarded-For chain = original visitor IP
		// * Bunny CDN sets X-Forwarded-For: <visitor>, Traefik appends CDN edge IP.
		// * Must come BEFORE X-Real-Ip because Traefik overwrites X-Real-Ip with CDN edge IP.
		if ip == "" {
			if xff := c.GetHeader("X-Forwarded-For"); xff != "" {
				ip = strings.TrimSpace(strings.SplitN(xff, ",", 2)[0])
			}
		}

		// * 2. X-Real-Ip — only useful if Traefik is not in the path
		if ip == "" {
			if v := c.GetHeader("X-Real-Ip"); v != "" {
				ip = strings.TrimSpace(v)
			}
		}

		// * 3. Last resort: RemoteAddr (CDN edge/shield IP — least accurate)
		if ip == "" {
			ip = c.ClientIP()
		}

		c.Set("clientIP", ip)
		c.Next()
	}
}

// * getClientIP reads the IP stored by StoreClientIPMiddleware, falling back
// * to c.ClientIP() if the context key is missing.
// *
// * 🔑 A request the edge spool's replay handed in (spool.WithReplay, PUL-87) has NO address: the spool never kept one
// * (ruling R9), and the in-process engine's socket is nobody's. "" here is what every caller already treats as
// * "no address": the datacenter and GeoIP lookups find nothing. Identity does not use
// * this for a replay (identityAddress).
// ClientIP is getClientIP for the server's own wiring outside this package (cmd/server): the caller's address as
// StoreClientIPMiddleware saved it, since gin's c.ClientIP() is 0.0.0.0 once IPWiperMiddleware has run.
func ClientIP(c *gin.Context) string { return getClientIP(c) }

func getClientIP(c *gin.Context) string {
	if isReplay(c) {
		return ""
	}
	if ip, ok := c.Get("clientIP"); ok {
		if s, ok := ip.(string); ok && s != "" {
			return s
		}
	}
	return c.ClientIP()
}

// ---------------------------------------------------------------------------
// Origin lockdown is enforced at the INGRESS, not here
// ---------------------------------------------------------------------------
//
// An app-level Bunny origin-auth check briefly lived here (07/08-08-2026) and has been
// removed. It duplicated `ingress-origin-auth-enforce`, the Traefik forwardAuth that has
// gated all 11 `apps` Ingresses since 01-08-2026, so it could never observe a request the
// ingress had not already rejected — and it held a SECOND, uncoordinated copy of the shared
// origin-auth token, which a routine central rotation would have desynced into a total
// ingestion outage. See Infra/Kubernetes/workloads/origin-auth/origin-auth-rollout.md.
//
// For any new gate the question is the runbook's: is the service Bunny-fronted? If yes, use
// `ingress-origin-auth-enforce`. Do not reimplement it in an application.

// * IPWiperMiddleware removes IP addresses from the request context.
// * Must run AFTER StoreClientIPMiddleware (which preserves the IP for rate limiting).
func IPWiperMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.RemoteAddr = "0.0.0.0:0"
		c.Request.Header.Del("X-Forwarded-For")
		c.Request.Header.Del("X-Real-IP")
		c.Request.Header.Del("X-Bunny-Client-IP")
		c.Request.Header.Del("X-Origin-Auth")
		c.Next()
	}
}

// * Security headers middleware
func SecurityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// * Security headers
		c.Writer.Header().Set("X-Content-Type-Options", "nosniff")
		c.Writer.Header().Set("X-Frame-Options", "DENY")
		c.Writer.Header().Set("X-XSS-Protection", "1; mode=block")
		c.Writer.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
		// ! CSP is set in main.go with captcha-aware connect-src — do not duplicate here
		c.Writer.Header().Set("Referrer-Policy", "no-referrer")

		// * Privacy headers
		c.Writer.Header().Set("X-Privacy-First", "true")

		c.Next()
	}
}

// * RateLimitMiddleware provides Redis-based rate limiting
// * limitType: "ingestion" (high volume) or "general" (API/dashboard)
func RateLimitMiddleware(rdb *redis.Client, cfg *config.Config, limitType string) gin.HandlerFunc {
	if rdb == nil {
		slog.Warn("redis client not available, rate limiting disabled")
		return func(c *gin.Context) { c.Next() }
	}

	return func(c *gin.Context) {
		var key string
		var limit int
		var window time.Duration = time.Minute

		if limitType == "ingestion" {
			// * High limits for event ingestion (3000 req/min)
			// * Always use IP-based for ingestion to prevent abuse.
			// * IP is HMAC-hashed via privacy.HashIdentifier so the Redis key
			// * is a true pseudonym, never the raw IP or a reversible hash.
			ipHash := privacy.HashIdentifier(getClientIP(c))
			key = "pulse:ratelimit:ingestion:" + ipHash
			limit = 3000
		} else {
			// * General limits for API/Dashboard
			// * For authenticated users, rate limit by user/org (more accurate)
			// * For unauthenticated users, fall back to IP-based rate limiting
			userID, userExists := c.Get("userID")
			orgID, orgExists := c.Get("organizationID")

			if orgExists && orgID != nil && orgID != "" {
				// * Rate limit by organization (shared across team members)
				key = "pulse:ratelimit:org:" + fmt.Sprintf("%v", orgID)
				limit = cfg.RateLimitRequestsPerMin
			} else if userExists && userID != nil && userID != "" {
				// * Rate limit by user (for users without org context)
				key = "pulse:ratelimit:user:" + fmt.Sprintf("%v", userID)
				limit = cfg.RateLimitRequestsPerMin
			} else {
				// * Fall back to IP-based for unauthenticated requests.
				// * HMAC-hashed via privacy.HashIdentifier.
				ipHash := privacy.HashIdentifier(getClientIP(c))
				key = "pulse:ratelimit:general:" + ipHash
				// * Lower limit for unauthenticated requests to prevent abuse
				limit = 300
			}
		}

		// * Atomic increment + expire via Lua script to prevent orphaned keys
		// * If INCR and EXPIRE were separate commands, a crash between them
		// * would leave a key with no TTL, permanently rate-limiting the client.
		result, err := atomicIncrScript.Run(c.Request.Context(), rdb, []string{key}, int(window.Seconds())).Int64()

		if err != nil {
			// * Redis is down — fall back to in-memory rate limiting
			slog.Error("redis error in rate limiter, using in-memory fallback", "error", err)
			if !memFallback.Check(key, limit) {
				retryAfter := int(window.Seconds())
				c.Header("Retry-After", strconv.Itoa(retryAfter))
				apierror.RateLimitExceeded(retryAfter).Abort(c)
				return
			}
			c.Next()
			return
		}

		count := result

		// * Calculate rate limit headers
		remaining := limit - int(count)
		if remaining < 0 {
			remaining = 0
		}
		resetAt := time.Now().Add(window).Unix()
		c.Header("X-RateLimit-Limit", strconv.Itoa(limit))
		c.Header("X-RateLimit-Remaining", strconv.Itoa(remaining))
		c.Header("X-RateLimit-Reset", strconv.FormatInt(resetAt, 10))

		if count > int64(limit) {
			retryAfter := int(window.Seconds())
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			apierror.RateLimitExceeded(retryAfter).Abort(c)
			return
		}

		c.Next()
	}
}

// ContextKeyAuthBearer is set to true when the request authenticated with an
// Authorization: Bearer header rather than the access_token cookie.
//
// Per-app sessions S3: the frontend keeps Pulse's session in host-only cookies
// on pulse.ciphera.net, which never reach this host, and sends the access token
// as a Bearer instead. The two credential shapes have different threat models,
// and two things downstream must know which one they are looking at:
//   - CSRFMiddleware: the double-submit cookie defends an AMBIENT credential
//     (a cookie the browser attaches on its own); a header a page has to set
//     explicitly cannot be attached by a cross-site form or image, so there is
//     nothing to defend and no cookie to compare against.
//   - issueCSRFCookie: minting a csrf_token for a Bearer session writes an apex
//     cookie (Domain=ciphera.net) nobody will read, and re-creates the
//     three-writers-one-name collision the design doc's §3.1 records.
const ContextKeyAuthBearer = "authBearer"

// * AuthMiddleware validates JWT from ciphera-id
// sessionMarkReadTimeout caps the ended-session check, and sessionMarkBackoff is
// how long the check is skipped after Redis failed to answer, so an outage costs
// one request per backoff the timeout instead of every request. Both fail open.
const (
	sessionMarkReadTimeout = 300 * time.Millisecond
	sessionMarkBackoff     = 5 * time.Second
)

// AuthMiddleware verifies a Ciphera ID session token and sets the person's id.
//
// marks is the Redis Ciphera ID records ended sessions in (internal/sessionmark);
// nil turns that check off (no Redis configured).
func AuthMiddleware(cfg *config.Config, marks redis.Cmdable) gin.HandlerFunc {
	// Unix nanoseconds until which the ended-session check is skipped. Per
	// middleware instance, so no state is shared between route groups or tests.
	var marksDownUntil atomic.Int64
	return func(c *gin.Context) {
		tokenString := ""
		viaBearer := false
		authHeader := c.GetHeader("Authorization")

		if authHeader != "" {
			tokenString = strings.Replace(authHeader, "Bearer ", "", 1)
			viaBearer = true
		} else {
			// * Fallback to Cookie
			cookie, err := c.Cookie("access_token")
			if err == nil {
				tokenString = cookie
			}
		}

		if tokenString == "" {
			c.Next() // Allow anonymous access for public endpoints
			return
		}

		// * SEC-7: a staging twin (SESSION_VERIFY=introspect) holds no JWT_SECRET and asks
		// * id-backend instead; verifyByIntrospection keeps every check below.
		if cfg.SessionVerify == "introspect" {
			sub, status, msg := verifyByIntrospection(c.Request.Context(), tokenString, time.Now())
			if status != 0 {
				slog.Warn("session introspection refused", "status", status)
				c.JSON(status, gin.H{"error": msg})
				c.Abort()
				return
			}
			c.Set("userID", sub)
			c.Set(ContextKeyAuthBearer, viaBearer)
			if !viaBearer {
				issueCSRFCookie(c, cfg)
			}
			c.Next()
			return
		}

		// * WithAudience(AudienceSession) requires "aud" to contain "ciphera:pulse" —
		// * missing entirely, or present but naming only another audience (a
		// * share-session cookie, a GSC state, a ciphera:warden token), fails the
		// * same way. Costs nothing against a real ciphera-id session: every access
		// * token it mints carries ["ciphera:id", "ciphera:pulse"] (see jwt_audience.go).
		token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return []byte(cfg.JWTSecret), nil
		}, jwt.WithLeeway(time.Minute), jwt.WithAudience(AudienceSession))

		if err != nil || !token.Valid {
			slog.Warn("token validation failed", "error", err)

			errMsg := "Invalid token"
			if err != nil && strings.Contains(err.Error(), "expired") {
				errMsg = "Token expired"
			}

			c.JSON(http.StatusUnauthorized, gin.H{"error": errMsg})
			c.Abort()
			return
		}

		// * PULSE-94 Phase 7: Ciphera ID stopped minting org_id/role claims in
		// * Phase 6, and ResolveTeam (team_resolution.go) is the only writer of
		// * "organizationID"/"organizationRole" — the ACTIVE team every other
		// * reader in this codebase trusts. This middleware sets only the
		// * person's identity.
		if claims, ok := token.Claims.(jwt.MapClaims); ok {
			if sub, ok := claims["sub"].(string); ok {
				// * 🔴 ENDED SESSIONS (07-11-2026). A signed token outlives its
				// * session by up to 15 minutes: a password change, a sign-out or
				// * an operator's revoke in Ciphera ID stops new tokens and cannot
				// * change one already issued. Ciphera ID marks every such end in
				// * the Redis both services share, and the token is refused here.
				// *
				// * Fail OPEN by ruling: a Redis error, timeout or backoff
				// * accepts the token (the behaviour before marks) and is counted.
				if now := time.Now().UnixNano(); marks != nil && now < marksDownUntil.Load() {
					metrics.SessionMarkErrors.WithLabelValues("read").Inc()
				} else if marks != nil {
					sid, _ := claims["sid"].(string)
					var iat int64
					if v, ok := claims["iat"].(float64); ok {
						iat = int64(v)
					}
					mctx, cancel := context.WithTimeout(c.Request.Context(), sessionMarkReadTimeout)
					ended, merr := sessionmark.Ended(mctx, marks, sub, sid, iat)
					cancel()
					switch {
					case merr != nil:
						metrics.SessionMarkErrors.WithLabelValues("read").Inc()
						marksDownUntil.Store(now + sessionMarkBackoff.Nanoseconds())
					case ended:
						metrics.SessionMarkRefusals.Inc()
						c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token", "code": "session_ended"})
						c.Abort()
						return
					}
				}
				c.Set("userID", sub)
			}
		}

		c.Set(ContextKeyAuthBearer, viaBearer)

		// * Issue CSRF cookie on every COOKIE-authenticated request so JS can
		// * read it and include it as X-CSRF-Token on subsequent mutations. A
		// * Bearer session gets none — see ContextKeyAuthBearer.
		if !viaBearer {
			issueCSRFCookie(c, cfg)
		}

		c.Next()
	}
}

// * RequireAuth middleware requires authentication
func RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		// * Skip authentication check for OPTIONS preflight requests
		// * CORS middleware handles these requests
		if c.Request.Method == "OPTIONS" {
			c.Next()
			return
		}

		userID, exists := c.Get("userID")
		if !exists || userID == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// * The server cannot know whether the reader sees a team on their own or as
// * part of one (PULSE-59 hides the word from someone who works alone), so
// * every one of these sentences has to hold in both states — no container
// * word at all (PULSE-69, ruled option A). Each message lives in ONE
// * place here and every site that used to inline its own copy of the JSON
// * now calls the matching respond* helper, so the wording can only ever
// * drift out of sync with itself, not with any other copy.
const (
	// orgRequiredMessage answers a request with no organization context at
	// all — no org claim on the token.
	orgRequiredMessage = "Sign in again to continue."
	// invalidOrgContextMessage answers a request where an organization claim
	// was present but could not be read as expected (wrong type on the
	// context value, not merely absent).
	invalidOrgContextMessage = "Your session could not be read. Sign in again."
	// roleRequiredMessage covers RequirePermission's backward-compat path,
	// where the caller's JWT predates organization membership rows and
	// carries only a role slug that turned out to be missing or empty.
	roleRequiredMessage = "Your role could not be read. Sign in again."
)

// respondOrgRequired writes the 403 a caller gets when the request carries no
// organization context at all. ORG_REQUIRED is wire contract and unchanged;
// only the human-readable message is shared.
func respondOrgRequired(c *gin.Context) {
	c.JSON(http.StatusForbidden, gin.H{
		"error": orgRequiredMessage,
		"code":  "ORG_REQUIRED",
	})
}

// respondInvalidOrgContext writes the 500 a caller gets when an organization
// claim was present but could not be read as a string.
func respondInvalidOrgContext(c *gin.Context) {
	c.JSON(http.StatusInternalServerError, gin.H{"error": invalidOrgContextMessage})
}

// respondRoleRequired writes the 403 RequirePermission's path-3 branch gives
// a caller whose JWT carries no readable role slug. ROLE_REQUIRED is wire
// contract and unchanged; only the human-readable message is shared.
func respondRoleRequired(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
		"error":   "ROLE_REQUIRED",
		"message": roleRequiredMessage,
	})
}

// * issueCSRFCookie generates and sets a CSRF double-submit cookie if one is not
// * already present. The cookie is intentionally NOT HttpOnly so that JavaScript
// * can read the value and include it in the X-CSRF-Token request header.
func issueCSRFCookie(c *gin.Context, cfg *config.Config) {
	if _, err := c.Cookie("csrf_token"); err == nil {
		return // already set — no need to regenerate
	}

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		slog.Error("failed to generate csrf token", "error", err)
		return
	}
	token := hex.EncodeToString(b)

	secure := cfg.Env != "development"

	// * Scope cookie domain to the frontend host so it works across subdomains
	// * (e.g. pulse.ciphera.net and pulse-api.ciphera.net). Empty string lets the
	// * browser default to the exact origin, which is fine for same-domain setups.
	var cookieDomain string
	if parsed, err := url.Parse(cfg.FrontendURL); err == nil && parsed.Hostname() != "" {
		host := parsed.Hostname()
		// * Only set domain for real hostnames (not localhost/IPs)
		if host != "localhost" && !strings.Contains(host, ":") && strings.Contains(host, ".") {
			// * Use parent domain so cookie is shared across subdomains
			parts := strings.Split(host, ".")
			if len(parts) > 2 {
				cookieDomain = strings.Join(parts[len(parts)-2:], ".")
			} else {
				cookieDomain = host
			}
		}
	}

	http.SetCookie(c.Writer, &http.Cookie{
		Name:     "csrf_token",
		Value:    token,
		Path:     "/",
		Domain:   cookieDomain,
		MaxAge:   86400, // 24h
		Secure:   secure,
		HttpOnly: false, // intentional: JS reads this to send X-CSRF-Token header
		SameSite: http.SameSiteStrictMode,
	})
}

// * CSRFMiddleware enforces the double-submit cookie pattern on state-changing
// * requests. It compares the X-CSRF-Token header against the csrf_token cookie
// * using a constant-time comparison to prevent timing attacks.
// * Safe methods (GET, HEAD, OPTIONS) are skipped.
func CSRFMiddleware() gin.HandlerFunc {
	safeMethods := map[string]bool{
		http.MethodGet:     true,
		http.MethodHead:    true,
		http.MethodOptions: true,
	}

	return func(c *gin.Context) {
		if safeMethods[c.Request.Method] {
			c.Next()
			return
		}

		// * A Bearer-authenticated request carries no ambient credential, so the
		// * double-submit check has nothing to protect and no cookie to read. The
		// * flag is set by AuthMiddleware, which every group mounts ahead of this;
		// * a request that never passed it is treated as cookie-authenticated
		// * and checked in full, which is the safe default.
		if c.GetBool(ContextKeyAuthBearer) {
			c.Next()
			return
		}

		cookieToken, err := c.Cookie("csrf_token")
		if err != nil || cookieToken == "" {
			c.JSON(http.StatusForbidden, gin.H{"error": "CSRF token missing"})
			c.Abort()
			return
		}

		headerToken := c.GetHeader("X-CSRF-Token")
		if headerToken == "" {
			c.JSON(http.StatusForbidden, gin.H{"error": "CSRF token missing"})
			c.Abort()
			return
		}

		if subtle.ConstantTimeCompare([]byte(cookieToken), []byte(headerToken)) != 1 {
			c.JSON(http.StatusForbidden, gin.H{"error": "CSRF token invalid"})
			c.Abort()
			return
		}

		c.Next()
	}
}

// * RequireJSONContentType rejects state-changing requests (POST, PUT, PATCH) that
// * do not declare Content-Type: application/json. This prevents content-type
// * confusion attacks where a browser form or plain-text body is accepted by Gin's
// * JSON binder, potentially amplifying CSRF or injection risks.
// * GET, HEAD, OPTIONS, and DELETE are skipped (no request body expected).
func RequireJSONContentType() gin.HandlerFunc {
	mutationMethods := map[string]bool{
		http.MethodPost:  true,
		http.MethodPut:   true,
		http.MethodPatch: true,
	}

	return func(c *gin.Context) {
		if !mutationMethods[c.Request.Method] {
			c.Next()
			return
		}

		ct := c.GetHeader("Content-Type")
		if !strings.HasPrefix(ct, "application/json") {
			c.JSON(http.StatusUnsupportedMediaType, gin.H{
				"error": "Content-Type must be application/json",
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

// * CacheControlMiddleware sets the Cache-Control of a dashboard read (the stats routes, the share surface,
// * /sites/overview, /sites/:id/data-window): `private, no-cache`. private (F-03): no shared cache (a CDN, a proxy)
// * may store an answer that belongs to one person or team. no-cache: a browser may keep it but asks again before
// * every use.
// *
// * Until 10-12-2026 it sent `private, max-age=N, stale-while-revalidate=2N` with a window per route (5 to 60 s),
// * and the API's edge overwrote every answer's Cache-Control with `public, max-age=0`, so browsers asked again on
// * every read anyway (R92). This keeps that behaviour once the edge stops overwriting the header, without the
// * edge's "public". The routes that must never be stored keep NoCacheMiddleware's no-store.
func CacheControlMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// * Only apply to GET requests
		if c.Request.Method != "GET" {
			c.Next()
			return
		}

		c.Header("Cache-Control", "private, no-cache")
		// * X-Pulse-Team (PULSE-89): the active team now varies a GET's answer
		// * the same way Authorization/Cookie do — a browser or service-worker
		// * cache keyed on the URL alone would answer one team's request with
		// * a stored response from another.
		c.Header("Vary", "Authorization, Cookie, X-Pulse-Team")

		c.Next()
	}
}

// * NoCacheMiddleware prevents caching for sensitive endpoints
func NoCacheMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
		c.Header("Pragma", "no-cache")
		c.Header("Expires", "0")

		c.Next()
	}
}

// * isMachineAuthMode reports a machine credential — an API key or an MCP OAuth
// * grant. BOTH copies of the RBAC fuse below refuse one outright on the
// * session paths (MCP design §4.3): a machine principal resolves through the
// * role path or not at all, and a grant has no role at all. Adding a third
// * machine credential means adding it HERE, once, for both fuses.
func isMachineAuthMode(mode any) bool {
	return mode == AuthModeAPIKey || mode == AuthModeMCPGrant
}

// * HasPermissionInRequest resolves whether the CURRENT request's principal
// * holds perm, using the same three resolution paths as RequirePermission
// * below (context roleID → DB member lookup → legacy slug) but WITHOUT
// * writing a response. It exists for field-conditional checks inside handlers
// * whose route-level permission is coarser: PUT /sites/:id runs under
// * sites.edit, but flipping uptime_enabled additionally requires
// * uptime.manage — a permission that was defined, listed as grantable, and
// * enforced nowhere until 13-08-2026.
// *
// * Differences from the middleware, both deliberate:
// *   - No lazy UpsertOrgMemberBySlug on a member-mirror miss — this helper is
// *     read-only; the slug fallback grants the same built-in authority.
// *   - No site-scope re-check — the route middleware already verified the
// *     :id site for site-scoped roles on this very request.
// * The API-key fuse is kept: a key resolves through the roleID path or not
// * at all (Path 3 would otherwise grant a key its creator's owner slug).
func HasPermissionInRequest(c *gin.Context, db *database.Client, resolver *permissions.Resolver, perm permissions.Permission) (bool, error) {
	ctx := c.Request.Context()

	if roleIDVal, ok := c.Get("roleID"); ok {
		if roleID, ok := roleIDVal.(string); ok && roleID != "" {
			return resolver.HasPermission(ctx, roleID, perm)
		}
	}

	if mode, _ := c.Get(ctxAuthMode); isMachineAuthMode(mode) {
		return false, nil
	}

	orgIDVal, _ := c.Get("organizationID")
	orgID, _ := orgIDVal.(string)
	userIDVal, _ := c.Get("userID")
	userID, _ := userIDVal.(string)
	if orgID != "" && userID != "" {
		if roleID, err := db.GetMemberRoleID(ctx, orgID, userID); err == nil && roleID != "" {
			return resolver.HasPermission(ctx, roleID, perm)
		}
	}

	slugVal, _ := c.Get("organizationRole")
	slug, _ := slugVal.(string)
	switch slug {
	case "owner":
		return true, nil
	case "admin":
		return permissionInList(permissions.DefaultAdminPermissions, perm), nil
	case "member":
		return permissionInList(permissions.DefaultMemberPermissions, perm), nil
	}
	return false, nil
}

func permissionInList(list []permissions.Permission, perm permissions.Permission) bool {
	for _, p := range list {
		if p == perm {
			return true
		}
	}
	return false
}

// * roleChecker is what RequirePermission asks of a role: whether it holds a permission, and whether it is limited to
// * some sites. permissions.Resolver in production.
type roleChecker interface {
	RolePermissions
	IsSiteScoped(ctx context.Context, roleID string) (bool, error)
}

// * RequirePermission returns middleware that checks whether the authenticated
// * principal's role has the specified permission, from the "roleID" context
// * key (UUID) alone.
// *
// * 🔴 PULSE-94 Phase 7 deleted the other two resolution paths this used to
// * carry: a DB lookup with a lazy self-heal (UpsertOrgMemberBySlug — a read
// * request writing an RBAC row), and a fallback that trusted a JWT's
// * "organizationRole" slug with no membership row at all — granting EVERY
// * permission on "owner". Both existed to keep old JWT shapes working; Pulse
// * mints no such tokens any more, and RequireTeam (team_resolution.go),
// * mounted ahead of this on every group that carries it, now GUARANTEES
// * roleID is already set for a session before this middleware ever runs —
// * see its own comment. A machine principal (an API key, an MCP OAuth grant)
// * sets roleID at auth time and resolves through Path 1 or not at all, same
// * as before: the FUSE below is what a key without one is refused by.
func RequirePermission(db *database.Client, resolver roleChecker, perm permissions.Permission) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == "OPTIONS" {
			c.Next()
			return
		}

		ctx := c.Request.Context()

		// Path 1: roleID UUID in context.
		roleIDVal, hasRoleID := c.Get("roleID")
		if hasRoleID {
			roleID, ok := roleIDVal.(string)
			if ok && roleID != "" {
				has, err := resolver.HasPermission(ctx, roleID, perm)
				if err != nil {
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
						"error": "PERMISSION_CHECK_FAILED",
					})
					return
				}
				if !has {
					c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
						"error":    "INSUFFICIENT_PERMISSION",
						"message":  "You do not have permission to perform this action",
						"required": string(perm),
					})
					return
				}
				// Site-scope enforcement. 🔴 A scope that cannot be read refuses (R92, 10-12-2026): until then an error
				// here passed the request as if the role covered every site, which a role limited to some sites does not.
				if siteID := c.Param("id"); siteID != "" {
					scoped, err := resolver.IsSiteScoped(ctx, roleID)
					if err != nil {
						slog.Error("site scope check failed", "error", err, "roleID", roleID)
						c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "SITE_SCOPE_CHECK_FAILED"})
						return
					}
					if scoped {
						granted, err := db.HasSiteGrant(ctx, roleID, siteID)
						if err != nil {
							c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "SITE_SCOPE_CHECK_FAILED"})
							return
						}
						if !granted {
							c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
								"error":   "SITE_ACCESS_DENIED",
								"message": "Your role does not have access to this site",
							})
							return
						}
					}
				}
				c.Next()
				return
			}
		}

		// FUSE — an API-key or MCP-grant principal resolves through Path 1 or
		// not at all; see the doc comment above for why.
		if mode, _ := c.Get(ctxAuthMode); isMachineAuthMode(mode) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error":    "INSUFFICIENT_PERMISSION",
				"message":  "This API key's role does not grant the required permission",
				"required": string(perm),
			})
			return
		}

		// No roleID and not a machine principal: a session reached this
		// middleware without RequireTeam ever resolving a team, which should
		// be unreachable — RequireTeam runs first on every group that mounts
		// this. Refuse rather than silently pass.
		respondRoleRequired(c)
	}
}

// * TieredRateLimitMiddleware provides endpoint-specific rate limiting (Fix 7.1: Inadequate Rate Limiting Granularity)
// * limitTier: "cheap" (1000/min), "standard" (300/min), "expensive" (60/min — see the case below)
// * This protects expensive endpoints (dashboard) from abuse while allowing high-volume cheap endpoints
func TieredRateLimitMiddleware(rdb *redis.Client, cfg *config.Config, limitTier string) gin.HandlerFunc {
	if rdb == nil {
		slog.Warn("redis client not available, tiered rate limiting disabled")
		return func(c *gin.Context) { c.Next() }
	}

	// * Define limits per tier
	var limit int
	var window time.Duration = time.Minute

	switch limitTier {
	case "cheap":
		// * High-volume, low-cost endpoints (e.g., simple GETs)
		limit = 1000
	case "expensive":
		// * Expensive endpoints (dashboard, heavy aggregations, realtime polling)
		// * Rate limit key is per-endpoint, so each path has its own counter.
		// * Realtime polls every 5s (12 req/min); allow headroom for multiple tabs and reloads.
		limit = 60
	case "ai":
		// * Barry (PUL-78): every question sends figures to an outside model and spends credits. Ten a minute per
		// * person is far above a person typing; the monthly allowance is the real limit, this stops a script.
		limit = 10
	case "standard":
		// * Default API endpoints
		limit = 300
	default:
		limit = 300
	}

	return func(c *gin.Context) {
		// * Build rate limit key based on user/org/endpoint
		var key string

		// * Include endpoint path in key for per-endpoint rate limiting
		endpoint := c.Request.URL.Path

		if userID, exists := c.Get("userID"); exists && userID != nil {
			key = fmt.Sprintf("pulse:ratelimit:%s:user:%v:%s", limitTier, userID, endpoint)
		} else if orgID, exists := c.Get("organizationID"); exists && orgID != nil {
			key = fmt.Sprintf("pulse:ratelimit:%s:org:%v:%s", limitTier, orgID, endpoint)
		} else {
			// * Fall back to IP-based for unauthenticated.
			// * HMAC-hashed via privacy.HashIdentifier.
			ipHash := privacy.HashIdentifier(getClientIP(c))
			key = fmt.Sprintf("pulse:ratelimit:%s:ip:%s:%s", limitTier, ipHash, endpoint)
		}

		// * Atomic increment + expire via Lua script (see RateLimitMiddleware for rationale)
		result, err := atomicIncrScript.Run(c.Request.Context(), rdb, []string{key}, int(window.Seconds())).Int64()

		if err != nil {
			// * Redis is down — fall back to in-memory rate limiting
			slog.Error("redis error in tiered rate limiter, using in-memory fallback", "error", err)
			if !memFallback.Check(key, limit) {
				retryAfter := int(window.Seconds())
				c.Header("Retry-After", strconv.Itoa(retryAfter))
				apierror.RateLimitExceeded(retryAfter).
					WithDetails(map[string]interface{}{"tier": limitTier, "limit": limit}).
					Abort(c)
				return
			}
			c.Next()
			return
		}

		count := result

		// * Calculate rate limit headers
		remaining := limit - int(count)
		if remaining < 0 {
			remaining = 0
		}
		resetAt := time.Now().Add(window).Unix()
		c.Header("X-RateLimit-Limit", strconv.Itoa(limit))
		c.Header("X-RateLimit-Remaining", strconv.Itoa(remaining))
		c.Header("X-RateLimit-Reset", strconv.FormatInt(resetAt, 10))

		if count > int64(limit) {
			retryAfter := int(window.Seconds())
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			apierror.RateLimitExceeded(retryAfter).
				WithDetails(map[string]interface{}{"tier": limitTier, "limit": limit}).
				Abort(c)
			return
		}

		c.Next()
	}
}

// lastActiveThrottle throttles the PULSE-84 §4.3 last_active_at write to at
// most once per interval per (organization, user), IN-PROCESS. Two replicas
// each keep their own clock, so the true write rate across the fleet is at
// most 2x the interval, never exactly 1x — accepted by design (§7 build
// note): nothing reads this column yet, so the only cost of undercounting a
// touch is one extra write, and Redis for a value nothing downstream depends
// on would be a second moving part for no observed win. A miss on redeploy
// (the map resets) costs one extra write per session, never a wrong answer.
//
// sync.Map, not a mutex+map: the same shape as internal/permissions.Resolver's
// cache, for the same reason — many readers, rare writers, and no entry is
// ever removed except by the process restarting.
type lastActiveThrottle struct {
	seen     sync.Map // key "orgID:userID" -> time.Time of the last allowed touch
	interval time.Duration
}

func newLastActiveThrottle(interval time.Duration) *lastActiveThrottle {
	return &lastActiveThrottle{interval: interval}
}

// allow reports whether enough time has passed since the last allowed touch
// for this key, and if so records now as the new last-touch time. A race
// between two goroutines on the same key can let both through — the result
// is one extra write, never a lost one, which is the safe side of this
// trade-off.
func (t *lastActiveThrottle) allow(key string, now time.Time) bool {
	if v, ok := t.seen.Load(key); ok {
		if now.Sub(v.(time.Time)) < t.interval {
			return false
		}
	}
	t.seen.Store(key, now)
	return true
}

// lastActiveTouchInterval is the §4.3 rate: at most once per 5 minutes per
// (team, user).
const lastActiveTouchInterval = 5 * time.Minute

var globalLastActiveThrottle = newLastActiveThrottle(lastActiveTouchInterval)

// lastActiveTouchStore is the one method touchLastActiveThrottled needs.
// Narrow on purpose: PULSE-89's ResolveTeam (internal/api/team_resolution.go)
// calls this from behind its own TeamResolutionStore interface, not a
// concrete *database.Client, and Go allows the interface-to-interface
// argument exactly because TeamResolutionStore's method set is a superset of
// this one — *database.Client satisfies both with no changes either way.
type lastActiveTouchStore interface {
	TouchOrgMemberLastActive(ctx context.Context, orgID, userID string) error
}

// touchLastActiveThrottled fires TouchOrgMemberLastActive at most once per
// lastActiveTouchInterval per (orgID, userID), detached from the request so
// it can never block or fail it — the same fire-and-forget shape as
// pushOrgMembershipToIris (iris_membership_push.go), and for the same reason:
// this is a nice-to-have write on the hottest path in the app (ResolveTeam
// runs on every request that needs a team).
func touchLastActiveThrottled(c *gin.Context, db lastActiveTouchStore, orgID, userID string) {
	if !globalLastActiveThrottle.allow(orgID+":"+userID, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
	go func() {
		defer cancel()
		if err := db.TouchOrgMemberLastActive(ctx, orgID, userID); err != nil {
			slog.Warn("touch last_active_at failed", "org_id", orgID, "error", err)
		}
	}()
}
