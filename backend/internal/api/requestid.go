package api

import (
	"log"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/apierror"
	"github.com/gin-gonic/gin"
)

// RequestIDMiddleware adds a unique request ID to each request context
// This ID can be used for tracing errors across logs and responses
func RequestIDMiddleware() gin.HandlerFunc {
	return apierror.RequestIDMiddleware()
}

// * RequestLoggerMiddleware logs every request as
// * `[REQUEST_ID] METHOD PATH?QUERY STATUS DURATION` — the exact line the
// * shared captcha/pkg/errors logger writes, with ONE difference: on the MCP
// * authorization surfaces the query VALUES are redacted (threat model T23,
// * D-TM3). /oauth/authorize's query carries state, code_challenge and
// * redirect_uri; nothing there belongs in a log that Loki keeps for days.
// *
// * It is owned here rather than wrapped because the shared logger captures
// * RawQuery BEFORE c.Next(), so no route-level middleware can redact what it
// * prints. Everywhere else the line is unchanged — the estate-wide logger
// * fix is its own item (PULSE-47). Names are kept, values redacted, by the
// * rule sanitizeLogPath already states: unconditionally, so a parameter
// * added later is covered by default.
func RequestLoggerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		// * A report link's token, an install link's and a WordPress connect request's id are bearer capabilities
		// * (tokenPathRoots): never logged.
		// * The tracker's settings read and the maintenance notice's read name a site in their path: redacted.
		path := redactUptimeNoticePath(redactScriptSettingsPath(redactTokenPath(c.Request.URL.Path)))
		raw := c.Request.URL.RawQuery

		c.Next()

		path += logQueryFor(c.Request.URL.Path, raw)
		log.Printf("[%s] %s %s %d %v",
			apierror.GetRequestID(c),
			c.Request.Method,
			path,
			c.Writer.Status(),
			time.Since(start),
		)
	}
}

// * logQueryFor is what the request log carries of a request's query, with the "?" before it, or "" for none:
// *   - nothing of it for a request that names a token root (namesTokenRoot says why): "?[REDACTED]";
// *   - the parameters' names without their values on the surfaces redactQueryFor names (sanitizeLogPath);
// *   - the query as it was sent everywhere else, as before.
func logQueryFor(urlPath, rawQuery string) string {
	switch {
	case rawQuery == "":
		return ""
	case namesTokenRoot(urlPath, rawQuery):
		return "?" + tokenRouteQueryRedacted
	case redactQueryFor(urlPath):
		return sanitizeLogPath("?" + rawQuery)
	}
	return "?" + rawQuery
}

// * redactQueryFor names the surfaces whose query VALUES never reach a log, while their parameters' names do.
// *
// * The token routes (tokenPathRoots) are not on it, on purpose: logQueryFor decides them before it asks this, and
// * more strictly (none of their query is logged). They stood here too until 04-12-2026, as a second rule that
// * nothing depended on any more: a deliberate fault in it went unnoticed by every test of the log, because the
// * stricter rule had already answered. One rule for them, in one place.
func redactQueryFor(path string) bool {
	// * /api/v1/integrations/: Google's OAuth redirects (Search Console, GA4) carry the one-time
	// * authorization code and the signed state (found in staging's log, 30-09-2026, PULSE-140).
	for _, p := range []string{"/oauth/", "/.well-known/", "/mcp", "/api/v1/connect/", "/api/v1/connected-apps", "/api/v1/integrations/"} {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}
