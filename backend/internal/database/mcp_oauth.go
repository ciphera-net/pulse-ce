package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * The Pulse Analytics MCP authorization server's storage (migration 192;
// * an internal note §3.7, threat model
// * an internal note). Codes and pending
// * authorization requests are NOT here — they live in Redis for seconds or
// * minutes and are consumed with GETDEL.

var (
	ErrMCPClientNotFound = errors.New("mcp client not found")
	ErrMCPGrantNotFound  = errors.New("mcp grant not found")
	ErrMCPTokenNotFound  = errors.New("mcp token not found")
	// * ErrMCPConnectionLimit: the person already holds the most live
	// * connections one person may hold in the organisation (PULSE-52).
	ErrMCPConnectionLimit = errors.New("mcp connection limit reached")
)

const (
	MCPClientCIMD          = "cimd"
	MCPClientDCR           = "dcr"
	MCPClientPreregistered = "preregistered"

	MCPTokenAccess  = "access"
	MCPTokenRefresh = "refresh"

	// * Why a grant stopped working (the migration's CHECK is the vocabulary;
	// * append-only).
	MCPRevokedByUser         = "user"
	MCPRevokedByClient       = "client"
	MCPRevokedMemberRemoved  = "member_removed"
	MCPRevokedPermissionLost = "permission_lost"
	MCPRevokedSitesDeleted   = "sites_deleted"
	MCPRevokedRefreshReuse   = "refresh_reuse"
	MCPRevokedCodeReplay     = "code_replay"
	MCPRevokedReplaced       = "replaced"
	// * An operator revoked it from Warden (POST /internal/admin/mcp/grants/:id/revoke, migration 285).
	MCPRevokedByOperator = "operator"
)

// * MCPClient is an OAuth client of the MCP authorization server.
type MCPClient struct {
	ClientID     string     `json:"client_id"`
	Kind         string     `json:"kind"`
	ClientName   string     `json:"client_name"`
	RedirectURIs []string   `json:"redirect_uris"`
	Verified     bool       `json:"verified"`
	FetchedAt    *time.Time `json:"fetched_at"`
	CacheUntil   *time.Time `json:"cache_until"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at"`
}

const mcpClientColumns = `client_id, kind, client_name, redirect_uris, verified, fetched_at, cache_until, created_at, last_used_at`

func scanMCPClient(scan func(dest ...any) error) (*MCPClient, error) {
	var m MCPClient
	if err := scan(&m.ClientID, &m.Kind, &m.ClientName, pq.Array(&m.RedirectURIs), &m.Verified,
		&m.FetchedAt, &m.CacheUntil, &m.CreatedAt, &m.LastUsedAt); err != nil {
		return nil, err
	}
	return &m, nil
}

// * GetMCPClient loads a client by id.
func (c *Client) GetMCPClient(ctx context.Context, clientID string) (*MCPClient, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	m, err := scanMCPClient(c.getDB().QueryRowContext(ctx,
		`SELECT `+mcpClientColumns+` FROM mcp_clients WHERE client_id = $1`, clientID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMCPClientNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get mcp client: %w", err)
	}
	return m, nil
}

// * CreateMCPClient inserts a DCR registration. The id is minted by the caller
// * and is random, so a conflict is a bug, not a race to paper over.
func (c *Client) CreateMCPClient(ctx context.Context, m *MCPClient) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO mcp_clients (client_id, kind, client_name, redirect_uris, verified)
		VALUES ($1, $2, $3, $4, $5)`,
		m.ClientID, m.Kind, m.ClientName, pq.Array(m.RedirectURIs), m.Verified)
	if err != nil {
		return fmt.Errorf("create mcp client: %w", err)
	}
	return nil
}

// * UpsertMCPClient writes a CIMD document that validated, or a pre-registered
// * client's current definition from code. It is the ONLY writer of a CIMD row,
// * and it is called only for a document that passed every check — a failed or
// * invalid fetch is never stored (CIMD draft §5.2), so a cached row is always
// * a document that was valid when fetched.
func (c *Client) UpsertMCPClient(ctx context.Context, m *MCPClient) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO mcp_clients (client_id, kind, client_name, redirect_uris, verified, fetched_at, cache_until)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (client_id) DO UPDATE SET
			client_name = EXCLUDED.client_name,
			redirect_uris = EXCLUDED.redirect_uris,
			verified = EXCLUDED.verified,
			fetched_at = EXCLUDED.fetched_at,
			cache_until = EXCLUDED.cache_until
		WHERE mcp_clients.kind = EXCLUDED.kind`,
		m.ClientID, m.Kind, m.ClientName, pq.Array(m.RedirectURIs), m.Verified, m.FetchedAt, m.CacheUntil)
	if err != nil {
		return fmt.Errorf("upsert mcp client: %w", err)
	}
	return nil
}

