//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/inactivedeletion"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// A lifecycle message Dittofeed decided is due (POST /internal/lifecycle/v1/messages; plan
// an internal note, "Message path: the build", ruled 05-11-2026). Wave 1's
// service emails take the same path (wave1_deliver.go).
//
// 🔑 DITTOFEED DECIDES WHEN; PULSE-BACKEND DECIDES WHETHER AND WHAT. Dittofeed's segments run on facts up to 15
// minutes old and hold no name, so every message is re-checked here, at the moment it arrives, against Pulse's
// own tables (the lookups in internal/database/lifecycle_messages.go) and built by the produce* functions, under
// the dedup keys defined beside them. Iris's unique index then makes each message exactly-once however often it
// is asked for.
//
// Which rules apply, from each type's configuration (LifecycleMessageRules): the NotBefore floor (no backfill
// blast, whatever a journey matches), the minimum delay (nudge AfterDays / Step2AfterDays, install-stalled
// AfterHours, dormant AfterDays), first-data's recency (WindowDays), the nudge's excluded owners and step-2
// switch. There is no upper bound for the other types: when to send is the journey's decision. (Until
// 05-11-2026 four hourly jobs sent these emails, selected by window, and an upper bound was their outage
// tolerance.)

// lifecycleProducer is the slice of *database.Client that produces to Iris.
type lifecycleProducer interface {
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType,
		payload json.RawMessage, linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// lifecycleMessageStore is what DeliverLifecycleMessage reads and writes.
type lifecycleMessageStore interface {
	lifecycleProducer
	ListSiteLessOrgOwners(ctx context.Context, orgID string) ([]database.SiteLessOrg, error)
	GetOrgFirstData(ctx context.Context, orgID string) (*database.OrgFirstData, error)
	GetInstallNeverStarted(ctx context.Context, orgID, siteID string) (*database.StalledInstall, error)
	// What Pulse found when it last looked at a site before its install reminder (install_reminder_look.go).
	installLookReader
	GetOrgDormancy(ctx context.Context, orgID string) (*database.DormantOrg, error)
	// The inactive-workspace rule's view of a workspace: the dormant email stands down for one it warns.
	GetInactivityRow(ctx context.Context, orgID string) (*database.InactivityRow, error)
	HasInactivityWarning(ctx context.Context, orgID string) (bool, error)
	wave1Store
	offerStore
	welcomeStore
	routedStore
	uptimeStore
}

// LifecycleMessageRules are the lifecycle types' configurations, built in main.go from the LIFECYCLE_* settings
// (W1-f from the "went quiet" email's INSTALL_SILENT_NOTIFY_NOT_BEFORE). A nil entry is a type that is not configured
// (its NotBefore floor unset or unparseable): its messages are skipped (not_configured). Wave 1's plan emails need
// no floor: a plan ending or renewing within days is news whenever it is asked for.
type LifecycleMessageRules struct {
	Nudge              *LifecycleNudgeConfig
	FirstData          *LifecycleFirstDataConfig
	InstallStalled     *LifecycleInstallStalledConfig
	Dormant            *LifecycleDormantConfig
	InstallStillSilent *LifecycleStillSilentConfig
	// IntegrationsNotBefore is the integration emails' floor (IntegrationEmailsNotBefore in production); zero leaves
	// them unconfigured.
	IntegrationsNotBefore time.Time
	// WelcomeNotBefore is the welcome note's floor (WelcomeNoteNotBefore in production); zero leaves it
	// unconfigured.
	WelcomeNotBefore time.Time
	// DunningDays is BILLING_DUNNING_DAYS, the window the payment reminder names the end of; it must exceed the
	// reminder's day 10, else the reminder is unconfigured.
	DunningDays int
}

// LifecycleMessage is one message as Dittofeed asked for it.
type LifecycleMessage struct {
	Type           notifications.NotificationType
	OrganizationID string
	// SiteID is the site an install-stalled message is about (the pending_site_id trait); empty otherwise.
	SiteID string
	// Step is which nudge, integration stop or card email (1 or 2); zero otherwise.
	Step int
	// MessageID is a routed message's dedup key, or the probe's id (MessageTypeRouted, MessageTypeProbe), or the
	// down email's dedup key a still-down message follows (UptimeMonitorStillDown); empty otherwise.
	MessageID string
}

// LifecycleDelivery is what became of a message: produced to Iris (a duplicate counts: the original already
// went out), or skipped, with the reason.
type LifecycleDelivery struct {
	Produced bool
	Skipped  string
}

// Skip reasons. A fixed vocabulary: they label a metric and travel back to Dittofeed.
const (
	SkipNotConfigured = "not_configured" // the type is not configured
	SkipKillSwitch    = "kill_switch"    // customer-email-disabled or the type's own switch
	SkipNoLongerTrue  = "no_longer_true" // the fact the message states does not hold now
	SkipBeforeFloor   = "before_floor"   // older than the type's NotBefore floor
	SkipTooEarly      = "too_early"      // inside the type's minimum delay
	SkipNotRecent     = "not_recent"     // first data that landed outside WindowDays
	SkipExcluded      = "excluded"       // the nudge's owner is on its exclusion list
	SkipStepDisabled  = "step_disabled"  // a second nudge while Step2AfterDays is 0
	SkipRefused       = "refused"        // install-stalled: the workspace's limit refused the events
	SkipUnexplained   = "unexplained"    // install-stalled: verified, nothing stored, no drop recorded
	// dormant: the inactive-workspace rule warns this workspace instead (it has, or its next pass will)
	SkipInactivityWarning = "inactivity_warning"
	// the install reminders of day 30 and day 60: visits reach Pulse and every one was filtered, so the script works
	// and no later reminder goes (day 14 was the site's last)
	SkipScriptWorks = "script_works"
	// the welcome note: the workspace's first owner was already in another workspace, joined before this one, so they
	// are not new to Pulse (they opened another team; the note welcomes people who signed up)
	SkipNotNew = "not_new"
	// the monitor still down: its team turned the check's outage emails off (the Uptime module, round 6's Alerts part)
	SkipEmailsOff = "emails_off"
	// (The install reminder of day 30 gives way once day 60 is due with Wave 1's SkipSuperseded, the same meaning: the
	// first email asked inside the second one's window, which goes instead.)
)

// lifecycleBoundarySlack is how far short of a type's minimum delay a message still counts as on time.
//
// 🔴 A journey's wait ends at the boundary, not after it: Dittofeed wakes at the lifecycle feed's copy of the
// timestamp plus the delay, and that copy has whole seconds (time.RFC3339) while these checks read Postgres's
// microseconds, so the wake lands up to a second BEFORE the minimum; its worker's clock is not this pod's either.
// Without slack a message asked at its boundary is too_early whenever the request is faster than the
// timestamp's fraction of a second, and Dittofeed never asks again for a skipped message (05-11-2026: two live
// install runs were set to wake 0.893 s and 0.649 s early). The journeys now ask ten minutes late; this keeps
// the boundary itself on time for a run that started before that margin, and for any clock between the two.
const lifecycleBoundarySlack = time.Minute

// ErrLifecycleBadRequest wraps a message no lifecycle type accepts (an unknown type, a missing site, a step
// other than 1 or 2). The handler answers it 422.
var ErrLifecycleBadRequest = errors.New("bad lifecycle message")

func lifecycleSwitchFor(t notifications.NotificationType) (string, bool) {
	switch t {
	case notifications.LifecycleNoSite:
		return features.LifecycleNudgeDisabled, true
	case notifications.LifecycleFirstData:
		return features.LifecycleFirstDataDisabled, true
	case notifications.LifecycleInstallStalled, notifications.LifecycleInstallNote, notifications.LifecycleInstallFinal,
		notifications.LifecycleInstallLive, notifications.LifecycleInstallLast:
		// * The day-4 note and the reminders of day 14, 30 and 60 follow the 24-hour install email under the same
		// * switch: stopping install mail stops all five.
		return features.LifecycleInstallStalledDisabled, true
	case notifications.LifecycleDormant:
		return features.LifecycleDormantDisabled, true
	case notifications.BillingPlanEnding, notifications.BillingRenewalUpcoming, notifications.BillingPaymentReminder,
		notifications.BillingCardExpiring, notifications.BillingOfferEnding:
		return features.PlanEmailsDisabled, true
	case notifications.SiteInstallStillSilent:
		// * The day-30 step follows the day-14 email under the same switch: stopping one stops both.
		return features.InstallSilentNotifyDisabled, true
	case notifications.SiteIntegrationStopped, notifications.SiteIntegrationReady:
		return features.IntegrationEmailsDisabled, true
	case notifications.LifecycleWelcomeNote:
		return features.LifecycleWelcomeDisabled, true
	case notifications.UptimeMonitorStillDown:
		return features.MonitorStillDownDisabled, true
	}
	return "", false
}

// DeliverLifecycleMessage re-checks one message against Pulse's own state and produces it, or says why not.
// database.ErrNoSuchWorkspace when the workspace does not exist; ErrLifecycleBadRequest for a malformed message.
func DeliverLifecycleMessage(ctx context.Context, store lifecycleMessageStore, flags features.Flags, rules LifecycleMessageRules, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	// * The routed path (dittofeed_path.go): a moved type's stored request, and the latency probe.
	switch m.Type {
	case MessageTypeRouted:
		return deliverRoutedMessage(ctx, store, flags, m, now.UTC())
	case MessageTypeProbe:
		return deliverProbe(m, now)
	}
	// * A still-down message names its outage by the down email's key; every other lifecycle message is about the
	// * workspace (or a site) as it is now and carries none.
	if (m.MessageID != "") != (m.Type == notifications.UptimeMonitorStillDown) {
		return LifecycleDelivery{}, fmt.Errorf("%w: only a routed message, a probe or a still-down message carries a message_id, and a still-down message must", ErrLifecycleBadRequest)
	}
	own, ok := lifecycleSwitchFor(m.Type)
	if !ok {
		return LifecycleDelivery{}, fmt.Errorf("%w: type %q is not a lifecycle type", ErrLifecycleBadRequest, m.Type)
	}
	if ok, engaged := features.MaySend(flags, own); !ok {
		slog.Info("lifecycle message: skipped, a kill switch is engaged or not yet known", "type", m.Type, "switch", engaged)
		return LifecycleDelivery{Skipped: SkipKillSwitch}, nil
	}
	now = now.UTC()
	switch m.Type {
	case notifications.LifecycleNoSite:
		return deliverNudge(ctx, store, rules.Nudge, m, now)
	case notifications.LifecycleFirstData:
		return deliverFirstData(ctx, store, flags, rules.FirstData, m, now)
	case notifications.LifecycleInstallStalled:
		return deliverInstallStalled(ctx, store, flags, rules.InstallStalled, m, now)
	case notifications.LifecycleInstallNote:
		return deliverInstallNote(ctx, store, rules.InstallStalled, m, now)
	case notifications.LifecycleInstallFinal:
		return deliverInstallFinal(ctx, store, flags, rules.InstallStalled, m, now)
	case notifications.LifecycleInstallLive:
		return deliverInstallLater(ctx, store, flags, rules.InstallStalled, m, now, installLive)
	case notifications.LifecycleInstallLast:
		return deliverInstallLater(ctx, store, flags, rules.InstallStalled, m, now, installLast)
	case notifications.BillingPlanEnding:
		return deliverPlanEnding(ctx, store, m, now)
	case notifications.BillingRenewalUpcoming:
		return deliverRenewal(ctx, store, m, now)
	case notifications.SiteInstallStillSilent:
		return deliverInstallStillSilent(ctx, store, rules.InstallStillSilent, m, now)
	case notifications.SiteIntegrationStopped:
		return deliverIntegrationStopped(ctx, store, rules.IntegrationsNotBefore, m, now)
	case notifications.SiteIntegrationReady:
		return deliverIntegrationReady(ctx, store, rules.IntegrationsNotBefore, m, now)
	case notifications.BillingPaymentReminder:
		return deliverPaymentReminder(ctx, store, rules.DunningDays, m, now)
	case notifications.LifecycleWelcomeNote:
		return deliverWelcomeNote(ctx, store, rules.WelcomeNotBefore, m, now)
	case notifications.UptimeMonitorStillDown:
		return deliverMonitorStillDown(ctx, store, m, now)
	case notifications.BillingCardExpiring:
		return deliverCardExpiring(ctx, store, m, now)
	case notifications.BillingOfferEnding:
		return deliverOfferEnding(ctx, store, m, now)
	default: // notifications.LifecycleDormant
		return deliverDormant(ctx, store, flags, rules.Dormant, m, now)
	}
}

func deliverySkipped(reason string) (LifecycleDelivery, error) {
	return LifecycleDelivery{Skipped: reason}, nil
}

func deliveryProduced(err error) (LifecycleDelivery, error) {
	if err != nil {
		return LifecycleDelivery{}, err
	}
	return LifecycleDelivery{Produced: true}, nil
}

func deliverNudge(ctx context.Context, store lifecycleMessageStore, cfg *LifecycleNudgeConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if cfg == nil {
		return deliverySkipped(SkipNotConfigured)
	}
	var afterDays int
	switch m.Step {
	case lifecycleNudgeStep:
		afterDays = cfg.AfterDays
	case lifecycleNudgeStep2:
		if !cfg.step2Enabled() {
			return deliverySkipped(SkipStepDisabled)
		}
		afterDays = cfg.Step2AfterDays
	default:
		return LifecycleDelivery{}, fmt.Errorf("%w: a nudge's step is 1 or 2, not %d", ErrLifecycleBadRequest, m.Step)
	}
	owners, err := store.ListSiteLessOrgOwners(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if len(owners) == 0 {
		return deliverySkipped(SkipNoLongerTrue)
	}
	excluded := make(map[string]bool, len(cfg.ExcludedOwnerIDs))
	for _, id := range cfg.ExcludedOwnerIDs {
		excluded[id] = true
	}
	// * The minimum and the "N days ago" in the copy read the same clock, so a nudge on time by the slack says
	// * its full number of days.
	late := now.Add(lifecycleBoundarySlack)
	// * The owner addressed is the newest one that passes every rule. The reason reported when none does is the
	// * newest owner's own, the one a reader of the log would look at first.
	reason := ""
	for _, o := range owners {
		r := ""
		switch {
		case excluded[o.OwnerUserID]:
			r = SkipExcluded
		case o.OwnerJoinedAt.Before(cfg.NotBefore):
			r = SkipBeforeFloor
		case o.OwnerJoinedAt.After(late.AddDate(0, 0, -afterDays)):
			r = SkipTooEarly
		}
		if r == "" {
			return deliveryProduced(produceLifecycleNoSite(ctx, store, o, nudgeDays(late, o.OwnerJoinedAt), m.Step))
		}
		if reason == "" {
			reason = r
		}
	}
	return deliverySkipped(reason)
}

func deliverFirstData(ctx context.Context, store lifecycleMessageStore, flags features.Flags, cfg *LifecycleFirstDataConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if cfg == nil {
		return deliverySkipped(SkipNotConfigured)
	}
	o, err := store.GetOrgFirstData(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case o == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case o.FirstEventAt.Before(cfg.NotBefore):
		return deliverySkipped(SkipBeforeFloor)
	case o.FirstEventAt.Before(now.AddDate(0, 0, -cfg.WindowDays)):
		return deliverySkipped(SkipNotRecent)
	}
	return deliveryProduced(produceLifecycleFirstData(ctx, store, *o, weeklySummaryOn(flags)))
}

// weeklySummaryOn is whether the weekly summary will reach a workspace, by the weekly job's own gate
// (weekly_summary_job.go): its kill switch is not engaged. The first-data email mentions the summary only then (copy
// round 6, W1-g). Every workspace gets the summary since 09-11-2026 (its beta flag was released and removed).
func weeklySummaryOn(flags features.Flags) bool {
	ok, _ := features.MaySend(flags, features.WeeklySummaryDisabled)
	return ok
}

func deliverInstallStalled(ctx context.Context, store lifecycleMessageStore, flags features.Flags, cfg *LifecycleInstallStalledConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.SiteID == "" {
		return LifecycleDelivery{}, fmt.Errorf("%w: an install-stalled message names its site", ErrLifecycleBadRequest)
	}
	if cfg == nil {
		return deliverySkipped(SkipNotConfigured)
	}
	si, err := store.GetInstallNeverStarted(ctx, m.OrganizationID, m.SiteID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case si == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case si.CreatedAt.Before(cfg.NotBefore):
		return deliverySkipped(SkipBeforeFloor)
	case si.CreatedAt.After(now.Add(lifecycleBoundarySlack - time.Duration(cfg.AfterHours)*time.Hour)):
		return deliverySkipped(SkipTooEarly)
	}
	traffic, filterReason := classifyInstallTraffic(*si)
	switch traffic {
	case installTrafficRefused:
		return deliverySkipped(SkipRefused)
	case installTrafficUnexplained:
		slog.Warn("lifecycle message: a verified site stored nothing and recorded no drop; not notifying",
			"organizationID", si.OrganizationID, "siteID", si.SiteID)
		return deliverySkipped(SkipUnexplained)
	}
	add := installReminderAdditionsFor(ctx, store, flags, *si, traffic, now)
	return deliveryProduced(produceLifecycleInstallStalled(ctx, store, *si, traffic, filterReason, add))
}

// deliverInstallNote is install-stalled's check with the note's own minimum delay (NoteAfterDays from the site's
// creation) and its own per-site dedup key: the same site, the same floor, the same refusals.
func deliverInstallNote(ctx context.Context, store lifecycleMessageStore, cfg *LifecycleInstallStalledConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.SiteID == "" {
		return LifecycleDelivery{}, fmt.Errorf("%w: an install note names its site", ErrLifecycleBadRequest)
	}
	if cfg == nil || cfg.NoteAfterDays <= 0 {
		return deliverySkipped(SkipNotConfigured)
	}
	si, err := store.GetInstallNeverStarted(ctx, m.OrganizationID, m.SiteID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case si == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case si.CreatedAt.Before(cfg.NotBefore):
		return deliverySkipped(SkipBeforeFloor)
	case si.CreatedAt.After(now.Add(lifecycleBoundarySlack).AddDate(0, 0, -cfg.NoteAfterDays)):
		return deliverySkipped(SkipTooEarly)
	}
	traffic, filterReason := classifyInstallTraffic(*si)
	switch traffic {
	case installTrafficRefused:
		return deliverySkipped(SkipRefused)
	case installTrafficUnexplained:
		return deliverySkipped(SkipUnexplained)
	}
	return deliveryProduced(produceLifecycleInstallNote(ctx, store, *si, traffic, filterReason))
}

// produceLifecycleInstallNote produces the install note (day 4 in production, where the Infra manifest sets
// LIFECYCLE_INSTALL_NOTE_AFTER_DAYS=4; the code default is day 7): install-stalled's payload, fanned out to the whole
// workspace like it, under its own per-site key, so a site gets one note however often a journey asks.
// Iris draws it as a note a person signs, with no button; the link only serves a reader with no email.
func produceLifecycleInstallNote(ctx context.Context, db lifecycleProducer, o database.StalledInstall, traffic installTraffic, filterReason string) error {
	payload, err := json.Marshal(notifications.LifecycleInstallStalledPayload{
		SiteID:        o.SiteID,
		SiteCreatedAt: o.CreatedAt.UTC().Format(time.RFC3339),
		Domain:        o.Domain,
		Traffic:       string(traffic),
		FilterReason:  filterReason,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + o.SiteID
	linkLabel := "check_install"
	siteID := o.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, notifications.LifecycleInstallNote,
		payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey: lifecycleInstallNoteDedupKey(o.SiteID),
			SiteID:   &siteID,
		})
	return err
}

// lifecycleInstallNoteDedupKey: one note per site, ever. Nothing time-varying, as everywhere in this family.
func lifecycleInstallNoteDedupKey(siteID string) string {
	return "lifecycle_install_note:" + siteID
}

// deliverInstallFinal is the note's check with the last reminder's own minimum delay (FinalAfterDays from the site's
// creation) and its own per-site key (copy round 19, 25-11-2026): the same site, the same floor, the same refusals.
func deliverInstallFinal(ctx context.Context, store lifecycleMessageStore, flags features.Flags, cfg *LifecycleInstallStalledConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if m.SiteID == "" {
		return LifecycleDelivery{}, fmt.Errorf("%w: a last install reminder names its site", ErrLifecycleBadRequest)
	}
	if cfg == nil || cfg.FinalAfterDays <= 0 {
		return deliverySkipped(SkipNotConfigured)
	}
	si, err := store.GetInstallNeverStarted(ctx, m.OrganizationID, m.SiteID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case si == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case si.CreatedAt.Before(cfg.NotBefore):
		return deliverySkipped(SkipBeforeFloor)
	case si.CreatedAt.After(now.Add(lifecycleBoundarySlack).AddDate(0, 0, -cfg.FinalAfterDays)):
		return deliverySkipped(SkipTooEarly)
	}
	traffic, filterReason := classifyInstallTraffic(*si)
	switch traffic {
	case installTrafficRefused:
		return deliverySkipped(SkipRefused)
	case installTrafficUnexplained:
		return deliverySkipped(SkipUnexplained)
	}
	add := installReminderAdditionsFor(ctx, store, flags, *si, traffic, now)
	return deliveryProduced(produceLifecycleInstallFinal(ctx, store, *si, traffic, filterReason, add))
}

// produceLifecycleInstallFinal produces the last install reminder: install-stalled's payload, fanned out to the whole
// workspace like the note, under its own per-site key, so a site gets one however often a journey asks. Its link is
// the site's dashboard, the button Iris prints when every visit was filtered; when nothing arrived Iris links the
// install guide instead.
func produceLifecycleInstallFinal(ctx context.Context, db lifecycleProducer, o database.StalledInstall, traffic installTraffic, filterReason string, add installReminderAdditions) error {
	p := notifications.LifecycleInstallStalledPayload{
		SiteID:        o.SiteID,
		SiteCreatedAt: o.CreatedAt.UTC().Format(time.RFC3339),
		Domain:        o.Domain,
		Traffic:       string(traffic),
		FilterReason:  filterReason,
	}
	add.apply(&p)
	payload, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + o.SiteID
	linkLabel := "check_install"
	siteID := o.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, notifications.LifecycleInstallFinal,
		payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey: lifecycleInstallFinalDedupKey(o.SiteID),
			SiteID:   &siteID,
		})
	return err
}

