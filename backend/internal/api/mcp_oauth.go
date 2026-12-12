package api

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * The Pulse Analytics MCP authorization server (ruling D1: Pulse is
// * the AS for its own MCP resource; sign-in stays with Ciphera ID through the
// * existing Pulse login). Design an internal note
// * §3; threat model an internal note —
// * the T-numbers below are its rows.
// *
// * Everything here is mounted behind the mcp-disabled kill switch (T24a;
// * MountMCPSurface): engaged, every route in this file is the router's 404.

const (
	mcpPRMPath       = "/.well-known/oauth-protected-resource/mcp"
	mcpPRMRootPath   = "/.well-known/oauth-protected-resource"
	mcpASMetaPath    = "/.well-known/oauth-authorization-server"
	mcpAuthorizePath = "/oauth/authorize"
	mcpTokenPath     = "/oauth/token"
	mcpRegisterPath  = "/oauth/register"
	mcpRevokePath    = "/oauth/revoke"

	mcpAccessTTL   = time.Hour
	mcpRefreshTTL  = 30 * 24 * time.Hour
	mcpCodeTTL     = 120 * time.Second
	mcpPendingTTL  = 10 * time.Minute
	mcpCodeUsedTTL = 10 * time.Minute

	mcpDCRPrefix   = "dcr_"
	mcpMaxState    = 1024
	mcpFormMaxBody = 16 << 10
	mcpDCRMaxBody  = 8 << 10
)

// * mcpLimiter is one fixed-window limit on the unauthenticated surface (T24).
// * Each is created through newMCPLimiter, which REGISTERS it, and
// * warmMCPOAuthMetrics pre-creates the rate_limited cell of every registered
// * limiter: a limiter cannot exist without its metric cell, so the first trip
// * after a restart is visible to an increase() alert (a cell born at 1 is not).
type mcpLimiter struct {
	name   string
	limit  int
	window time.Duration
}

var mcpLimiters []*mcpLimiter

func newMCPLimiter(name string, limit int, window time.Duration) *mcpLimiter {
	l := &mcpLimiter{name: name, limit: limit, window: window}
	mcpLimiters = append(mcpLimiters, l)
	return l
}

var (
	limAuthorize = newMCPLimiter("authorize", 300, time.Minute)
	// * The token endpoint is keyed per client_id AND per IP: every Claude
	// * user reaches it from one /21, so an IP-only limit would throttle all of
	// * them together. That key needs the parsed form, so a request refused
	// * BEFORE client_id is known (not a form, a repeated parameter, no
	// * client_id) spends limTokenMalformed, per IP: well-formed traffic never
	// * touches it, and malformed traffic cannot dodge a limit by being
	// * malformed (M3 review, 24-09-2026).
	limToken          = newMCPLimiter("token", 120, time.Minute)
	limTokenMalformed = newMCPLimiter("token_malformed", 60, time.Minute)
	limRegister       = newMCPLimiter("register", 60, time.Minute)
	limRegisterDay    = newMCPLimiter("register_day", 200, 24*time.Hour)
	limRevoke         = newMCPLimiter("revoke", 120, time.Minute)
)

// * MCPResourceMetadataURL is the protected-resource metadata document the
// * 401 challenge names (RFC 9728, path-suffixed form).
func MCPResourceMetadataURL(baseURL string) string {
	return strings.TrimRight(baseURL, "/") + mcpPRMPath
}

// * MCPOAuth is the authorization server.
type MCPOAuth struct {
	DB    *database.Client
	Redis *redis.Client
	Perms mcpRolePermissions
	// BaseURL is the ISSUER (config MCP_PUBLIC_BASE_URL). Permanent: clients
	// compare it byte for byte on every response, forever (design §3.3).
	BaseURL string
	// FrontendURL is where the consent page lives (config FRONTEND_URL).
	// ⚠️ Not PULSE_APP_URL, which names the API host despite its comment.
	FrontendURL string
	CIMD        *CIMDFetcher
	Now         func() time.Time

	ensured sync.Map // pre-registered clients already written this process
}

// * mcpRolePermissions is the slice of permissions.Resolver the AS uses.
type mcpRolePermissions interface {
	RolePermissions
	IsSiteScoped(ctx context.Context, roleID string) (bool, error)
}

func (o *MCPOAuth) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *MCPOAuth) issuer() string { return strings.TrimRight(o.BaseURL, "/") }

// * MountMCPOAuth registers the unauthenticated half: the two discovery
// * documents and the four OAuth endpoints. The consent and Connected apps
// * routes need the session chain and are mounted beside the API-key routes.
func MountMCPOAuth(r gin.IRoutes, o *MCPOAuth) {
	warmMCPOAuthMetrics()
	r.GET(mcpPRMPath, o.ProtectedResourceMetadata)
	r.GET(mcpPRMRootPath, o.ProtectedResourceMetadata)
	r.GET(mcpASMetaPath, o.AuthorizationServerMetadata)
	// * capture logs what each client sent and what it got back (mcp_capture.go).
	r.GET(mcpAuthorizePath, o.capture("authorize"), o.Authorize)
	// * T21: the token, registration and revocation endpoints answer no
	// * browser — every launch client calls them server-side or natively.
	r.POST(mcpTokenPath, o.capture("token"), oauthNoCORS(), o.Token)
	r.POST(mcpRegisterPath, o.capture("register"), oauthNoCORS(), o.Register)
	r.POST(mcpRevokePath, o.capture("revoke"), oauthNoCORS(), o.Revoke)
}

