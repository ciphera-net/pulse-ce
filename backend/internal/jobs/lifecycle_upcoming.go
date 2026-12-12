//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/gsc"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The upcoming lifecycle emails: which email goes to which workspace next, and when (GET
// /internal/admin/lifecycle/upcoming; plan an internal note, "The
// upcoming-mails view"). Read-only: it reads, computes and answers, and writes nothing anywhere.
//
// 🔑 PULSE-BACKEND COMPUTES THE SCHEDULE BECAUSE NOTHING ELSE CAN TELL IT. A Dittofeed delay is a Temporal timer
// computed once, when its node starts; the wake time is stored nowhere that can be queried, and no endpoint lists the
// users that are waiting. But every timed journey waits until a trait the lifecycle feed sent plus an offset, so the
// same facts give the same instants. Dittofeed's copy of a trait is the feed's (lifecycleFeedTraits, segmentFactTraits)
// and this view reads the traits through those same functions, so it dates a wait from the very value Dittofeed
// holds, whole seconds included. Checked on the two test workspaces of 05-11-2026: the forecast was right to the second
// against the timers Temporal held for them (read with `temporal workflow show` that day) and against the two emails
// when they went, 07-11-2026 11:29:50 and 08-11-2026 11:29:37 UTC (see TestUpcomingFiveNovemberForecastPair).
//
// What it does NOT know, stated here because the page must say it too:
//   - a run that started on an older value of a trait wakes at that older instant, and pulse-backend then answers
//     too_early (the row shows the instant the CURRENT value gives);
//   - a run keeps the journey definition it started with, so when a wait changes, the runs already waiting wake at
//     the old instant until they end (the row shows the instant the table below gives);
//   - a segment-entry journey with no timer (first data, integration ready, integration stopped's first message)
//     enters when something happens, which cannot be forecast, so those have no row;
//   - whether a message will pass its re-check when it arrives (the real deliver* rules, at the due instant) is not
//     computed: the row names the kill switches and configured floors that would stop it now, nothing more.

const (
	upcomingDay = 24 * time.Hour

	// upcomingMargin is MARGIN in df_lifecycle_journeys.py: every wait of the trait-timed journeys ends this long after
	// its trait plus its offset, so a wake never lands on the boundary pulse-backend checks (lifecycleBoundarySlack).
	upcomingMargin = 10 * time.Minute

	// upcomingGrace is how long past its instant a row stays listed: a message due a moment ago may not have gone yet
	// (the jobs tick every 15 minutes, a journey's message is asked within seconds), and an operator looking for "the
	// mail that is about to go" should still see it.
	upcomingGrace = 15 * time.Minute

	// UpcomingDefaultDays and UpcomingMaxDays bound the window a caller may ask for.
	UpcomingDefaultDays = 7
	UpcomingMaxDays     = 31

	// upcomingScheduleLimit bounds the report-schedule read. The read takes the oldest first, so a long overdue
	// backlog would crowd out newer rows past it; a thousand live schedules is far beyond what exists.
	upcomingScheduleLimit = 1000
)

// Where a row comes from, and how well its instant is known. The precision words are the page's, and are an API.
const (
	UpcomingSourceJourney        = "journey"
	UpcomingSourceWeeklySummary  = "weekly_summary"
	UpcomingSourceMonthlySummary = "monthly_summary"
	UpcomingSourceYearlySummary  = "yearly_summary"
	UpcomingSourceReportSchedule = "report_schedule"

	// UpcomingPrecisionExact: a Dittofeed timer on a trait: the wake is the trait's instant plus the wait, to the
	// second. UpcomingPrecisionWithin17m: the instant is when a fact becomes true or a job's slot opens, and the email
	// follows by up to 17 minutes (the feed's 15-minute pass, or the job's 15-minute tick, plus Dittofeed's two-minute
	// compute). UpcomingPrecisionApproximate: a fixed wait counted from a moment this view only knows to within a
	// minute or more, so the instant is the earliest the email can go.
	UpcomingPrecisionExact       = "exact"
	UpcomingPrecisionWithin17m   = "within_17m"
	UpcomingPrecisionApproximate = "approximate"
)

// ErrUpcomingWindow is Upcoming's answer for a window outside 1 to UpcomingMaxDays days.
var ErrUpcomingWindow = errors.New("the window must be between 1 and 31 days")

// UpcomingEmail is one email about to go. Ids, names of workspaces and the email type only: never a person, an address
// or a site's domain.
type UpcomingEmail struct {
	OrganizationID string `json:"organization_id"`
	// OrganizationName is null while Pulse has no directory row for the workspace yet (a team created in the last
	// minute), never an empty string standing for "unknown".
	OrganizationName *string `json:"organization_name"`
	// EmailType is the notification type key that would be sent.
	EmailType string `json:"email_type"`
	Source    string `json:"source"`
	// Journey is the Dittofeed journey's name, for a journey row only.
	Journey string    `json:"journey,omitempty"`
	DueAt   time.Time `json:"due_at"`
	// Basis says what the instant is counted from, in words ("owner joined + 4 days").
	Basis     string `json:"basis"`
	Precision string `json:"precision"`
	// BlockedBy is every kill switch, floor and unconfigured rule that would stop the email if it were asked for now,
	// as "kill_switch:<flag>", "floor:<setting>", "not_configured:<setting>" or "not_routed:<flag>". Never null.
	BlockedBy []string `json:"blocked_by"`
	// Timezone is the workspace's timezone, its oldest live site's (the summaries' slots are counted in it), so the page
	// can show the instant in the workspace's own time. Null for a workspace with no live site.
	Timezone *string `json:"timezone"`
}

