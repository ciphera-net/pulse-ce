package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * ErrAPIKeyNotFound is returned when no live key matches a presented token.
// * Callers must translate this to 401 without echoing anything about why.
var ErrAPIKeyNotFound = errors.New("api key not found")

// * APIKey is a credential Pulse issues to a customer for the public read API.
// *
// * The token itself is never stored and never recoverable — only its SHA-256
// * digest, plus the non-secret display fragments. LastUsedAt and RevokedAt are
// * pointers so "never used" and "not revoked" are nil rather than a zero time
// * that reads as 1 January year 1.
type APIKey struct {
	ID              string     `json:"id"`
	OrganizationID  string     `json:"organization_id"`
	CreatedByUserID string     `json:"created_by_user_id"`
	Name            string     `json:"name"`
	KeyPrefix       string     `json:"key_prefix"`
	KeyLast4        string     `json:"key_last4"`
	RoleID          string     `json:"role_id"`
	ScopeAllSites   bool       `json:"scope_all_sites"`
	SiteIDs         []string   `json:"site_ids"`
	ExpiresAt       time.Time  `json:"expires_at"`
	LastUsedAt      *time.Time `json:"last_used_at"`
	RevokedAt       *time.Time `json:"revoked_at"`
	CreatedAt       time.Time  `json:"created_at"`
}

// * IsLive reports whether the key may authenticate a request right now.
// * Revocation and expiry are checked in Go rather than in the lookup query so
// * the auth path can tell "no such key" apart from "known key, no longer valid"
// * for its own logging, while still returning an identical 401 to the caller.
func (k *APIKey) IsLive(now time.Time) bool {
	if k == nil || k.RevokedAt != nil {
		return false
	}
	return now.Before(k.ExpiresAt)
}

// * CanReadSite reports whether this key is scoped to the given site.
// * There is no fallback: a key that is not org-wide reads exactly the sites named
// * on it. Callers must not substitute an organization check here — the whole
// * point of per-site scoping is that org membership is NOT sufficient.
func (k *APIKey) CanReadSite(siteID string) bool {
	if k == nil {
		return false
	}
	if k.ScopeAllSites {
		return true
	}
	for _, id := range k.SiteIDs {
		if id == siteID {
			return true
		}
	}
	return false
}

const apiKeyColumns = `
	id, organization_id, created_by_user_id, name, key_prefix, key_last4,
	role_id, scope_all_sites, site_ids, expires_at, last_used_at, revoked_at, created_at
`

