package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// GetOrganizationBySlug reads one team by its slug, or nil, nil when there is none. organizations.slug is UNIQUE
// across every team, so the lookup is never ambiguous, and it is exact: slugs are stored lower case and a
// differently-cased spelling is a different (absent) slug. The row is read exactly as GetOrganizationByID reads it
// (organizationColumns, scanOrganization).
//
// Its first caller is the demo site's provisioning, which probes the demo team by its slug before it creates one.
func (c *Client) GetOrganizationBySlug(ctx context.Context, slug string) (*Organization, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	org, err := scanOrganization(c.getDB().QueryRowContext(ctx, `
		SELECT `+organizationColumns+`
		  FROM organizations
		 WHERE slug = $1`,
		slug,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get organization by slug: %w", err)
	}
	return org, nil
}