// LifecycleUpcomingResult is the view's answer.
type LifecycleUpcomingResult struct {
	GeneratedAt time.Time `json:"generated_at"`
	WindowDays  int       `json:"window_days"`
	// FeedLastSuccessAt is the newest time the lifecycle feed told Dittofeed anything (lifecycle_feed_state.sent_at):
	// the page shows it so a stopped or lagging feed is visible. It is a lower bound on the feed's last successful pass,
	// which is only a per-process gauge and is stored nowhere (a pass with nothing to send leaves no row). Null when the
	// feed has never sent.
	FeedLastSuccessAt *time.Time      `json:"feed_last_success_at"`
	Rows              []UpcomingEmail `json:"rows"`
}

// ── The mirror of the journeys ────────────────────────────────────────────────────────────────────────────────

// 🔴 MIRRORED BY HAND on 09-11-2026 from df_lifecycle_journeys.py (the journeys with a wait, and the segments that
// start on a day count) and df_message_path.py (the monitor still-down journey), both in
// an internal note Dittofeed holds the live definitions and nothing reads them
// back, so a change to a wait there (an offset, a trait, a new timed node) is not seen here until this table is edited
// in the same change. Nothing fails when they drift: the rows are then wrong, not missing. A drift guard that reads the
// journeys through Dittofeed's admin API is the design's next step. The no-site and install waits were mirrored again
// on 12-11-2026 (day 1 and day 4; 24 hours and day 4), and the payment reminder (day 7) and tracking quiet (day 14) the
// same day (timing round 16).

// timedNode mirrors one delay node of a Dittofeed journey that waits until a user property plus an offset
// (delay_until in the script): the wake is trait + offset + upcomingMargin, to the second.
type timedNode struct {
	journey string // the journey's name
	node    string // the delay node's id in the script, to read this table next to it
	email   notifications.NotificationType
	step    int // the step of the message after the wait (the nudge's, the card's), 0 when it has none
	trait   string
	offset  time.Duration // the script's seconds, without the margin
	basis   string
	// applies is the journey's segment, for the facts the wait does not itself need; nil when the trait is all it needs.
	applies func(upcomingTraits) bool
}

var timedNodes = []timedNode{
	// Lifecycle: no site. Entry: sites < 1 and owner_joined_at within 3 days; a run that has entered goes on to day 4,
	// and pulse-backend re-checks the site count at each message. The node ids are the script's, named for the waits
	// before 12-11-2026 (day 3 and day 10).
	{journey: "Lifecycle: no site", node: "wait-day-3", email: notifications.LifecycleNoSite, step: lifecycleNudgeStep,
		trait: "owner_joined_at", offset: 1 * upcomingDay, basis: "owner joined + 1 day", applies: hasNoSite},
	{journey: "Lifecycle: no site", node: "wait-day-10", email: notifications.LifecycleNoSite, step: lifecycleNudgeStep2,
		trait: "owner_joined_at", offset: 4 * upcomingDay, basis: "owner joined + 4 days", applies: hasNoSite},

	// Lifecycle: install. Entry: pending_site_created_at within 3 days, which the first split reads too; the day-4
	// note's split reads "site without data, day 4" (within 5 days). Node ids named for 48 hours and day 7, as above.
	{journey: "Lifecycle: install", node: "wait-48h", email: notifications.LifecycleInstallStalled,
		trait: "pending_site_created_at", offset: 1 * upcomingDay, basis: "site added + 24 hours"},
	{journey: "Lifecycle: install", node: "wait-day-7", email: notifications.LifecycleInstallNote,
		trait: "pending_site_created_at", offset: 4 * upcomingDay, basis: "site added + 4 days"},

	// Lifecycle: payment reminder. Entry: subscription_status = past_due.
	// The node id is the script's, named for day 10 before 12-11-2026.
	{journey: "Lifecycle: payment reminder", node: "wait-day-10", email: notifications.BillingPaymentReminder,
		trait: "payment_failed_at", offset: 7 * upcomingDay, basis: "payment failed + 7 days", applies: isPastDue},

	// Lifecycle: welcome note. Entry: owner_joined_at within 1 day.
	{journey: "Lifecycle: welcome note", node: "wait-2h", email: notifications.LifecycleWelcomeNote,
		trait: "owner_joined_at", offset: 2 * time.Hour, basis: "owner joined + 2 hours"},

	// Lifecycle: card expiring. Entry: card_expiring. The traits are the card's last valid day less 30 and 7 days
	// (cardNoticeAt), so the offsets are the margin alone.
	{journey: "Lifecycle: card expiring", node: "wait-30-days", email: notifications.BillingCardExpiring, step: 1,
		trait: "card_notice_1_at", basis: "card's last day - 30 days", applies: hasExpiringCard},
	{journey: "Lifecycle: card expiring", node: "wait-7-days", email: notifications.BillingCardExpiring, step: 2,
		trait: "card_notice_2_at", basis: "card's last day - 7 days", applies: hasExpiringCard},

	// Lifecycle: offer ending. Entry: offer_open. The traits are the offer's last day less 7 days and less 1 day at
	// 08:00 UTC (offerNoticeAt), so the offsets are the margin alone.
	{journey: "Lifecycle: offer ending", node: "wait-7-days", email: notifications.BillingOfferEnding, step: 1,
		trait: "offer_notice_1_at", basis: "offer's last day - 7 days", applies: hasOpenOffer},
	{journey: "Lifecycle: offer ending", node: "wait-1-day", email: notifications.BillingOfferEnding, step: 2,
		trait: "offer_notice_2_at", basis: "offer's last day - 1 day", applies: hasOpenOffer},

	// Lifecycle: tracking quiet. Entry: install_quiet_open.
	// The node id is the script's, named for day 30 before 12-11-2026.
	{journey: "Lifecycle: tracking quiet", node: "wait-day-30", email: notifications.SiteInstallStillSilent,
		trait: "install_quiet_since", offset: 14 * upcomingDay, basis: "tracking went quiet + 14 days", applies: hasQuietTracking},
}