func scanAPIKey(scan func(dest ...any) error) (*APIKey, error) {
	var k APIKey
	err := scan(
		&k.ID, &k.OrganizationID, &k.CreatedByUserID, &k.Name, &k.KeyPrefix, &k.KeyLast4,
		&k.RoleID, &k.ScopeAllSites, pq.Array(&k.SiteIDs), &k.ExpiresAt,
		&k.LastUsedAt, &k.RevokedAt, &k.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	// * pq decodes an empty array as nil; normalize so callers never have to
	// * distinguish nil from empty for a column that is NOT NULL in the schema.
	if k.SiteIDs == nil {
		k.SiteIDs = []string{}
	}
	return &k, nil
}

// * CreateAPIKey persists a new key. keyHash is the SHA-256 digest of the full
// * token; the token itself is returned to the caller once and never stored.
func (c *Client) CreateAPIKey(ctx context.Context, k *APIKey, keyHash []byte) (*APIKey, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		INSERT INTO api_keys (
			organization_id, created_by_user_id, name, key_hash, key_prefix, key_last4,
			role_id, scope_all_sites, site_ids, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING ` + apiKeyColumns

	created, err := scanAPIKey(c.getDB().QueryRowContext(ctx, query,
		k.OrganizationID, k.CreatedByUserID, k.Name, keyHash, k.KeyPrefix, k.KeyLast4,
		k.RoleID, k.ScopeAllSites, pq.Array(k.SiteIDs), k.ExpiresAt,
	).Scan)
	if err != nil {
		return nil, fmt.Errorf("create api key: %w", err)
	}
	return created, nil
}

// * GetAPIKeyByHash resolves a presented token's digest to its key row.
// *
// * This runs on every API request, which is why the digest is unsalted and
// * uniquely indexed — one index probe, no per-row work. Revocation and expiry
// * are deliberately NOT filtered here; the caller checks IsLive so it can
// * distinguish an unknown token from a dead one when deciding what to log.
func (c *Client) GetAPIKeyByHash(ctx context.Context, keyHash []byte) (*APIKey, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT ` + apiKeyColumns + ` FROM api_keys WHERE key_hash = $1`

	key, err := scanAPIKey(c.getDB().QueryRowContext(ctx, query, keyHash).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAPIKeyNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get api key by hash: %w", err)
	}
	return key, nil
}

// * ListAPIKeys returns an organization's keys, newest first, including revoked
// * ones — a revoked key is part of the org's security history and hiding it
// * would make the list useless for answering "what existed when".
func (c *Client) ListAPIKeys(ctx context.Context, orgID string) ([]*APIKey, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT ` + apiKeyColumns + ` FROM api_keys WHERE organization_id = $1 ORDER BY created_at DESC`

	rows, err := c.getDB().QueryContext(ctx, query, orgID)
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	defer rows.Close()

	keys := []*APIKey{}
	for rows.Next() {
		key, err := scanAPIKey(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list api keys: scan: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	return keys, nil
}

// * CountActiveAPIKeys counts an org's non-revoked, non-expired keys, for the
// * per-plan cap. Expired keys do not count against the cap — they cannot be used.
func (c *Client) CountActiveAPIKeys(ctx context.Context, orgID string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT COUNT(*) FROM api_keys
		WHERE organization_id = $1 AND revoked_at IS NULL AND expires_at > NOW()
	`
	var count int
	if err := c.getDB().QueryRowContext(ctx, query, orgID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active api keys: %w", err)
	}
	return count, nil
}

// * RevokeAPIKey marks a key revoked. Scoped by organization so a key id from
// * another tenant cannot be revoked even if its UUID is known. Revoking an
// * already-revoked key leaves the original timestamp intact — the interesting
// * fact is when it FIRST stopped working.
func (c *Client) RevokeAPIKey(ctx context.Context, orgID, keyID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE api_keys SET revoked_at = NOW()
		WHERE id = $1 AND organization_id = $2 AND revoked_at IS NULL
	`
	res, err := c.getDB().ExecContext(ctx, query, keyID, orgID)
	if err != nil {
		return fmt.Errorf("revoke api key: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke api key: %w", err)
	}
	if affected == 0 {
		// * Either it does not exist, belongs to another org, or was already
		// * revoked. All three are "nothing to revoke" from the caller's side.
		return ErrAPIKeyNotFound
	}
	return nil
}

// * TouchAPIKeyLastUsed records that a key authenticated a request.
// *
// * Best-effort and off the hot path: this is written asynchronously and its
// * failure must never fail a customer's request. It is a UI affordance ("this
// * key has never been used — safe to delete") and a leak-triage signal, not an
// * accounting record.
func (c *Client) TouchAPIKeyLastUsed(ctx context.Context, keyID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `UPDATE api_keys SET last_used_at = NOW() WHERE id = $1`, keyID); err != nil {
		return fmt.Errorf("touch api key last used: %w", err)
	}
	return nil
}

// * APIKeyUsage is one recorded API request.
type APIKeyUsage struct {
	// * Exactly one of APIKeyID and MCPGrantID is set: the row was written by
	// * an API key or by an MCP connection (migration 192's CHECK).
	APIKeyID       *string
	MCPGrantID     *string
	OrganizationID string
	SiteID         *string
	Endpoint       string
	Status         int
	RowCount       *int
	CostUnits      *int
	// Tool names the MCP tool behind a /mcp row (migration 191); nil on REST.
	Tool *string
}

// * InsertAPIKeyUsage appends to the usage trail. Written asynchronously; see the
// * migration header for why this exists at all (PrivacyLogger redacts IPs and
// * org_audit_log covers only mutations, so there is no fallback trail).
func (c *Client) InsertAPIKeyUsage(ctx context.Context, u *APIKeyUsage) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		INSERT INTO api_key_usage (api_key_id, mcp_grant_id, organization_id, site_id, endpoint, status, row_count, cost_units, tool)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`
	if _, err := c.getDB().ExecContext(ctx, query,
		u.APIKeyID, u.MCPGrantID, u.OrganizationID, u.SiteID, u.Endpoint, u.Status, u.RowCount, u.CostUnits, u.Tool,
	); err != nil {
		return fmt.Errorf("insert api key usage: %w", err)
	}
	return nil
}

// * DeleteExpiredAPIKeyUsageBatch removes usage rows recorded strictly before
// * cutoff, in batches, and returns the total number deleted.
// *
// * Batched for the same reason PurgeExpiredEventsBatch is: api_key_usage takes one
// * row per API request and is not partitioned (migration 113 explains why), so the
// * FIRST run after this job ships deletes everything older than the window in one
// * go. A single unbounded DELETE would hold row locks on a table the request path
// * writes to — and those writes are best-effort, so blocking them silently drops
// * trail entries. Committing per batch keeps each lock short.
// *
// * The delete is by primary key from a bounded subselect ordered on the org index,
// * so it never degenerates into a sequential scan of the whole table.
func (c *Client) DeleteExpiredAPIKeyUsageBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}

	var totalDeleted int64

	for {
		query := `
			DELETE FROM api_key_usage
			WHERE id IN (
				SELECT id FROM api_key_usage
				WHERE occurred_at < $1
				LIMIT $2
			)
		`

		// * Timeout per batch, not for the whole loop: a first run on a large table
		// * legitimately takes many batches, and a loop-wide deadline would cancel it
		// * partway every time and never make progress past the same point.
		batchCtx, cancel := withTimeout(ctx, SlowQueryTimeout)
		result, err := c.getDB().ExecContext(batchCtx, query, cutoff, batchSize)
		cancel()
		if err != nil {
			return totalDeleted, fmt.Errorf("delete expired api key usage: %w", err)
		}

		rowsDeleted, err := result.RowsAffected()
		if err != nil {
			return totalDeleted, fmt.Errorf("delete expired api key usage: rows affected: %w", err)
		}

		totalDeleted += rowsDeleted

		if rowsDeleted < int64(batchSize) {
			break
		}

		select {
		case <-ctx.Done():
			return totalDeleted, ctx.Err()
		default:
		}
	}

	return totalDeleted, nil
}
