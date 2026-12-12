package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"
)

// The two reads behind the demo site's write fence (an internal note
// §5b E8). The demo site (sites.is_demo, migration 245) is a synthetic site: its rows are written only by its own
// generator and its .example domain resolves nowhere, so a member's write to it, or the deletion of the team that
// holds it, must be refused before it does anything.

// IsDemoSite reports whether siteID is the demo site, soft-deleted or not (the row is still the demo's).
//
// A site that does not exist is not the demo site, and neither is an id Postgres cannot read as a uuid at all
// (22P02, or 22021 for bytes it cannot store): both are (false, nil), so a malformed :id reaches its handler, which
// answers it as it always did. Any other failure is an error, and the fence reads it as "may be the demo" and
// refuses the write.
//
// 🔑 siteID goes to Postgres as given, so Postgres decides which spellings name the demo site, exactly as it does for
// the handler's own lookup (upper case, braces, no hyphens, hyphens between any two groups of four digits).
func (c *Client) IsDemoSite(ctx context.Context, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var isDemo bool
	err := c.getDB().QueryRowContext(ctx, `SELECT is_demo FROM sites WHERE id = $1`, siteID).Scan(&isDemo)
	switch {
	case errors.Is(err, sql.ErrNoRows), isUnreadableUUID(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("is demo site: %w", err)
	}
	return isDemo, nil
}

// OrgHoldsDemoSite reports whether the team owns the demo site, soft-deleted or not: deleting that team would
// destroy the public demo with it.
func (c *Client) OrgHoldsDemoSite(ctx context.Context, orgID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var holds bool
	err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sites WHERE organization_id = $1 AND is_demo)`, orgID).Scan(&holds)
	if err != nil {
		return false, fmt.Errorf("org holds demo site: %w", err)
	}
	return holds, nil
}

// isUnreadableUUID reports Postgres refusing to read a value as a uuid: invalid_text_representation (the text is not
// a uuid) or character_not_in_repertoire (a NUL or a byte sequence its encoding cannot store, which a decoded URL
// path can carry). Nothing else a plain `id = $1` lookup can raise belongs here.
func isUnreadableUUID(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && (pqErr.Code == "22P02" || pqErr.Code == "22021")
}