// * MCPMetadataPath reports the discovery documents, which CORSMiddleware
// * serves to ANY origin without credentials (T21): they are public and
// * credential-free, and a browser-based MCP client must be able to read them.
func MCPMetadataPath(path string) bool {
	return path == mcpPRMPath || path == mcpPRMRootPath || path == mcpASMetaPath
}

// ---------- discovery (RFC 9728, RFC 8414; design §3.3) ----------

func (o *MCPOAuth) ProtectedResourceMetadata(c *gin.Context) {
	c.Header("Cache-Control", "public, max-age=300")
	c.JSON(http.StatusOK, gin.H{
		"resource":                 MCPResourceURL(o.BaseURL),
		"authorization_servers":    []string{o.issuer()},
		"scopes_supported":         []string{MCPScope},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Pulse Analytics",
	})
}

func (o *MCPOAuth) AuthorizationServerMetadata(c *gin.Context) {
	iss := o.issuer()
	c.Header("Cache-Control", "public, max-age=300")
	c.JSON(http.StatusOK, gin.H{
		"issuer":                                     iss,
		"authorization_endpoint":                     iss + mcpAuthorizePath,
		"token_endpoint":                             iss + mcpTokenPath,
		"registration_endpoint":                      iss + mcpRegisterPath,
		"revocation_endpoint":                        iss + mcpRevokePath,
		"response_types_supported":                   []string{"code"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":           []string{"S256"},
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"revocation_endpoint_auth_methods_supported": []string{"none"},
		// * Claude picks CIMD only when this AND "none" are advertised.
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
		"scopes_supported":                               []string{MCPScope},
	})
}

// ---------- errors, limits, helpers ----------

// * oauthJSONError is the RFC 6749 §5.2 error body. The description is fixed
// * text written here, never an internal error string.
func oauthJSONError(c *gin.Context, status int, code, desc string) {
	c.Header("Cache-Control", "no-store")
	c.AbortWithStatusJSON(status, gin.H{"error": code, "error_description": desc})
}

// * oauthNoCORS strips the CORS headers CORSMiddleware already set and
// * refuses any request that carries an Origin (T21).
func oauthNoCORS() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		for _, k := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials",
			"Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Access-Control-Expose-Headers", "Access-Control-Max-Age"} {
			h.Del(k)
		}
		if c.GetHeader("Origin") != "" {
			oauthJSONError(c, http.StatusBadRequest, "invalid_request", "This endpoint is not available to browsers.")
			return
		}
		c.Next()
	}
}

// * allow is a fixed-window limit on the shared Redis (the same atomic
// * INCR+EXPIRE script and in-memory fallback as the tiered limiter), answered
// * in the OAuth error shape with a Retry-After.
func (o *MCPOAuth) allow(c *gin.Context, l *mcpLimiter, key string) bool {
	name, limit, window := l.name, l.limit, l.window
	k := "pulse:ratelimit:mcp:" + name + ":" + key
	n, err := atomicIncrScript.Run(c.Request.Context(), o.Redis, []string{k}, int(window.Seconds())).Int64()
	if err != nil {
		slog.Error("mcp oauth rate limit: redis unavailable, using in-memory fallback", "error", err)
		if memFallback.Check(k, limit) {
			return true
		}
		n = int64(limit) + 1
	}
	if n <= int64(limit) {
		return true
	}
	c.Header("Retry-After", strconv.Itoa(int(window.Seconds())))
	metrics.MCPOAuth.WithLabelValues(name, "rate_limited", "unknown").Inc()
	oauthJSONError(c, http.StatusTooManyRequests, "temporarily_unavailable", "Too many requests. Retry later.")
	return false
}

func ipKey(c *gin.Context) string { return privacy.HashIdentifier(getClientIP(c)) }

var b32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// * randomID is 128 bits of CSPRNG output as 26 lowercase base32 characters —
// * the pending-request handle (T2) and the DCR client id.
func randomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return b32.EncodeToString(b), nil
}

func validRequestID(id string) bool {
	if len(id) != 26 {
		return false
	}
	_, err := b32.DecodeString(id)
	return err == nil
}

func mcpDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func pendingKey(id string) string     { return "pulse:mcp:pending:" + id }
func codeKey(h string) string         { return "pulse:mcp:code:" + h }
func codeUsedKey(h string) string     { return "pulse:mcp:codeused:" + h }
func retryKey(hash []byte) string     { return "pulse:mcp:rtretry:" + hex.EncodeToString(hash) }
func dcrDayKey(ip, day string) string { return "pulse:mcp:dcrday:" + ip + ":" + day }

// * resourceOK accepts an absent resource or the canonical resource URI (a
// * trailing slash tolerated). Anything else is invalid_target (RFC 8707).
func (o *MCPOAuth) resourceOK(values []string) bool {
	canon := MCPResourceURL(o.BaseURL)
	for _, v := range values {
		if v != canon && v != canon+"/" {
			return false
		}
	}
	return true
}

// * validPKCEChallenge: S256 is base64url(SHA-256(verifier)), always 43
// * characters (RFC 7636 §4.2).
func validPKCEChallenge(ch string) bool {
	if len(ch) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(ch)
	return err == nil
}

// * validPKCEVerifier: 43–128 unreserved characters (RFC 7636 §4.1).
func validPKCEVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' || r == '~') {
			return false
		}
	}
	return true
}

