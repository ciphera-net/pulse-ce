package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// * The session-authenticated half of the MCP authorization server: the
// * consent page's backend (pulse.ciphera.net/connect) and Settings → Connected
// * apps (design §3.2, §3.5, §3.8). Mounted behind the session chain, BEARER
// * ONLY (D-TM10): the consent page sends its session as Authorization from
// * page memory, so there is no ambient cookie for a cross-site form to ride,
// * and a cookie-authenticated request to these routes is refused outright.

// * RequireBearerSession refuses a session that arrived as a cookie. Mount it
// * after AuthMiddleware, which records the credential shape.
func RequireBearerSession() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !c.GetBool(ContextKeyAuthBearer) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "bearer_required",
				"message": "Sign in again from the Pulse app.",
			})
			return
		}
		c.Next()
	}
}

func (o *MCPOAuth) loadPending(c *gin.Context) (*mcpPending, bool) {
	id := c.Param("id")
	if !validRequestID(id) {
		c.JSON(http.StatusNotFound, gin.H{"error": "request_expired", "message": "This connection request has expired or was already used. Start again from your assistant."})
		return nil, false
	}
	raw, err := o.Redis.Get(c.Request.Context(), pendingKey(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		c.JSON(http.StatusNotFound, gin.H{"error": "request_expired", "message": "This connection request has expired or was already used. Start again from your assistant."})
		return nil, false
	}
	if err != nil {
		slog.Error("mcp: load pending request failed", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "unavailable", "message": "Pulse is temporarily unavailable. Try again shortly."})
		return nil, false
	}
	var p mcpPending
	if err := json.Unmarshal(raw, &p); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "request_expired", "message": "This connection request has expired or was already used. Start again from your assistant."})
		return nil, false
	}
	return &p, true
}

// * GetConnectRequest returns what the consent screen shows — and nothing
// * about who started the request (T2): holding the id discloses only the
// * client's name, whether it is verified, where the approval goes, and the
// * scope. Any signed-in user may read it; approving is what binds it.
func (o *MCPOAuth) GetConnectRequest(c *gin.Context) {
	p, ok := o.loadPending(c)
	if !ok {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"client_name":     p.ClientName,
		"client_verified": p.ClientVerified,
		"client_brand":    mcpClientBrand(p.ClientID, p.ClientVerified),
		"client_kind":     p.ClientKind,
		"redirect_host":   redirectHost(p.RedirectURI),
		"loopback_only":   p.LoopbackOnly,
		"scope":           []string{MCPScope},
		"expires_at":      p.CreatedAt.Add(mcpPendingTTL),
	})
}

type mcpApproveRequest struct {
	ScopeAllSites bool     `json:"scope_all_sites"`
	SiteIDs       []string `json:"site_ids"`
}