// lifecycleInstallFinalDedupKey: one last reminder per site, ever, apart from the 24-hour email's and the note's.
func lifecycleInstallFinalDedupKey(siteID string) string {
	return "lifecycle_install_final:" + siteID
}

// installLater names one of the install reminders that follow day 14 (copy round 22, K3 A, 28-11-2026).
type installLater int

const (
	installLive installLater = iota // day 30: lifecycle_install_live
	installLast                     // day 60: lifecycle_install_last
)

// deliverInstallLater re-checks the install reminders of day 30 and day 60, as the note and day 14 are re-checked (the
// same site, floor and refusals), with three differences ruled on 28-11-2026 (ask 16): they go only to a site from which
// nothing at all has arrived (a filtered site's script works, skipped script_works); day 30 stands down once day 60 is
// due, so a site already waiting past day 60 when the journeys start is asked once, for the last one (superseded); and
// day 60 stands down where the inactive-workspace rule warns the workspace instead (inactivity_warning), as the dormant
// email does: the warning says the site never received data and what a sign-in keeps.
//
// Where day 60 goes to a team the rule does not warn yet but is on its way to delete (ruling R158, W2 b,
// 07-12-2026), its payload carries that deletion's day (inactive_deletion_on, from the same read of the rule), and
// Iris names it: "If nobody signs in to the team before <day>, Pulse deletes it with its sites."
func deliverInstallLater(ctx context.Context, store lifecycleMessageStore, flags features.Flags, cfg *LifecycleInstallStalledConfig, m LifecycleMessage, now time.Time, step installLater) (LifecycleDelivery, error) {
	if m.SiteID == "" {
		return LifecycleDelivery{}, fmt.Errorf("%w: an install reminder names its site", ErrLifecycleBadRequest)
	}
	if cfg == nil {
		return deliverySkipped(SkipNotConfigured)
	}
	after := cfg.LiveAfterDays
	if step == installLast {
		after = cfg.LastAfterDays
	}
	if after <= 0 {
		return deliverySkipped(SkipNotConfigured)
	}
	si, err := store.GetInstallNeverStarted(ctx, m.OrganizationID, m.SiteID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case si == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case si.CreatedAt.Before(cfg.NotBefore):
		return deliverySkipped(SkipBeforeFloor)
	case si.CreatedAt.After(now.Add(lifecycleBoundarySlack).AddDate(0, 0, -after)):
		return deliverySkipped(SkipTooEarly)
	case step == installLive && cfg.LastAfterDays > 0 &&
		!si.CreatedAt.After(now.Add(lifecycleBoundarySlack).AddDate(0, 0, -cfg.LastAfterDays)):
		// * Day 60 would be accepted now (the same boundary as its too_early check), so day 30 gives way to it.
		return deliverySkipped(SkipSuperseded)
	}
	traffic, filterReason := classifyInstallTraffic(*si)
	switch traffic {
	case installTrafficRefused:
		return deliverySkipped(SkipRefused)
	case installTrafficUnexplained:
		return deliverySkipped(SkipUnexplained)
	case installTrafficFiltered:
		return deliverySkipped(SkipScriptWorks)
	}
	typ, key, deletionOn := notifications.LifecycleInstallLive, lifecycleInstallLiveDedupKey(si.SiteID), ""
	if step == installLast {
		outlook, err := inactivityOutlookFor(ctx, store, flags, m.OrganizationID, now)
		if err != nil {
			return LifecycleDelivery{}, err
		}
		if outlook.warnsInstead {
			return deliverySkipped(SkipInactivityWarning)
		}
		if outlook.deletionOn != nil {
			deletionOn = outlook.deletionOn.Format(time.DateOnly)
		}
		typ, key = notifications.LifecycleInstallLast, lifecycleInstallLastDedupKey(si.SiteID)
	}
	add := installReminderAdditionsFor(ctx, store, flags, *si, traffic, now)
	return deliveryProduced(produceLifecycleInstallLater(ctx, store, *si, typ, key, traffic, filterReason, deletionOn, add))
}

