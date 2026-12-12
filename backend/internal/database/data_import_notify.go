package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// * The two reads M13's inline notification producer needs beyond the import row itself (design
// * an internal note §3.10c, PULSE-121). Neither touches an
// * imported-data table: the site's name, calendar and deletion, and who in the workspace may act on
// * the site's import.

// DataImportNoticeSite is what a notification about a site's import says about the site.
type DataImportNoticeSite struct {
	Domain   string
	Timezone string
	// Deleted is sites.deleted_at IS NOT NULL. A soft-deleted site's import was failed
	// reconnect_required by the delete itself, and "connect again" would be false (M13-d).
	Deleted bool
}

// GetDataImportNoticeSite reads the site a notification is about, soft-deleted or not. Returns nil
// when the site no longer exists at all (a hard delete cascades its import away with it).
func (c *Client) GetDataImportNoticeSite(ctx context.Context, siteID string) (*DataImportNoticeSite, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var s DataImportNoticeSite
	var tz sql.NullString
	var deletedAt *time.Time
	err := c.getDB().QueryRowContext(ctx,
		`SELECT domain, timezone, deleted_at FROM sites WHERE id = $1`, siteID).Scan(&s.Domain, &tz, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get data import notice site: %w", err)
	}
	s.Timezone = tz.String
	s.Deleted = deletedAt != nil
	return &s, nil
}

// ListSiteMembersWithPermission returns the user ids of orgID's LIVE members whose role grants perm
// on siteID: the owner role (which holds every permission, as permissions.Resolver treats it), or a
// role whose permissions list it — and, for a site-scoped role, only with a role_site_grants row for
// this site. Sorted, so the audience a caller builds from it is stable.
//
// It is M13-f's fallback audience (design §3.10c): when the person who started an import is gone,
// the notification goes to whoever can act on the site's import, which is integrations.manage.
//
// 🔴 A ROW ALONE IS NOT ENOUGH, as IsOrgMember says: a team whose organizations row is gone (its
// members cascade away with it, migration 200) or an erased person is excluded even while a
// membership row survives them, or an erased account would be addressed.
func (c *Client) ListSiteMembersWithPermission(ctx context.Context, orgID, siteID, perm string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.user_id::text
		  FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1
		   AND (r.slug = 'owner' OR $3 = ANY(r.permissions))
		   AND (NOT r.site_scoped
		        OR EXISTS (SELECT 1 FROM role_site_grants g WHERE g.role_id = r.id AND g.site_id = $2))
		   AND EXISTS (SELECT 1 FROM organizations o WHERE o.id = $1)
		   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = m.user_id)
		 ORDER BY m.user_id`, orgID, siteID, perm)
	if err != nil {
		return nil, fmt.Errorf("list site members with permission: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list site members with permission: scan: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list site members with permission: iterate: %w", err)
	}
	return out, nil
}