func hasNoSite(t upcomingTraits) bool {
	n, ok := t.count("sites")
	return ok && n < 1
}
func isPastDue(t upcomingTraits) bool        { return t.word("subscription_status") == "past_due" }
func hasExpiringCard(t upcomingTraits) bool  { return t.flag("card_expiring") }
func hasOpenOffer(t upcomingTraits) bool     { return t.flag("offer_open") }
func hasQuietTracking(t upcomingTraits) bool { return t.flag("install_quiet_open") }

// fixedWait mirrors a delay node of a fixed length (a Second delay in the script) counted from a moment the journey
// reached it: not a trait. The moment is the stop or the outage the view knows, and the journey reached the node a
// little after it, so the row is approximate and its instant is the earliest the email can go.
type fixedWait struct {
	journey string
	node    string
	email   notifications.NotificationType
	step    int
	wait    time.Duration // the script's seconds, without the margin
	basis   string
}

var (
	// Lifecycle: integration stopped. The first message at entry (a connection stopped), then 3 days and the reminder
	// (step 2). The journey re-enters a day or more after a run ends, so a stop that comes while one is under way waits
	// for the next run: the instant is the earliest.
	integrationStoppedReminder = fixedWait{journey: "Lifecycle: integration stopped", node: "wait-3-days",
		email: notifications.SiteIntegrationStopped, step: 2, wait: 3 * upcomingDay, basis: "integration stopped + 3 days"}
	// Lifecycle: monitor still down (df_message_path.py). A run per down event, then a day, then the reminder while
	// that outage is still open. The run exists only if the down email was routed through Dittofeed when it went.
	monitorStillDownReminder = fixedWait{journey: "Lifecycle: monitor still down", node: "wait",
		email: notifications.UptimeMonitorStillDown, wait: 24 * time.Hour, basis: "monitor down + 24 hours"}
)

// The segments of the journeys that start on a fact and wait for nothing: the message is asked the moment the workspace
// enters. They are forecast only where the clock alone says when (a day count passing a threshold); first data and
// integration ready depend on an event and are not forecast. The numbers mirror the script's segments.
const (
	dormantSegmentFrom  = 60 // seg["dormant"]: days_since_data >= 60 (and < 67)
	planEndingSegmentTo = 8  // seg["ending"]: days_until_plan_end >= 0 and < 8
	renewalSegmentTo    = 15 // seg["renewal"]: days_until_renewal >= 0 and < 15
	installFinalFrom    = 14 // seg["install14"]: pending_site_days >= 14
	installLiveFrom     = 30 // seg["install30"]: pending_site_days >= 30 and < 60
	installLastFrom     = 60 // seg["install60"]: pending_site_days >= 60
)

// entryJourney is a journey with no timer, entered when a segment is.
type entryJourney struct {
	journey string
	email   notifications.NotificationType
	basis   string
	// enters is when the workspace enters the segment, at the earliest, from the traits as they are at now; false when
	// it is in the segment already, is past it, or never will be.
	enters func(t upcomingTraits, now time.Time) (time.Time, bool)
}

var entryJourneys = []entryJourney{
	{journey: "Lifecycle: dormant", email: notifications.LifecycleDormant, basis: "last data + 60 days", enters: dormantEntry},
	{journey: "Lifecycle: plan ending", email: notifications.BillingPlanEnding, basis: "plan ends - 7 days",
		enters: dayCountEntry("days_until_plan_end", planEndingSegmentTo)},
	{journey: "Lifecycle: yearly renewal", email: notifications.BillingRenewalUpcoming, basis: "yearly renewal - 14 days",
		enters: dayCountEntry("days_until_renewal", renewalSegmentTo)},
	{journey: "Lifecycle: install, day 14", email: notifications.LifecycleInstallFinal, basis: "site added + 14 days",
		enters: installFinalEntry},
	{journey: "Lifecycle: install, day 30", email: notifications.LifecycleInstallLive, basis: "site added + 30 days",
		enters: installDayEntry(installLiveFrom)},
	{journey: "Lifecycle: install, day 60", email: notifications.LifecycleInstallLast, basis: "site added + 60 days",
		enters: installDayEntry(installLastFrom)},
}

// dormantEntry: days_since_data reaches 60 when 60 whole days have passed since the last data.
func dormantEntry(t upcomingTraits, _ time.Time) (time.Time, bool) {
	days, ok := t.count("days_since_data")
	last, hasLast := t.instant("last_data_at")
	if !ok || !hasLast || days >= dormantSegmentFrom {
		return time.Time{}, false
	}
	return last.Add(dormantSegmentFrom * upcomingDay), true
}