// * MCPGrant is a connection: one user's approval of one client for one
// * organisation and a site scope.
type MCPGrant struct {
	ID             string     `json:"id"`
	OrganizationID string     `json:"organization_id"`
	UserID         string     `json:"user_id"`
	ClientID       string     `json:"client_id"`
	ClientName     string     `json:"client_name"`
	ClientVerified bool       `json:"client_verified"`
	RedirectURI    string     `json:"redirect_uri"`
	ScopeAllSites  bool       `json:"scope_all_sites"`
	SiteIDs        []string   `json:"site_ids"`
	CreatedAt      time.Time  `json:"created_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
	RevokedReason  *string    `json:"revoked_reason"`
}

// * IsLive reports whether the connection may be used right now: not revoked,
// * and its refresh horizon not passed.
func (g *MCPGrant) IsLive(now time.Time) bool {
	return g != nil && g.RevokedAt == nil && now.Before(g.ExpiresAt)
}

// * CanReadSite reports whether the grant's own scope names the site. As for
// * API keys, there is no organisation fallback.
func (g *MCPGrant) CanReadSite(siteID string) bool {
	if g == nil {
		return false
	}
	if g.ScopeAllSites {
		return true
	}
	for _, id := range g.SiteIDs {
		if id == siteID {
			return true
		}
	}
	return false
}

const mcpGrantColumns = `g.id, g.organization_id, g.user_id, g.client_id, g.client_name, g.client_verified,
	g.redirect_uri, g.scope_all_sites, g.site_ids, g.created_at, g.last_used_at, g.expires_at,
	g.revoked_at, g.revoked_reason`

func scanMCPGrant(scan func(dest ...any) error, extra ...any) (*MCPGrant, error) {
	var g MCPGrant
	dest := []any{&g.ID, &g.OrganizationID, &g.UserID, &g.ClientID, &g.ClientName, &g.ClientVerified,
		&g.RedirectURI, &g.ScopeAllSites, pq.Array(&g.SiteIDs), &g.CreatedAt, &g.LastUsedAt, &g.ExpiresAt,
		&g.RevokedAt, &g.RevokedReason}
	if err := scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	if g.SiteIDs == nil {
		g.SiteIDs = []string{}
	}
	return &g, nil
}

// * MCPTokenPair is one issue of credentials: an access token and the refresh
// * token minted with it. Only hashes reach the database.
type MCPTokenPair struct {
	AccessHash       []byte
	AccessExpiresAt  time.Time
	RefreshHash      []byte
	RefreshExpiresAt time.Time
}

func insertMCPPair(ctx context.Context, tx *sql.Tx, grantID string, p MCPTokenPair) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mcp_tokens (token_hash, grant_id, kind, expires_at) VALUES ($1, $2, 'access', $3)`,
		p.AccessHash, grantID, p.AccessExpiresAt); err != nil {
		return fmt.Errorf("insert access token: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mcp_tokens (token_hash, grant_id, kind, expires_at, access_hash) VALUES ($1, $2, 'refresh', $3, $4)`,
		p.RefreshHash, grantID, p.RefreshExpiresAt, p.AccessHash); err != nil {
		return fmt.Errorf("insert refresh token: %w", err)
	}
	return nil
}

