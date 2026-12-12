package database

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// Routed sends (plan an internal note, "The four direct billing emails
// through Dittofeed"): emails pulse-backend hands to Iris's /v1/send itself, a dedicated template and sometimes a PDF,
// instead of producing an Iris event. Each moves through Dittofeed under a send key of its own: its track event's
// name, its journey's entry and its routed message's type_key. Iris never sees these keys, so they are not
// notification types, and the notifications registry stays Iris's list.
const (
	// SendInvoiceEmail is the invoice email with its PDF (odoosync); its in-app event, billing_invoice_sent, follows a
	// successful send.
	SendInvoiceEmail notifications.NotificationType = "billing_invoice_email"
	// SendCreditNoteEmail is the refund's credit-note email with its PDF (odoosync).
	SendCreditNoteEmail notifications.NotificationType = "billing_credit_note_email"
	// SendPaymentFailedEmail is the dunning email a failed payment sends (the Mollie webhook).
	SendPaymentFailedEmail notifications.NotificationType = "billing_payment_failed_email"
	// SendSystemBroadcast is a Warden broadcast, an announcement or a maintenance notice (13-11-2026, ruling:
	// every Pulse email goes through Dittofeed). It is ONE call to Iris's admin broadcast, which fans out to the chosen
	// workspaces and people and keeps the announcement record, so it moves as one routed send, never as one event per
	// workspace (that would make one announcement per workspace). It belongs to no single workspace, so it is routed
	// under SystemBroadcastUserID.
	SendSystemBroadcast notifications.NotificationType = "system_broadcast"
	// SendProgrammeEmail is an open-source or startup programme email to the applicant (14-11-2026, ruling):
	// the application arrived, its decision (an approval carries the single-use claim link), or the approval re-sent
	// with a fresh link. Routed under SystemProgrammeUserID: an applicant usually has no workspace yet.
	SendProgrammeEmail notifications.NotificationType = "programme_application_email"
)

// SystemBroadcastUserID is the Dittofeed user a broadcast is routed under: one fixed id, never a workspace, like the
// latency probe's user. The lifecycle feed's stray sweep keeps it (it erases every other user that is no workspace).
const SystemBroadcastUserID = "00000000-0000-4000-8000-000000000002"

// SystemProgrammeUserID is the Dittofeed user the programme emails are routed under, for the same reason: one fixed
// id, never a workspace, kept by the lifecycle feed's stray sweep.
const SystemProgrammeUserID = "00000000-0000-4000-8000-000000000003"

// RoutedSender sends a routed send that Dittofeed, or the safety net, handed back: the email its producer would have
// sent, rebuilt from the stored request. ProduceRoutedMessage calls it after the message is claimed, so at most once
// from there; the producer's own guard covers its direct path and its retries.
type RoutedSender func(ctx context.Context, m *DittofeedMessage) error

// SetRoutedSender wires the sender for a send key at boot. A key with no sender is never routed (RouteSend), so a
// message is never stored that nothing could deliver.
func (c *Client) SetRoutedSender(key notifications.NotificationType, s RoutedSender) {
	if c.routedSenders == nil {
		c.routedSenders = map[notifications.NotificationType]RoutedSender{}
	}
	c.routedSenders[key] = s
}

// RouteSend is the chokepoint's rule for a send (CreateAndFanoutEvent takes the same decision for an event). It
// answers whether the caller sends now:
//   - the send does not move (no Dittofeed, no wave or its wave not released, the bypass, no sender): yes, directly;
//   - routed, and handed back by its journey or the safety net: yes;
//   - routed and waiting: no. The sender registered for key sends it when its journey hands it back, or the safety net
//     does after dittofeedFallbackAfter.
//
// The first ask for a message id stores the message and writes its outbox row (StoreDittofeedMessage); request is what
// the sender needs to rebuild the email, never an address. Every error answers yes, as a failed route produces an
// event directly: the caller's own guard (the invoice claim, the webhook claim) keeps the email exactly-once either way.
func (c *Client) RouteSend(ctx context.Context, key notifications.NotificationType, orgID, messageID string, request json.RawMessage) bool {
	r := c.dittofeedRouter
	if r == nil || !r.HasWave(key) || c.routedSenders[key] == nil {
		return true
	}
	if !r.RouteViaDittofeed(key) {
		metrics.MessagesRouted.WithLabelValues(string(key), "iris").Inc()
		return true
	}
	stored, outcome, err := c.DittofeedMessageOutcome(ctx, messageID)
	if err == nil && stored {
		return outcome != ""
	}
	fresh := false
	if err == nil {
		fresh, err = c.StoreDittofeedMessage(ctx, messageID, string(key), orgID, request, time.Now())
	}
	if err != nil {
		metrics.MessagesRouted.WithLabelValues(string(key), "direct_after_route_failure").Inc()
		slog.Error("dittofeed route of a send failed; sending directly", "key", key, "org_id", orgID,
			"message_id", messageID, "error", err)
		return true
	}
	if fresh {
		metrics.MessagesRouted.WithLabelValues(string(key), "dittofeed").Inc()
	}
	// * Not fresh: another caller stored it between the read and the insert, and it waits for the same journey.
	return false
}