// * ApproveConnectRequest turns a pending request into a single-use code for
// * the SESSION's organisation (T5: the org_id claim, never a body field),
// * with integrations.manage enforced by the route (D4). The redirect back to
// * the client — code, state and iss — is built HERE (T14).
func (o *MCPOAuth) ApproveConnectRequest(c *gin.Context) {
	ctx := c.Request.Context()
	orgID, userID := c.GetString("organizationID"), c.GetString("userID")
	fail := func(status int, outcome, code, msg string) {
		mcpOAuthMetric("approve", outcome, "unknown")
		c.JSON(status, gin.H{"error": code, "message": msg})
	}
	if orgID == "" || userID == "" {
		fail(http.StatusForbidden, "forbidden", "no_workspace", "Choose a team first.")
		return
	}
	var req mcpApproveRequest
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "invalid_request", "invalid_request", "The request body is not valid JSON.")
		return
	}
	if req.SiteIDs == nil {
		req.SiteIDs = []string{}
	}
	// * The same coherence rule as the grants table and API keys: org-wide is
	// * an explicit true, a site list is non-empty.
	if req.ScopeAllSites && len(req.SiteIDs) > 0 {
		fail(http.StatusBadRequest, "invalid_request", "invalid_scope", "Choose all sites or a list of sites, not both.")
		return
	}
	if !req.ScopeAllSites && len(req.SiteIDs) == 0 {
		fail(http.StatusBadRequest, "invalid_request", "no_sites", "Choose at least one site.")
		return
	}
	p, ok := o.loadPending(c)
	if !ok {
		mcpOAuthMetric("approve", "not_found", "unknown")
		return
	}

	seen := map[string]bool{}
	for _, id := range req.SiteIDs {
		if _, err := uuid.Parse(id); err != nil || seen[id] {
			fail(http.StatusBadRequest, "invalid_request", "invalid_site", "site_ids must be distinct sites you can see.")
			return
		}
		seen[id] = true
		s, err := o.DB.GetSiteByID(ctx, id)
		if err != nil || s == nil || s.DeletedAt != nil || s.OrganizationID == nil || *s.OrganizationID != orgID {
			fail(http.StatusBadRequest, "invalid_request", "invalid_site", "site_ids must be distinct sites you can see.")
			return
		}
	}
	// * A site-scoped role (a pre-trim custom role) may connect only the sites
	// * it can see, and never "all sites".
	roleID, err := o.DB.GetMemberRoleID(ctx, orgID, userID)
	if err != nil {
		fail(http.StatusForbidden, "forbidden", "not_a_member", "You are not a member of this team.")
		return
	}
	if scoped, err := o.Perms.IsSiteScoped(ctx, roleID); err != nil {
		slog.Error("mcp: site-scope check failed", "error", err)
		fail(http.StatusInternalServerError, "server_error", "server_error", "Something went wrong on our side. Try again.")
		return
	} else if scoped {
		if req.ScopeAllSites {
			fail(http.StatusForbidden, "forbidden", "site_scoped_role", "Your role covers some sites only. Choose them individually.")
			return
		}
		for _, id := range req.SiteIDs {
			if has, err := o.DB.HasSiteGrant(ctx, roleID, id); err != nil || !has {
				fail(http.StatusForbidden, "forbidden", "site_scoped_role", "Your role does not cover one of the chosen sites.")
				return
			}
		}
	}

	// * Each person may hold plans.MaxMCPConnectionsPerMember live connections
	// * in an organisation, on every plan, apart from its API keys (PULSE-52;
	// * design S9 as ruled 24-09-2026). A reconnection of the same app by the
	// * same person replaces the old connection, so it does not need a second
	// * slot. CreateMCPGrant enforces the same bound under a lock at redemption;
	// * this check is the one the person reads.
	live, err1 := o.DB.CountLiveMCPGrantsForMember(ctx, orgID, userID)
	replacing, err2 := o.DB.HasLiveMCPGrant(ctx, orgID, userID, p.ClientID)
	if err := errors.Join(err1, err2); err != nil {
		slog.Error("mcp: connection limit check failed", "error", err)
		fail(http.StatusInternalServerError, "server_error", "server_error", "Something went wrong on our side. Try again.")
		return
	}
	if replacing {
		live--
	}
	if live >= plans.MaxMCPConnectionsPerMember {
		fail(http.StatusForbidden, "limit_reached", "credential_limit_reached", mcpConnectionLimitMessage)
		return
	}

	// * GETDEL binds the request to THIS approval atomically: a second approve
	// * or a deny racing it finds nothing (T2).
	if err := o.Redis.GetDel(ctx, pendingKey(c.Param("id"))).Err(); err != nil {
		fail(http.StatusNotFound, "not_found", "request_expired", "This connection request has expired or was already used. Start again from your assistant.")
		return
	}
	code, _, err := apikey.GenerateMCP(apikey.PrefixMCPCode)
	if err != nil {
		fail(http.StatusInternalServerError, "server_error", "server_error", "Something went wrong on our side. Try again.")
		return
	}
	raw, _ := json.Marshal(mcpCode{ClientID: p.ClientID, ClientKind: p.ClientKind, ClientName: p.ClientName,
		ClientVerified: p.ClientVerified, RedirectURI: p.RedirectURI, CodeChallenge: p.CodeChallenge,
		OrgID: orgID, UserID: userID, AllSites: req.ScopeAllSites, SiteIDs: req.SiteIDs})
	if err := o.Redis.Set(ctx, codeKey(mcpDigest(code)), raw, mcpCodeTTL).Err(); err != nil {
		slog.Error("mcp: store code failed", "error", err)
		fail(http.StatusServiceUnavailable, "server_error", "unavailable", "Pulse is temporarily unavailable. Try again shortly.")
		return
	}
	to, err := redirectWith(p.RedirectURI, map[string]string{"code": code, "state": p.State, "iss": o.issuer()})
	if err != nil {
		fail(http.StatusInternalServerError, "server_error", "server_error", "Something went wrong on our side. Try again.")
		return
	}
	mcpOAuthMetric("approve", "ok", p.ClientKind)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"redirect": to})
}

