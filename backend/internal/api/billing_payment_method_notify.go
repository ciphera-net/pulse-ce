//go:build !community

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// paymentMethodNoticeStore is what announcing a payment method change needs; *database.Client satisfies it.
type paymentMethodNoticeStore interface {
	ListOrgMembersWithPermission(ctx context.Context, orgID, perm string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// paymentMethodChanged reports whether storing the mandate next over the one the workspace had is a change of payment
// method. An empty next is no payment method at all (Mollie sent no mandate, which ApplyMandateUpdate would still
// store), and the same mandate again is the method it already had.
func paymentMethodChanged(previous, next string) bool { return next != "" && next != previous }

// announcePaymentMethodUpdated produces billing_payment_method_updated to everyone in the workspace whose role grants
// billing.manage, named one by one: never the team fan-out, which an empty recipient list would mean, so a workspace
// with nobody who manages billing is told nothing and logged. Whoever changed the method is never named (Iris holds no
// names); the day is the one Mollie says the payment that set up the new method was paid, so a redelivered webhook
// states the same day.
//
// The key carries the Mollie payment, which the webhook claims once: one email per card change. Best-effort: the new
// method is stored and the claim done, so a failed email must not fail the webhook (a 500 would only make Mollie
// redeliver a delivery the ledger answers as a duplicate).
func announcePaymentMethodUpdated(ctx context.Context, db paymentMethodNoticeStore, orgID, paymentID string, changedAt time.Time) {
	managers, err := db.ListOrgMembersWithPermission(ctx, orgID, string(permissions.BillingManage))
	if err != nil {
		slog.Error("payment method updated: could not list who manages billing; nobody told", "error", err,
			"orgID", orgID, "paymentID", paymentID)
		return
	}
	if len(managers) == 0 {
		slog.Warn("payment method updated: nobody in the team can manage billing; nobody told",
			"orgID", orgID, "paymentID", paymentID)
		return
	}
	to := make([]messaging.Subject, 0, len(managers))
	for _, userID := range managers {
		to = append(to, messaging.Subject{SubjectType: messaging.SubjectTypeUser, SubjectRef: userID})
	}
	payload, err := json.Marshal(notifications.BillingPaymentMethodUpdatedPayload{ChangedOn: changedAt.UTC().Format(time.DateOnly)})
	if err != nil {
		slog.Error("payment method updated: could not marshal the notification", "error", err, "orgID", orgID, "paymentID", paymentID)
		return
	}
	linkURL, linkLabel := "/settings/organization/billing", "view_billing"
	if _, _, err := db.CreateAndFanoutEvent(ctx, orgID, notifications.BillingPaymentMethodUpdated, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: "billing_payment_method_updated:" + orgID + ":" + paymentID, Recipients: to}); err != nil {
		slog.Error("payment method updated: failed to announce the change", "error", err, "orgID", orgID, "paymentID", paymentID)
	}
}