func pkceMatches(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// * redirectWith builds the redirect back to the client with params merged
// * into the registered redirect URI's own query. iss is added by every caller
// * (T14): it is built HERE, server-side, so no frontend path can drop it.
func redirectWith(redirectURI string, params map[string]string) (string, error) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// * singleValued refuses a request that repeats an OAuth parameter (RFC 6749
// * §3.1: "parameters MUST NOT be included more than once").
func singleValued(v url.Values, keys ...string) bool {
	for _, k := range keys {
		if len(v[k]) > 1 {
			return false
		}
	}
	return true
}

func mcpOAuthMetric(endpoint, outcome, kind string) {
	metrics.MCPOAuth.WithLabelValues(endpoint, outcome, kind).Inc()
}

func warmMCPOAuthMetrics() {
	endpoints := map[string][]string{
		"authorize":     {"ok", "invalid_request", "invalid_client", "unsupported_response_type", "invalid_target", "server_error", "rate_limited"},
		"approve":       {"ok", "invalid_request", "not_found", "forbidden", "limit_reached", "server_error"},
		"deny":          {"ok", "not_found"},
		"token_code":    {"ok", "invalid_request", "invalid_grant", "code_replay", "limit_reached", "server_error", "rate_limited"},
		"token_refresh": {"ok", "retry", "invalid_request", "invalid_grant", "refresh_reuse", "permission_lost", "server_error", "rate_limited"},
		"register":      {"ok", "invalid_client_metadata", "invalid_redirect_uri", "reserved_name", "server_error", "rate_limited"},
		"revoke":        {"ok", "noop", "invalid_request", "server_error", "rate_limited"},
	}
	// * Every registered limiter's rate_limited cell (allow() labels it
	// * client_kind "unknown": it runs before the client is resolved).
	for _, l := range mcpLimiters {
		metrics.MCPOAuth.WithLabelValues(l.name, "rate_limited", "unknown")
	}
	for ep, outcomes := range endpoints {
		for _, oc := range outcomes {
			for _, kind := range []string{database.MCPClientCIMD, database.MCPClientDCR, database.MCPClientPreregistered, "unknown"} {
				metrics.MCPOAuth.WithLabelValues(ep, oc, kind)
			}
		}
	}
	// * Every allowlisted host, read from the allowlist itself: a literal list
	// * here once missed vscode.dev (added in #701), leaving VS Code's first
	// * failed fetch invisible to an increase() rule (PULSE-53).
	hosts := []string{"refused"}
	for h := range mcpCIMDHosts {
		hosts = append(hosts, h)
	}
	for _, host := range hosts {
		for _, oc := range []string{"ok", "refused", "unreachable", "invalid", "not_json", "too_large", "status_3xx", "status_4xx", "status_5xx"} {
			metrics.MCPCIMDFetch.WithLabelValues(host, oc)
		}
	}
	for _, r := range []string{database.MCPRevokedByUser, database.MCPRevokedByClient, database.MCPRevokedMemberRemoved,
		database.MCPRevokedPermissionLost, database.MCPRevokedSitesDeleted, database.MCPRevokedRefreshReuse,
		database.MCPRevokedCodeReplay, database.MCPRevokedReplaced, database.MCPRevokedByOperator} {
		metrics.MCPGrantRevocations.WithLabelValues(r)
	}
}

// ---------- clients ----------

var errMCPUnknownClient = errors.New("unknown mcp client")

// * resolveClient finds a client by id: pre-registered (code), CIMD (fetched
// * or a still-fresh cached copy), or DCR (a stored registration).
func (o *MCPOAuth) resolveClient(ctx context.Context, id string) (*database.MCPClient, error) {
	if pc, ok := mcpPreregisteredClients[id]; ok {
		c := pc
		if _, done := o.ensured.Load(id); !done {
			// * The row exists only so grants can reference it; the code is
			// * the definition, rewritten on each process's first use.
			if err := o.DB.UpsertMCPClient(ctx, &c); err != nil {
				return nil, err
			}
			o.ensured.Store(id, true)
		}
		return &c, nil
	}
	if cimdClientURL(id) {
		cached, err := o.DB.GetMCPClient(ctx, id)
		if err != nil && !errors.Is(err, database.ErrMCPClientNotFound) {
			return nil, err
		}
		if err == nil && cached.Kind == database.MCPClientCIMD && cached.CacheUntil != nil && o.now().Before(*cached.CacheUntil) {
			return cached, nil
		}
		if o.CIMD == nil {
			return nil, errMCPUnknownClient
		}
		fresh, err := o.CIMD.Fetch(ctx, id)
		if err != nil {
			slog.Warn("mcp: client metadata document refused", "host", mustHost(id), "error", err)
			return nil, errMCPUnknownClient
		}
		if err := o.DB.UpsertMCPClient(ctx, fresh); err != nil {
			return nil, err
		}
		return fresh, nil
	}
	if strings.HasPrefix(id, mcpDCRPrefix) && validRequestID(strings.TrimPrefix(id, mcpDCRPrefix)) {
		c, err := o.DB.GetMCPClient(ctx, id)
		if errors.Is(err, database.ErrMCPClientNotFound) {
			return nil, errMCPUnknownClient
		}
		if err != nil {
			return nil, err
		}
		if c.Kind != database.MCPClientDCR {
			return nil, errMCPUnknownClient
		}
		return c, nil
	}
	return nil, errMCPUnknownClient
}

// ---------- /oauth/authorize ----------

// * mcpPending is a request between /oauth/authorize and the consent page's
// * approve/deny: in Redis for 10 minutes, bound to NOBODY until approved (T2).
type mcpPending struct {
	ClientID       string    `json:"client_id"`
	ClientKind     string    `json:"client_kind"`
	ClientName     string    `json:"client_name"`
	ClientVerified bool      `json:"client_verified"`
	LoopbackOnly   bool      `json:"loopback_only"`
	RedirectURI    string    `json:"redirect_uri"`
	State          string    `json:"state"`
	CodeChallenge  string    `json:"code_challenge"`
	CreatedAt      time.Time `json:"created_at"`
}

// * Authorize validates the client and the exact redirect, requires PKCE S256,
// * stores the pending request and sends the browser to the consent page.
// * Errors BEFORE the redirect is validated are JSON here and never redirect
// * (T6); errors after it go back to the client with state and iss (T14).
func (o *MCPOAuth) Authorize(c *gin.Context) {
	ctx := c.Request.Context()
	q := c.Request.URL.Query()
	kind := "unknown"
	fail := func(status int, code, desc string) {
		mcpOAuthMetric("authorize", code, kind)
		oauthJSONError(c, status, code, desc)
	}
	if !o.allow(c, limAuthorize, ipKey(c)) {
		return
	}
	if !singleValued(q, "client_id", "redirect_uri", "response_type", "code_challenge", "code_challenge_method", "state", "scope") {
		fail(http.StatusBadRequest, "invalid_request", "A parameter was sent more than once.")
		return
	}
	clientID, redirectURI, state := q.Get("client_id"), q.Get("redirect_uri"), q.Get("state")
	if clientID == "" {
		fail(http.StatusBadRequest, "invalid_request", "client_id is required.")
		return
	}
	client, err := o.resolveClient(ctx, clientID)
	if errors.Is(err, errMCPUnknownClient) {
		fail(http.StatusBadRequest, "invalid_client", "Unknown client, or its metadata could not be verified.")
		return
	}
	if err != nil {
		slog.Error("mcp: resolve client failed", "error", err)
		fail(http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	kind = client.Kind
	if redirectURI == "" || !redirectAllowed(client.RedirectURIs, redirectURI) {
		fail(http.StatusBadRequest, "invalid_request", "redirect_uri is not registered for this client.")
		return
	}
	back := func(code, desc string) {
		mcpOAuthMetric("authorize", code, kind)
		to, err := redirectWith(redirectURI, map[string]string{"error": code, "error_description": desc, "state": state, "iss": o.issuer()})
		if err != nil {
			oauthJSONError(c, http.StatusBadRequest, "invalid_request", "redirect_uri is not a valid URL.")
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Redirect(http.StatusFound, to)
	}
	// * After the redirect is validated, EVERY error goes back to the client
	// * with its exact state and iss (RFC 6749 §4.1.2.1, RFC 9207) — an oversized
	// * state too. mcpMaxState bounds what the pending request STORES; echoing it
	// * in this immediate redirect stores nothing (M3 review, 24-09-2026).
	if len(state) > mcpMaxState {
		back("invalid_request", "state is too long.")
		return
	}
	if q.Get("response_type") != "code" {
		back("unsupported_response_type", "Only response_type=code is supported.")
		return
	}
	if q.Get("code_challenge_method") != "S256" || !validPKCEChallenge(q.Get("code_challenge")) {
		back("invalid_request", "PKCE with code_challenge_method=S256 is required.")
		return
	}
	if !o.resourceOK(q["resource"]) {
		back("invalid_target", "resource must be "+MCPResourceURL(o.BaseURL)+".")
		return
	}
	// * scope: there is one, pulse:read, and every grant carries it. Anything
	// * else requested is ignored rather than refused (RFC 6749 §3.3 lets the
	// * AS narrow), so a client that also asks for, say, offline_access still
	// * connects; the token response states the scope actually granted.

	id, err := randomID()
	if err != nil {
		back("server_error", "Something went wrong on our side. Try again.")
		return
	}
	p := mcpPending{ClientID: client.ClientID, ClientKind: client.Kind, ClientName: client.ClientName,
		ClientVerified: client.Verified, LoopbackOnly: allLoopback(client.RedirectURIs), RedirectURI: redirectURI,
		State: state, CodeChallenge: q.Get("code_challenge"), CreatedAt: o.now().UTC()}
	raw, _ := json.Marshal(p)
	if err := o.Redis.Set(ctx, pendingKey(id), raw, mcpPendingTTL).Err(); err != nil {
		slog.Error("mcp: store pending authorization failed", "error", err)
		back("temporarily_unavailable", "Pulse Analytics is temporarily unavailable. Try again shortly.")
		return
	}
	mcpOAuthMetric("authorize", "ok", kind)
	c.Header("Cache-Control", "no-store")
	c.Redirect(http.StatusFound, strings.TrimRight(o.FrontendURL, "/")+"/connect?request="+id)
}

// ---------- /oauth/token ----------

// * mcpCode is what an authorization code stands for: in Redis for 120 s,
// * consumed with GETDEL (T8).
type mcpCode struct {
	ClientID       string   `json:"client_id"`
	ClientKind     string   `json:"client_kind"`
	ClientName     string   `json:"client_name"`
	ClientVerified bool     `json:"client_verified"`
	RedirectURI    string   `json:"redirect_uri"`
	CodeChallenge  string   `json:"code_challenge"`
	OrgID          string   `json:"org_id"`
	UserID         string   `json:"user_id"`
	AllSites       bool     `json:"all_sites"`
	SiteIDs        []string `json:"site_ids"`
}

type mcpTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// * mcpIssued is a freshly minted pair, plaintext and hashes.
type mcpIssued struct {
	Access, Refresh string
	Pair            database.MCPTokenPair
}

func mintMCPPair(now time.Time) (*mcpIssued, error) {
	at, ah, err := apikey.GenerateMCP(apikey.PrefixMCPAccess)
	if err != nil {
		return nil, err
	}
	rt, rh, err := apikey.GenerateMCP(apikey.PrefixMCPRefresh)
	if err != nil {
		return nil, err
	}
	return &mcpIssued{Access: at, Refresh: rt, Pair: database.MCPTokenPair{
		AccessHash: ah, AccessExpiresAt: now.Add(mcpAccessTTL),
		RefreshHash: rh, RefreshExpiresAt: now.Add(mcpRefreshTTL)}}, nil
}

func (o *MCPOAuth) writeTokens(c *gin.Context, access, refresh string, accessExpires time.Time) {
	exp := int(accessExpires.Sub(o.now()).Seconds())
	if exp < 1 {
		exp = 1
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.JSON(http.StatusOK, mcpTokenResponse{AccessToken: access, TokenType: "Bearer", ExpiresIn: exp,
		RefreshToken: refresh, Scope: MCPScope})
}

// * parseOAuthForm reads an application/x-www-form-urlencoded body, bounded.
// * On failure it returns the error description and writes NOTHING: the caller
// * decides which limiter the refusal spends before answering it.
func parseOAuthForm(c *gin.Context) (url.Values, string) {
	mt, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" {
		return nil, "Send the request as application/x-www-form-urlencoded."
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, mcpFormMaxBody)
	if err := c.Request.ParseForm(); err != nil {
		return nil, "The request body could not be read."
	}
	return c.Request.PostForm, ""
}

// * Token exchanges a code or a refresh token. Public clients only
// * (token_endpoint_auth_method none): the client is identified by client_id
// * and proves possession through PKCE (codes) or rotation (refresh).
func (o *MCPOAuth) Token(c *gin.Context) {
	// * Refused before client_id is known: spends the per-IP malformed limit.
	malformed := func(desc string) {
		if o.allow(c, limTokenMalformed, ipKey(c)) {
			oauthJSONError(c, http.StatusBadRequest, "invalid_request", desc)
		}
	}
	f, bad := parseOAuthForm(c)
	if bad != "" {
		malformed(bad)
		return
	}
	if !singleValued(f, "grant_type", "code", "code_verifier", "redirect_uri", "client_id", "refresh_token") {
		malformed("A parameter was sent more than once.")
		return
	}
	clientID := f.Get("client_id")
	if clientID == "" {
		malformed("client_id is required.")
		return
	}
	if !o.allow(c, limToken, mcpDigest(clientID)[:16]+":"+ipKey(c)) {
		return
	}
	if !o.resourceOK(f["resource"]) {
		oauthJSONError(c, http.StatusBadRequest, "invalid_target", "resource must be "+MCPResourceURL(o.BaseURL)+".")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		o.tokenFromCode(c, f, clientID)
	case "refresh_token":
		o.tokenFromRefresh(c, f, clientID)
	default:
		oauthJSONError(c, http.StatusBadRequest, "unsupported_grant_type", "Use authorization_code or refresh_token.")
	}
}

func (o *MCPOAuth) tokenFromCode(c *gin.Context, f url.Values, clientID string) {
	ctx := c.Request.Context()
	code, verifier, redirectURI := f.Get("code"), f.Get("code_verifier"), f.Get("redirect_uri")
	if code == "" || verifier == "" || redirectURI == "" {
		mcpOAuthMetric("token_code", "invalid_request", "unknown")
		oauthJSONError(c, http.StatusBadRequest, "invalid_request", "code, code_verifier and redirect_uri are required.")
		return
	}
	invalid := func(outcome, kind string) {
		mcpOAuthMetric("token_code", outcome, kind)
		oauthJSONError(c, http.StatusBadRequest, "invalid_grant", "The authorization code is invalid, expired or already used.")
	}
	if apikey.ParseMCP(code, apikey.PrefixMCPCode) != nil {
		invalid("invalid_grant", "unknown")
		return
	}
	h := mcpDigest(code)
	// * GETDEL BEFORE the verifier is compared (T8, D-TM6): a code grants
	// * exactly one verifier guess. Checking first would allow a guess per
	// * request until the code expired.
	raw, err := o.Redis.GetDel(ctx, codeKey(h)).Bytes()
	if errors.Is(err, redis.Nil) {
		o.revokeReplayedCode(ctx, h)
		invalid("invalid_grant", "unknown")
		return
	}
	if err != nil {
		slog.Error("mcp: code lookup failed", "error", err)
		mcpOAuthMetric("token_code", "server_error", "unknown")
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	var cd mcpCode
	if err := json.Unmarshal(raw, &cd); err != nil {
		invalid("invalid_grant", "unknown")
		return
	}
	// * The code is bound to the client, the exact redirect, and the PKCE
	// * challenge (T7); resource was checked in Token.
	if cd.ClientID != clientID || cd.RedirectURI != redirectURI || !validPKCEVerifier(verifier) || !pkceMatches(verifier, cd.CodeChallenge) {
		invalid("invalid_grant", cd.ClientKind)
		return
	}

	// * The approver may have lost access in the seconds since approving.
	probe := &database.MCPGrant{OrganizationID: cd.OrgID, UserID: cd.UserID}
	ok, _, err := grantStillAuthorised(ctx, o.DB, o.Perms, probe)
	if err != nil {
		slog.Error("mcp: authorisation re-check at code redemption failed", "error", err)
		mcpOAuthMetric("token_code", "server_error", cd.ClientKind)
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	if !ok {
		invalid("invalid_grant", cd.ClientKind)
		return
	}
	// * …and a chosen site may have been deleted since.
	sites := []string{}
	if !cd.AllSites {
		for _, id := range cd.SiteIDs {
			if s, err := o.DB.GetSiteByID(ctx, id); err == nil && s != nil && s.DeletedAt == nil &&
				s.OrganizationID != nil && *s.OrganizationID == cd.OrgID {
				sites = append(sites, id)
			}
		}
		if len(sites) == 0 {
			invalid("invalid_grant", cd.ClientKind)
			return
		}
	}

	now := o.now()
	iss, err := mintMCPPair(now)
	if err != nil {
		mcpOAuthMetric("token_code", "server_error", cd.ClientKind)
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	g, replaced, err := o.DB.CreateMCPGrant(ctx, &database.MCPGrant{
		OrganizationID: cd.OrgID, UserID: cd.UserID, ClientID: cd.ClientID, ClientName: cd.ClientName,
		ClientVerified: cd.ClientVerified, RedirectURI: cd.RedirectURI, ScopeAllSites: cd.AllSites, SiteIDs: sites,
	}, iss.Pair, plans.MaxMCPConnectionsPerMember)
	if errors.Is(err, database.ErrMCPConnectionLimit) {
		// * Only a race reaches this: approve refused a person already at the
		// * bound, so here another app of theirs was redeemed in between. The
		// * code is spent; the client starts again once one is disconnected.
		mcpOAuthMetric("token_code", "limit_reached", cd.ClientKind)
		oauthJSONError(c, http.StatusBadRequest, "invalid_grant", mcpConnectionLimitMessage)
		return
	}
	if err != nil {
		slog.Error("mcp: create grant failed", "error", err)
		mcpOAuthMetric("token_code", "server_error", cd.ClientKind)
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	// * The consumed-code marker makes a second redemption recognisable after
	// * the code itself is gone, so it can revoke what the first one produced.
	if err := o.Redis.Set(ctx, codeUsedKey(h), g.ID, mcpCodeUsedTTL).Err(); err != nil {
		slog.Warn("mcp: consumed-code marker not written", "error", err)
	}
	actor := cd.UserID
	auditGrant(ctx, o.DB, g, "mcp_connection_created", &actor, nil)
	for _, id := range replaced {
		auditGrant(ctx, o.DB, &database.MCPGrant{ID: id, OrganizationID: g.OrganizationID, UserID: g.UserID,
			ClientName: g.ClientName, ClientVerified: g.ClientVerified}, "mcp_connection_revoked", &actor,
			map[string]any{"reason": database.MCPRevokedReplaced, "replaced_by": g.ID})
		metrics.MCPGrantRevocations.WithLabelValues(database.MCPRevokedReplaced).Inc()
	}
	mcpOAuthMetric("token_code", "ok", cd.ClientKind)
	o.writeTokens(c, iss.Access, iss.Refresh, iss.Pair.AccessExpiresAt)
}

// * revokeReplayedCode: a second redemption of a code revokes the grant the
// * first produced, and every token issued from it (RFC 9700 §4.2.4; T8).
func (o *MCPOAuth) revokeReplayedCode(ctx context.Context, h string) {
	gid, err := o.Redis.Get(ctx, codeUsedKey(h)).Result()
	if err != nil || gid == "" {
		return
	}
	if _, err := revokeGrantAndAudit(ctx, o.DB, "", gid, database.MCPRevokedCodeReplay, nil); err != nil &&
		!errors.Is(err, database.ErrMCPGrantNotFound) {
		slog.Error("mcp: revoke on code replay failed", "error", err, "connection_id", gid)
	}
	mcpOAuthMetric("token_code", "code_replay", "unknown")
}

func (o *MCPOAuth) tokenFromRefresh(c *gin.Context, f url.Values, clientID string) {
	ctx := c.Request.Context()
	rt := f.Get("refresh_token")
	invalid := func(outcome string) {
		mcpOAuthMetric("token_refresh", outcome, "unknown")
		oauthJSONError(c, http.StatusBadRequest, "invalid_grant", "The refresh token is invalid, expired or revoked. Connect again.")
	}
	serverError := func(err error) {
		slog.Error("mcp: refresh failed", "error", err)
		mcpOAuthMetric("token_refresh", "server_error", "unknown")
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
	}
	if rt == "" {
		mcpOAuthMetric("token_refresh", "invalid_request", "unknown")
		oauthJSONError(c, http.StatusBadRequest, "invalid_request", "refresh_token is required.")
		return
	}
	if apikey.ParseMCP(rt, apikey.PrefixMCPRefresh) != nil {
		invalid("invalid_grant")
		return
	}
	hash := apikey.Hash(rt)

	// * Every refresh re-checks membership and integrations.manage (design
	// * §3.8, T16) — before the rotation, so a lost permission revokes the
	// * connection instead of extending it.
	g, kind, err := o.DB.GetMCPGrantByTokenHash(ctx, hash)
	if errors.Is(err, database.ErrMCPTokenNotFound) {
		invalid("invalid_grant")
		return
	}
	if err != nil {
		serverError(err)
		return
	}
	if kind == database.MCPTokenRefresh && g.ClientID == clientID && g.RevokedAt == nil {
		ok, reason, err := grantStillAuthorised(ctx, o.DB, o.Perms, g)
		if err != nil {
			serverError(err)
			return
		}
		if !ok {
			if _, err := revokeGrantAndAudit(ctx, o.DB, g.OrganizationID, g.ID, reason, nil); err != nil &&
				!errors.Is(err, database.ErrMCPGrantNotFound) {
				slog.Error("mcp: revoke on lost authorisation failed", "error", err)
			}
			invalid("permission_lost")
			return
		}
	}

	now := o.now()
	next, err := mintMCPPair(now)
	if err != nil {
		serverError(err)
		return
	}
	res, err := o.DB.RotateMCPRefreshToken(ctx, hash, clientID, now, next.Pair, func(*database.MCPGrant) {
		o.storeRetry(ctx, hash, rt, next)
	})
	if err != nil {
		serverError(err)
		return
	}
	switch res.Outcome {
	case database.MCPRefreshRotated:
		mcpOAuthMetric("token_refresh", "ok", "unknown")
		o.writeTokens(c, next.Access, next.Refresh, next.Pair.AccessExpiresAt)
	case database.MCPRefreshRetry:
		// * A benign retry (T9a): answer with the SAME pair the rotation
		// * issued, so whichever response the client keeps is usable.
		if cached, ok := o.loadRetry(ctx, hash, rt); ok {
			mcpOAuthMetric("token_refresh", "retry", "unknown")
			o.writeTokens(c, cached.Access, cached.Refresh, cached.AccessExpiresAt)
			return
		}
		// * The retry cache is gone (Redis restarted): retire the unused
		// * successor and issue a new pair instead (D-TM11's fallback).
		alt, err := mintMCPPair(now)
		if err != nil {
			serverError(err)
			return
		}
		ok, err := o.DB.SupersedeMCPRefreshSuccessor(ctx, hash, now, alt.Pair)
		if err != nil {
			serverError(err)
			return
		}
		if !ok {
			invalid("invalid_grant")
			return
		}
		o.storeRetry(ctx, hash, rt, alt)
		mcpOAuthMetric("token_refresh", "retry", "unknown")
		o.writeTokens(c, alt.Access, alt.Refresh, alt.Pair.AccessExpiresAt)
	case database.MCPRefreshReuse:
		auditGrant(ctx, o.DB, res.Grant, "mcp_connection_revoked", nil, map[string]any{"reason": database.MCPRevokedRefreshReuse})
		metrics.MCPGrantRevocations.WithLabelValues(database.MCPRevokedRefreshReuse).Inc()
		invalid("refresh_reuse")
	default:
		invalid("invalid_grant")
	}
}

// ---------- the benign-retry cache (T9a, D-TM11) ----------

// * The rotation's new pair is kept for the retry window so a retry is
// * answered with the SAME tokens — encrypted under a key derived from the
// * PRESENTED refresh token, which is stored nowhere (only its SHA-256 is).
// * Redis alone therefore holds nothing usable: to read the pair you must
// * already hold the token it replaced. AAD binds the blob to its key.

type mcpRetryPair struct {
	Access          string    `json:"a"`
	Refresh         string    `json:"r"`
	AccessExpiresAt time.Time `json:"e"`
}

func retryAEAD(presented string) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, []byte(presented))
	mac.Write([]byte("pulse-mcp-refresh-retry-v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (o *MCPOAuth) storeRetry(ctx context.Context, hash []byte, presented string, iss *mcpIssued) {
	aead, err := retryAEAD(presented)
	if err != nil {
		return
	}
	plain, _ := json.Marshal(mcpRetryPair{Access: iss.Access, Refresh: iss.Refresh, AccessExpiresAt: iss.Pair.AccessExpiresAt})
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return
	}
	blob := aead.Seal(nonce, nonce, plain, hash)
	if err := o.Redis.Set(ctx, retryKey(hash), blob, database.MCPRefreshRetryWindow+5*time.Second).Err(); err != nil {
		slog.Warn("mcp: refresh retry cache not written", "error", err)
	}
}

func (o *MCPOAuth) loadRetry(ctx context.Context, hash []byte, presented string) (*mcpRetryPair, bool) {
	blob, err := o.Redis.Get(ctx, retryKey(hash)).Bytes()
	if err != nil {
		return nil, false
	}
	aead, err := retryAEAD(presented)
	if err != nil || len(blob) < aead.NonceSize() {
		return nil, false
	}
	plain, err := aead.Open(nil, blob[:aead.NonceSize()], blob[aead.NonceSize():], hash)
	if err != nil {
		return nil, false
	}
	var p mcpRetryPair
	if json.Unmarshal(plain, &p) != nil {
		return nil, false
	}
	return &p, true
}

// ---------- /oauth/register (constrained DCR, design §3.4) ----------

type mcpDCRRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

// * Register accepts PUBLIC clients only, with https or loopback redirects,
// * a bounded name that may not impersonate a verified or reserved one (T1,
// * D-TM5), per-IP limits per minute and per day, and no logo or JWKS
// * fetched. DCR is deprecated in MCP 2026-07-28 in favour of CIMD; it exists
// * here for VS Code, Copilot Studio and Le Chat, which require it.
func (o *MCPOAuth) Register(c *gin.Context) {
	ctx := c.Request.Context()
	c.Header("Cache-Control", "no-store")
	reject := func(outcome, code, desc string) {
		mcpOAuthMetric("register", outcome, database.MCPClientDCR)
		oauthJSONError(c, http.StatusBadRequest, code, desc)
	}
	if !o.allow(c, limRegister, ipKey(c)) {
		return
	}
	day := o.now().UTC().Format("20060102")
	if !o.allow(c, limRegisterDay, day+":"+ipKey(c)) {
		return
	}
	if mt, _, err := mime.ParseMediaType(c.GetHeader("Content-Type")); err != nil || mt != "application/json" {
		reject("invalid_client_metadata", "invalid_client_metadata", "Send the registration as application/json.")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, mcpDCRMaxBody)
	var req mcpDCRRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		reject("invalid_client_metadata", "invalid_client_metadata", "The registration is not valid JSON.")
		return
	}
	if req.TokenEndpointAuthMethod != "" && req.TokenEndpointAuthMethod != "none" {
		reject("invalid_client_metadata", "invalid_client_metadata", "Only public clients (token_endpoint_auth_method none) can register.")
		return
	}
	grants := req.GrantTypes
	if len(grants) == 0 {
		grants = []string{"authorization_code", "refresh_token"}
	}
	for _, g := range grants {
		if g != "authorization_code" && g != "refresh_token" {
			reject("invalid_client_metadata", "invalid_client_metadata", "grant_types may contain only authorization_code and refresh_token.")
			return
		}
	}
	for _, r := range req.ResponseTypes {
		if r != "code" {
			reject("invalid_client_metadata", "invalid_client_metadata", "response_types may contain only code.")
			return
		}
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > mcpDCRMaxRedirects {
		reject("invalid_redirect_uri", "invalid_redirect_uri", fmt.Sprintf("Register between 1 and %d redirect URIs.", mcpDCRMaxRedirects))
		return
	}
	for _, r := range req.RedirectURIs {
		if _, ok := validRedirectURI(r); !ok {
			reject("invalid_redirect_uri", "invalid_redirect_uri", "Redirect URIs must be https, or http on 127.0.0.1, [::1] or localhost, with no fragment.")
			return
		}
	}
	name := cleanClientName(req.ClientName)
	if name == "" {
		name = "Unnamed app"
	}
	if ok, _ := reservedNameAllowed(name, req.RedirectURIs); !ok {
		reject("reserved_name", "invalid_client_metadata", "That client_name is reserved. Choose a name that is not another product's.")
		return
	}

	rid, err := randomID()
	if err != nil {
		mcpOAuthMetric("register", "server_error", database.MCPClientDCR)
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	client := &database.MCPClient{ClientID: mcpDCRPrefix + rid, Kind: database.MCPClientDCR, ClientName: name,
		RedirectURIs: req.RedirectURIs, Verified: false}
	if err := o.DB.CreateMCPClient(ctx, client); err != nil {
		slog.Error("mcp: dcr insert failed", "error", err)
		mcpOAuthMetric("register", "server_error", database.MCPClientDCR)
		oauthJSONError(c, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again.")
		return
	}
	mcpOAuthMetric("register", "ok", database.MCPClientDCR)
	// * RFC 7591 §3.2.1: every registered value, including the ones the AS
	// * chose (the id, the cleaned name, the defaulted grant types).
	c.JSON(http.StatusCreated, gin.H{
		"client_id":                  client.ClientID,
		"client_id_issued_at":        o.now().Unix(),
		"client_name":                name,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                grants,
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// ---------- /oauth/revoke (RFC 7009) ----------

// * Revoke ends the connection a token belongs to — access or refresh, for a
// * public client revoking IS disconnecting (T12, D-TM7), so the live access
// * token dies with it. The token must belong to the calling client; an
// * unknown or foreign token answers 200 and changes nothing (RFC 7009 §2.2).
func (o *MCPOAuth) Revoke(c *gin.Context) {
	ctx := c.Request.Context()
	// * Per IP, and FIRST: a malformed request spends the limit like any other.
	if !o.allow(c, limRevoke, ipKey(c)) {
		return
	}
	f, bad := parseOAuthForm(c)
	if bad != "" {
		mcpOAuthMetric("revoke", "invalid_request", "unknown")
		oauthJSONError(c, http.StatusBadRequest, "invalid_request", bad)
		return
	}
	token, clientID := f.Get("token"), f.Get("client_id")
	if token == "" || clientID == "" {
		mcpOAuthMetric("revoke", "invalid_request", "unknown")
		oauthJSONError(c, http.StatusBadRequest, "invalid_request", "token and client_id are required.")
		return
	}
	done := func(outcome string) {
		mcpOAuthMetric("revoke", outcome, "unknown")
		c.Header("Cache-Control", "no-store")
		c.Status(http.StatusOK)
	}
	if apikey.ParseMCP(token, apikey.PrefixMCPAccess) != nil && apikey.ParseMCP(token, apikey.PrefixMCPRefresh) != nil {
		done("noop")
		return
	}
	g, _, err := o.DB.GetMCPGrantByTokenHash(ctx, apikey.Hash(token))
	if errors.Is(err, database.ErrMCPTokenNotFound) {
		done("noop")
		return
	}
	if err != nil {
		slog.Error("mcp: revoke lookup failed", "error", err)
		mcpOAuthMetric("revoke", "server_error", "unknown")
		c.Header("Retry-After", "5")
		oauthJSONError(c, http.StatusServiceUnavailable, "temporarily_unavailable", "Try again shortly.")
		return
	}
	if g.ClientID != clientID || g.RevokedAt != nil {
		done("noop")
		return
	}
	if _, err := revokeGrantAndAudit(ctx, o.DB, g.OrganizationID, g.ID, database.MCPRevokedByClient, nil); err != nil &&
		!errors.Is(err, database.ErrMCPGrantNotFound) {
		slog.Error("mcp: revoke failed", "error", err)
		mcpOAuthMetric("revoke", "server_error", "unknown")
		c.Header("Retry-After", "5")
		oauthJSONError(c, http.StatusServiceUnavailable, "temporarily_unavailable", "Try again shortly.")
		return
	}
	done("ok")
}