// installFinalEntry: pending_site_days reaches 14 when 14 whole days have passed since the newest site without data
// was added, as dormancy's count does from the last data.
func installFinalEntry(t upcomingTraits, _ time.Time) (time.Time, bool) {
	days, ok := t.count("pending_site_days")
	added, hasAdded := t.instant("pending_site_created_at")
	if !ok || !hasAdded || days >= installFinalFrom {
		return time.Time{}, false
	}
	return added.Add(installFinalFrom * upcomingDay), true
}

// installDayEntry is installFinalEntry for the reminders of day 30 and day 60 (copy round 22): pending_site_days reaches
// from when that many whole days have passed since the newest site without data was added. A site whose visits are all
// filtered enters too and is skipped at delivery (script_works), as the forecast says nothing about traffic.
func installDayEntry(from int) func(t upcomingTraits, _ time.Time) (time.Time, bool) {
	return func(t upcomingTraits, _ time.Time) (time.Time, bool) {
		days, ok := t.count("pending_site_days")
		added, hasAdded := t.instant("pending_site_created_at")
		if !ok || !hasAdded || days >= from {
			return time.Time{}, false
		}
		return added.Add(time.Duration(from) * upcomingDay), true
	}
}

// dayCountEntry: a "days until" trait counts calendar days (UTC) and the segment takes the values below `to`, so the
// workspace enters at 00:00 UTC of the day the count reaches to-1. A count already below `to` (in the segment, or past
// the day it counts to) is not an entry.
func dayCountEntry(key string, to int) func(upcomingTraits, time.Time) (time.Time, bool) {
	return func(t upcomingTraits, now time.Time) (time.Time, bool) {
		days, ok := t.count(key)
		if !ok || days < to {
			return time.Time{}, false
		}
		n := now.UTC()
		today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
		return today.AddDate(0, 0, days-(to-1)), true
	}
}

// ── The facts ─────────────────────────────────────────────────────────────────────────────────────────────────

// upcomingTraitKeys are the traits the view reads, and the only ones it holds. 🔴 The facts behind it are the lifecycle
// feed's workspace row and three groups of its segment facts (database.ListLifecycleTimerFacts: billing, integrations
// and open episodes), so any other trait would be a zero that stands for "not loaded"; it is absent instead, and a
// rule that asks for it gets "no fact", never a made-up zero. TestUpcomingTraitKeysAreTheFeedsKeys ties every key
// here to a key the feed really sends.
var upcomingTraitKeys = []string{
	// The workspace row.
	"sites", "owner_joined_at", "pending_site_created_at", "pending_site_days", "last_data_at", "days_since_data",
	// Billing.
	"subscription_status", "payment_failed_at", "card_expiring", "card_notice_1_at", "card_notice_2_at",
	"offer_open", "offer_notice_1_at", "offer_notice_2_at",
	"days_until_plan_end", "days_until_renewal",
	// Integrations.
	"gsc_stopped", "gsc_stopped_since", "bing_stopped", "bing_stopped_since",
	// Open episodes.
	"install_quiet_open", "install_quiet_since",
}

// upcomingTraits are a workspace's traits exactly as the feed sends them: instants as RFC3339 strings with whole
// seconds, counts as ints, nil for a fact that does not hold.
type upcomingTraits map[string]any

// upcomingTraitsOf builds the traits the feed would send for the workspace at now, through the feed's own functions,
// and keeps the keys the view reads.
func upcomingTraitsOf(w database.LifecycleFeedWorkspace, f *database.SegmentFacts, now time.Time) upcomingTraits {
	all := lifecycleFeedTraits(w, now)
	for k, v := range segmentFactTraits(f, w.OwnerJoinedAt, false, now) {
		all[k] = v
	}
	out := make(upcomingTraits, len(upcomingTraitKeys))
	for _, k := range upcomingTraitKeys {
		out[k] = all[k]
	}
	return out
}

// instant is a trait that is an instant, or false when it is null (the fact does not hold) or unreadable.
func (t upcomingTraits) instant(key string) (time.Time, bool) {
	s, ok := t[key].(string)
	if !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), true
}

func (t upcomingTraits) count(key string) (int, bool) { n, ok := t[key].(int); return n, ok }
func (t upcomingTraits) word(key string) string       { s, _ := t[key].(string); return s }
func (t upcomingTraits) flag(key string) bool         { b, _ := t[key].(bool); return b }

// upcomingInput is one workspace's facts for the schedule.
type upcomingInput struct {
	ws    database.LifecycleFeedWorkspace
	facts *database.SegmentFacts
	// downs is the start of each of the workspace's open outages.
	downs []time.Time
	now   time.Time
}

// ── The schedule ──────────────────────────────────────────────────────────────────────────────────────────────

