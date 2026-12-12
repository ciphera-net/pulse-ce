//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// The plan-end emails' sentence about the data (round 23, D3 A, ruled 28-11-2026; plan
// an internal note, "The data-deletion notice (R2)"). Since 07-11-2026 a team
// whose paid plan or grant ends keeps the old plan's period for 30 days (D16), then the free plan's 6 months apply and
// the next daily purge deletes what is older. Both emails said the data stays, and quoted the free plan before that day;
// they now carry the hold's last day, whether a site holds older data, and the free plan as billing counts it.

// oldestVisitReader is what planEndRetentionFacts reads: database.Client in production.
type oldestVisitReader interface {
	OldestCountedPageview(ctx context.Context, orgID string) (time.Time, bool, error)
}

// planEndRetentionFacts measures what a plan-end email says about the data when the hold ends at holdUntil: the free
// plan's numbers (its events, its ceiling, its period and its sites, each read from billing and the plan table), and
// whether the workspace's oldest counted visit is older than the free period on that day (the
// purge's own cutoff, database.EventsRetentionCutoff). A failed read states the rule anyway (OlderData with the day):
// "visits and events older than 6 months are kept until 28 May, then deleted" is true whether or not any exist, where
// "your data stays in place" might not be.
func planEndRetentionFacts(ctx context.Context, store oldestVisitReader, orgID string, holdUntil time.Time) notifications.PlanEndRetention {
	months := plans.SiteRetentionMonths(billing.FreePlanID)
	r := notifications.PlanEndRetention{
		FreeEventLimit:      billing.FreeEventLimit,
		FreeEventCeiling:    billing.FreeEventLimit * billing.HardCeilingMultiplier,
		FreeRetentionMonths: months,
		FreeSiteLimit:       plans.SiteLimit(billing.FreePlanID),
	}
	older := true
	oldest, found, err := store.OldestCountedPageview(ctx, orgID)
	if err != nil {
		slog.Warn("plan-end email: the oldest visit could not be read; the email states the deletion rule", "org_id", orgID, "error", err)
	} else {
		older = found && oldest.Before(database.EventsRetentionCutoff(months, holdUntil))
	}
	if older {
		r.OlderData = true
		r.HoldUntil = holdUntil.UTC().Format(time.DateOnly)
	}
	return r
}

// onlySiteReader reads the domain of a workspace's only live site (database.Client.OnlySiteDomain).
type onlySiteReader interface {
	OnlySiteDomain(ctx context.Context, orgID string) (string, error)
}

// onlySiteDomain names the workspace's only site for an email about the whole workspace (ask 18, ruled 29-11-2026):
// "" when it has several or none, or when the read fails, and the email then keeps its plural, which is true either way.
func onlySiteDomain(ctx context.Context, r onlySiteReader, orgID string) string {
	d, err := r.OnlySiteDomain(ctx, orgID)
	if err != nil {
		slog.Warn("plan-end email: the workspace's only site could not be read; the email keeps its plural", "org_id", orgID, "error", err)
		return ""
	}
	return d
}

// planEndingHoldUntil is the hold's last day for a plan that ends on endsOn (a civil UTC day): a cancellation moves to
// the free plan at its effective instant, on endsOn (database.FinalizeCanceledSubscriptions), a grant on the day after
// its last day (database.GrantExpiredSQLPredicate); the hold lasts plans.PlanEndRetentionHoldDays from the move.
func planEndingHoldUntil(endsOn time.Time, reason string) time.Time {
	move := endsOn
	if reason == database.PlanEndGrant {
		move = endsOn.AddDate(0, 0, 1)
	}
	return move.AddDate(0, 0, plans.PlanEndRetentionHoldDays)
}
