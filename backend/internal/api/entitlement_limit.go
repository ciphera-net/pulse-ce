//go:build !community

package api

import (
	"context"
	"fmt"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
)

// Cloud only: the per-site ingest cap scales with the team's paid plan. The Community Edition has no plans to pay
// for, so it never attaches this loader and every site keeps the event rate limiter's flat floor.

// EntitlementBillingStore is the narrow DB surface EntitlementLimitLoader needs —
// scoped to exactly the read it makes, matching this file's other single-purpose
// store interfaces (EventIngestionStore above).
type EntitlementBillingStore interface {
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
}

// EntitlementLimitLoader builds a ratelimit.EntitlementLimitFunc that resolves an
// organization's current plan pageview limit via ONE organization_billing read —
// the same read refreshHardCeilingFlag makes (billing_handlers.go) — plus
// billing.ResolveEntitlement (PULSE-166).
//
// This function itself does no caching: it is the "cheapest existing billing read"
// wired at the composition root (cmd/server/main.go) into
// ratelimit.EventRateLimiter.WithEntitledLimit, which is what keeps it off the
// per-event ingest hot path via its own in-process per-org cache and TTL.
func EntitlementLimitLoader(db EntitlementBillingStore) ratelimit.EntitlementLimitFunc {
	return func(ctx context.Context, orgID string) (int64, error) {
		orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
		if err != nil {
			return 0, fmt.Errorf("entitled limit: get billing row: %w", err)
		}
		input := billing.EntitlementInput{HasBillingRow: false}
		if orgBilling != nil {
			input = billing.EntitlementInputForRow(
				orgBilling.SubscriptionStatus, orgBilling.PageviewLimit, orgBilling.BillingSubscriptionID)
		}
		return billing.ResolveEntitlement(input).PlanLimit, nil
	}
}
