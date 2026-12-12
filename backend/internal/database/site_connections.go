package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The connections a platform app makes to a site (migration 318): today the WordPress plugin's "Connect to Pulse"
// (an internal note §2.10; review
// an internal note). The pending approval and the one-time code are NOT
// here: they live in Redis for minutes and are spent with GETDEL. A row is written when the plugin swaps its code.
//
// 🔑 A connection is the SITE's, not a person's (review S20): it reads only whether the site receives visits, so a
// member who approved it and later leaves the team, or loses the role, does not end it. The team is the site's own
// (sites.organization_id), read by a join, never stored here.

// ErrSiteConnectionNotFound: no live connection answers the lookup (an unknown or revoked token, a connection of
// another site, or a site that waits to be deleted). Callers answer every one of these the same way.
var ErrSiteConnectionNotFound = errors.New("site connection not found")

const (
	// SiteConnectionWordPress is the WordPress plugin. The migration's CHECK is the vocabulary (append-only).
	SiteConnectionWordPress = "wordpress"

	// Why a connection stopped (the migration's CHECK; append-only).
	SiteConnectionRevokedByUser     = "user"        // ended from Pulse (DELETE /api/v1/sites/:id/connections/:id)
	SiteConnectionRevokedByPlugin   = "plugin"      // the plugin's Disconnect or uninstall (POST /oauth/wordpress/revoke)
	SiteConnectionRevokedReplaced   = "replaced"    // the oldest beyond MaxLiveSiteConnections
	SiteConnectionRevokedCodeReplay = "code_replay" // the code that made it was presented a second time

	// MaxLiveSiteConnections bounds the live connections of one site and platform: every subsite of a subdirectory
	// network connects to one Pulse site with its own token, and repeated approvals (review S3) leave at most this
	// many behind. A new connection revokes the oldest beyond it.
	MaxLiveSiteConnections = 10

	// siteConnectionTouchEvery is how often last_used_at moves: at most once an hour, so a status read every few
	// seconds writes nothing.
	siteConnectionTouchEvery = time.Hour

	// siteConnectionsLockClass is the first key of CreateSiteConnection's advisory lock ("WPC"), the two-int32 form.
	// Distinct from 4207 to 4212 and from mcpGrantLockClass (0x4D4350); the single-bigint locks (sweeps, billing,
	// rollups) live in a key space Postgres keeps apart from this one.
	siteConnectionsLockClass = 0x575043
)

