package database

import (
	"context"
	"fmt"
)

// Per-user GDPR erasure (P6 item 3, migration 167).
//
// 🔑 WHAT THIS EXISTS TO CLOSE. ciphera-id's EraseAccount reached exactly two
// pulse tables — notification_receipts, plus notification_deliveries by cascade
// — through POST /internal/users/:id/scrub-notifications. Everything else keyed
// to that user survived indefinitely, reachable by no code path at all.
//
// Every statement here is idempotent: ciphera-id does not retry today, but a
// repeated erase must be a clean no-op rather than an error, and the endpoint
// is the kind of thing an operator re-runs when they are unsure whether the
// first attempt landed.

// UserErasureCounts reports what each step actually removed, so a PARTIAL
// erasure can never be reported as a complete one — the same honesty
// ciphera-id's EraseResult applies to its relay leg. The three team-name
// counts (migration 260) are the person's key row and the sealed rows they
// sent and were sent, in every team, kept rows in teams they left included;
// the two team-email counts (migration 264) are the same for sealed emails.
type UserErasureCounts struct {
	Tombstoned            bool  `json:"tombstoned"`
	Memberships           int64 `json:"organization_members"`
	NotificationReceipts  int64 `json:"notification_receipts"`
	NotificationPrefs     int64 `json:"notification_preferences"`
	NotificationDigests   int64 `json:"notification_digest_sends"`
	AuditActorEmails      int64 `json:"org_audit_log_actor_emails_cleared"`
	OrphanSitesDeleted    int64 `json:"orphan_sites_deleted"`
	GSCConnections        int64 `json:"gsc_connections_severed"`
	UserPreferences       int64 `json:"user_preferences"`
	MCPConnections        int64 `json:"mcp_connections_deleted"`
	BarryTurns            int64 `json:"barry_turns_deleted"`
	BarryNoteAuthors      int64 `json:"barry_note_authors_cleared"`
	DataImports           int64 `json:"data_imports_severed"`
	TeamIdentityKeys      int64 `json:"team_identity_keys"`
	TeamNamesSent         int64 `json:"team_sealed_names_sent"`
	TeamNamesReceived     int64 `json:"team_sealed_names_received"`
	TeamEmailsSent        int64 `json:"team_sealed_emails_sent"`
	TeamEmailsReceived    int64 `json:"team_sealed_emails_received"`
	OrganizationsAffected int   `json:"organizations_affected"`

	// SiteConnectionApprovers: the site connections (migration 318) whose approver was this person. The connections
	// stay, as they are their sites'; only who approved them is forgotten.
	SiteConnectionApprovers int64 `json:"site_connection_approvers_cleared"`
}

// TombstoneUser records that a ciphera-id user is erased. Returns whether THIS
// call created the tombstone, so a repeat erase is distinguishable from a first.
//
// 🔴 THE ERASE HANDLER MUST CALL THIS FIRST. EnsureMembership re-creates an
// organization_members row from any still-valid session JWT when the lookup
// misses, and tokens live 15 minutes (access) against 30 days (refresh). Delete
// the membership before the tombstone exists and the row grows back during the
// erase itself. Migration 162 learned this on the organization axis; this is the
// same hole on the user axis.
func (c *Client) TombstoneUser(ctx context.Context, userID string) (first bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx,
		`INSERT INTO deleted_users (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, userID)
	if err != nil {
		return false, fmt.Errorf("tombstone user: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("tombstone user: rows affected: %w", err)
	}
	return rows > 0, nil
}

// IsUserTombstoned reports whether a user has been erased. EnsureMembership
// consults it before self-healing a member row.
func (c *Client) IsUserTombstoned(ctx context.Context, userID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var exists bool
	err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM deleted_users WHERE user_id = $1)`, userID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("is user tombstoned: %w", err)
	}
	return exists, nil
}