// produceLifecycleInstallLater produces a reminder of day 30 or day 60: install-stalled's payload, fanned out to the
// whole workspace like day 14, under the reminder's own per-site key, so a site gets each once however often a journey
// asks. The link is the site's dashboard, as day 14's; Iris prints the install guide, the button these two carry.
// deletionOn is day 60's inactive_deletion_on (YYYY-MM-DD), "" to leave it out (day 30 always, and a team that is not
// on its way to the inactive-workspace deletion).
func produceLifecycleInstallLater(ctx context.Context, db lifecycleProducer, o database.StalledInstall, typ notifications.NotificationType, dedupKey string, traffic installTraffic, filterReason, deletionOn string, add installReminderAdditions) error {
	p := notifications.LifecycleInstallStalledPayload{
		SiteID:             o.SiteID,
		SiteCreatedAt:      o.CreatedAt.UTC().Format(time.RFC3339),
		Domain:             o.Domain,
		Traffic:            string(traffic),
		FilterReason:       filterReason,
		InactiveDeletionOn: deletionOn,
	}
	add.apply(&p)
	payload, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + o.SiteID
	linkLabel := "check_install"
	siteID := o.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, typ, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedupKey, SiteID: &siteID})
	return err
}

// lifecycleInstallLiveDedupKey and lifecycleInstallLastDedupKey: one reminder of each per site, ever, apart from the
// others' keys.
func lifecycleInstallLiveDedupKey(siteID string) string { return "lifecycle_install_live:" + siteID }
func lifecycleInstallLastDedupKey(siteID string) string { return "lifecycle_install_last:" + siteID }