// SiteConnection is one connection, as Pulse may show it to the site's team. The token's hash is not in it.
type SiteConnection struct {
	ID            string     `json:"id"`
	Platform      string     `json:"platform"`
	SiteID        string     `json:"site_id"`
	ApprovedBy    *string    `json:"-"`
	Host          string     `json:"host"`
	PluginVersion *string    `json:"plugin_version"`
	CreatedAt     time.Time  `json:"created_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	RevokedAt     *time.Time `json:"-"`
	RevokedReason *string    `json:"-"`
}

const siteConnectionColumns = `id::text, platform, site_id::text, approved_by::text, host, plugin_version, created_at,
	last_used_at, revoked_at, revoked_reason`

func scanSiteConnection(scan func(dest ...any) error) (*SiteConnection, error) {
	var sc SiteConnection
	if err := scan(&sc.ID, &sc.Platform, &sc.SiteID, &sc.ApprovedBy, &sc.Host, &sc.PluginVersion, &sc.CreatedAt,
		&sc.LastUsedAt, &sc.RevokedAt, &sc.RevokedReason); err != nil {
		return nil, err
	}
	return &sc, nil
}

// NewSiteConnection is what CreateSiteConnection stores.
type NewSiteConnection struct {
	Platform      string
	SiteID        string
	ApprovedBy    string // "" for nobody (never in practice: an approval has a person)
	Host          string
	PluginVersion string // "" when the plugin did not say
	TokenHash     []byte // sha256 of the status token
}

// CreateSiteConnection stores a new live connection and, in the same transaction, revokes ('replaced') the oldest
// live connections of the same site and platform beyond maxLive, counting the new one. It returns the new row and the
// ids it revoked, for the caller's audit rows. The new connection itself is never among them.
//
// Every writer for a site goes one at a time, under an advisory lock of the site's own: without it two connections
// made together could each count the other as absent and leave maxLive + 1 live.
func (c *Client) CreateSiteConnection(ctx context.Context, n NewSiteConnection, maxLive int) (created *SiteConnection, replaced []string, err error) {
	if maxLive < 1 {
		return nil, nil, fmt.Errorf("create site connection: maxLive %d", maxLive)
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create site connection: begin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`,
		siteConnectionsLockClass, n.SiteID+":"+n.Platform); err != nil {
		return nil, nil, fmt.Errorf("create site connection: lock: %w", err)
	}
	created, err = scanSiteConnection(tx.QueryRowContext(ctx, `
		INSERT INTO site_connections (platform, site_id, approved_by, host, token_hash, plugin_version)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, NULLIF($6, ''))
		RETURNING `+siteConnectionColumns,
		n.Platform, n.SiteID, n.ApprovedBy, n.Host, n.TokenHash, n.PluginVersion).Scan)
	if err != nil {
		return nil, nil, fmt.Errorf("create site connection: insert: %w", err)
	}
	// * The new row is kept whatever the clocks say; of the others, the newest maxLive-1 stay live.
	rows, err := tx.QueryContext(ctx, `
		UPDATE site_connections SET revoked_at = NOW(), revoked_reason = 'replaced'
		 WHERE id IN (
			SELECT id FROM site_connections
			 WHERE site_id = $1 AND platform = $2 AND revoked_at IS NULL AND id <> $3
			 ORDER BY created_at DESC, id DESC
			OFFSET $4)
		RETURNING id::text`, n.SiteID, n.Platform, created.ID, maxLive-1)
	if err != nil {
		return nil, nil, fmt.Errorf("create site connection: replace: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("create site connection: replace scan: %w", err)
		}
		replaced = append(replaced, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("create site connection: replace: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("create site connection: commit: %w", err)
	}
	return created, replaced, nil
}

// SiteConnectionStatus is what a live status token stands for: its connection, and the three columns of its site
// that the install status is worked out from (InstallStatusAt).
type SiteConnectionStatus struct {
	ConnectionID    string
	SiteID          string
	LastUsedAt      *time.Time
	FirstEventAt    *time.Time
	LastEventAt     *time.Time
	QuietAfterHours *int
}

// GetLiveSiteConnectionByTokenHash resolves a status token's hash to its live connection and its site. An unknown
// hash, a revoked connection and a site that waits to be deleted are all ErrSiteConnectionNotFound: the caller answers
// them alike (review S6).
func (c *Client) GetLiveSiteConnectionByTokenHash(ctx context.Context, hash []byte) (*SiteConnectionStatus, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var s SiteConnectionStatus
	err := c.getDB().QueryRowContext(ctx, `
		SELECT sc.id::text, sc.site_id::text, sc.last_used_at, s.first_event_at, s.last_event_at, s.quiet_after_hours
		  FROM site_connections sc
		  JOIN sites s ON s.id = sc.site_id
		 WHERE sc.token_hash = $1 AND sc.revoked_at IS NULL AND s.deleted_at IS NULL`, hash).
		Scan(&s.ConnectionID, &s.SiteID, &s.LastUsedAt, &s.FirstEventAt, &s.LastEventAt, &s.QuietAfterHours)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSiteConnectionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get site connection by token: %w", err)
	}
	return &s, nil
}

