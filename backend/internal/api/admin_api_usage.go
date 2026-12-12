//go:build !community

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/apiusage"
	"github.com/ciphera/pulse-backend/internal/database"
)

// AdminAPIUsageHandler answers GET /internal/admin/api-usage: who uses the public API and which AI assistants are
// connected, as the operator sees it on Warden's API and MCP page (30-11-2026). Every API key and every connection of
// every team with its state, what the usage trail recorded for it in the window, a key's most used endpoints and a
// connection's live tokens, and the headline counts. Every rule is package apiusage's (apiusage.BuildOverview), so the
// page lays the answer out and cannot disagree with it. Warden is the only caller.
//
// retentionDays is config.APIKeyUsageRetentionDays: the counts never reach further back than the trail keeps, and the
// answer states both windows.
//
// Read-only, and operator-only like everything under /internal/admin: ids, names, counts and times, never a key, a
// token, a hash of either or an address. Nothing is recorded, as for the team list.
func AdminAPIUsageHandler(src apiusage.Source, retentionDays int) gin.HandlerFunc {
	return func(c *gin.Context) {
		o, err := apiusage.BuildOverview(c.Request.Context(), src, retentionDays, time.Now())
		if err != nil {
			slog.Error("api usage overview: could not read the keys, connections or usage", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the API and MCP view could not be read"})
			return
		}
		c.JSON(http.StatusOK, o)
	}
}

// AdminGrantRevoker is what the operator revoke needs: the revoke Settings → MCP uses, with its audit row, and a read of
// the connection by id. *database.Client in production.
type AdminGrantRevoker interface {
	grantRevoker
	GetMCPGrantByID(ctx context.Context, grantID string) (*database.MCPGrant, error)
}

// adminRevokeAnswer is the operator revoke's answer.
type adminRevokeAnswer struct {
	GrantID        string    `json:"grant_id"`
	OrganizationID string    `json:"organization_id"`
	RevokedAt      time.Time `json:"revoked_at"`
	RevokedReason  *string   `json:"revoked_reason"`
	// AlreadyRevoked is true when the connection had stopped before this call: nothing changed, no audit row was
	// written, and RevokedAt and RevokedReason are the first revocation's (the interesting fact is when and why it
	// FIRST stopped, as RevokeMCPGrant keeps it).
	AlreadyRevoked bool `json:"already_revoked"`
}

func revokeAnswer(g *database.MCPGrant, already bool) adminRevokeAnswer {
	a := adminRevokeAnswer{GrantID: g.ID, OrganizationID: g.OrganizationID, RevokedReason: g.RevokedReason, AlreadyRevoked: already}
	if g.RevokedAt != nil {
		a.RevokedAt = g.RevokedAt.UTC()
	}
	return a
}

// AdminRevokeMCPGrantHandler is POST /internal/admin/mcp/grants/:id/revoke: an operator ends one connected assistant
// from Warden. It is the revoke Settings → MCP uses (revokeGrantAndAudit, which DisconnectApp calls), with reason
// 'operator' (migration 285) and the operator as the org_audit_log actor: every token of the connection dies on its
// next use, and the team's own audit log names the act. Not scoped to a team: the operator surface reaches every one.
//
// ⚠️ X-Operator-Id is REQUIRED and resolved BEFORE the mutation, exactly as GrantPlanHandler does it: the audit write
// is best-effort by design, so an actor that cannot be resolved must not end a customer's connection and leave no
// author.
//
// Idempotent: a connection that had already stopped answers 200 with already_revoked true and its first revocation's
// time and reason, changes nothing and writes no audit row (nothing happened to record; Warden's own log records the
// attempt). An id no connection has is 404.
func AdminRevokeMCPGrantHandler(store AdminGrantRevoker) gin.HandlerFunc {
	return func(c *gin.Context) {
		grantID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		actorID, ok := adminActor(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()

		g, err := revokeGrantAndAudit(ctx, store, "", grantID, database.MCPRevokedByOperator, &actorID)
		if err == nil {
			slog.Info("mcp: an operator revoked a connection", "connection_id", g.ID, "organization_id", g.OrganizationID,
				"operator", actorID)
			c.JSON(http.StatusOK, revokeAnswer(g, false))
			return
		}
		if !errors.Is(err, database.ErrMCPGrantNotFound) {
			slog.Error("mcp: operator revoke failed", "error", err, "connection_id", grantID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "The connection could not be revoked. Revoking it again is safe."})
			return
		}

		// Nothing live matched: the connection stopped before this call (revoked or lapsed and since revoked), or no
		// connection has the id. A revocation is final, so what this read finds cannot change under it.
		existing, err := store.GetMCPGrantByID(ctx, grantID)
		if errors.Is(err, database.ErrMCPGrantNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "There is no connection with that id."})
			return
		}
		if err != nil {
			slog.Error("mcp: operator revoke could not read the connection", "error", err, "connection_id", grantID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "The connection could not be revoked. Revoking it again is safe."})
			return
		}
		if existing.RevokedAt == nil {
			// RevokeMCPGrant matched no live row, yet the row reads live: not a state any writer produces. Said, not
			// reported as success.
			slog.Error("mcp: operator revoke found a live connection the revoke did not match", "connection_id", grantID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "The connection could not be revoked. Revoking it again is safe."})
			return
		}
		c.JSON(http.StatusOK, revokeAnswer(existing, true))
	}
}
