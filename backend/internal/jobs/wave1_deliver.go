//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/gsc"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// Wave 1's service emails, asked for by Dittofeed's journeys through the lifecycle message path (plan
// an internal note, "Wave 1 producers: the build"; words: copy round 6).
//
// 🔑 A MESSAGE NAMES THE WORKSPACE, NEVER THE INSTANCE. Each deliver* below finds every instance due in the workspace
// (a plan end, a renewal, a quiet episode), re-checks it, and produces each under its own dedup key, so Iris sends
// each exactly once however often a journey asks. The journeys re-enter at most once a day while their fact holds
// (Dittofeed patch 0003), so a second instance in a workspace that already has one is picked up by the next run.

const (
	// planEndingNoticeDays is how many days before a plan ends its email may go (W1-c: the week before).
	planEndingNoticeDays = 7
	// renewalNoticeDays is how many days before a yearly charge its email may go (W1-d).
	renewalNoticeDays = 14
	// integrationReminderDays is how long a connection has been stopped before its reminder (W1-a step 2).
	integrationReminderDays = 3
	// integrationReadyWindowDays is how recent a first sync must be for its email (W1-b).
	integrationReadyWindowDays = 7
	// paymentReminderAfterDays is the day of the dunning window the payment reminder goes (W1-e: day 7 of 14 since
	// 12-11-2026, timing round 16, so a full week is left; day 10 before). 🔴 Move it BEFORE the journey's wait
	// (df_lifecycle_journeys.py), never after: an ask before this minimum is skipped too_early and never asked again.
	paymentReminderAfterDays = 7
	// cardNoticeFirstDays and cardNoticeSecondDays are how many days before the card's last valid day its two emails
	// go (copy round 8 N4): step 1 while 8 to 30 days are left, step 2 from 7 days to the day itself.
	cardNoticeFirstDays  = 30
	cardNoticeSecondDays = 7
	// offerNoticeFirstDays and offerNoticeSecondDays are how many days before an offer's last day to accept its two
	// reminders go (ruling D19, copy round 28): 7 days before and the day before.
	offerNoticeFirstDays  = 7
	offerNoticeSecondDays = 1
)

// IntegrationEmailsNotBefore is the integration emails' floor (LifecycleMessageRules.IntegrationsNotBefore): a stop,
// or a connection, from before they shipped is never spoken about (every lifecycle type's NOT_BEFORE discipline: no
// backfill of old news). A constant rather than a setting: it is the same instant in every environment.
var IntegrationEmailsNotBefore = time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)

// Skip reasons added by Wave 1 (the vocabulary beside SkipNotConfigured).
const (
	// SkipPlanChanging: the renewal applies a scheduled change to a monthly plan, so the yearly plan does not renew.
	SkipPlanChanging = "plan_changing"
	// SkipNoData: a connection's first sync stored no day, so there is no range to report.
	SkipNoData = "no_data"
	// SkipSuperseded: the first card email asked for inside the second one's window, which goes instead.
	SkipSuperseded = "superseded"
)

// wave1Store is what Wave 1's deliveries read.
type wave1Store interface {
	GetPlanEnding(ctx context.Context, orgID string) (*database.PlanEnding, error)
	// The plan-end email's data sentence (round 23, D3 A): the workspace's oldest counted visit.
	OldestCountedPageview(ctx context.Context, orgID string) (time.Time, bool, error)
	// The plan-end email names the workspace's only site (ask 18, 29-11-2026).
	onlySiteReader
	MarkGrantEndNoticed(ctx context.Context, orgID string, endsOn time.Time) error
	GetRenewal(ctx context.Context, orgID string) (*database.Renewal, error)
	ListOpenQuietEpisodes(ctx context.Context, orgID string) ([]database.QuietEpisode, error)
	ListStoppedIntegrations(ctx context.Context, orgID string, gscMaxRetries int) ([]database.StoppedIntegration, error)
	ListReadyIntegrations(ctx context.Context, orgID string, since time.Time) ([]database.ReadyIntegration, error)
	GetPaymentFailure(ctx context.Context, orgID string) (*database.PaymentFailure, error)
	GetCardExpiring(ctx context.Context, orgID string) (*database.CardExpiring, error)
}