// * mcpGrantLockClass is the first key of CreateMCPGrant's advisory lock ("MCP").
const mcpGrantLockClass = 0x4D4350

// * CreateMCPGrant stores a new connection and its first token pair in one
// * transaction — the grant is created at the code's FIRST redemption, never
// * at approve, so an approval nobody redeemed leaves nothing behind (D-TM6).
// *
// * Any live grant the same user holds for the same client in the same
// * organisation is revoked in the same transaction ('replaced'): connecting
// * an assistant again is a reconnection, not a second connection, and it must
// * not quietly consume a second connection slot. The replaced grant ids are
// * returned so the caller can audit them.
// *
// * maxPerMember bounds the person's live connections in the organisation,
// * counted AFTER the replacement: over it, nothing is written and
// * ErrMCPConnectionLimit is returned (the whole transaction rolls back, the
// * replacement too). Approve checks the same bound first, with a message the
// * person reads; this is the invariant under concurrency (T18).
// *
// * MediumQueryTimeout, not Fast: this is a multi-statement transaction
// * (lock, replace, count, insert grant, insert two tokens, touch client)
// * that SERIALISES behind the same advisory lock as every other concurrent
// * redemption by the same person — the deadline has to cover the queue, not
// * one query. Two tabs approved together are the ordinary case; under CI's
// * shared load, redeeming with n=8 at once measured the whole group taking
// * up to ~6s at FastQueryTimeout's 3s, cancelling a live lock wait with
// * "canceling statement due to user request" and leaving a real redemption
// * to fail rather than merely replace. A customer hitting that on a slow
// * node would see their MCP client's "connect" button fail outright instead
// * of just connecting a beat late — worse than the extra latency this
// * buys. billing_tx.go's own multi-statement transactions already use
// * MediumQueryTimeout for the same reason.
func (c *Client) CreateMCPGrant(ctx context.Context, g *MCPGrant, pair MCPTokenPair, maxPerMember int) (created *MCPGrant, replaced []string, err error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: begin: %w", err)
	}
	defer tx.Rollback()

	// * Serialise with every other redemption by the same person in the same
	// * organisation — for ANY app. For the same app (two tabs approved at
	// * once), without it both UPDATEs below can find nothing committed to
	// * replace and both INSERT: two live grants. For different apps, without
	// * it two redemptions each count the other's uncommitted grant as absent
	// * and together pass the per-person bound (PULSE-52). Under READ COMMITTED
	// * each statement after the lock takes a new snapshot, so the one that
	// * waited sees what the other just committed. The partial unique index
	// * uq_mcp_grants_live_per_user_client is the same-app invariant underneath.
	// * The TWO-key form: Postgres keeps it apart from the single-bigint key
	// * space the sweep locks (sweeplock.go) and billing (billing_tx.go) use.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`,
		mcpGrantLockClass, g.OrganizationID+":"+g.UserID); err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: lock: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		UPDATE mcp_grants SET revoked_at = NOW(), revoked_reason = 'replaced'
		WHERE organization_id = $1 AND user_id = $2 AND client_id = $3 AND revoked_at IS NULL
		RETURNING id`, g.OrganizationID, g.UserID, g.ClientID)
	if err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: replace: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("create mcp grant: replace scan: %w", err)
		}
		replaced = append(replaced, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: replace: %w", err)
	}

	var live int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM mcp_grants
		WHERE organization_id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > NOW()`,
		g.OrganizationID, g.UserID).Scan(&live); err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: count: %w", err)
	}
	if live >= maxPerMember {
		return nil, nil, ErrMCPConnectionLimit
	}

	created, err = scanMCPGrant(tx.QueryRowContext(ctx, `
		INSERT INTO mcp_grants AS g (organization_id, user_id, client_id, client_name, client_verified,
			redirect_uri, scope_all_sites, site_ids, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING `+mcpGrantColumns,
		g.OrganizationID, g.UserID, g.ClientID, g.ClientName, g.ClientVerified,
		g.RedirectURI, g.ScopeAllSites, pq.Array(g.SiteIDs), pair.RefreshExpiresAt).Scan)
	if err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: insert: %w", err)
	}
	if err := insertMCPPair(ctx, tx, created.ID, pair); err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_clients SET last_used_at = NOW() WHERE client_id = $1`, g.ClientID); err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: touch client: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("create mcp grant: commit: %w", err)
	}
	return created, replaced, nil
}

// * MCPAccess is a presented access token resolved to its grant.
type MCPAccess struct {
	Grant          *MCPGrant
	TokenExpiresAt time.Time
	TokenRevoked   bool
}

// * GetMCPAccessToken resolves an access token's digest to its grant, in one
// * indexed lookup on every /mcp call. Like GetAPIKeyByHash it does NOT filter
// * liveness in SQL; the caller decides, so logging can tell "unknown" from
// * "dead" while the answer to the client stays identical.
func (c *Client) GetMCPAccessToken(ctx context.Context, hash []byte) (*MCPAccess, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var a MCPAccess
	var revokedAt *time.Time
	g, err := scanMCPGrant(c.getDB().QueryRowContext(ctx, `
		SELECT `+mcpGrantColumns+`, t.expires_at, t.revoked_at
		FROM mcp_tokens t JOIN mcp_grants g ON g.id = t.grant_id
		WHERE t.token_hash = $1 AND t.kind = 'access'`, hash).Scan, &a.TokenExpiresAt, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMCPTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get mcp access token: %w", err)
	}
	a.Grant, a.TokenRevoked = g, revokedAt != nil
	return &a, nil
}

// * GetMCPGrantByTokenHash resolves either token kind to its grant (for
// * /oauth/revoke and the refresh pre-check). Liveness is the caller's call.
func (c *Client) GetMCPGrantByTokenHash(ctx context.Context, hash []byte) (*MCPGrant, string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var kind string
	g, err := scanMCPGrant(c.getDB().QueryRowContext(ctx, `
		SELECT `+mcpGrantColumns+`, t.kind
		FROM mcp_tokens t JOIN mcp_grants g ON g.id = t.grant_id
		WHERE t.token_hash = $1`, hash).Scan, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrMCPTokenNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("get mcp grant by token: %w", err)
	}
	return g, kind, nil
}

// * MCPRefreshOutcome is what presenting a refresh token amounted to.
type MCPRefreshOutcome int

const (
	// * MCPRefreshRotated: the token was live; it is now retired and next is
	// * the connection's live pair.
	MCPRefreshRotated MCPRefreshOutcome = iota
	// * MCPRefreshRetry: the token was retired by a rotation at most
	// * MCPRefreshRetryWindow ago and that rotation's successor has never been
	// * used — a client whose response was lost is asking again (T9a, D-TM11).
	// * Successor holds the successor's refresh hash; the caller answers with
	// * the SAME pair (from its encrypted retry cache) or, if that is gone,
	// * calls SupersedeMCPRefreshSuccessor.
	MCPRefreshRetry
	// * MCPRefreshReuse: a retired token outside the window, or after its
	// * successor was used — a theft signal. The grant has been REVOKED in the
	// * same transaction (T9).
	MCPRefreshReuse
	// * MCPRefreshInvalid: unknown, not a refresh token, expired, revoked
	// * connection, or presented by another client. Nothing changes.
	MCPRefreshInvalid
)

// * MCPRefreshRetryWindow bounds the benign-retry rule (threat model T9a).
const MCPRefreshRetryWindow = 30 * time.Second

// * MCPRefreshResult is the outcome and the grant it concerned.
type MCPRefreshResult struct {
	Outcome   MCPRefreshOutcome
	Grant     *MCPGrant
	Successor []byte // MCPRefreshRetry only
}

// * RotateMCPRefreshToken exchanges a refresh token, in ONE transaction with
// * the presented row locked (SELECT … FOR UPDATE), so two concurrent refreshes
// * with the same token serialise: the first rotates, the second sees a token
// * retired seconds ago with an unused successor and is answered as a retry —
// * both get a usable result and the connection survives (T9a).
// *
// * beforeCommit runs after the new pair is written and BEFORE the commit. The
// * handler uses it to store the retry cache, so a concurrent refresh that
// * proceeds the moment this commit releases the lock always finds it.
func (c *Client) RotateMCPRefreshToken(ctx context.Context, hash []byte, clientID string, now time.Time,
	next MCPTokenPair, beforeCommit func(g *MCPGrant)) (*MCPRefreshResult, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("rotate mcp refresh: begin: %w", err)
	}
	defer tx.Rollback()

	var (
		kind                 string
		expiresAt            time.Time
		rotatedAt, revokedAt *time.Time
		successor            []byte
	)
	// * Lock the presented token and its grant ONLY. The successor is read by a
	// * SEPARATE statement below, after the lock is held: under READ COMMITTED a
	// * statement that waited on a row lock re-checks just the locked rows, and
	// * any other table in the same statement is still read from the snapshot
	// * taken BEFORE the wait — in which the concurrent rotation's successor
	// * does not exist yet. Joined here, a waiting refresh saw "no successor",
	// * called the retry theft and revoked the connection (caught by
	// * TestMCPOAuthConcurrentRefreshSerialises).
	g, err := scanMCPGrant(tx.QueryRowContext(ctx, `
		SELECT `+mcpGrantColumns+`, t.kind, t.expires_at, t.rotated_at, t.revoked_at, t.successor_hash
		FROM mcp_tokens t
		JOIN mcp_grants g ON g.id = t.grant_id
		WHERE t.token_hash = $1
		FOR UPDATE OF t, g`, hash).Scan,
		&kind, &expiresAt, &rotatedAt, &revokedAt, &successor)
	if errors.Is(err, sql.ErrNoRows) {
		return &MCPRefreshResult{Outcome: MCPRefreshInvalid}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("rotate mcp refresh: lookup: %w", err)
	}
	successorUnused := false
	if successor != nil {
		var succRotated, succRevoked sql.NullTime
		err := tx.QueryRowContext(ctx, `SELECT rotated_at, revoked_at FROM mcp_tokens WHERE token_hash = $1`,
			successor).Scan(&succRotated, &succRevoked)
		switch {
		case err == nil:
			successorUnused = !succRotated.Valid && !succRevoked.Valid
		case !errors.Is(err, sql.ErrNoRows):
			return nil, fmt.Errorf("rotate mcp refresh: successor: %w", err)
		}
	}
	res := &MCPRefreshResult{Grant: g}
	if kind != MCPTokenRefresh || g.ClientID != clientID || g.RevokedAt != nil {
		res.Outcome = MCPRefreshInvalid
		return res, nil
	}

	if rotatedAt != nil || revokedAt != nil {
		if rotatedAt != nil && revokedAt == nil && now.Sub(*rotatedAt) <= MCPRefreshRetryWindow && successorUnused {
			res.Outcome, res.Successor = MCPRefreshRetry, successor
			return res, nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE mcp_grants SET revoked_at = NOW(), revoked_reason = 'refresh_reuse'
			WHERE id = $1 AND revoked_at IS NULL`, g.ID); err != nil {
			return nil, fmt.Errorf("rotate mcp refresh: revoke on reuse: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("rotate mcp refresh: commit revoke: %w", err)
		}
		res.Outcome = MCPRefreshReuse
		return res, nil
	}
	if !now.Before(expiresAt) {
		res.Outcome = MCPRefreshInvalid
		return res, nil
	}

	if err := insertMCPPair(ctx, tx, g.ID, next); err != nil {
		return nil, fmt.Errorf("rotate mcp refresh: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE mcp_tokens SET rotated_at = $2, successor_hash = $3 WHERE token_hash = $1`,
		hash, now, next.RefreshHash); err != nil {
		return nil, fmt.Errorf("rotate mcp refresh: retire: %w", err)
	}
	// * last_used_at is NOT moved here: it means "last read analytics", which
	// * only an /mcp call does. A refresh keeps the connection alive; it reads
	// * nothing, and Connected apps must be able to say "never used".
	if _, err := tx.ExecContext(ctx, `
		UPDATE mcp_grants SET expires_at = $2 WHERE id = $1`,
		g.ID, next.RefreshExpiresAt); err != nil {
		return nil, fmt.Errorf("rotate mcp refresh: extend: %w", err)
	}
	g.ExpiresAt = next.RefreshExpiresAt
	if beforeCommit != nil {
		beforeCommit(g)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("rotate mcp refresh: commit: %w", err)
	}
	res.Outcome = MCPRefreshRotated
	return res, nil
}