// journeyRows is every email the workspace's journeys will ask for, from the facts at in.now, whatever the window: the
// caller keeps the rows it wants. A row needs its fact (a workspace with no owner row has no nudge, no welcome note),
// so a missing trait is a missing row.
func journeyRows(in upcomingInput, rules LifecycleMessageRules) []UpcomingEmail {
	t := upcomingTraitsOf(in.ws, in.facts, in.now)
	var rows []UpcomingEmail
	add := func(journey string, email notifications.NotificationType, due time.Time, basis, precision string, blocked []string) {
		rows = append(rows, UpcomingEmail{
			OrganizationID: in.ws.OrganizationID,
			EmailType:      string(email),
			Source:         UpcomingSourceJourney,
			Journey:        journey,
			DueAt:          due.UTC(),
			Basis:          basis,
			Precision:      precision,
			BlockedBy:      blocked,
		})
	}

	for _, n := range timedNodes {
		if n.applies != nil && !n.applies(t) {
			continue
		}
		at, ok := t.instant(n.trait)
		if !ok {
			continue
		}
		add(n.journey, n.email, at.Add(n.offset+upcomingMargin), n.basis, UpcomingPrecisionExact,
			ruleBlockers(n.email, n.step, floorInstant(n.email, t), rules))
	}

	if since, ok := integrationStoppedSince(t); ok {
		w := integrationStoppedReminder
		add(w.journey, w.email, since.Add(w.wait+upcomingMargin), w.basis, UpcomingPrecisionApproximate,
			ruleBlockers(w.email, w.step, since, rules))
	}
	for _, started := range in.downs {
		w := monitorStillDownReminder
		add(w.journey, w.email, started.Add(w.wait+upcomingMargin), w.basis, UpcomingPrecisionApproximate,
			ruleBlockers(w.email, w.step, time.Time{}, rules))
	}

	for _, e := range entryJourneys {
		if at, ok := e.enters(t, in.now); ok {
			add(e.journey, e.email, at, e.basis, UpcomingPrecisionWithin17m,
				ruleBlockers(e.email, 0, floorInstant(e.email, t), rules))
		}
	}
	return rows
}

// integrationStoppedSince is when the workspace's first stop began among the connections the feed knows a time for
// (Search Console and Bing; bunny.net records none). The reminder is counted from the earliest: the journey's run
// started when the workspace first entered its segment.
func integrationStoppedSince(t upcomingTraits) (time.Time, bool) {
	var since time.Time
	found := false
	for _, provider := range []string{"gsc", "bing"} {
		if n, _ := t.count(provider + "_stopped"); n < 1 {
			continue
		}
		at, ok := t.instant(provider + "_stopped_since")
		if ok && (!found || at.Before(since)) {
			since, found = at, true
		}
	}
	return since, found
}

// floorInstant is the instant a type's NOT_BEFORE floor is read against: the fact the message is about. Zero for a type
// with no floor, or one whose floor reads an instant the feed does not carry.
func floorInstant(email notifications.NotificationType, t upcomingTraits) time.Time {
	var key string
	switch email {
	case notifications.LifecycleNoSite, notifications.LifecycleWelcomeNote:
		key = "owner_joined_at"
	case notifications.LifecycleInstallStalled, notifications.LifecycleInstallNote, notifications.LifecycleInstallFinal,
		notifications.LifecycleInstallLive, notifications.LifecycleInstallLast:
		key = "pending_site_created_at"
	case notifications.LifecycleDormant:
		key = "last_data_at"
	default:
		return time.Time{}
	}
	at, _ := t.instant(key)
	return at
}

// ruleBlockers are the configured rules that would stop the message if it were asked for now, by the rules
// DeliverLifecycleMessage applies: a type left unconfigured (its setting unset or unparseable: every ask is skipped),
// and a floor the fact falls before. 🔴 Not the kill switches (the caller asks the flags) and not the re-check of the
// fact at the due instant (a later step of the design).
func ruleBlockers(email notifications.NotificationType, step int, instant time.Time, rules LifecycleMessageRules) []string {
	var out []string
	before := func(floor time.Time) bool { return !instant.IsZero() && instant.Before(floor) }
	switch email {
	case notifications.LifecycleNoSite:
		cfg := rules.Nudge
		if cfg == nil {
			return []string{upcomingNotConfigured("LIFECYCLE_NUDGE_NOT_BEFORE")}
		}
		if step == lifecycleNudgeStep2 && !cfg.step2Enabled() {
			out = append(out, upcomingNotConfigured("LIFECYCLE_NUDGE_STEP2_AFTER_DAYS"))
		}
		if before(cfg.NotBefore) {
			out = append(out, upcomingFloor("LIFECYCLE_NUDGE_NOT_BEFORE"))
		}
	case notifications.LifecycleInstallStalled, notifications.LifecycleInstallNote, notifications.LifecycleInstallFinal,
		notifications.LifecycleInstallLive, notifications.LifecycleInstallLast:
		cfg := rules.InstallStalled
		if cfg == nil {
			return []string{upcomingNotConfigured("LIFECYCLE_INSTALL_STALLED_NOT_BEFORE")}
		}
		if email == notifications.LifecycleInstallNote && cfg.NoteAfterDays <= 0 {
			out = append(out, upcomingNotConfigured("LIFECYCLE_INSTALL_NOTE_AFTER_DAYS"))
		}
		if email == notifications.LifecycleInstallFinal && cfg.FinalAfterDays <= 0 {
			out = append(out, upcomingNotConfigured("LIFECYCLE_INSTALL_FINAL_AFTER_DAYS"))
		}
		if email == notifications.LifecycleInstallLive && cfg.LiveAfterDays <= 0 {
			out = append(out, upcomingNotConfigured("LIFECYCLE_INSTALL_LIVE_AFTER_DAYS"))
		}
		if email == notifications.LifecycleInstallLast && cfg.LastAfterDays <= 0 {
			out = append(out, upcomingNotConfigured("LIFECYCLE_INSTALL_LAST_AFTER_DAYS"))
		}
		if before(cfg.NotBefore) {
			out = append(out, upcomingFloor("LIFECYCLE_INSTALL_STALLED_NOT_BEFORE"))
		}
	case notifications.LifecycleDormant:
		cfg := rules.Dormant
		if cfg == nil {
			return []string{upcomingNotConfigured("LIFECYCLE_DORMANT_NOT_BEFORE")}
		}
		if before(cfg.NotBefore) {
			out = append(out, upcomingFloor("LIFECYCLE_DORMANT_NOT_BEFORE"))
		}
	case notifications.BillingPaymentReminder:
		if rules.DunningDays <= paymentReminderAfterDays {
			out = append(out, upcomingNotConfigured("BILLING_DUNNING_DAYS"))
		}
	case notifications.SiteInstallStillSilent:
		// The floor is read against when the episode was first SEEN, which the feed does not carry: not judged here.
		if cfg := rules.InstallStillSilent; cfg == nil || cfg.AfterDays <= 0 {
			out = append(out, upcomingNotConfigured("INSTALL_SILENT_NOTIFY_NOT_BEFORE"))
		}
	case notifications.SiteIntegrationStopped:
		if rules.IntegrationsNotBefore.IsZero() {
			return []string{upcomingNotConfigured("INTEGRATION_EMAILS_NOT_BEFORE")}
		}
		if before(rules.IntegrationsNotBefore) {
			out = append(out, upcomingFloor("INTEGRATION_EMAILS_NOT_BEFORE"))
		}
	case notifications.LifecycleWelcomeNote:
		if rules.WelcomeNotBefore.IsZero() {
			return []string{upcomingNotConfigured("WELCOME_NOTE_NOT_BEFORE")}
		}
		if before(rules.WelcomeNotBefore) {
			out = append(out, upcomingFloor("WELCOME_NOTE_NOT_BEFORE"))
		}
	}
	return out
}

