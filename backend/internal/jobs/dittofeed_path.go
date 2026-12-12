//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The path every moved email takes through Dittofeed (plan an internal note,
// "Phase 5 step 2 and Waves 2–3: the build"). The chokepoint (database.CreateAndFanoutEvent) asks DittofeedRouting
// whether a type goes through Dittofeed; if it does, the exact Iris request is stored in pulse-backend and Dittofeed
// gets the type and the dedup key only. The type's journey hands the key back to the message path as a
// MessageTypeRouted message, and deliverRoutedMessage produces the stored request. The latency probe takes the same
// path and is answered by deliverProbe.

const (
	// MessageTypeRouted is the message path's type for a message routed through Dittofeed: its message_id is the
	// dedup key the chokepoint stored the request under. The template sends {{ tags.triggeringMessageId }}, the
	// messageId of the event that started the journey (v0.23.0: event-entry runs start with it).
	MessageTypeRouted notifications.NotificationType = "pulse_message"
	// MessageTypeProbe is the latency probe's type: its message_id carries the instant it was sent.
	MessageTypeProbe notifications.NotificationType = database.LatencyProbeEvent
)

// ProbeUserID is the latency probe's Dittofeed user: one fixed id, never a workspace.
const ProbeUserID = "00000000-0000-4000-8000-000000000001"

// messageWaves is every type that moves to Dittofeed, and its wave. Wave 2: moments with time to spare; Wave 3:
// usage and account changes; Wave 4: the urgent ones, released only after the probe held its budget for a week, by
// an explicit release (ruled 05-11-2026). A type not listed never moves (lifecycle and Wave 1 types already start in
// Dittofeed; ID's sign-in mail stays direct, ruled 06-11-2026).
var messageWaves = map[notifications.NotificationType]int{
	notifications.SiteImportCompleted:    2,
	notifications.SiteImportStopped:      2,
	notifications.SiteReportReady:        2,
	notifications.SitePagespeedDrop:      2,
	notifications.SitePagespeedRecovered: 2,
	notifications.SitePagesDecayed:       2,
	notifications.SiteEventsRejected:     2,
	notifications.SiteInstallSilent:      2,
	notifications.SiteInstallRecovered:   2,
	// A goal's first conversion (copy round 9, N5): a moment with time to spare.
	notifications.SiteGoalFirstConversion: 2,
	// A site's best day and its visitor milestones (copy round 24): moments of closed days, with time to spare.
	notifications.SiteBestDay:        2,
	notifications.SiteVisitMilestone: 2,
	// A site's performance report (02-12-2026, the monitoring-on-by-default beta): a finished weekly or monthly run, with
	// time to spare. Its job decides the run and builds the numbers; Dittofeed hands each report back by its dedup key.
	notifications.SitePerformanceFirstReport: 2,
	notifications.SitePerformanceReport:      2,
	// The weekly summary (08-11-2026): Phase 5's scope listed it and no wave carried it. The Monday job still decides
	// when and builds the numbers; Dittofeed hands each workspace's summary back by id, as for every moved type.
	notifications.SummaryWeekly: 2,
	// The monthly summary (09-11-2026) rides with the weekly: its job still decides when and builds the numbers, and
	// Dittofeed hands each workspace's summary back by id, as for every moved type.
	notifications.SummaryMonthly: 2,
	// The yearly summary (first edition 1 January 2027) rides with the monthly, on the same terms.
	notifications.SummaryYearly: 2,
	// The daily summary rides with them: its job decides the day, builds the numbers and names its recipients (the
	// members who switched it on), and Dittofeed hands each workspace's day back by id with that recipient list.
	notifications.SummaryDaily: 2,

	notifications.BillingPageview80:           3,
	notifications.BillingPageview90:           3,
	notifications.BillingPageview100:          3,
	notifications.BillingPlanRenewed:          3,
	notifications.BillingSubscriptionCanceled: 3,
	notifications.BillingInvoiceSent:          3,
	notifications.BillingCreditNote:           3,
	// A member's role changed (copy round 9, N7): an account change.
	notifications.TeamRoleChanged: 3,
	// The plan has ended (09-11-2026): the billing pass's moment email, which no wave carried until the inventory of
	// that day found it.
	notifications.BillingPlanEnded: 3,
	// A team's payment method changed: an account change, told to everyone who can manage billing. Its producer (the
	// Mollie webhook) has no kill switch, like the other billing types here, so it has no messageSwitches entry.
	notifications.BillingPaymentMethodUpdated: 3,
	// An offer was made to a team (rulings D19 to D22, copy round 28): a billing moment, told to the people who can manage
	// billing. Like the other billing moment types it has no messageSwitches entry (its producer is the operator's
	// route). The reminders are lifecycle messages, not routed ones (lifecycleSwitchFor).
	notifications.BillingOfferMade: 3,
	// The inactive-workspace rule (Terms 14.3): the two warnings and the confirmation after a deletion, told to the
	// members. Like every Pulse email, they go through Dittofeed: the inactivedeletion job decides the day (it owns the
	// deletion date the warnings announce) and produces through CreateAndFanoutEvent, and Dittofeed hands each one back
	// by id. The warning's switch is in messageSwitches; the confirmation has none, on purpose (see there).
	notifications.AccountInactiveWarning: 3,
	notifications.AccountInactiveDeleted: 3,
	// The notice before a site's oldest data is first deleted (round 23): an account change with a month to spare, told
	// to the members who can export the data. The retentionnotice job decides the day; Dittofeed hands it back by id.
	notifications.AccountDataDeletionNotice: 3,

	notifications.UptimeMonitorDown:      4,
	notifications.UptimeMonitorRecovered: 4,
	notifications.UptimeSSLExpiring:      4,
	notifications.UptimeSSLExpiringSoon:  4, // the certificate's next steps (copy round 8) ride with the 14-day email
	notifications.UptimeSSLExpired:       4,
	notifications.UptimeDomainExpiring:   4, // a domain's expiry (iris migration 066) rides with the certificate emails
	notifications.BillingPaymentFailed:   4,
	// No automatic try of a failed payment is left (iris migration 068): it follows the payment-failed email.
	notifications.BillingRetriesEnded:   4,
	notifications.SecurityAPIKeyCreated: 4,
	// A dashboard shared by link (copy round 9, N6) rides with the API key: an access grant, urgent.
	notifications.SiteShareLinkEnabled: 4,
	// Someone joined through an invite link (copy round 18): an access grant to every site, so it rides with the share link.
	notifications.TeamMemberJoinedViaLink: 4,

	// Wave 5, the routed sends (09-11-2026): the emails pulse-backend sends itself, not as Iris events
	// (database.RouteSend). Their own release, because a replica still on the previous build would read a routed send
	// as an event; the senders are registered at boot (main.go), and a key with none is never routed.
	database.SendInvoiceEmail:       5,
	database.SendCreditNoteEmail:    5,
	database.SendPaymentFailedEmail: 5,
	// A Warden broadcast (13-11-2026): one routed send per broadcast, under database.SystemBroadcastUserID. Its sender
	// (api.RoutedBroadcastSender) makes the one Iris call the handler used to make, and writes the same audit rows.
	database.SendSystemBroadcast: 5,
	// The programme emails to an applicant (14-11-2026): one routed send per email, under
	// database.SystemProgrammeUserID; api.RoutedProgrammeEmailSender sends it (an approval's claim token is minted then).
	database.SendProgrammeEmail: 5,
}

