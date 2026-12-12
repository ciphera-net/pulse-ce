package database

import (
	"context"
	"fmt"
)

// Org-deletion support: the org-wide mirror cleanups the delete handler was
// missing (F-D3, migration 162). Every statement here is idempotent —
// DeleteTeamCascade's callers retry, and a repeat run must be a clean no-op,
// never an error.
//
// PULSE-94 Phase 7 (design §7 Phase 7, §12's 28-09-2026 log entry): the
// tombstone this file used to write (`deleted_organizations`, TombstoneOrganization/
// IsOrganizationTombstoned) is gone. It existed to stop a still-valid session
// JWT from self-healing a member row back into existence mid-delete; every
// writer capable of doing that (EnsureMembership, RequirePermission's lazy
// upsert, ResolveTeam's claim heal) is deleted in the same phase, so there is
// nothing left that could race a delete this way. What replaces it is
// migration 200's foreign key: `organizations` row deletion (the LAST
// statement DeleteTeamCascade runs, see team_delete.go) cascades to any
// member/role/invite-link row still standing, which is a correctness
// guarantee Postgres enforces rather than a race window every writer had to
// remember to check.

// DeleteAPIKeysByOrganizationID hard-deletes an org's API keys (api_key_usage
// cascades, migration 113). Deletion, not revocation, because organization_roles
// cleanup follows and api_keys.role_id is ON DELETE RESTRICT — a revoked key
// still pins its role row.
func (c *Client) DeleteAPIKeysByOrganizationID(ctx context.Context, orgID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM api_keys WHERE organization_id = $1`, orgID)
	if err != nil {
		return 0, fmt.Errorf("delete org api keys: %w", err)
	}
	return res.RowsAffected()
}

// DeleteOrgMembersByOrganizationID removes the org's member mirror rows.
func (c *Client) DeleteOrgMembersByOrganizationID(ctx context.Context, orgID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM organization_members WHERE organization_id = $1`, orgID)
	if err != nil {
		return 0, fmt.Errorf("delete org members: %w", err)
	}
	return res.RowsAffected()
}

// DeleteOrgRolesByOrganizationID removes the org's role rows (role_site_grants
// cascades, migration 105). MUST run after api-key and member deletion: both
// tables FK organization_roles (api_keys RESTRICT, organization_members via
// fk_member_role).
func (c *Client) DeleteOrgRolesByOrganizationID(ctx context.Context, orgID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM organization_roles WHERE organization_id = $1`, orgID)
	if err != nil {
		return 0, fmt.Errorf("delete org roles: %w", err)
	}
	return res.RowsAffected()
}
