package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * Context keys for an API-key principal.
// *
// * These are deliberately DISJOINT from the session keys (userID, organizationID,
// * organizationRole). Reusing those would let a key flow into middleware written
// * for a logged-in browser user — which is the single root cause behind every
// * high-severity finding in the API threat model:
// *
// *   - EnsureMembership turns a read request into an organization_members INSERT
// *     that outlives revocation of the key.
// *   - RequirePermission Path 3 grants every permission on slug == "owner".
// *   - verifySiteAccess authorizes on organizationID and never consults the site
// *     grant, so per-site scoping silently becomes org-wide.
// *
// * roleID is the one shared key, and that is intentional: it is the input to
// * RequirePermission's Path 1, which is already wired to the cached resolver and
// * is the only path a key is allowed to take.
const (
	ctxAuthMode = "authMode"
	ctxAPIKey   = "apiKey"
	ctxRoleID   = "roleID"

	// * AuthModeAPIKey marks a request authenticated by an issued credential
	// * rather than a user session.
	AuthModeAPIKey = "api_key"
)

// * Query parameter names that must never carry a credential. A key in a URL ends
// * up in browser history, Referer headers, proxy logs and our own access log —
// * PrivacyLogger redacts values now, but the right answer is to refuse the shape.
var credentialQueryParams = []string{"api_key", "apikey", "key", "token", "access_token"}

// * APIKeyStore is the slice of the database client the key middleware needs.
// * Narrow by design so the middleware is testable without a live Postgres.
type APIKeyStore interface {
	GetAPIKeyByHash(ctx context.Context, keyHash []byte) (*database.APIKey, error)
	TouchAPIKeyLastUsed(ctx context.Context, keyID string) error
}

// * APIKeyFromContext returns the authenticated key for this request.
func APIKeyFromContext(c *gin.Context) (*database.APIKey, bool) {
	v, ok := c.Get(ctxAPIKey)
	if !ok {
		return nil, false
	}
	key, ok := v.(*database.APIKey)
	return key, ok
}

// * unauthorized answers every authentication failure identically.
// *
// * Malformed token, unknown token, revoked key and expired key are all one
// * response. Distinguishing them tells an attacker whether they have the format
// * right, whether a token was ever real, and whether a leaked key has been
// * noticed yet — none of which they should learn from us.
func unauthorized(c *gin.Context) {
	c.Header("WWW-Authenticate", `Bearer realm="pulse"`)
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
		"error": gin.H{
			"type":    "unauthorized",
			"code":    "invalid_api_key",
			"message": "Missing or invalid API key. Pass it as: Authorization: Bearer pulse_sk_live_…",
		},
	})
}

// * APIKeyAuthMiddleware authenticates a request from an Authorization: Bearer
// * credential and establishes an API-key principal.
// *
// * It sets authMode, apiKey and roleID — and never userID, organizationID or
// * organizationRole. See the context-key block above for why that matters.
func APIKeyAuthMiddleware(store APIKeyStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		// * Refuse a credential in the query string outright rather than accepting
		// * it and hoping the log redaction holds.
		for _, param := range credentialQueryParams {
			if c.Query(param) != "" {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
					"error": gin.H{
						"type":    "invalid_request",
						"code":    "credential_in_query_string",
						"message": "API keys must be sent in the Authorization header, never in the URL. A key in a query string leaks into browser history, Referer headers and proxy logs.",
						"param":   param,
					},
				})
				return
			}
		}

		token, ok := bearerToken(c.GetHeader("Authorization"))
		if !ok {
			unauthorized(c)
			return
		}

		// * Structural pre-filter so junk never reaches the database. A token that
		// * parses is still entirely unauthenticated until its digest matches.
		if _, err := apikey.Parse(token); err != nil {
			unauthorized(c)
			return
		}

		key, err := store.GetAPIKeyByHash(c.Request.Context(), apikey.Hash(token))
		if err != nil {
			if err != database.ErrAPIKeyNotFound {
				slog.Error("api key lookup failed", "error", err)
			}
			unauthorized(c)
			return
		}

		if !key.IsLive(time.Now()) {
			// * Worth an operator log line: a request bearing a real, known token
			// * that is revoked or expired is either a stale integration or someone
			// * using a credential that was taken away.
			slog.Warn("api key rejected: not live",
				"api_key_id", key.ID, "organization_id", key.OrganizationID,
				"revoked", key.RevokedAt != nil, "expires_at", key.ExpiresAt)
			unauthorized(c)
			return
		}

		c.Set(ctxAuthMode, AuthModeAPIKey)
		c.Set(ctxAPIKey, key)
		c.Set(ctxRoleID, key.RoleID)

		// * last_used_at is a UI affordance and a leak-triage signal, not an
		// * accounting record — written off the request path so a slow or failing
		// * write can never turn into a failed customer request. Detached context
		// * because the request's own context is cancelled the moment it completes.
		go func(keyID string) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := store.TouchAPIKeyLastUsed(ctx, keyID); err != nil {
				slog.Warn("failed to record api key last_used_at", "api_key_id", keyID, "error", err)
			}
		}(key.ID)

		c.Next()
	}
}