var waveFlags = map[int]string{
	2: features.DittofeedRouteWave2,
	3: features.DittofeedRouteWave3,
	4: features.DittofeedRouteWave4,
	5: features.DittofeedRouteWave5,
}

// messageSwitches is the kill switch each moved type's producer asks (with the umbrella, through features.MaySend).
// Delivery asks the same again, so an email stopped while it was in Dittofeed stays stopped; a type its producer
// sends with no switch (PageSpeed, billing, uptime, the API key) is delivered with none, as before.
var messageSwitches = map[notifications.NotificationType]string{
	notifications.SiteImportCompleted:     features.DataImportNotifyDisabled,
	notifications.SiteImportStopped:       features.DataImportNotifyDisabled,
	notifications.SiteReportReady:         features.ReportSchedulesDisabled,
	notifications.SitePagesDecayed:        features.PageDecayWatchDisabled,
	notifications.SiteEventsRejected:      features.RejectedEventsNotifyDisabled,
	notifications.SiteInstallSilent:       features.InstallSilentNotifyDisabled,
	notifications.SiteInstallRecovered:    features.InstallSilentNotifyDisabled,
	notifications.SiteGoalFirstConversion: features.GoalFirstConversionDisabled,
	notifications.SummaryWeekly:           features.WeeklySummaryDisabled,
	notifications.SummaryMonthly:          features.MonthlySummaryDisabled,
	notifications.SummaryYearly:           features.YearlySummaryDisabled,
	notifications.SummaryDaily:            features.DailySummaryDisabled,
	notifications.SiteBestDay:             features.SiteMomentsDisabled,
	notifications.SiteVisitMilestone:      features.SiteMomentsDisabled,
	// A report still in Dittofeed when its switch is engaged stays unsent, as its job sends nothing new.
	notifications.SitePerformanceFirstReport: features.PerformanceReportsDisabled,
	notifications.SitePerformanceReport:      features.PerformanceReportsDisabled,
	// A warning announces a deletion the switch stops, so a warning still in Dittofeed when it is engaged stays unsent.
	// 🔑 The confirmation (AccountInactiveDeleted) has NO entry: it reports a deletion that already happened and is the
	// person's last email before their address is erased, so one already in Dittofeed is delivered whatever the
	// switches say. The job asks both switches before it produces one, so engaging either stops new confirmations.
	notifications.AccountInactiveWarning: features.InactiveDeletionDisabled,
	// A notice still in Dittofeed when its switch is engaged stays unsent, as a warning does.
	notifications.AccountDataDeletionNotice: features.DataDeletionNoticeDisabled,
}