// LifecycleStillSilentConfig is W1-f's rule: NotBefore is the "went quiet" email's floor (an episode first seen before it
// is never spoken about, as for that email), AfterDays the step's age in days since the site's last event.
type LifecycleStillSilentConfig struct {
	NotBefore time.Time
	AfterDays int
}

// deliverPlanEnding: the workspace's plan ends within planEndingNoticeDays. For a grant the email is also what lets it
// end: once it is produced the grant is marked noticed for that end date (MarkGrantEndNoticed), and only a noticed
// grant is moved to the free plan by the billing pass (EndNoticedGrants), so the email never promises an end that
// does not come, and no grant ends unannounced. Produced first, marked second: a failed mark is asked again by the
// next run (the email is a dedup no-op then), and a failed email marks nothing.
func deliverPlanEnding(ctx context.Context, store lifecycleMessageStore, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	pe, err := store.GetPlanEnding(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if pe == nil {
		return deliverySkipped(SkipNoLongerTrue)
	}
	switch days := civilDaysUntil(pe.EndsOn, now); {
	case days < 0:
		return deliverySkipped(SkipNoLongerTrue)
	case days > planEndingNoticeDays:
		return deliverySkipped(SkipTooEarly)
	}
	facts := planEndRetentionFacts(ctx, store, pe.OrganizationID, planEndingHoldUntil(pe.EndsOn, pe.Reason))
	facts.OnlySiteDomain = onlySiteDomain(ctx, store, pe.OrganizationID)
	offer := planEndingOffer(ctx, store, pe.OrganizationID, now)
	if err := produceBillingPlanEnding(ctx, store, *pe, facts, offer); err != nil {
		return LifecycleDelivery{}, err
	}
	if pe.Reason == database.PlanEndGrant {
		if err := store.MarkGrantEndNoticed(ctx, pe.OrganizationID, pe.EndsOn); err != nil {
			return LifecycleDelivery{}, err
		}
	}
	return LifecycleDelivery{Produced: true}, nil
}

// produceBillingPlanEnding: offer is the workspace's open, unexpired offer, when it has one, and the email then names its
// last day and plan (ruling D19: it stands in for the 7-day offer reminder); nil leaves the payload as it always was.
func produceBillingPlanEnding(ctx context.Context, db lifecycleProducer, pe database.PlanEnding, facts notifications.PlanEndRetention, offer *database.BillingOffer) error {
	endsOn := pe.EndsOn.Format(time.DateOnly)
	p := notifications.BillingPlanEndingPayload{EndsOn: endsOn, Reason: pe.Reason, PlanEndRetention: facts}
	if offer != nil {
		p.OfferAcceptBy, p.OfferPlanID = offer.AcceptBy.String(), offer.PlanID
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := billingSettingsPath
	linkLabel := "view_billing"
	_, _, err = db.CreateAndFanoutEvent(ctx, pe.OrganizationID, notifications.BillingPlanEnding, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: billingPlanEndingDedupKey(pe.OrganizationID, endsOn)})
	return err
}

// billingPlanEndingDedupKey: one email per workspace and end day. Cancelling, resuming and cancelling again for the
// same period end is one end.
func billingPlanEndingDedupKey(orgID, endsOn string) string {
	return "billing_plan_ending:" + orgID + ":" + endsOn
}

// deliverRenewal: the workspace's yearly plan renews within renewalNoticeDays. The amount is the price catalog's,
// net of VAT, for what renews (a scheduled change applies at the renewal); none where the catalog does not know
// the plan (a legacy plan renews on what Mollie charges, which Pulse does not store).
func deliverRenewal(ctx context.Context, store lifecycleMessageStore, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	r, err := store.GetRenewal(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if r == nil || r.Interval != "year" {
		return deliverySkipped(SkipNoLongerTrue)
	}
	switch days := civilDaysUntil(r.RenewsOn, now); {
	case days < 0:
		return deliverySkipped(SkipNoLongerTrue)
	case days > renewalNoticeDays:
		return deliverySkipped(SkipTooEarly)
	}
	plan, limit := r.PlanID, r.PageviewLimit
	if r.PendingPlanID != "" {
		if r.PendingInterval != "" && r.PendingInterval != "year" {
			return deliverySkipped(SkipPlanChanging)
		}
		plan, limit = r.PendingPlanID, r.PendingLimit
	}
	return deliveryProduced(produceBillingRenewalUpcoming(ctx, store, *r, plan, limit))
}

func produceBillingRenewalUpcoming(ctx context.Context, db lifecycleProducer, r database.Renewal, plan string, limit int64) error {
	renewsOn := r.RenewsOn.Format(time.DateOnly)
	p := notifications.BillingRenewalUpcomingPayload{RenewsOn: renewsOn}
	// The payload's amount is "net of VAT" (Iris words it "excluding VAT"): the business price, the list price
	// without its Belgian VAT, which is exactly what a reverse-charge or export buyer pays and the net of a
	// Belgian or EU consumer's charge while OSS destination rates are off.
	if list, ok := billing.GetPriceCentsOK(plan, limit, "year"); ok {
		p.AmountCents, p.Currency = billing.BusinessPriceCents(list), "EUR"
	}
	// A subscription created at an agreed offer renews at the offer's renewal price, unless a plan change is pending
	// (the new plan renews at the price list).
	if r.AgreedRenewalPriceCents > 0 && r.PendingPlanID == "" {
		p.AmountCents, p.Currency = billing.BusinessPriceCents(r.AgreedRenewalPriceCents), "EUR"
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := billingSettingsPath
	linkLabel := "view_billing"
	_, _, err = db.CreateAndFanoutEvent(ctx, r.OrganizationID, notifications.BillingRenewalUpcoming, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: billingRenewalUpcomingDedupKey(r.OrganizationID, renewsOn)})
	return err
}

// billingRenewalUpcomingDedupKey: one email per workspace and charge date.
func billingRenewalUpcomingDedupKey(orgID, renewsOn string) string {
	return "billing_renewal_upcoming:" + orgID + ":" + renewsOn
}

// deliverInstallStillSilent: every open quiet episode in the workspace that is AfterDays old and was first seen
// after the floor. Produced if any was; otherwise the first episode's reason.
func deliverInstallStillSilent(ctx context.Context, store lifecycleMessageStore, cfg *LifecycleStillSilentConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if cfg == nil || cfg.AfterDays <= 0 {
		return deliverySkipped(SkipNotConfigured)
	}
	eps, err := store.ListOpenQuietEpisodes(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if len(eps) == 0 {
		return deliverySkipped(SkipNoLongerTrue)
	}
	late := now.Add(lifecycleBoundarySlack)
	produced, reason := false, ""
	for _, ep := range eps {
		r := ""
		switch {
		case ep.OpenedAt.Before(cfg.NotBefore):
			r = SkipBeforeFloor
		case ep.StartedAt.After(late.AddDate(0, 0, -cfg.AfterDays)):
			r = SkipTooEarly
		}
		if r != "" {
			if reason == "" {
				reason = r
			}
			continue
		}
		if err := produceSiteInstallStillSilent(ctx, store, m.OrganizationID, ep); err != nil {
			return LifecycleDelivery{}, err
		}
		produced = true
	}
	if produced {
		return LifecycleDelivery{Produced: true}, nil
	}
	return deliverySkipped(reason)
}

// produceSiteInstallStillSilent produces the follow-up step (day 14 after the last event since 12-11-2026, day 30
// before) with the "went quiet" email's payload (the instant of the last event, never an age), fanned out to the
// workspace like it.
func produceSiteInstallStillSilent(ctx context.Context, db lifecycleProducer, orgID string, ep database.QuietEpisode) error {
	payload, err := json.Marshal(notifications.SiteInstallSilentPayload{
		SiteID:      ep.SiteID,
		LastEventAt: ep.StartedAt.UTC().Format(time.RFC3339),
		Domain:      ep.Domain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + ep.SiteID
	linkLabel := "view_site"
	siteID := ep.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, orgID, notifications.SiteInstallStillSilent, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: siteInstallStillSilentDedupKey(ep.SiteID, ep.StartedAt), SiteID: &siteID})
	return err
}

// siteInstallStillSilentDedupKey: one follow-up per silence episode, keyed on its start as the "went quiet" email is
// (no day count in it, so moving the day re-sends nothing).
func siteInstallStillSilentDedupKey(siteID string, startedAt time.Time) string {
	return "site_install_still_silent:" + siteID + ":" + strconv.FormatInt(startedAt.Unix(), 10)
}

// deliverIntegrationStopped: every stopped connection in the workspace that stopped after the floor; step 2 only for
// one stopped integrationReminderDays or more (the journey asks 3 days after step 1; a newer stop waits its own).
func deliverIntegrationStopped(ctx context.Context, store lifecycleMessageStore, floor time.Time, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.Step != 1 && m.Step != 2 {
		return LifecycleDelivery{}, fmt.Errorf("%w: an integration's stop message is step 1 or 2, not %d", ErrLifecycleBadRequest, m.Step)
	}
	if floor.IsZero() {
		return deliverySkipped(SkipNotConfigured)
	}
	stopped, err := store.ListStoppedIntegrations(ctx, m.OrganizationID, gsc.MaxRetries)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if len(stopped) == 0 {
		return deliverySkipped(SkipNoLongerTrue)
	}
	late := now.Add(lifecycleBoundarySlack)
	produced, reason := false, ""
	for _, si := range stopped {
		r := ""
		switch {
		case si.StoppedAt.Before(floor):
			r = SkipBeforeFloor
		case m.Step == 2 && si.StoppedAt.After(late.AddDate(0, 0, -integrationReminderDays)):
			r = SkipTooEarly
		}
		if r != "" {
			if reason == "" {
				reason = r
			}
			continue
		}
		if err := produceSiteIntegrationStopped(ctx, store, m.OrganizationID, si, m.Step); err != nil {
			return LifecycleDelivery{}, err
		}
		produced = true
	}
	if produced {
		return LifecycleDelivery{Produced: true}, nil
	}
	return deliverySkipped(reason)
}

func produceSiteIntegrationStopped(ctx context.Context, db lifecycleProducer, orgID string, si database.StoppedIntegration, step int) error {
	reason := "unreachable"
	if si.KeyRejected {
		reason = "key_rejected"
	}
	payload, err := json.Marshal(notifications.SiteIntegrationStoppedPayload{
		SiteID:      si.SiteID,
		Domain:      si.Domain,
		Integration: si.Integration,
		Reason:      reason,
		StoppedOn:   siteDay(si.StoppedAt, si.Timezone),
		Step:        step,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + si.SiteID + "/settings?tab=integrations"
	linkLabel := "view_site"
	siteID := si.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, orgID, notifications.SiteIntegrationStopped, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: siteIntegrationStoppedDedupKey(si.SiteID, si.Integration, si.StoppedAt, step), SiteID: &siteID})
	return err
}

// siteIntegrationStoppedDedupKey: one email per stop and step. A reconnect that stops again is a new stop.
func siteIntegrationStoppedDedupKey(siteID, integration string, stoppedAt time.Time, step int) string {
	return "site_integration_stopped:" + siteID + ":" + integration + ":" + strconv.FormatInt(stoppedAt.Unix(), 10) + ":" + strconv.Itoa(step)
}

// deliverIntegrationReady: every connection made after the floor whose first sync ended in the last
// integrationReadyWindowDays and stored at least a day.
func deliverIntegrationReady(ctx context.Context, store lifecycleMessageStore, floor time.Time, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if floor.IsZero() {
		return deliverySkipped(SkipNotConfigured)
	}
	ready, err := store.ListReadyIntegrations(ctx, m.OrganizationID, now.AddDate(0, 0, -integrationReadyWindowDays))
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if len(ready) == 0 {
		return deliverySkipped(SkipNoLongerTrue)
	}
	produced, reason := false, ""
	for _, ri := range ready {
		r := ""
		switch {
		case ri.ConnectedAt.Before(floor):
			r = SkipBeforeFloor
		case ri.From.IsZero():
			r = SkipNoData
		}
		if r != "" {
			if reason == "" {
				reason = r
			}
			continue
		}
		if err := produceSiteIntegrationReady(ctx, store, m.OrganizationID, ri); err != nil {
			return LifecycleDelivery{}, err
		}
		produced = true
	}
	if produced {
		return LifecycleDelivery{Produced: true}, nil
	}
	return deliverySkipped(reason)
}

func produceSiteIntegrationReady(ctx context.Context, db lifecycleProducer, orgID string, ri database.ReadyIntegration) error {
	payload, err := json.Marshal(notifications.SiteIntegrationReadyPayload{
		SiteID:      ri.SiteID,
		Domain:      ri.Domain,
		Integration: ri.Integration,
		From:        ri.From.Format(time.DateOnly),
		To:          ri.To.Format(time.DateOnly),
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	page := "/search"
	if ri.Integration == database.IntegrationBunny {
		page = "/cdn"
	}
	linkURL := "/sites/" + ri.SiteID + page
	linkLabel := "view_site"
	siteID := ri.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, orgID, notifications.SiteIntegrationReady, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: siteIntegrationReadyDedupKey(ri.SiteID, ri.Integration, ri.ConnectedAt), SiteID: &siteID})
	return err
}

// siteIntegrationReadyDedupKey: one email per connection. A forced full re-sync re-stamps Search Console's backfill
// and must not announce the same data again; a reconnect to another property or pull zone is a new connection, with
// its own import to announce. "Connect again" to the same Search Console property, pull zone or Bing property keeps
// the connection and its created_at, and the data it already announced (ConnectGSCConnection, ConnectBunnyConnection,
// ConnectBingConnection).
func siteIntegrationReadyDedupKey(siteID, integration string, connectedAt time.Time) string {
	return "site_integration_ready:" + siteID + ":" + integration + ":" + strconv.FormatInt(connectedAt.Unix(), 10)
}

// deliverPaymentReminder: a payment failed paymentReminderAfterDays ago or more and is still unpaid, inside the
// dunning window (W1-e). Its words promise the cure: a card updated while past due pays the open amount and keeps
// the plan (pulse-backend#1238), so this type ships after it. deadline is the day the window runs out, when the
// billing pass moves the workspace to the free plan (ExpireDunning).
func deliverPaymentReminder(ctx context.Context, store lifecycleMessageStore, dunningDays int, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if dunningDays <= paymentReminderAfterDays {
		return deliverySkipped(SkipNotConfigured)
	}
	pf, err := store.GetPaymentFailure(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if pf == nil {
		return deliverySkipped(SkipNoLongerTrue)
	}
	deadline := billing.DunningDeadline(pf.FailedAt, dunningDays)
	switch {
	case pf.FailedAt.After(now.Add(lifecycleBoundarySlack).AddDate(0, 0, -paymentReminderAfterDays)):
		return deliverySkipped(SkipTooEarly)
	case !now.Before(deadline):
		return deliverySkipped(SkipNoLongerTrue)
	}
	return deliveryProduced(produceBillingPaymentReminder(ctx, store, *pf, deadline))
}

func produceBillingPaymentReminder(ctx context.Context, db lifecycleProducer, pf database.PaymentFailure, deadline time.Time) error {
	payload, err := json.Marshal(notifications.BillingPaymentReminderPayload{
		FailedOn: pf.FailedAt.UTC().Format(time.DateOnly),
		Deadline: deadline.UTC().Format(time.DateOnly),
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := billingSettingsPath
	linkLabel := "view_billing"
	_, _, err = db.CreateAndFanoutEvent(ctx, pf.OrganizationID, notifications.BillingPaymentReminder, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: billingPaymentReminderDedupKey(pf.OrganizationID, pf.FailedAt)})
	return err
}

// billingPaymentReminderDedupKey: one reminder per failed payment.
func billingPaymentReminderDedupKey(orgID string, failedAt time.Time) string {
	return "billing_payment_reminder:" + orgID + ":" + strconv.FormatInt(failedAt.Unix(), 10)
}

// deliverCardExpiring: the workspace's card is valid only until a day before its next charge (GetCardExpiring), so
// the charge would fail. Step 1 goes while 8 to 30 days of the card are left, step 2 from 7 days to its last day: the
// two never go at once, and a card first seen 5 days out gets step 2 alone. A new card (a new mandate) clears the
// fact, so a step asked after it is no_longer_true. Each mandate, card and step is one email
// (billingCardExpiringDedupKey).
func deliverCardExpiring(ctx context.Context, store lifecycleMessageStore, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.Step != 1 && m.Step != 2 {
		return LifecycleDelivery{}, fmt.Errorf("%w: a card message is step 1 or 2, not %d", ErrLifecycleBadRequest, m.Step)
	}
	ce, err := store.GetCardExpiring(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if ce == nil {
		return deliverySkipped(SkipNoLongerTrue)
	}
	return cardExpiringStep(ctx, store, *ce, m.Step, civilDaysUntil(ce.CardExpiresOn, now))
}

// cardExpiringStep decides a card step from the card's days left (0 on its last day) and produces it when due.
func cardExpiringStep(ctx context.Context, db lifecycleProducer, ce database.CardExpiring, step, daysLeft int) (LifecycleDelivery, error) {
	switch {
	case daysLeft < 0:
		return deliverySkipped(SkipNoLongerTrue)
	case step == 1 && daysLeft > cardNoticeFirstDays, step == 2 && daysLeft > cardNoticeSecondDays:
		return deliverySkipped(SkipTooEarly)
	case step == 1 && daysLeft <= cardNoticeSecondDays:
		return deliverySkipped(SkipSuperseded)
	}
	return deliveryProduced(produceBillingCardExpiring(ctx, db, ce, step))
}

func produceBillingCardExpiring(ctx context.Context, db lifecycleProducer, ce database.CardExpiring, step int) error {
	expiresOn := ce.CardExpiresOn.Format(time.DateOnly)
	payload, err := json.Marshal(notifications.BillingCardExpiringPayload{
		CardExpiresOn: expiresOn,
		NextChargeOn:  ce.NextChargeOn.Format(time.DateOnly),
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := billingSettingsPath
	linkLabel := "view_billing"
	_, _, err = db.CreateAndFanoutEvent(ctx, ce.OrganizationID, notifications.BillingCardExpiring, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: billingCardExpiringDedupKey(ce.OrganizationID, ce.MandateID, expiresOn, step)})
	return err
}

// billingCardExpiringDedupKey: one email per workspace, mandate, card and step. A new card is a new mandate, so it
// has its own two emails if it too runs out before a charge, even in the month the old one did.
func billingCardExpiringDedupKey(orgID, mandateID, cardExpiresOn string, step int) string {
	return "billing_card_expiring:" + orgID + ":" + mandateID + ":" + cardExpiresOn + ":" + strconv.Itoa(step)
}

// siteDay is t's calendar day in the site's time zone (UTC when it has none or names no zone Go knows).
func siteDay(t time.Time, tz string) string {
	loc, err := time.LoadLocation(tz)
	if tz == "" || err != nil {
		loc = time.UTC
	}
	return t.In(loc).Format(time.DateOnly)
}

// billingSettingsPath is the workspace's billing page, every billing email's button.
const billingSettingsPath = "/settings/organization/billing"

// civilDaysUntil is how many calendar days (UTC) lie from now's day to day's: 0 on the day, negative after it.
func civilDaysUntil(day, now time.Time) int {
	d := func(t time.Time) time.Time {
		t = t.UTC()
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	return int(d(day).Sub(d(now)).Hours() / 24)
}
