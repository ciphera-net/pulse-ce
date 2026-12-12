package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// * An MCP OAuth grant as a Principal (design §4.3): a connection one user
// * approved for one organisation and a site scope. Like an API key it is a
// * machine credential with disjoint context keys — it never becomes a user.

// * MCPGrantStore is what the /mcp verifier and the lifecycle need about grants.
type MCPGrantStore interface {
	GetMCPAccessToken(ctx context.Context, hash []byte) (*database.MCPAccess, error)
	GetMemberRoleID(ctx context.Context, orgID, userID string) (string, error)
	RevokeMCPGrant(ctx context.Context, orgID, grantID, reason string) (*database.MCPGrant, error)
	TouchMCPGrantLastUsed(ctx context.Context, grantID string) error
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// * RolePermissions answers "does this role hold this permission" — the
// * context-free half of RBAC (permissions.Resolver), never the session path.
type RolePermissions interface {
	HasPermission(ctx context.Context, roleID string, perm permissions.Permission) (bool, error)
}

type grantPrincipal struct{ g *database.MCPGrant }

// * GrantPrincipal wraps a loaded, live grant.
func GrantPrincipal(g *database.MCPGrant) Principal { return grantPrincipal{g: g} }

func (p grantPrincipal) OrganizationID() string         { return p.g.OrganizationID }
func (p grantPrincipal) CanReadSite(siteID string) bool { return p.g.CanReadSite(siteID) }
func (p grantPrincipal) Kind() string                   { return PrincipalMCPGrant }
func (p grantPrincipal) ID() string                     { return p.g.ID }

// * ExpiresAt is the connection's refresh horizon — it moves forward with
// * every refresh, so it is "until you disconnect it, or 30 days idle".
func (p grantPrincipal) ExpiresAt() time.Time { return p.g.ExpiresAt }
func (p grantPrincipal) AllSites() bool       { return p.g.ScopeAllSites }

// * grantStillAuthorised re-checks, for a grant about to be used, that the
// * user who approved it is still a member of its organisation AND still holds
// * integrations.manage there (threat model T16, D-TM4: on every /mcp call and
// * every refresh, not only when the lifecycle hooks fire).
// *
// * 🔴 It uses the CONTEXT-FREE pair GetMemberRoleID + HasPermission, never
// * HasPermissionInRequest: that reads the session context keys, which a
// * machine principal must never populate (design §4.3).
// *
// * ok=false carries the revocation reason; err means the check itself could
// * not run, and the caller fails closed without revoking anything.
func grantStillAuthorised(ctx context.Context, gs MCPGrantStore, perms RolePermissions, g *database.MCPGrant) (ok bool, reason string, err error) {
	roleID, err := gs.GetMemberRoleID(ctx, g.OrganizationID, g.UserID)
	if errors.Is(err, database.ErrMemberNotFound) {
		return false, database.MCPRevokedMemberRemoved, nil
	}
	if err != nil {
		return false, "", err
	}
	has, err := perms.HasPermission(ctx, roleID, permissions.IntegrationsManage)
	if err != nil {
		return false, "", err
	}
	if !has {
		return false, database.MCPRevokedPermissionLost, nil
	}
	return true, "", nil
}

// * grantRevoker is what ending a connection needs: the revoke and its audit
// * row. MCPGrantStore and *database.Client both satisfy it; the operator
// * revoke (AdminRevokeMCPGrantHandler) needs nothing more of a store.
type grantRevoker interface {
	RevokeMCPGrant(ctx context.Context, orgID, grantID, reason string) (*database.MCPGrant, error)
	auditLogWriter
}

// * revokeGrantAndAudit ends a connection and writes the org_audit_log row
// * every grant lifecycle event gets (threat model T26, D-TM8). actorID is the
// * human who caused it, or nil for a system event. Best-effort on the audit
// * write, like every other handler here — never on the revoke itself.
func revokeGrantAndAudit(ctx context.Context, gs grantRevoker, orgID, grantID, reason string, actorID *string) (*database.MCPGrant, error) {
	g, err := gs.RevokeMCPGrant(ctx, orgID, grantID, reason)
	if err != nil {
		return nil, err
	}
	auditGrant(ctx, gs, g, "mcp_connection_revoked", actorID, map[string]any{"reason": reason})
	metrics.MCPGrantRevocations.WithLabelValues(reason).Inc()
	return g, nil
}

// * auditLogWriter is the one method an org_audit_log write needs. auditGrant
// * takes it rather than the whole MCPGrantStore, so a route that revokes
// * grants without ever verifying a token (a member's role change) can audit
// * them too. MCPGrantStore and *database.Client both satisfy it.
type auditLogWriter interface {
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// * auditGrant writes one grant event. The payload names the connection and
// * the app, never a token or a redirect query.
func auditGrant(ctx context.Context, gs auditLogWriter, g *database.MCPGrant, action string, actorID *string, extra map[string]any) {
	payload := map[string]any{
		"connection_id": g.ID, "client_name": g.ClientName, "client_verified": g.ClientVerified,
		"all_sites": g.ScopeAllSites, "site_count": len(g.SiteIDs), "user_id": g.UserID,
	}
	for k, v := range extra {
		payload[k] = v
	}
	if err := gs.InsertAuditLog(ctx, g.OrganizationID, actorID, nil, action, "mcp_connection", payload); err != nil {
		slog.Error("audit log write failed", "error", err, "action", action, "connection_id", g.ID)
	}
}

// * verifyGrantToken resolves a pulse_at_ access token for /mcp. Every
// * credential failure is the bare auth.ErrInvalidToken (D-TM2): expired,
// * revoked, unknown, malformed and "the approver lost access" are ONE answer,
// * because the SDK writes the error's text into the 401 body.
func verifyGrantToken(ctx context.Context, gs MCPGrantStore, perms RolePermissions, token string) (*auth.TokenInfo, error) {
	if gs == nil || perms == nil || apikey.ParseMCP(token, apikey.PrefixMCPAccess) != nil {
		metrics.MCPAuth.WithLabelValues("rejected", "grant").Inc()
		return nil, auth.ErrInvalidToken
	}
	a, err := gs.GetMCPAccessToken(ctx, apikey.Hash(token))
	if errors.Is(err, database.ErrMCPTokenNotFound) {
		metrics.MCPAuth.WithLabelValues("rejected", "grant").Inc()
		return nil, auth.ErrInvalidToken
	}
	if err != nil {
		slog.Error("mcp: access token lookup failed", "error", err)
		metrics.MCPAuth.WithLabelValues("unavailable", "grant").Inc()
		return nil, errors.New("temporarily unavailable, retry shortly")
	}
	now := time.Now()
	if a.TokenRevoked || !now.Before(a.TokenExpiresAt) || !a.Grant.IsLive(now) {
		metrics.MCPAuth.WithLabelValues("rejected", "grant").Inc()
		return nil, auth.ErrInvalidToken
	}

	ok, reason, err := grantStillAuthorised(ctx, gs, perms, a.Grant)
	if err != nil {
		slog.Error("mcp: grant authorisation re-check failed", "error", err, "connection_id", a.Grant.ID)
		metrics.MCPAuth.WithLabelValues("unavailable", "grant").Inc()
		return nil, errors.New("temporarily unavailable, retry shortly")
	}
	if !ok {
		// * The approver left or was demoted: the connection ends now, not
		// * when the lifecycle hook (or the next refresh) gets round to it.
		if _, err := revokeGrantAndAudit(ctx, gs, a.Grant.OrganizationID, a.Grant.ID, reason, nil); err != nil &&
			!errors.Is(err, database.ErrMCPGrantNotFound) {
			slog.Error("mcp: revoke on lost authorisation failed", "error", err, "connection_id", a.Grant.ID)
		}
		metrics.MCPAuth.WithLabelValues("rejected", "grant").Inc()
		return nil, auth.ErrInvalidToken
	}

	go func(id string) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := gs.TouchMCPGrantLastUsed(ctx, id); err != nil {
			slog.Warn("mcp: record connection last_used_at failed", "connection_id", id, "error", err)
		}
	}(a.Grant.ID)

	metrics.MCPAuth.WithLabelValues("ok", "grant").Inc()
	return &auth.TokenInfo{
		Scopes:     []string{MCPScope},
		Expiration: a.TokenExpiresAt,
		Extra:      map[string]any{mcpPrincipalExtra: GrantPrincipal(a.Grant)},
	}, nil
}

// * isGrantToken reports the pulse_at_ shape without parsing it.
func isGrantToken(token string) bool { return strings.HasPrefix(token, apikey.PrefixMCPAccess+"_") }