// DittofeedRouting is the chokepoint's database.DittofeedRouter.
type DittofeedRouting struct {
	Flags features.Flags
}

// HasWave reports whether typ moves to Dittofeed at all.
func (r DittofeedRouting) HasWave(typ notifications.NotificationType) bool {
	_, ok := messageWaves[typ]
	return ok
}

// RouteViaDittofeed reports whether typ goes through Dittofeed now: its wave released and the bypass not engaged.
// Until the rules load the bypass counts as engaged (it fails closed) and every wave as off: today's path.
func (r DittofeedRouting) RouteViaDittofeed(typ notifications.NotificationType) bool {
	wave, ok := messageWaves[typ]
	if !ok {
		return false
	}
	if r.Flags.Disabled(features.DittofeedBypass, features.FailClosed) {
		return false
	}
	return r.Flags.Enabled(waveFlags[wave], features.Subject{})
}

// routedStore is what delivering a routed message needs.
type routedStore interface {
	GetDittofeedMessage(ctx context.Context, messageID string) (*database.DittofeedMessage, error)
	ClaimDittofeedMessage(ctx context.Context, messageID, outcome string, at time.Time) (bool, error)
	ProduceRoutedMessage(ctx context.Context, m *database.DittofeedMessage) error
	// GetOrganizationBilling reads the team's billing row for a type whose fact is checked again at delivery
	// (messageRechecks).
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
}

// messageRechecks are the moved types whose fact is checked again when the message comes back from Dittofeed, because
// it can stop being true between the produce and the delivery: the producer decided under the team's billing lock, and
// the journey or the safety net delivers minutes later. A message whose fact no longer holds is claimed as skipped and
// never produced. A type not listed is delivered as stored.
var messageRechecks = map[notifications.NotificationType]func(ctx context.Context, store routedStore, msg *database.DittofeedMessage,
	now time.Time) (still bool, why string, err error){
	// The retries-ended email (billing_retries_ended.go): the team paid, or a payment of the open amount is in flight,
	// or the end of the tries the email is about was reset.
	notifications.BillingRetriesEnded: retriesEndedStillTrue,
}

// Skip reasons of the routed path (beside SkipKillSwitch).
const (
	SkipAlreadyDelivered = "already_delivered" // delivered before (a retried webhook, or the safety net was first)
	SkipProbe            = "probe"             // the latency probe: measured, never produced
)

// deliverRoutedMessage produces a routed message that came back through the message path: the request its producer
// built, once. The workspace must be the one the message was routed for.
func deliverRoutedMessage(ctx context.Context, store routedStore, flags features.Flags, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.MessageID == "" {
		return LifecycleDelivery{}, fmt.Errorf("%w: a routed message needs its message_id", ErrLifecycleBadRequest)
	}
	msg, err := store.GetDittofeedMessage(ctx, m.MessageID)
	if errors.Is(err, database.ErrNoSuchDittofeedMessage) {
		return LifecycleDelivery{}, fmt.Errorf("%w: no message was routed under %q", ErrLifecycleBadRequest, m.MessageID)
	}
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if msg.OrgID != m.OrganizationID {
		return LifecycleDelivery{}, fmt.Errorf("%w: message %q was routed for another workspace", ErrLifecycleBadRequest, m.MessageID)
	}
	typ := notifications.NotificationType(msg.TypeKey)
	if msg.DeliveredAt != nil {
		metrics.MessagesDelivered.WithLabelValues(msg.TypeKey, "duplicate").Inc()
		return deliverySkipped(SkipAlreadyDelivered)
	}
	return deliverStored(ctx, store, flags, msg, typ, database.DittofeedMessageProduced, now)
}

