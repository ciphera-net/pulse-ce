//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The billing pass's card read (copy round 8 N4, "card expires before the next charge"; plan
// an internal note). Mollie sends no webhook when a card nears its expiry,
// so the pass reads each renewing subscription's mandate at most once a day and stores the card's last valid day
// (migration 259). The lifecycle feed turns it into the card_expiring fact, Dittofeed times the two emails, and the
// lifecycle message path re-checks it (wave1_deliver.go, deliverCardExpiring).

const (
	// cardExpiryReadEvery is how long a mandate's read stays fresh. A card's expiry moves only when its holder adds
	// a new card (a new mandate, which clears the read at once) or a card scheme updates it in place, so once a day is
	// ample for an email that goes 30 and 7 days ahead.
	cardExpiryReadEvery = 24 * time.Hour
	// cardExpiryReadsPerPass bounds one pass's Mollie calls (the pass is hourly; a backlog drains over several).
	cardExpiryReadsPerPass = 50
	// cardExpiryPassBudget bounds one pass's time on the reads: they run inside the billing pass's 10-minute lock, with
	// the rest of the pass still to do after them. A pass starts no read once the budget is spent, so it overruns it by
	// one read at most (the Mollie client's own timeout); what is left waits for the next pass, oldest read first.
	cardExpiryPassBudget = 2 * time.Minute
)

// cardExpiryStore is what the card read uses of *database.Client.
type cardExpiryStore interface {
	ListCardExpiryChecksDue(ctx context.Context, checkedBefore time.Time, limit int) ([]database.CardExpiryCheck, error)
	RecordCardExpiry(ctx context.Context, orgID, mandateID string, expiresOn *time.Time, checkedAt time.Time) (bool, error)
}

// mandateCardReader is the one Mollie call the card read needs (billing.MollieAPI has it).
type mandateCardReader interface {
	GetMandateCardExpiry(ctx context.Context, customerID, mandateID string) (*time.Time, error)
}

// refreshCardExpiries reads the card behind every due mandate and stores what it found, within
// cardExpiryPassBudget by clock. A failed read is logged, counted and left for the next pass; a mandate Mollie no longer
// holds is stored as no card, since there is no card left to warn about, and so is a read Mollie refuses for good (a
// 4xx asking again will not change): stamped, it is read again tomorrow instead of first in every hourly pass. Never
// fails the pass: the card email is the only thing that depends on it.
func refreshCardExpiries(ctx context.Context, store cardExpiryStore, mollie mandateCardReader, now time.Time, clock func() time.Time) {
	started := clock()
	due, err := store.ListCardExpiryChecksDue(ctx, now.Add(-cardExpiryReadEvery), cardExpiryReadsPerPass)
	if err != nil {
		metrics.BillingCardExpiryReads.WithLabelValues("error").Inc()
		slog.Error("billing lifecycle: list card expiry reads failed", "component", "billing", "error", err)
		return
	}
	for i, ce := range due {
		if ctx.Err() != nil {
			return
		}
		if spent := clock().Sub(started); spent >= cardExpiryPassBudget {
			slog.Info("billing lifecycle: card expiry reads stopped at their time budget; the rest wait for the next pass",
				"component", "billing", "read", i, "left", len(due)-i, "spent", spent.Round(time.Second))
			return
		}
		expires, err := mollie.GetMandateCardExpiry(ctx, ce.CustomerID, ce.MandateID)
		outcome := "card"
		switch {
		case err != nil && billing.IsMollieNotFound(err):
			expires, outcome = nil, "not_found"
		case err != nil && billing.IsMollieRefusal(err):
			slog.Warn("billing lifecycle: Mollie refused the card expiry read; stored as no card, read again tomorrow",
				"component", "billing", "org_id", ce.OrganizationID, "error", err)
			expires, outcome = nil, "refused"
		case err != nil:
			metrics.BillingCardExpiryReads.WithLabelValues("error").Inc()
			slog.Warn("billing lifecycle: read card expiry failed; read again next pass", "component", "billing",
				"org_id", ce.OrganizationID, "error", err)
			continue
		case expires == nil:
			outcome = "no_card"
		}
		written, err := store.RecordCardExpiry(ctx, ce.OrganizationID, ce.MandateID, expires, now)
		if err != nil {
			metrics.BillingCardExpiryReads.WithLabelValues("error").Inc()
			slog.Error("billing lifecycle: record card expiry failed", "component", "billing", "org_id", ce.OrganizationID, "error", err)
			continue
		}
		if !written {
			outcome = "replaced"
		}
		metrics.BillingCardExpiryReads.WithLabelValues(outcome).Inc()
	}
}
