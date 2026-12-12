package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// InactivityRow is one workspace as the inactive-workspace rule reads it (Terms 14.3; package inactivedeletion): the
// facts its quiet day is computed from, and the two that exempt it. Every time is the newest of its kind, nil when the
// workspace has none.
type InactivityRow struct {
	OrganizationID string
	CreatedAt      time.Time
	// Members is how many people belong to the workspace. Zero is an orphan: a sole owner erased on the legacy path.
	Members int
	// LastActiveAt is the newest organization_members.last_active_at, stamped on authenticated requests since
	// 26-09-2026 (nil for a member who has not used Pulse since then).
	LastActiveAt *time.Time
	// LastJoinedAt is the newest organization_members.joined_at: a member who just joined has not been idle for 90 days.
	LastJoinedAt *time.Time
	// LastEventAt is the newest sites.last_event_at over the workspace's live sites that are not the demo.
	LastEventAt *time.Time
	// Paying: a plan other than free whose status is active, trialing or past_due. A granted plan (no Mollie
	// subscription) counts: the rule exempts "a workspace on a paid plan", and a grant is one.
	Paying bool
	// HasDemo: the workspace holds the demo site, which is never deleted by this rule.
	HasDemo bool
}

// ListInactivityRows reads every workspace once, with the facts the inactive-workspace rule needs. Sites that are
// soft-deleted are left out (their data goes with the 7-day purge); the demo site's events never count as activity.
func (c *Client) ListInactivityRows(ctx context.Context) ([]InactivityRow, error) {
	return c.inactivityRows(ctx, nil)
}

// GetInactivityRow reads one workspace as ListInactivityRows does; nil when there is no such workspace.
func (c *Client) GetInactivityRow(ctx context.Context, orgID string) (*InactivityRow, error) {
	rows, err := c.inactivityRows(ctx, &orgID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// inactivityRows is the one query behind both readers: every workspace, or the one named.
func (c *Client) inactivityRows(ctx context.Context, orgID *string) ([]InactivityRow, error) {
	rows, err := c.getDB().QueryContext(ctx, `
		WITH m AS (
			SELECT organization_id, count(*) AS members, max(last_active_at) AS last_active, max(joined_at) AS last_joined
			  FROM organization_members
			 GROUP BY organization_id
		), s AS (
			SELECT organization_id,
			       max(last_event_at) FILTER (WHERE NOT is_demo) AS last_event,
			       bool_or(is_demo) AS has_demo
			  FROM sites
			 WHERE deleted_at IS NULL AND organization_id IS NOT NULL
			 GROUP BY organization_id
		)
		SELECT o.id, o.created_at, coalesce(m.members, 0), m.last_active, m.last_joined, s.last_event,
		       coalesce(b.subscription_status IN ('active', 'trialing', 'past_due') AND coalesce(b.plan_id, 'free') <> 'free', false),
		       coalesce(s.has_demo, false)
		  FROM organizations o
		  LEFT JOIN m ON m.organization_id = o.id
		  LEFT JOIN s ON s.organization_id = o.id
		  LEFT JOIN organization_billing b ON b.organization_id = o.id
		 WHERE $1::uuid IS NULL OR o.id = $1::uuid
		 ORDER BY o.created_at`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list inactivity rows: %w", err)
	}
	defer rows.Close()
	var out []InactivityRow
	for rows.Next() {
		var r InactivityRow
		var lastActive, lastJoined, lastEvent sql.NullTime
		if err := rows.Scan(&r.OrganizationID, &r.CreatedAt, &r.Members, &lastActive, &lastJoined, &lastEvent,
			&r.Paying, &r.HasDemo); err != nil {
			return nil, fmt.Errorf("scan inactivity row: %w", err)
		}
		r.LastActiveAt = nullTimePtr(lastActive)
		r.LastJoinedAt = nullTimePtr(lastJoined)
		r.LastEventAt = nullTimePtr(lastEvent)
		out = append(out, r)
	}
	return out, rows.Err()
}

// InactivityMemberFact is one member of one workspace as the operator's inactivity view reads it (Warden's Inactivity
// page): who, when they joined, when they last used Pulse, and in how many OTHER workspaces they are. A warning tells a
// member in no other workspace that their Ciphera ID account goes too.
type InactivityMemberFact struct {
	OrganizationID string
	UserID         string
	// JoinedAt is nil only for a row written before joined_at was stamped.
	JoinedAt *time.Time
	// LastActiveAt is nil for a member who has not used Pulse since 26-09-2026, when it began to be stamped.
	LastActiveAt *time.Time
	// OtherWorkspaces is counted as ListInactivityWorkspaceMembers counts it: the member's other memberships.
	OtherWorkspaces int
}

// ListInactivityMemberFacts reads every member of every workspace in one query, for the operator's inactivity view
// (GET /internal/admin/inactivity). Ids and times only: Pulse holds no name or address for a person.
func (c *Client) ListInactivityMemberFacts(ctx context.Context) ([]InactivityMemberFact, error) {
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id::text, user_id::text, joined_at, last_active_at,
		       count(*) OVER (PARTITION BY user_id) - 1
		  FROM organization_members
		 ORDER BY organization_id, joined_at NULLS LAST, user_id`)
	if err != nil {
		return nil, fmt.Errorf("list inactivity member facts: %w", err)
	}
	defer rows.Close()
	var out []InactivityMemberFact
	for rows.Next() {
		var m InactivityMemberFact
		var joined, lastActive sql.NullTime
		if err := rows.Scan(&m.OrganizationID, &m.UserID, &joined, &lastActive, &m.OtherWorkspaces); err != nil {
			return nil, fmt.Errorf("scan inactivity member fact: %w", err)
		}
		m.JoinedAt = nullTimePtr(joined)
		m.LastActiveAt = nullTimePtr(lastActive)
		out = append(out, m)
	}
	return out, rows.Err()
}

// InactivityHistory is what the rule has done so far: the workspaces it deleted and the Ciphera ID accounts erased
// after them.
type InactivityHistory struct {
	WorkspacesDeleted int
	AccountsErased    int
}

// GetInactivityHistory counts the rule's deletions and erases, ever (the ledger is never pruned).
func (c *Client) GetInactivityHistory(ctx context.Context) (InactivityHistory, error) {
	var h InactivityHistory
	err := c.getDB().QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM inactive_workspace_episodes WHERE deleted_at IS NOT NULL),
		       (SELECT count(*) FROM inactive_workspace_members WHERE id_outcome = 'erased')`).
		Scan(&h.WorkspacesDeleted, &h.AccountsErased)
	if err != nil {
		return h, fmt.Errorf("read inactivity history: %w", err)
	}
	return h, nil
}
