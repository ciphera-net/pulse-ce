package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The operator's API and MCP view (Warden's API and MCP page, GET /internal/admin/api-usage, 30-11-2026): every API
// key and every connected assistant across all teams, and what the usage trail recorded for each. These are the
// reads; package apiusage decides what they mean (which status is a refusal, which token is live, which endpoints
// lead), so the rules are testable without a database. Read-only.
//
// 🔴 NEVER A SECRET. api_keys.key_hash and mcp_tokens.token_hash are not selected here; the key list reuses
// apiKeyColumns, whose display fragments (key_prefix, key_last4) stop at this package: the view's own types carry
// neither.

// ListAllAPIKeys returns every API key of every team, newest first, revoked and expired ones included: a key that
// stopped working is part of a team's history, as ListAPIKeys says for one team.
func (c *Client) ListAllAPIKeys(ctx context.Context) ([]*APIKey, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `SELECT `+apiKeyColumns+` FROM api_keys ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("list all api keys: %w", err)
	}
	defer rows.Close()
	keys := []*APIKey{}
	for rows.Next() {
		k, err := scanAPIKey(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list all api keys: scan: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list all api keys: %w", err)
	}
	return keys, nil
}

// AdminMCPGrant is one connection with the kind of its OAuth client.
type AdminMCPGrant struct {
	MCPGrant
	// ClientKind is mcp_clients.kind (cimd, dcr or preregistered). Nil only when the client row is missing, which the
	// RESTRICT foreign key rules out; the join is a LEFT JOIN so such a connection is still listed, never dropped.
	ClientKind *string
}

// ListAllMCPGrants returns every connection of every team, newest first, revoked and lapsed ones included (the daily
// purge removes a connection 90 days after it ended, so the list is bounded).
func (c *Client) ListAllMCPGrants(ctx context.Context) ([]AdminMCPGrant, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+mcpGrantColumns+`, c.kind
		FROM mcp_grants g LEFT JOIN mcp_clients c ON c.client_id = g.client_id
		ORDER BY g.created_at DESC, g.id`)
	if err != nil {
		return nil, fmt.Errorf("list all mcp grants: %w", err)
	}
	defer rows.Close()
	out := []AdminMCPGrant{}
	for rows.Next() {
		var kind sql.NullString
		g, err := scanMCPGrant(rows.Scan, &kind)
		if err != nil {
			return nil, fmt.Errorf("list all mcp grants: scan: %w", err)
		}
		row := AdminMCPGrant{MCPGrant: *g}
		if kind.Valid {
			k := kind.String
			row.ClientKind = &k
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list all mcp grants: %w", err)
	}
	return out, nil
}

// APIUsageCount is the number of usage rows recorded since a moment for one credential, route template, MCP tool and
// status. Exactly one of APIKeyID and MCPGrantID is set (migration 192's CHECK).
type APIUsageCount struct {
	APIKeyID   *string
	MCPGrantID *string
	Endpoint   string
	// Tool is the MCP tool behind a /mcp row; nil on a REST row.
	Tool   *string
	Status int
	Count  int
}

// ListAPIUsageCounts counts api_key_usage rows recorded at or after since, by credential, route template, tool and
// status. The status stays a column rather than a "refused" flag so package apiusage, not this SQL, decides which
// status is a refusal. Bounded by since; the table keeps API_KEY_USAGE_RETENTION_DAYS (90 by default) of rows.
func (c *Client) ListAPIUsageCounts(ctx context.Context, since time.Time) ([]APIUsageCount, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT api_key_id, mcp_grant_id, endpoint, tool, status, COUNT(*)
		FROM api_key_usage
		WHERE occurred_at >= $1
		GROUP BY api_key_id, mcp_grant_id, endpoint, tool, status`, since)
	if err != nil {
		return nil, fmt.Errorf("list api usage counts: %w", err)
	}
	defer rows.Close()
	out := []APIUsageCount{}
	for rows.Next() {
		var u APIUsageCount
		if err := rows.Scan(&u.APIKeyID, &u.MCPGrantID, &u.Endpoint, &u.Tool, &u.Status, &u.Count); err != nil {
			return nil, fmt.Errorf("list api usage counts: scan: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list api usage counts: %w", err)
	}
	return out, nil
}

// MCPTokenCount is the number of a connection's unexpired tokens of one kind in one retirement state.
type MCPTokenCount struct {
	GrantID string
	Kind    string // access | refresh
	// Rotated is a refresh token exchanged for its successor; Revoked a token retired without being exchanged.
	Rotated bool
	Revoked bool
	Count   int
}

// ListMCPTokenCounts counts the tokens that have not expired at now, by connection, kind and retirement state. Never a
// token or its hash. Package apiusage decides which of these are live (and that none is, for a connection that is
// not). Bounded by idx_mcp_tokens_expires.
func (c *Client) ListMCPTokenCounts(ctx context.Context, now time.Time) ([]MCPTokenCount, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT grant_id, kind, rotated_at IS NOT NULL, revoked_at IS NOT NULL, COUNT(*)
		FROM mcp_tokens
		WHERE expires_at > $1
		GROUP BY 1, 2, 3, 4`, now)
	if err != nil {
		return nil, fmt.Errorf("list mcp token counts: %w", err)
	}
	defer rows.Close()
	out := []MCPTokenCount{}
	for rows.Next() {
		var t MCPTokenCount
		if err := rows.Scan(&t.GrantID, &t.Kind, &t.Rotated, &t.Revoked, &t.Count); err != nil {
			return nil, fmt.Errorf("list mcp token counts: scan: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list mcp token counts: %w", err)
	}
	return out, nil
}
