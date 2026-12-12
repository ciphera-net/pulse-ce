package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
)

// A team's invoice, credit-note and failed-payment emails go to its owner, and to nobody else (ruling R141,
// 07-12-2026; an internal note). They go by user id: Iris resolves the
// person's address, and Pulse holds none (Ciphera ID is zero-knowledge). Until then they went to the billing email a
// team typed at checkout, a stored address the same ruling removes.

// TeamOwner is the member who holds a team's owner role.
type TeamOwner struct {
	UserID string
	// Owners is how many members hold the owner role. Pulse keeps exactly one (the guarded transfer,
	// organization_transfer.go); more than one is a state that should not exist. The earliest-joined owner is the one
	// returned, so every read gives the same answer, and BillingRecipient logs the count.
	Owners int
}

// GetTeamOwner returns the team's owner, or nil when no member holds its owner role. ErrNoSuchWorkspace when the team
// does not exist (deleted since the email was asked for).
func (c *Client) GetTeamOwner(ctx context.Context, orgID string) (*TeamOwner, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	var o TeamOwner
	// * count(*) OVER () is computed before the LIMIT, so it counts every owner row, not the one returned.
	err := c.getDB().QueryRowContext(ctx, `
		SELECT om.user_id, count(*) OVER ()
		  FROM organization_members om
		  JOIN organization_roles r
		    ON r.id = om.role_id
		   AND r.organization_id = om.organization_id
		   AND r.slug = 'owner'
		 WHERE om.organization_id = $1
		 ORDER BY om.joined_at, om.user_id
		 LIMIT 1`, orgID).Scan(&o.UserID, &o.Owners)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get team owner: %w", err)
	}
	return &o, nil
}

// TeamOwnerReader reads a team's owner (*Client). The billing email senders take it as an interface so their tests can
// name the owner without a database.
type TeamOwnerReader interface {
	GetTeamOwner(ctx context.Context, orgID string) (*TeamOwner, error)
}

// BillingRecipient returns the user id a team's invoice, credit-note and failed-payment emails go to: its owner.
// It returns "" with no error when the team has no owner or no longer exists; the caller then sends nothing and counts
// it. There is no fallback to a stored address, by design: the billing email is removed (R138, R141, R144), and a team
// always has an owner while it exists. An error is a failed read, which the caller treats as a failed send.
func BillingRecipient(ctx context.Context, r TeamOwnerReader, orgID string) (string, error) {
	o, err := r.GetTeamOwner(ctx, orgID)
	if errors.Is(err, ErrNoSuchWorkspace) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if o == nil {
		return "", nil
	}
	if o.Owners > 1 {
		slog.Warn("billing email: the team has more than one owner; it goes to the earliest", "org_id", orgID, "owners", o.Owners)
	}
	return o.UserID, nil
}