// TouchSiteConnection moves a live connection's last_used_at to now, at most once an hour: a write is made only when
// the stored instant is older than that (or absent). It reports whether it wrote.
func (c *Client) TouchSiteConnection(ctx context.Context, id string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE site_connections SET last_used_at = NOW()
		 WHERE id = $1 AND revoked_at IS NULL
		   AND (last_used_at IS NULL OR last_used_at < NOW() - make_interval(secs => $2))`,
		id, siteConnectionTouchEvery.Seconds())
	if err != nil {
		return false, fmt.Errorf("touch site connection: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("touch site connection: rows affected: %w", err)
	}
	return n > 0, nil
}

// RevokedSiteConnection is a connection a revoke ended, with what its audit row names: the site's team and its
// registered address.
type RevokedSiteConnection struct {
	ID             string
	SiteID         string
	OrganizationID string // "" for a site with no team (none exist)
	Domain         string
	Reason         string
}

// revokeSiteConnectionsWhere ends every live connection matching cond (with args from $2 on; $1 is the reason) and
// returns them with their site's team and address.
func (c *Client) revokeSiteConnectionsWhere(ctx context.Context, cond, reason string, args ...any) ([]RevokedSiteConnection, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		WITH ended AS (
			UPDATE site_connections SET revoked_at = NOW(), revoked_reason = $1
			 WHERE revoked_at IS NULL AND `+cond+`
			RETURNING id, site_id)
		SELECT e.id::text, e.site_id::text, COALESCE(s.organization_id::text, ''), s.domain
		  FROM ended e JOIN sites s ON s.id = e.site_id`, append([]any{reason}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("revoke site connection: %w", err)
	}
	defer rows.Close()
	var out []RevokedSiteConnection
	for rows.Next() {
		r := RevokedSiteConnection{Reason: reason}
		if err := rows.Scan(&r.ID, &r.SiteID, &r.OrganizationID, &r.Domain); err != nil {
			return nil, fmt.Errorf("revoke site connection: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("revoke site connection: %w", err)
	}
	return out, nil
}

// RevokeSiteConnectionByTokenHash ends the live connection a status token names. It answers nil, nil when no live
// connection has that hash (unknown, or already ended): revoking is idempotent (RFC 7009's rule).
func (c *Client) RevokeSiteConnectionByTokenHash(ctx context.Context, hash []byte, reason string) (*RevokedSiteConnection, error) {
	got, err := c.revokeSiteConnectionsWhere(ctx, `token_hash = $2`, reason, hash)
	if err != nil || len(got) == 0 {
		return nil, err
	}
	return &got[0], nil
}

// RevokeSiteConnection ends one live connection of one site. ErrSiteConnectionNotFound when the site has no live
// connection with that id (unknown, already ended, or another site's).
func (c *Client) RevokeSiteConnection(ctx context.Context, siteID, connectionID, reason string) (*RevokedSiteConnection, error) {
	got, err := c.revokeSiteConnectionsWhere(ctx, `id = $2 AND site_id = $3`, reason, connectionID, siteID)
	if err != nil {
		return nil, err
	}
	if len(got) == 0 {
		return nil, ErrSiteConnectionNotFound
	}
	return &got[0], nil
}

// RevokeSiteConnectionByID ends one live connection by its id alone, for the code replay (the code knows the
// connection, not its site). nil, nil when it is unknown or already ended.
func (c *Client) RevokeSiteConnectionByID(ctx context.Context, connectionID, reason string) (*RevokedSiteConnection, error) {
	got, err := c.revokeSiteConnectionsWhere(ctx, `id = $2`, reason, connectionID)
	if err != nil || len(got) == 0 {
		return nil, err
	}
	return &got[0], nil
}

// ListLiveSiteConnections returns a site's live connections, newest first.
func (c *Client) ListLiveSiteConnections(ctx context.Context, siteID string) ([]*SiteConnection, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+siteConnectionColumns+`
		  FROM site_connections
		 WHERE site_id = $1 AND revoked_at IS NULL
		 ORDER BY created_at DESC, id DESC`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list site connections: %w", err)
	}
	defer rows.Close()
	out := []*SiteConnection{}
	for rows.Next() {
		sc, err := scanSiteConnection(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list site connections: scan: %w", err)
		}
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list site connections: %w", err)
	}
	return out, nil
}

// SiteConnectionRetention is how long a revoked connection is kept: the daily purge deletes it 30 days after it was
// revoked (design §2.10, B7). A live connection is never purged.
const SiteConnectionRetention = 30 * 24 * time.Hour

// PurgeRevokedSiteConnections deletes the connections revoked before cutoff (reads idx_site_connections_revoked).
func (c *Client) PurgeRevokedSiteConnections(ctx context.Context, cutoff time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM site_connections WHERE revoked_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("purge site connections: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("purge site connections: rows affected: %w", err)
	}
	return n, nil
}

// EraseSiteConnectionApprovers forgets userID as the approver of every connection (the erase step): the connections
// stay, as they are the sites' (review S20). Idempotent.
func (c *Client) EraseSiteConnectionApprovers(ctx context.Context, userID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `UPDATE site_connections SET approved_by = NULL WHERE approved_by = $1`, userID)
	if err != nil {
		return 0, fmt.Errorf("erase site connection approvers: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("erase site connection approvers: rows affected: %w", err)
	}
	return n, nil
}