func upcomingKillSwitch(flag string) string    { return "kill_switch:" + flag }
func upcomingFloor(name string) string         { return "floor:" + name }
func upcomingNotConfigured(name string) string { return "not_configured:" + name }
func upcomingNotRouted(flag string) string     { return "not_routed:" + flag }
func upcomingSwitchFor(r UpcomingEmail) string {
	switch r.Source {
	case UpcomingSourceWeeklySummary:
		return features.WeeklySummaryDisabled
	case UpcomingSourceMonthlySummary:
		return features.MonthlySummaryDisabled
	case UpcomingSourceYearlySummary:
		return features.YearlySummaryDisabled
	case UpcomingSourceReportSchedule:
		return features.ReportSchedulesDisabled
	}
	own, _ := lifecycleSwitchFor(notifications.NotificationType(r.EmailType))
	return own
}

// ── The service ───────────────────────────────────────────────────────────────────────────────────────────────

// lifecycleUpcomingStore is the slice of *database.Client the view reads. Every one is a read; the feed's own queries
// (workspaces, state), a subset of its facts (ListLifecycleTimerFacts: never the product group, which reads imported
// data an operator may not reach), the report schedules' due scan, the workspace directory and the summaries' site list
// (each workspace's timezone is its oldest live site's).
type lifecycleUpcomingStore interface {
	ListLifecycleFeedWorkspaces(ctx context.Context) ([]database.LifecycleFeedWorkspace, error)
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	ListLifecycleTimerFacts(ctx context.Context, gscMaxRetries int) (map[string]*database.SegmentFacts, error)
	ListLifecycleFeedState(ctx context.Context) ([]database.LifecycleFeedState, error)
	ListOpenDownEpisodes(ctx context.Context) ([]database.OpenDownEpisode, error)
	ListDueReportSchedules(ctx context.Context, now time.Time, limit int) ([]*database.ReportSchedule, error)
	GetOrganizationsByIDs(ctx context.Context, ids []string) (map[string]database.OrganizationDirectoryRow, error)
}

var _ lifecycleUpcomingStore = (*database.Client)(nil)

// weeklyUpcomingSource is the weekly summary's schedule (WeeklySummaryJob.UpcomingSlots).
type weeklyUpcomingSource interface {
	UpcomingSlots(ctx context.Context, now time.Time) ([]WeeklyUpcoming, error)
}

var _ weeklyUpcomingSource = (*WeeklySummaryJob)(nil)

// monthlyUpcomingSource is the monthly summary's schedule (MonthlySummaryJob.UpcomingSlots).
type monthlyUpcomingSource interface {
	UpcomingSlots(ctx context.Context, now time.Time) ([]MonthlyUpcoming, error)
}

var _ monthlyUpcomingSource = (*MonthlySummaryJob)(nil)

// yearlyUpcomingSource is the yearly summary's schedule (YearlySummaryJob.UpcomingSlots).
type yearlyUpcomingSource interface {
	UpcomingSlots(ctx context.Context, now time.Time) ([]YearlyUpcoming, error)
}

var _ yearlyUpcomingSource = (*YearlySummaryJob)(nil)

// LifecycleUpcoming answers which lifecycle emails go next. Built once in main.go; safe for concurrent use.
type LifecycleUpcoming struct {
	store   lifecycleUpcomingStore
	weekly  weeklyUpcomingSource
	monthly monthlyUpcomingSource
	// yearly is optional (SetYearly): a view built without it lists no yearly rows.
	yearly yearlyUpcomingSource
	flags  features.Flags
	rules  LifecycleMessageRules
	now    func() time.Time
}

