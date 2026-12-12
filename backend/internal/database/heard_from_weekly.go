//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// HeardFromTeam is one team as the weekly numbers count it (GET /internal/admin/heard-from/weekly, Warden's page): when
// it was created, its outcome, and the three billing fields billing.ResolveEntitlement decides "paying" from. Nothing
// that names the team is read: no id, no name, no slug, and never the words under "Other".
type HeardFromTeam struct {
	CreatedAt time.Time
	// HeardFrom is the stored outcome (HeardFromOutcomes), nil while the team's question is open.
	HeardFrom *string
	// HasBillingRow is false for a team with no organization_billing row: the free plan, never paying.
	HasBillingRow      bool
	SubscriptionStatus string
	PageviewLimit      int64
	// SubscriptionID is the Mollie subscription id, read only because billing.ResolveEntitlement tells a paid
	// subscription from a grant by whether it is empty. It never leaves the handler.
	SubscriptionID string
}

// ListHeardFromTeams reads every team created in [from, to), with its outcome and its billing row. A team deleted since
// is gone from organizations and is not counted.
func (c *Client) ListHeardFromTeams(ctx context.Context, from, to time.Time) ([]HeardFromTeam, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT o.created_at, o.heard_from, b.organization_id IS NOT NULL,
		       COALESCE(b.subscription_status, ''), COALESCE(b.pageview_limit, 0), COALESCE(b.billing_subscription_id, '')
		  FROM organizations o
		  LEFT JOIN organization_billing b ON b.organization_id = o.id
		 WHERE o.created_at >= $1 AND o.created_at < $2`, from, to)
	if err != nil {
		return nil, fmt.Errorf("list heard from teams: %w", err)
	}
	defer rows.Close()
	out := []HeardFromTeam{}
	for rows.Next() {
		var t HeardFromTeam
		var heard sql.NullString
		if err := rows.Scan(&t.CreatedAt, &heard, &t.HasBillingRow, &t.SubscriptionStatus, &t.PageviewLimit, &t.SubscriptionID); err != nil {
			return nil, fmt.Errorf("list heard from teams: scan: %w", err)
		}
		if heard.Valid {
			t.HeardFrom = &heard.String
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list heard from teams: %w", err)
	}
	return out, nil
}