func deliverDormant(ctx context.Context, store lifecycleMessageStore, flags features.Flags, cfg *LifecycleDormantConfig, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if cfg == nil {
		return deliverySkipped(SkipNotConfigured)
	}
	d, err := store.GetOrgDormancy(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case d == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case d.LastEventAt.Before(cfg.NotBefore):
		return deliverySkipped(SkipBeforeFloor)
	case d.LastEventAt.After(now.Add(lifecycleBoundarySlack).AddDate(0, 0, -cfg.AfterDays)):
		return deliverySkipped(SkipTooEarly)
	}
	warns, err := inactivityWarnsInstead(ctx, store, flags, m.OrganizationID, now)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if warns {
		return deliverySkipped(SkipInactivityWarning)
	}
	return deliveryProduced(produceLifecycleDormant(ctx, store, *d, cfg.AfterDays))
}

// inactivityWarnsInstead reports whether the inactive-workspace rule (Terms 14.3) warns this workspace instead of the
// dormant email ("Your sites have gone quiet"): it already has, or the workspace qualifies now and the rule is running,
// so its next hourly pass will. The warning names the deletion and its date, so it says everything the dormant email
// would, and two emails about one silence would be one too many (plan
// an internal note, "How users hear about it"). While the rule's switch
// is engaged it warns nobody, so the dormant email goes as before.
func inactivityWarnsInstead(ctx context.Context, store lifecycleMessageStore, flags features.Flags, orgID string, now time.Time) (bool, error) {
	o, err := inactivityOutlookFor(ctx, store, flags, orgID, now)
	return o.warnsInstead, err
}