// deliverStored claims a stored message with outcome (produced, or fallback for the safety net), re-asks its kill
// switches, and produces it. A claim another delivery won is skipped: the message is produced at most once from here.
func deliverStored(ctx context.Context, store routedStore, flags features.Flags, msg *database.DittofeedMessage, typ notifications.NotificationType, outcome string, now time.Time) (LifecycleDelivery, error) {
	if own, ok := messageSwitches[typ]; ok {
		if may, engaged := features.MaySend(flags, own); !may {
			if claimed, err := store.ClaimDittofeedMessage(ctx, msg.MessageID, database.DittofeedMessageSkipped, now); err != nil {
				return LifecycleDelivery{}, err
			} else if claimed {
				metrics.MessagesDelivered.WithLabelValues(msg.TypeKey, "skipped").Inc()
				slog.Info("routed message: skipped, a kill switch is engaged", "type", typ, "switch", engaged,
					"message_id", msg.MessageID)
			}
			return deliverySkipped(SkipKillSwitch)
		}
	}
	if recheck, ok := messageRechecks[typ]; ok {
		still, why, err := recheck(ctx, store, msg, now)
		if err != nil {
			return LifecycleDelivery{}, err
		}
		if !still {
			if claimed, err := store.ClaimDittofeedMessage(ctx, msg.MessageID, database.DittofeedMessageSkipped, now); err != nil {
				return LifecycleDelivery{}, err
			} else if claimed {
				metrics.MessagesDelivered.WithLabelValues(msg.TypeKey, "skipped").Inc()
				slog.Info("routed message: skipped, what it says no longer holds", "type", typ, "reason", why,
					"message_id", msg.MessageID)
			}
			return deliverySkipped(SkipNoLongerTrue)
		}
	}
	claimed, err := store.ClaimDittofeedMessage(ctx, msg.MessageID, outcome, now)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if !claimed {
		metrics.MessagesDelivered.WithLabelValues(msg.TypeKey, "duplicate").Inc()
		return deliverySkipped(SkipAlreadyDelivered)
	}
	if err := store.ProduceRoutedMessage(ctx, msg); err != nil {
		// * Claimed and not produced: a terminal Iris refusal (a producer bug, dead-lettered in iris_outbox for a
		// * human) or both stores down. Transient Iris failures never get here: they are spooled.
		metrics.MessagesDelivered.WithLabelValues(msg.TypeKey, "failed").Inc()
		return LifecycleDelivery{}, fmt.Errorf("produce routed message %s: %w", msg.MessageID, err)
	}
	metrics.MessagesDelivered.WithLabelValues(msg.TypeKey, outcome).Inc()
	return deliveryProduced(nil)
}

// probeMessageID is the probe's message id: the instant it was sent, in Unix nanoseconds.
func probeMessageID(sentAt time.Time) string {
	return string(MessageTypeProbe) + ":" + strconv.FormatInt(sentAt.UnixNano(), 10)
}

// parseProbeMessageID returns the instant a probe was sent, from its message id.
func parseProbeMessageID(id string) (time.Time, bool) {
	raw, ok := strings.CutPrefix(id, string(MessageTypeProbe)+":")
	if !ok {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, n), true
}

// deliverProbe measures a latency probe that came back through the message path and produces nothing. A probe more
// than a day old, or from the future by more than a minute (clocks), is a bad message, not a measurement.
func deliverProbe(m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.OrganizationID != ProbeUserID {
		return LifecycleDelivery{}, fmt.Errorf("%w: a probe comes from the probe user", ErrLifecycleBadRequest)
	}
	sentAt, ok := parseProbeMessageID(m.MessageID)
	if !ok {
		return LifecycleDelivery{}, fmt.Errorf("%w: %q is not a probe's message id", ErrLifecycleBadRequest, m.MessageID)
	}
	age := now.Sub(sentAt)
	if age < -time.Minute || age > 24*time.Hour {
		return LifecycleDelivery{}, fmt.Errorf("%w: probe %q is %s old", ErrLifecycleBadRequest, m.MessageID, age)
	}
	if age < 0 {
		age = 0
	}
	metrics.MessagesE2E.Observe(age.Seconds())
	return deliverySkipped(SkipProbe)
}
