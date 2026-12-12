//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// The offer reminders (billing_offer_ending; rulings D19 to D22 of copy round 28, plan
// an internal note section 6c). Dittofeed times them on the feed's
// offer_notice_1_at and offer_notice_2_at traits (seven days before the offer's last day to accept, and the day before)
// and asks for each through the lifecycle message path; this file decides whether and what, and produces to the people
// who can manage billing, named one by one. The email when the offer is made is not here: the operator's route produces
// it (internal/api/offer_emails_notify.go).

// offerEmailsNotBefore is the offer reminders' floor: an offer created before it is never reminded of. No offer existed
// in production before it (measured 03-12-2026 18:12 UTC), so the floor changes nothing today; it bounds the back
// catalogue as every lifecycle type's does, should an offer ever predate the emails.
var offerEmailsNotBefore = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

// SkipNoRecipients: nobody in the workspace has a role that grants billing.manage, so there is nobody to tell.
const SkipNoRecipients = "no_recipients"

// offerReminderGap is the least time between the email sent when an offer is made and a reminder of it.
const offerReminderGap = 24 * time.Hour

// offerNoticeDays is how many days before the offer's last day a step's reminder is due.
func offerNoticeDays(step int) int {
	if step == 1 {
		return offerNoticeFirstDays
	}
	return offerNoticeSecondDays
}

// offerStore is what the offer reminders and the plan-ending email's offer sentence read.
type offerStore interface {
	GetOpenBillingOffer(ctx context.Context, orgID string) (*database.BillingOffer, error)
	ListOrgMembersWithPermission(ctx context.Context, orgID, perm string) ([]string, error)
}

// deliverOfferEnding: step 1 goes while 2 to 7 days of the offer's last day are left (0 on the last day itself), step 2
// on the day before and the last day. Each stands down once its moment has passed or the offer is no longer open
// (accepted, withdrawn, expired), and when its moment came less than a day after the offer was made. The 7-day reminder also stands down where the plan-ending email goes instead (ruling
// D19): the workspace's plan ends within that email's window, and that email names the offer; the day-before reminder
// is still sent. Each offer and step is one email per person (dedup key).
func deliverOfferEnding(ctx context.Context, store lifecycleMessageStore, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.Step != 1 && m.Step != 2 {
		return LifecycleDelivery{}, fmt.Errorf("%w: an offer message is step 1 or 2, not %d", ErrLifecycleBadRequest, m.Step)
	}
	offer, err := store.GetOpenBillingOffer(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if offer == nil || billing.IsOfferExpired(offer.AcceptBy, now) {
		return deliverySkipped(SkipNoLongerTrue)
	}
	if offer.CreatedAt.Before(offerEmailsNotBefore) {
		return deliverySkipped(SkipBeforeFloor)
	}
	daysLeft := civilDaysUntil(offer.AcceptBy.StartOfDayUTC(), now)
	switch {
	case daysLeft < 0:
		return deliverySkipped(SkipNoLongerTrue)
	case m.Step == 1 && daysLeft > offerNoticeFirstDays, m.Step == 2 && daysLeft > offerNoticeSecondDays:
		return deliverySkipped(SkipTooEarly)
	case m.Step == 1 && daysLeft <= offerNoticeSecondDays:
		return deliverySkipped(SkipSuperseded) // the day-before email covers it
	}
	// A reminder whose moment comes less than a day after the offer was made (or before it) stands down: the email
	// sent when the offer was made already said the same (ruling D19: a reminder whose day has passed when the offer is
	// made is skipped; within a day of it, the made email is that reminder). An offer made 5 days before its last day
	// therefore gets the made email and the day-before reminder, never a 7-day one minutes after the first.
	if offerNoticeTime(offer.AcceptBy.StartOfDayUTC(), offerNoticeDays(m.Step)).Sub(offer.CreatedAt) < offerReminderGap {
		return deliverySkipped(SkipSuperseded)
	}
	if m.Step == 1 {
		pe, err := store.GetPlanEnding(ctx, m.OrganizationID)
		if err != nil {
			return LifecycleDelivery{}, err
		}
		if pe != nil {
			if d := civilDaysUntil(pe.EndsOn, now); d >= 0 && d <= planEndingNoticeDays {
				return deliverySkipped(SkipSuperseded) // the plan-ending email names the offer
			}
		}
	}
	managers, err := store.ListOrgMembersWithPermission(ctx, m.OrganizationID, string(permissions.BillingManage))
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if len(managers) == 0 {
		slog.Warn("offer reminder: nobody in the team can manage billing; nobody told",
			"orgID", m.OrganizationID, "offerID", offer.ID, "step", m.Step)
		return deliverySkipped(SkipNoRecipients)
	}
	return deliveryProduced(produceBillingOfferEnding(ctx, store, *offer, m.Step, managers))
}

func produceBillingOfferEnding(ctx context.Context, db lifecycleProducer, offer database.BillingOffer, step int, managers []string) error {
	to := make([]messaging.Subject, 0, len(managers))
	for _, userID := range managers {
		to = append(to, messaging.Subject{SubjectType: messaging.SubjectTypeUser, SubjectRef: userID})
	}
	payload, err := json.Marshal(offer.EmailPayload())
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := billingSettingsPath
	linkLabel := "view_billing"
	_, _, err = db.CreateAndFanoutEvent(ctx, offer.OrganizationID, notifications.BillingOfferEnding, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: billingOfferEndingDedupKey(offer.ID, step), Recipients: to})
	return err
}

// billingOfferEndingDedupKey: one reminder per offer and step. Nothing time-varying.
func billingOfferEndingDedupKey(offerID string, step int) string {
	return "billing_offer_ending:" + offerID + ":" + strconv.Itoa(step)
}

// planEndingOffer is the workspace's open, unexpired offer for the plan-ending email's sentence about it (ruling D19):
// nil when there is none. A failed read is logged and answered as none, so the plan-ending email always goes, without
// the sentence.
func planEndingOffer(ctx context.Context, r offerStore, orgID string, now time.Time) *database.BillingOffer {
	o, err := r.GetOpenBillingOffer(ctx, orgID)
	if err != nil {
		slog.Warn("plan-end email: the workspace's open offer could not be read; the email goes without it", "org_id", orgID, "error", err)
		return nil
	}
	if o == nil || billing.IsOfferExpired(o.AcceptBy, now) {
		return nil
	}
	return o
}
