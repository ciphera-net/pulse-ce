package database

import (
	"context"
	"fmt"
	"time"
)

// The first-conversion sweep's state on goals (migration 262; copy round 9, N5, plan
// an internal note): first_conversion_checked_until is how far a goal's events
// have been read, NULL for a goal created before the migration (never watched), and first_conversion_on the site-local
// day of the first counted conversion, written once. Every write is guarded by the cursor the sweep read, so two passes
// can never both advance one goal, and a goal's first conversion is recorded exactly once.

// GoalAwaitingFirstConversion is a watched goal with no conversion found yet, on a live site of a workspace that
// exists: the sweep reads its events from CheckedUntil on.
type GoalAwaitingFirstConversion struct {
	GoalID         string
	SiteID         string
	OrganizationID string
	Name           string
	EventName      string
	CheckedUntil   time.Time
}

// ListGoalsAwaitingFirstConversion returns at most limit watched goals, the least recently read first: not converted,
// on a site that is not deleted and not a demo, in a workspace that exists.
func (c *Client) ListGoalsAwaitingFirstConversion(ctx context.Context, limit int) ([]GoalAwaitingFirstConversion, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT g.id, g.site_id, s.organization_id, g.name, g.event_name, g.first_conversion_checked_until
		  FROM goals g
		  JOIN sites s ON s.id = g.site_id
		  JOIN organizations o ON o.id = s.organization_id
		 WHERE g.first_conversion_on IS NULL
		   AND g.first_conversion_checked_until IS NOT NULL
		   AND s.deleted_at IS NULL
		   AND NOT s.is_demo
		 ORDER BY g.first_conversion_checked_until, g.id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list goals awaiting first conversion: %w", err)
	}
	defer rows.Close()
	var out []GoalAwaitingFirstConversion
	for rows.Next() {
		var g GoalAwaitingFirstConversion
		if err := rows.Scan(&g.GoalID, &g.SiteID, &g.OrganizationID, &g.Name, &g.EventName, &g.CheckedUntil); err != nil {
			return nil, fmt.Errorf("list goals awaiting first conversion: scan: %w", err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list goals awaiting first conversion: %w", err)
	}
	return out, nil
}

// AdvanceGoalFirstConversionCheck records that a goal's events from `from` to `to` hold no counted conversion. It
// writes only while the cursor is still `from` and nothing was recorded, and reports whether it did.
func (c *Client) AdvanceGoalFirstConversionCheck(ctx context.Context, goalID string, from, to time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE goals SET first_conversion_checked_until = $3
		 WHERE id = $1 AND first_conversion_checked_until = $2 AND first_conversion_on IS NULL`, goalID, from, to)
	if err != nil {
		return false, fmt.Errorf("advance goal first conversion check: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("advance goal first conversion check: %w", err)
	}
	return n > 0, nil
}

// RecordGoalFirstConversion records a goal's first counted conversion on day (YYYY-MM-DD, the site's), found between
// `from` and `to`. It writes only while the cursor is still `from`, nothing was recorded and the goal still counts
// eventName (a goal re-pointed at another event mid-read is read again), and reports whether it did: the caller sends
// the email only then.
func (c *Client) RecordGoalFirstConversion(ctx context.Context, goalID, eventName string, from, to time.Time, day string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE goals SET first_conversion_on = $5::date, first_conversion_checked_until = $4
		 WHERE id = $1 AND event_name = $2 AND first_conversion_checked_until = $3 AND first_conversion_on IS NULL`,
		goalID, eventName, from, to, day)
	if err != nil {
		return false, fmt.Errorf("record goal first conversion: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record goal first conversion: %w", err)
	}
	return n > 0, nil
}