// * DenyConnectRequest sends the browser back to the client with
// * access_denied. Any signed-in user may deny — a member who cannot connect
// * an app can still cancel a request cleanly.
func (o *MCPOAuth) DenyConnectRequest(c *gin.Context) {
	p, ok := o.loadPending(c)
	if !ok {
		mcpOAuthMetric("deny", "not_found", "unknown")
		return
	}
	if err := o.Redis.GetDel(c.Request.Context(), pendingKey(c.Param("id"))).Err(); err != nil {
		mcpOAuthMetric("deny", "not_found", p.ClientKind)
		c.JSON(http.StatusNotFound, gin.H{"error": "request_expired", "message": "This connection request has expired or was already used."})
		return
	}
	to, err := redirectWith(p.RedirectURI, map[string]string{"error": "access_denied",
		"error_description": "The user did not allow the connection.", "state": p.State, "iss": o.issuer()})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "server_error"})
		return
	}
	mcpOAuthMetric("deny", "ok", p.ClientKind)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"redirect": to})
}

// ---------- Settings → MCP (its Connected apps panel) ----------

type connectedAppView struct {
	ID             string     `json:"id"`
	ClientName     string     `json:"client_name"`
	ClientVerified bool       `json:"client_verified"`
	ClientBrand    *string    `json:"client_brand"`
	RedirectHost   string     `json:"redirect_host"`
	UserID         string     `json:"user_id"`
	ScopeAllSites  bool       `json:"scope_all_sites"`
	SiteIDs        []string   `json:"site_ids"`
	CreatedAt      time.Time  `json:"created_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
	RevokedReason  *string    `json:"revoked_reason"`
	// Status is decided HERE (the server owns it): connected, lapsed (30 days
	// unused, the assistant must connect again) or disconnected.
	Status string `json:"status"`
}

func (o *MCPOAuth) ListConnectedApps(c *gin.Context) {
	grants, err := o.DB.ListMCPGrants(c.Request.Context(), c.GetString("organizationID"))
	if err != nil {
		slog.Error("mcp: list connected apps failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load connected apps"})
		return
	}
	now := o.now()
	out := make([]connectedAppView, 0, len(grants))
	for _, g := range grants {
		status := "connected"
		switch {
		case g.RevokedAt != nil:
			status = "disconnected"
		case !now.Before(g.ExpiresAt):
			status = "lapsed"
		}
		out = append(out, connectedAppView{ID: g.ID, ClientName: g.ClientName, ClientVerified: g.ClientVerified,
			ClientBrand:  mcpClientBrand(g.ClientID, g.ClientVerified),
			RedirectHost: redirectHost(g.RedirectURI), UserID: g.UserID, ScopeAllSites: g.ScopeAllSites,
			SiteIDs: g.SiteIDs, CreatedAt: g.CreatedAt, LastUsedAt: g.LastUsedAt, ExpiresAt: g.ExpiresAt,
			RevokedAt: g.RevokedAt, RevokedReason: g.RevokedReason, Status: status})
	}
	ids := make([]string, len(out))
	for i, v := range out {
		ids[i] = v.UserID
	}
	// avatar_seeds (PUL-21): the stored avatar seed of whoever connected each
	// assistant, including people who have since left the team (ruling D2).
	c.JSON(http.StatusOK, gin.H{"connections": out, "avatar_seeds": avatarSeedsFor(c.Request.Context(), ids)})
}

// * DisconnectApp revokes a connection in the session's organisation; every
// * token dies on its next use (design §3.8) and an audit row names who did it.
func (o *MCPOAuth) DisconnectApp(c *gin.Context) {
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Connection not found"})
		return
	}
	actor := c.GetString("userID")
	_, err := revokeGrantAndAudit(c.Request.Context(), o.DB, c.GetString("organizationID"), id, database.MCPRevokedByUser, &actor)
	if errors.Is(err, database.ErrMCPGrantNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Connection not found"})
		return
	}
	if err != nil {
		slog.Error("mcp: disconnect failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to disconnect"})
		return
	}
	c.Status(http.StatusNoContent)
}

// * mcpConnectionLimitMessage is shown verbatim on /connect (and returned at
// * the token endpoint in the rare race approve cannot see). The sentence is the
// * ruled wording (A); the place name follows the page: Connected apps, then MCP
// * (24-09-2026, PULSE-54), then Developers (settings overhaul, round 9), where the
// * connected assistants are listed with a Disconnect button.
var mcpConnectionLimitMessage = "You can connect up to " + itoa(plans.MaxMCPConnectionsPerMember) +
	" apps here. Disconnect one in Settings → Developers to connect another."