// NewLifecycleUpcoming builds the view over the database, the weekly and monthly summary jobs, the kill switches and the
// lifecycle rules the message path judges by (the same LifecycleMessageRules main.go gives DeliverLifecycleMessage).
func NewLifecycleUpcoming(store lifecycleUpcomingStore, weekly weeklyUpcomingSource, monthly monthlyUpcomingSource, flags features.Flags, rules LifecycleMessageRules, now func() time.Time) *LifecycleUpcoming {
	if flags == nil {
		// * A view that cannot ask the switches would show every blocked email as free to go.
		panic("jobs: NewLifecycleUpcoming needs the feature flags that carry the kill switches")
	}
	return &LifecycleUpcoming{store: store, weekly: weekly, monthly: monthly, flags: flags, rules: rules, now: now}
}

// SetYearly gives the view the yearly summary's schedule. Called once, in main.go, before the view serves a request
// (a setter rather than a constructor argument, so the view's other callers are untouched).
func (u *LifecycleUpcoming) SetYearly(yearly yearlyUpcomingSource) { u.yearly = yearly }

// Upcoming lists the emails due within the next days days (and not more than upcomingGrace ago), soonest first; org, when
// set, keeps one workspace's. ErrUpcomingWindow for a window outside 1 to UpcomingMaxDays. Any read that fails fails
// the whole answer: half a schedule that looks complete is worse than none.
func (u *LifecycleUpcoming) Upcoming(ctx context.Context, days int, org string) (*LifecycleUpcomingResult, error) {
	if days < 1 || days > UpcomingMaxDays {
		return nil, ErrUpcomingWindow
	}
	now := u.now().UTC().Truncate(time.Second)
	from, to := now.Add(-upcomingGrace), now.Add(time.Duration(days)*upcomingDay)

	workspaces, err := u.store.ListLifecycleFeedWorkspaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("read workspaces: %w", err)
	}
	facts, err := u.store.ListLifecycleTimerFacts(ctx, gsc.MaxRetries)
	if err != nil {
		return nil, fmt.Errorf("read timer facts: %w", err)
	}
	state, err := u.store.ListLifecycleFeedState(ctx)
	if err != nil {
		return nil, fmt.Errorf("read feed state: %w", err)
	}
	downs, err := u.store.ListOpenDownEpisodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("read open outages: %w", err)
	}
	weekly, err := u.weekly.UpcomingSlots(ctx, now)
	if err != nil {
		return nil, fmt.Errorf("read weekly summary slots: %w", err)
	}
	monthly, err := u.monthly.UpcomingSlots(ctx, now)
	if err != nil {
		return nil, fmt.Errorf("read monthly summary slots: %w", err)
	}
	var yearly []YearlyUpcoming
	if u.yearly != nil {
		if yearly, err = u.yearly.UpcomingSlots(ctx, now); err != nil {
			return nil, fmt.Errorf("read yearly summary slots: %w", err)
		}
	}
	sites, err := u.store.ListWeeklySummarySites(ctx)
	if err != nil {
		return nil, fmt.Errorf("read sites: %w", err)
	}
	zones := map[string]string{}
	for _, ws := range groupWeeklySites(sites) {
		zones[ws.orgID] = database.SiteLocation(ws.sites[0]).String()
	}
	schedules, err := u.store.ListDueReportSchedules(ctx, to, upcomingScheduleLimit)
	if err != nil {
		return nil, fmt.Errorf("read report schedules: %w", err)
	}

	downsByOrg := map[string][]time.Time{}
	for _, d := range downs {
		downsByOrg[d.OrganizationID] = append(downsByOrg[d.OrganizationID], d.StartedAt)
	}

	rows := []UpcomingEmail{}
	keep := func(r UpcomingEmail) bool {
		return (org == "" || r.OrganizationID == org) && !r.DueAt.Before(from) && !r.DueAt.After(to)
	}
	for _, w := range workspaces {
		if org != "" && w.OrganizationID != org {
			continue
		}
		for _, r := range journeyRows(upcomingInput{ws: w, facts: facts[w.OrganizationID], downs: downsByOrg[w.OrganizationID], now: now}, u.rules) {
			if keep(r) {
				rows = append(rows, r)
			}
		}
	}
	for _, w := range weekly {
		basis := fmt.Sprintf("weekly slot Monday 08:00 %s, week of %s", w.Zone, w.Week.Format("2 Jan"))
		if w.Due.After(w.Slot) {
			basis += ", held until the last site's week ends"
		}
		r := UpcomingEmail{
			OrganizationID: w.OrganizationID,
			EmailType:      string(notifications.SummaryWeekly),
			Source:         UpcomingSourceWeeklySummary,
			DueAt:          w.Due.UTC(),
			Basis:          basis,
			Precision:      UpcomingPrecisionWithin17m,
			BlockedBy:      w.Blocked,
		}
		if keep(r) {
			rows = append(rows, r)
		}
	}
	for _, m := range monthly {
		basis := fmt.Sprintf("monthly slot the 1st 08:00 %s, month of %s", m.Zone, m.Month.Format("January 2006"))
		if m.Due.After(m.Slot) {
			basis += ", held until the last site's month ends"
		}
		r := UpcomingEmail{
			OrganizationID: m.OrganizationID,
			EmailType:      string(notifications.SummaryMonthly),
			Source:         UpcomingSourceMonthlySummary,
			DueAt:          m.Due.UTC(),
			Basis:          basis,
			Precision:      UpcomingPrecisionWithin17m,
			BlockedBy:      m.Blocked,
		}
		if keep(r) {
			rows = append(rows, r)
		}
	}
	for _, y := range yearly {
		basis := fmt.Sprintf("yearly slot 1 January 08:00 %s, year %s", y.Zone, y.Year.Format("2006"))
		if y.Due.After(y.Slot) {
			basis += ", held until the last site's year ends"
		}
		r := UpcomingEmail{
			OrganizationID: y.OrganizationID,
			EmailType:      string(notifications.SummaryYearly),
			Source:         UpcomingSourceYearlySummary,
			DueAt:          y.Due.UTC(),
			Basis:          basis,
			Precision:      UpcomingPrecisionWithin17m,
			BlockedBy:      y.Blocked,
		}
		if keep(r) {
			rows = append(rows, r)
		}
	}
	for _, s := range schedules {
		r := UpcomingEmail{
			OrganizationID: s.OrganizationID,
			EmailType:      string(notifications.SiteReportReady),
			Source:         UpcomingSourceReportSchedule,
			DueAt:          s.NextRunAt.UTC(),
			Basis:          reportScheduleBasis(s.Every),
			Precision:      UpcomingPrecisionWithin17m,
		}
		if keep(r) {
			rows = append(rows, r)
		}
	}

	names, err := u.names(ctx, rows)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].DueAt = rows[i].DueAt.Truncate(time.Second)
		if d, ok := names[rows[i].OrganizationID]; ok {
			name := d.Name
			rows[i].OrganizationName = &name
		}
		if zone, ok := zones[rows[i].OrganizationID]; ok {
			rows[i].Timezone = &zone
		}
		rows[i].BlockedBy = append(u.switchBlockers(rows[i]), rows[i].BlockedBy...)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case !a.DueAt.Equal(b.DueAt):
			return a.DueAt.Before(b.DueAt)
		case a.OrganizationID != b.OrganizationID:
			return a.OrganizationID < b.OrganizationID
		case a.EmailType != b.EmailType:
			return a.EmailType < b.EmailType
		}
		return a.Basis < b.Basis
	})

	return &LifecycleUpcomingResult{
		GeneratedAt:       now,
		WindowDays:        days,
		FeedLastSuccessAt: feedLastSuccess(state),
		Rows:              rows,
	}, nil
}