// ListOrgIDsByUserID returns every organization the user is a member of.
//
// 🔴 THIS QUERY DID NOT EXIST, AND THE WHOLE ENDPOINT HINGES ON IT. Pulse could
// delete ONE membership from ONE named org
// (DELETE /internal/organizations/:id/members/:userId — built, and never called
// from erasure) but had no way to ask "which orgs is this person in". Without it
// the caller would have to supply the list, and an id-supplied list DRIFTS from
// pulse's own mirror — which is precisely the divergence that leaves orphans
// behind.
func (c *Client) ListOrgIDsByUserID(ctx context.Context, userID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx,
		`SELECT organization_id FROM organization_members WHERE user_id = $1 ORDER BY organization_id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list org ids by user: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan org id: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate org ids: %w", err)
	}
	return out, nil
}

// DeleteOrgMembershipsByUserID removes the user from every organization.
func (c *Client) DeleteOrgMembershipsByUserID(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx, `DELETE FROM organization_members WHERE user_id = $1`, userID, "delete memberships")
}

// R2 (migration 171): DeleteNotificationPreferencesByUserID and
// DeleteNotificationDigestSendsByUserID are gone with their tables — the
// iris erasure hop owns those rows now, and the counts fields above are
// fed from its response.

// ClearOrgAuditActorEmail removes the readable identifier from audit rows the
// user authored, WITHOUT deleting the rows.
//
// 🔑 THE ROW STAYS, THE EMAIL GOES, AND THAT SPLIT IS THE POINT. org_audit_log
// is an organization's record of what was done to it; deleting entries would
// let an erasure rewrite another party's audit history. `actor_email` is
// PLAINTEXT (measured: 100 of 316 live rows carry one, across 12 distinct
// people) and is the only part that identifies a person — `actor_id` is an
// opaque uuid that, once the ciphera-id account is gone, resolves to nobody.
//
// So: null the email, keep the row and the uuid. The org keeps a complete and
// truthful log; the erased person is no longer named in it.
func (c *Client) ClearOrgAuditActorEmail(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx,
		`UPDATE org_audit_log SET actor_email = NULL WHERE actor_id = $1 AND actor_email IS NOT NULL`,
		userID, "clear audit actor emails")
}

// DeleteOrphanSitesByUserID deletes sites owned by this user that belong to NO
// organization. The sites-row delete cascades every site-scoped table.
//
// ⚠️ DELIBERATELY ONLY THE ORG-LESS ONES. `sites.user_id` is NOT NULL and is a
// FROZEN CREATOR RECORD that the codebase never updates on membership changes —
// an org-owned site belongs to the organization, and deleting it because its
// creator left would destroy a surviving customer's analytics. For those, the
// creator uuid is left in place: after erasure it points at an account that
// exists nowhere and identifies nobody.
//
// Measured 28-08-2026: zero org-less sites exist in production. The branch is
// kept correct rather than removed because the schema permits the state
// (organization_id is nullable) and the alternative is a site reachable by no
// deletion path at all.
func (c *Client) DeleteOrphanSitesByUserID(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx,
		`DELETE FROM sites WHERE user_id = $1 AND organization_id IS NULL`,
		userID, "delete orphan sites")
}

// DeleteGSCConnectionsByConnector severs every GSC connection the erased user
// authorised (G17, migration 168).
//
// 🔑 THE WHOLE ROW, AND ONLY THE ROW. The refresh token in it belongs to the
// same Google account as the address — erasing the name while keeping the
// credential would be incoherent — but the site's gsc_daily / gsc_data
// aggregates are ORGANIZATION data and are deliberately not touched (this is
// NOT DeleteGSCConnection, the disconnect, which purges them). The org
// reconnects with another account if it wants the sync back; that connect
// finds no row, cannot tell which property the rows came from, and deletes
// them before the new backfill (ConnectGSCConnection's ConnectNew).
//
// Rows with a NULL connector are untouched: nothing recorded who connected
// them and pulse cannot compare addresses it never learns, so severing them
// on anyone's erasure would damage a surviving customer on a guess.
func (c *Client) DeleteGSCConnectionsByConnector(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx, `DELETE FROM gsc_connections WHERE connected_by_user_id = $1`, userID, "sever gsc connections")
}

// execCount runs a single-parameter statement and returns rows affected.
func (c *Client) execCount(ctx context.Context, query, arg, what string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, query, arg)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("%s: rows affected: %w", what, err)
	}
	return n, nil
}