// inactivityOutlook is the inactive-workspace rule's view of one workspace at one instant, as a lifecycle email needs it.
type inactivityOutlook struct {
	// warnsInstead: the rule has warned the workspace, or warns it on its next pass (inactivityWarnsInstead).
	warnsInstead bool
	// deletionOn is the UTC day the rule deletes the workspace if nobody signs in, for one it does not warn yet but is
	// on its way to delete (inactivedeletion.DeletionIfNobodySignsIn); nil otherwise: warned, exempt, a site that has
	// received data, or the rule paused (engaged, it deletes nobody, so no day is promised).
	deletionOn *time.Time
}

// inactivityOutlookFor reads the rule's view once: whether it warns the workspace instead, and if not, the day it
// deletes the workspace when nobody signs in. Fail-closed on the day: a switch that is not known yet names no day.
func inactivityOutlookFor(ctx context.Context, store lifecycleMessageStore, flags features.Flags, orgID string, now time.Time) (inactivityOutlook, error) {
	warned, err := store.HasInactivityWarning(ctx, orgID)
	if err != nil || warned {
		return inactivityOutlook{warnsInstead: warned}, err
	}
	if ok, _ := features.MaySend(flags, features.InactiveDeletionDisabled); !ok {
		return inactivityOutlook{}, nil
	}
	row, err := store.GetInactivityRow(ctx, orgID)
	if err != nil || row == nil {
		return inactivityOutlook{}, err
	}
	if inactivedeletion.WillWarn(*row, now) {
		return inactivityOutlook{warnsInstead: true}, nil
	}
	if day, ok := inactivedeletion.DeletionIfNobodySignsIn(*row, now); ok {
		return inactivityOutlook{deletionOn: &day}, nil
	}
	return inactivityOutlook{}, nil
}

// nudgeDays is "you created it N days ago": whole days since the owner joined, never 0 (the copy cannot say
// "0 days").
func nudgeDays(now, joinedAt time.Time) int {
	days := int(now.Sub(joinedAt).Hours() / 24)
	if days < 1 {
		days = 1
	}
	return days
}
