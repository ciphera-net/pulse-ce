package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The previous bot filter's Postgres tables outlive its code by one step: nothing writes them since
// the bot filter's switch, and Cerberus v2's PR 3 (an internal note
// §7) takes a final dump and drops them. Until then a site's rows still leave them when its data does,
// so the final dump keeps nothing a retention period or a reset has removed. These two go with the
// tables.

// DeleteSessionHoldsBefore removes the holds of siteID whose whole range lies before `before`:
// retention deletes the site's rows in ClickHouse (eventstore), and a hold on a session with no row
// left hides nothing. A session that spans the cutoff keeps its hold.
func (c *Client) DeleteSessionHoldsBefore(ctx context.Context, siteID string, before time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM cerberus_session_holds WHERE site_id = $1 AND last_at < $2`, siteID, before.UTC())
	if err != nil {
		return 0, fmt.Errorf("delete holds before: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// deleteSiteHolds removes every hold of a site in the caller's transaction (the analytics reset).
func (c *Client) deleteSiteHolds(ctx context.Context, tx *sql.Tx, siteID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM cerberus_session_holds WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete site holds: %w", err)
	}
	return nil
}
