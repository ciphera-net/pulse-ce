//go:build !community

package api

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/billing"
)

// cancelTeamSubscription cancels a team's live Mollie subscription before the team is deleted (team_delete.go).
// Mollie's answer that it is already canceled counts as done.
func cancelTeamSubscription(ctx context.Context, customerID, subscriptionID string) error {
	if err := billing.GlobalMollieClient().CancelSubscription(ctx, customerID, subscriptionID); err != nil && !isMollieAlreadyCanceled(err) {
		return err
	}
	return nil
}