// * SupersedeMCPRefreshSuccessor is the retry path when the encrypted retry
// * cache is gone (Redis restarted): the presented token's still-unused
// * successor pair is retired and next replaces it — the D-TM11 fallback. The
// * successor must still be unused and the window still open, re-checked under
// * the lock; otherwise nothing changes and ok is false.
func (c *Client) SupersedeMCPRefreshSuccessor(ctx context.Context, hash []byte, now time.Time, next MCPTokenPair) (ok bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("supersede mcp successor: begin: %w", err)
	}
	defer tx.Rollback()
	var (
		grantID    string
		rotatedAt  *time.Time
		successor  []byte
		succAccess []byte
		succRot    sql.NullTime
		succRev    sql.NullTime
	)
	// * Two statements, not a join, for the reason RotateMCPRefreshToken gives:
	// * a statement that waited on a lock sees its other tables as of before the
	// * wait, so a concurrent supersede's new successor would be invisible.
	err = tx.QueryRowContext(ctx, `
		SELECT grant_id, rotated_at, successor_hash FROM mcp_tokens
		WHERE token_hash = $1 AND revoked_at IS NULL
		FOR UPDATE`, hash).Scan(&grantID, &rotatedAt, &successor)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && successor == nil) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("supersede mcp successor: lookup: %w", err)
	}
	err = tx.QueryRowContext(ctx, `
		SELECT access_hash, rotated_at, revoked_at FROM mcp_tokens WHERE token_hash = $1 FOR UPDATE`,
		successor).Scan(&succAccess, &succRot, &succRev)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("supersede mcp successor: successor: %w", err)
	}
	if rotatedAt == nil || now.Sub(*rotatedAt) > MCPRefreshRetryWindow || succRot.Valid || succRev.Valid {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE mcp_tokens SET revoked_at = $3 WHERE token_hash = $1 OR token_hash = $2`,
		successor, succAccess, now); err != nil {
		return false, fmt.Errorf("supersede mcp successor: retire: %w", err)
	}
	if err := insertMCPPair(ctx, tx, grantID, next); err != nil {
		return false, fmt.Errorf("supersede mcp successor: %w", err)
	}
	// * rotated_at is left as it was: the window stays anchored to the FIRST
	// * rotation, so retries cannot extend it indefinitely.
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_tokens SET successor_hash = $2 WHERE token_hash = $1`,
		hash, next.RefreshHash); err != nil {
		return false, fmt.Errorf("supersede mcp successor: relink: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_grants SET expires_at = $2 WHERE id = $1`,
		grantID, next.RefreshExpiresAt); err != nil {
		return false, fmt.Errorf("supersede mcp successor: extend: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("supersede mcp successor: commit: %w", err)
	}
	return true, nil
}

// * RevokeMCPGrant ends a connection. When orgID is non-empty the revoke is
// * scoped to that organisation, so a grant id from another tenant revokes
// * nothing. A grant already revoked keeps its first timestamp and reason —
// * the interesting fact is when and why it FIRST stopped working. Returns
// * ErrMCPGrantNotFound when nothing live matched.
func (c *Client) RevokeMCPGrant(ctx context.Context, orgID, grantID, reason string) (*MCPGrant, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	g, err := scanMCPGrant(c.getDB().QueryRowContext(ctx, `
		UPDATE mcp_grants AS g SET revoked_at = NOW(), revoked_reason = $3
		WHERE g.id = $1 AND ($2 = '' OR g.organization_id::text = $2) AND g.revoked_at IS NULL
		RETURNING `+mcpGrantColumns, grantID, orgID, reason).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMCPGrantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("revoke mcp grant: %w", err)
	}
	return g, nil
}

// * GetMCPGrantByID loads one connection by id, revoked or not, in any
// * organisation: the operator revoke's way to tell "already revoked" (a
// * success, said so) from "no such connection" (404) after RevokeMCPGrant
// * matched nothing live. Returns ErrMCPGrantNotFound when no row has the id.
func (c *Client) GetMCPGrantByID(ctx context.Context, grantID string) (*MCPGrant, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	g, err := scanMCPGrant(c.getDB().QueryRowContext(ctx, `
		SELECT `+mcpGrantColumns+` FROM mcp_grants g WHERE g.id = $1`, grantID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMCPGrantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get mcp grant: %w", err)
	}
	return g, nil
}

// * ListMCPGrants returns an organisation's connections, newest first,
// * revoked ones included — a disconnected assistant is part of the
// * organisation's security history, as a revoked key is.
func (c *Client) ListMCPGrants(ctx context.Context, orgID string) ([]*MCPGrant, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+mcpGrantColumns+` FROM mcp_grants g
		WHERE g.organization_id = $1 ORDER BY g.created_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list mcp grants: %w", err)
	}
	defer rows.Close()
	out := []*MCPGrant{}
	for rows.Next() {
		g, err := scanMCPGrant(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list mcp grants: scan: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// * CountLiveMCPGrantsForMember counts one person's usable connections in an
// * organisation, for the per-person bound approve checks (PULSE-52; the same
// * predicate CreateMCPGrant enforces under its lock).
func (c *Client) CountLiveMCPGrantsForMember(ctx context.Context, orgID, userID string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var n int
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM mcp_grants
		WHERE organization_id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > NOW()`, orgID, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count live mcp grants for member: %w", err)
	}
	return n, nil
}

// * TouchMCPGrantLastUsed records use at most once a minute per grant: the
// * conditional UPDATE writes nothing on the hot path most of the time.
func (c *Client) TouchMCPGrantLastUsed(ctx context.Context, grantID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE mcp_grants SET last_used_at = NOW()
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '1 minute')`, grantID); err != nil {
		return fmt.Errorf("touch mcp grant: %w", err)
	}
	return nil
}

// * RevokeMCPGrantsForMember revokes a user's live connections in one
// * organisation — the member-removed and permission-lost lifecycle events
// * (design §3.8). Unlike API keys, a connection does NOT survive its
// * approver leaving. Returns the revoked grants for auditing.
func (c *Client) RevokeMCPGrantsForMember(ctx context.Context, orgID, userID, reason string) ([]*MCPGrant, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		UPDATE mcp_grants AS g SET revoked_at = NOW(), revoked_reason = $3
		WHERE g.organization_id = $1 AND g.user_id = $2 AND g.revoked_at IS NULL
		RETURNING `+mcpGrantColumns, orgID, userID, reason)
	if err != nil {
		return nil, fmt.Errorf("revoke member mcp grants: %w", err)
	}
	defer rows.Close()
	out := []*MCPGrant{}
	for rows.Next() {
		g, err := scanMCPGrant(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("revoke member mcp grants: scan: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// * DeleteMCPGrantsByUserID erases a user's connections everywhere, with their
// * tokens and usage rows (FK cascades) — the Art. 17 per-user cascade. A
// * connection is the user's own act of consent and carries their id; unlike
// * an API key it does not outlive them.
func (c *Client) DeleteMCPGrantsByUserID(ctx context.Context, userID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM mcp_grants WHERE user_id = $1`, userID)
	if err != nil {
		return 0, fmt.Errorf("delete user mcp grants: %w", err)
	}
	return res.RowsAffected()
}

// * DeleteMCPGrantsByOrganizationID removes an organisation's connections,
// * tokens and usage rows, for the organisation-delete cascade.
func (c *Client) DeleteMCPGrantsByOrganizationID(ctx context.Context, orgID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM mcp_grants WHERE organization_id = $1`, orgID)
	if err != nil {
		return 0, fmt.Errorf("delete org mcp grants: %w", err)
	}
	return res.RowsAffected()
}

// * MCPPurgeCounts is what one purge pass removed.
type MCPPurgeCounts struct {
	Tokens     int64
	Grants     int64
	DCRClients int64
}

// * purgeMCPGrantsQuery removes a connection 90 days after it was revoked or
// * lapsed. COALESCE(revoked_at, expires_at) IS that moment (expires_at is NOT
// * NULL), spelled exactly as idx_mcp_grants_purge is, so the daily purge reads
// * the index rather than scanning every connection ever made
// * (TestMCPOAuthPurgeUsesItsIndex EXPLAINs this very string).
const purgeMCPGrantsQuery = `DELETE FROM mcp_grants WHERE COALESCE(revoked_at, expires_at) < $1`

// * PurgeMCPExpired removes what can no longer matter:
// *   - tokens expired more than a day ago (a rotated refresh token is kept
// *     until its OWN expiry, so reuse detection outlives the rotation);
// *   - connections revoked or lapsed more than 90 days ago, with their usage
// *     rows (the usage trail's own retention is 90 days);
// *   - DCR registrations older than 30 days that never produced a connection
// *     (design §3.4) — a registration is free to make, so an unused one is
// *     the shape a phishing kit leaves behind.
func (c *Client) PurgeMCPExpired(ctx context.Context, now time.Time) (MCPPurgeCounts, error) {
	var out MCPPurgeCounts
	run := func(q string, into *int64, args ...any) error {
		qctx, cancel := withTimeout(ctx, SlowQueryTimeout)
		defer cancel()
		res, err := c.getDB().ExecContext(qctx, q, args...)
		if err != nil {
			return err
		}
		*into, _ = res.RowsAffected()
		return nil
	}
	if err := run(`DELETE FROM mcp_tokens WHERE expires_at < $1`, &out.Tokens, now.Add(-24*time.Hour)); err != nil {
		return out, fmt.Errorf("purge mcp tokens: %w", err)
	}
	if err := run(purgeMCPGrantsQuery, &out.Grants, now.Add(-90*24*time.Hour)); err != nil {
		return out, fmt.Errorf("purge mcp grants: %w", err)
	}
	if err := run(`
		DELETE FROM mcp_clients c
		WHERE c.kind = 'dcr' AND c.created_at < $1
		  AND NOT EXISTS (SELECT 1 FROM mcp_grants g WHERE g.client_id = c.client_id)`,
		&out.DCRClients, now.Add(-30*24*time.Hour)); err != nil {
		return out, fmt.Errorf("purge mcp dcr clients: %w", err)
	}
	return out, nil
}

// * HasLiveMCPGrant reports whether the user already has a usable connection
// * for this client in this organisation — the one a new approval would
// * replace, so the credential cap must not count it twice.
func (c *Client) HasLiveMCPGrant(ctx context.Context, orgID, userID, clientID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var ok bool
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM mcp_grants
		WHERE organization_id = $1 AND user_id = $2 AND client_id = $3
		  AND revoked_at IS NULL AND expires_at > NOW())`, orgID, userID, clientID).Scan(&ok); err != nil {
		return false, fmt.Errorf("has live mcp grant: %w", err)
	}
	return ok, nil
}
