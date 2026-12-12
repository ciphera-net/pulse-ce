package database

import (
	"context"
	"fmt"
)

// ListOrgMembersWithPermission returns the user ids of orgID's LIVE members whose role grants perm: the owner role
// (which holds every permission, as permissions.Resolver treats it), or a role whose permissions list it, custom roles
// included. Sorted, so the audience a caller builds from it is stable.
//
// It is ListSiteMembersWithPermission for a permission that belongs to the workspace, not to a site (billing.manage):
// there is no site to grant, and the routes behind such a permission carry no site id, so RequirePermission applies no
// site-scope check to them. A site-scoped role that holds the permission therefore holds it for the workspace, and is
// listed.
//
// 🔴 A ROW ALONE IS NOT ENOUGH, as IsOrgMember says: an erased person is excluded even while a membership row survives
// them, or an erased account would be addressed. The organizations check is the site lister's, kept so the two agree
// (migration 200's foreign key already takes a gone team's members with it).
func (c *Client) ListOrgMembersWithPermission(ctx context.Context, orgID, perm string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.user_id::text
		  FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1
		   AND (r.slug = 'owner' OR $2 = ANY(r.permissions))
		   AND EXISTS (SELECT 1 FROM organizations o WHERE o.id = $1)
		   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = m.user_id)
		 ORDER BY m.user_id`, orgID, perm)
	if err != nil {
		return nil, fmt.Errorf("list org members with permission: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list org members with permission: scan: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list org members with permission: iterate: %w", err)
	}
	return out, nil
}