// * bearerToken extracts the credential from an Authorization header.
// * The scheme match is case-insensitive per RFC 7235; the token is not touched.
func bearerToken(header string) (string, bool) {
	const scheme = "bearer "
	if len(header) <= len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return "", false
	}
	token := strings.TrimSpace(header[len(scheme):])
	if token == "" {
		return "", false
	}
	return token, true
}

// * APINoCORSMiddleware makes the key surface unusable from browser JavaScript.
// *
// * The router-wide CORSMiddleware advertises Authorization with
// * Allow-Credentials: true, which is right for the dashboard and wrong here: the
// * first thing customers build with a read API is a public "live visitors" widget,
// * and the key goes into the frontend bundle — then into a CDN asset, the Wayback
// * Machine, and every visitor's devtools. That leak is caused by customer action,
// * so our own secret scanning never sees it.
// *
// * Stripping Access-Control-Allow-Origin means browser JS cannot read the
// * response at all, which is the cheapest possible control. Requests carrying an
// * Origin are rejected outright with an explanation, because failing silently
// * would just produce a confusing CORS error in someone's console.
func APINoCORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// * CORSMiddleware is mounted router-wide and has already run, so these
		// * have to be removed rather than merely not set.
		header := c.Writer.Header()
		for _, h := range []string{
			"Access-Control-Allow-Origin",
			"Access-Control-Allow-Credentials",
			"Access-Control-Allow-Headers",
			"Access-Control-Allow-Methods",
			"Access-Control-Expose-Headers",
			"Access-Control-Max-Age",
		} {
			header.Del(h)
		}

		if c.GetHeader("Origin") != "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
				"error": gin.H{
					"type":    "invalid_request",
					"code":    "browser_origin_not_supported",
					"message": "Pulse API keys are server-side only; use a public dashboard share link for browser widgets.",
				},
			})
			return
		}

		c.Next()
	}
}

// * verifyAPIKeySiteAccess resolves the :id path parameter against the key's scope.
// *
// * Deliberately NOT verifySiteAccess, which authorizes on organizationID and never
// * consults the site grant — routing a key through it would make per-site scoping
// * a silent no-op, returning every site in the org with a 200 and no error to
// * detect. It also falls through to is_public, which would let a key read OTHER
// * tenants' public sites, and holds a bcrypt password compare that would become an
// * oracle at API request rates.
// *
// * Returns 404 rather than 403 on a scope miss: a 403 confirms the site exists.
func verifyAPIKeySiteAccess(c *gin.Context, db SiteAccessStore, siteID string) *database.Site {
	key, ok := APIKeyFromContext(c)
	if !ok {
		unauthorized(c)
		return nil
	}

	// * The decision lives in ResolvePrincipalSite, shared with the MCP tools;
	// * this wrapper only writes REST's existing response bodies unchanged.
	site, perr := ResolvePrincipalSite(c.Request.Context(), db, APIKeyPrincipal(key), siteID)
	switch {
	case perr == nil:
		return site
	case perr == errSiteNotFound:
		notFoundSite(c)
	default:
		c.AbortWithStatusJSON(perr.Status, gin.H{
			"error": gin.H{"type": perr.Type, "code": perr.Code, "message": perr.Message},
		})
	}
	return nil
}

func notFoundSite(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
		"error": gin.H{
			"type":    "not_found",
			"code":    "site_not_found",
			"message": "No such site, or this API key is not scoped to it",
		},
	})
}
