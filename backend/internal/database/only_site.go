package database

import (
	"context"
	"database/sql"
	"fmt"
)

// OnlySiteDomain is the domain of the workspace's only live site that is not the demo, "" when it has none or several
// (ask 18, ruled 29-11-2026; plan an internal note, "Rulings on the
// rounds"). Most workspaces have one site, and an email about the whole workspace ("your sites") then names it instead.
// GetOrgFirstData and GetOrgDormancy compute the same in their own queries; this is the plan-end emails' read.
func (c *Client) OnlySiteDomain(ctx context.Context, orgID string) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var only sql.NullString
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT CASE WHEN count(*) = 1 THEN min(domain) END
		  FROM sites
		 WHERE organization_id = $1
		   AND deleted_at IS NULL
		   AND NOT is_demo`, orgID).Scan(&only); err != nil {
		return "", fmt.Errorf("only site domain: %w", err)
	}
	return only.String, nil
}