// names reads the directory row of every workspace in rows, in one query.
func (u *LifecycleUpcoming) names(ctx context.Context, rows []UpcomingEmail) (map[string]database.OrganizationDirectoryRow, error) {
	seen := map[string]bool{}
	var ids []string
	for _, r := range rows {
		if !seen[r.OrganizationID] {
			seen[r.OrganizationID] = true
			ids = append(ids, r.OrganizationID)
		}
	}
	sort.Strings(ids)
	names, err := u.store.GetOrganizationsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("read workspace names: %w", err)
	}
	return names, nil
}

// switchBlockers are the kill switches that would stop the row's email now, asked as its sender asks them (fail closed:
// until the rules have loaded, every switch counts as engaged, as it does for the sender): the umbrella, then the type's
// own, then, for a journey, the feed's (no new fact reaches Dittofeed while it is engaged), then, for the monitor
// reminder, the routing of the down email whose event starts its journey.
func (u *LifecycleUpcoming) switchBlockers(r UpcomingEmail) []string {
	out := []string{}
	engaged := func(flag string) bool { return flag != "" && u.flags.Disabled(flag, features.FailClosed) }
	if engaged(features.CustomerEmailDisabled) {
		out = append(out, upcomingKillSwitch(features.CustomerEmailDisabled))
	}
	if own := upcomingSwitchFor(r); engaged(own) {
		out = append(out, upcomingKillSwitch(own))
	}
	if r.Source != UpcomingSourceJourney {
		return out
	}
	if engaged(features.LifecycleFeedDisabled) {
		out = append(out, upcomingKillSwitch(features.LifecycleFeedDisabled))
	}
	if r.EmailType == string(notifications.UptimeMonitorStillDown) && !(DittofeedRouting{Flags: u.flags}).RouteViaDittofeed(notifications.UptimeMonitorDown) {
		// * The still-down journey starts on the down email's own event, written only while that type is routed.
		if engaged(features.DittofeedBypass) {
			out = append(out, upcomingKillSwitch(features.DittofeedBypass))
		} else {
			out = append(out, upcomingNotRouted(waveFlags[messageWaves[notifications.UptimeMonitorDown]]))
		}
	}
	return out
}

func reportScheduleBasis(every string) string {
	switch every {
	case "month":
		return "monthly report schedule"
	case "quarter":
		return "quarterly report schedule"
	}
	return "report schedule"
}

// feedLastSuccess is the newest sent_at of a workspace that still exists, nil when the feed has sent nothing.
func feedLastSuccess(state []database.LifecycleFeedState) *time.Time {
	var newest *time.Time
	for _, s := range state {
		if !s.WorkspaceExists {
			continue
		}
		if newest == nil || s.SentAt.After(*newest) {
			at := s.SentAt.UTC()
			newest = &at
		}
	}
	return newest
}
