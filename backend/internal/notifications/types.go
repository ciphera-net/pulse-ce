// Package notifications holds the typed event model and payload contracts.
package notifications

import (
	"encoding/json"
	"strings"
	"time"
)

type NotificationType string

const (
	BillingPaymentFailed        NotificationType = "billing_payment_failed"
	BillingPlanRenewed          NotificationType = "billing_plan_renewed"
	BillingUsageLimit           NotificationType = "billing_usage_limit"
	BillingSubscriptionCanceled NotificationType = "billing_subscription_canceled"
	BillingInvoiceSent          NotificationType = "billing_invoice_sent"
	// BillingCreditNote is a REFUND. It exists because a credit note used to
	// be produced as BillingInvoiceSent, so the customer's notification centre
	// read "Invoice #VF/2026/00029 — EUR €8.47 / Refund subscription" on the
	// day they were refunded — the in-app twin of the email defect fixed in
	// #492. iris migration 024 seeds the matching type.
	BillingCreditNote      NotificationType = "billing_credit_note"
	BillingPageview80      NotificationType = "billing_pageview_80"
	BillingPageview90      NotificationType = "billing_pageview_90"
	BillingPageview100     NotificationType = "billing_pageview_100"
	UptimeMonitorDown      NotificationType = "uptime_monitor_down"
	UptimeMonitorRecovered NotificationType = "uptime_monitor_recovered"
	UptimeSSLExpiring      NotificationType = "uptime_ssl_expiring"
	SecurityNewDeviceLogin NotificationType = "security_new_device_login"
	SecurityPasswordChange NotificationType = "security_password_changed"
	Security2FAEnabled     NotificationType = "security_2fa_enabled"
	SecurityAPIKeyCreated  NotificationType = "security_api_key_created"
	// * RETIRED 20-10-2026: the producer in internal/api/sites.go is gone (it
	// * told the person who had just added a site that they had added one, and
	// * notifications are email-only now). The constant stays for the stored
	// * events and is in RetiredTypes; iris retires the key in its registry.
	SiteAdded NotificationType = "site_added"
	// * The install watchers (iris migration 027, 14-09-2026). Filed in iris's
	// * `uptime` category — renamed "Monitoring" — because "the script went
	// * quiet" is the same kind of news as "the site is down" and shares its
	// * opt-out class. The `site_` prefix is the key's family on THIS side;
	// * Category() has no live caller, so the two vocabularies never meet.
	// * site_tracking_issue, which used to sit here, was retired unused by the
	// * same migration: it could never have carried an alarm from `site`.
	SiteInstallSilent    NotificationType = "site_install_silent"
	SiteInstallRecovered NotificationType = "site_install_recovered"
	// * Phase 2c: iris migration 028. Same category, same reasoning — "some of
	// * your events were not counted" is the same kind of news as "your site is
	// * down", and a person who silences one has silenced the right things.
	SiteEventsRejected NotificationType = "site_events_rejected"
	// * RETIRED 06-11-2026: the traffic watcher that produced these two (iris
	// * migration 029) is removed. The constants and their payload schema stay
	// * for the stored events and both are in RetiredTypes; iris retires the
	// * keys in its own registry once nothing is queued for them. They had
	// * replaced SiteTrafficDrop/Spike below, which stay RETIRED FOREVER
	// * (18-08-2026): 92 stored events under them were invalid by construction,
	// * and un-retiring a key re-arms all 92 at both send boundaries.
	SiteTrafficFell NotificationType = "site_traffic_fell"
	SiteTrafficRose NotificationType = "site_traffic_rose"
	// 🔴 NEW KEY, iris migration 031. SiteContentDecay below is RETIRED FOREVER
	// (18-08-2026) and is in RetiredTypes. PLURAL because its payload carries a
	// list: one event per SITE per pass, listing the pages whose episodes opened
	// in it — five decayed pages on one site is one piece of news, which is the
	// same measurement Phase 4 made one level down.
	SitePagesDecayed NotificationType = "site_pages_decayed"
	SiteExportReady  NotificationType = "site_export_ready"
	// * These two keep "pagespeed" in their VALUES after the feature was renamed to
	// * Performance, deliberately. notification_events.type is a HISTORICAL RECORD
	// * of what was sent; rewriting stored rows would edit the past, and the
	// * renderer has to keep understanding the old string for anything already
	// * delivered regardless. Emitting a new string as well would mean two types
	// * meaning one thing, for a value no customer ever sees — the renderer, not
	// * this constant, produces the words on screen.
	// *
	// * If they are ever changed, the frontend renderer map must accept BOTH before
	// * the backend emits the new one, or every already-delivered notification
	// * renders as an unknown type.
	SitePagespeedDrop      NotificationType = "site_pagespeed_drop"
	SitePagespeedRecovered NotificationType = "site_pagespeed_recovered"
	// * The analytics-history import's two notifications (iris migration 038;
	// * design §3.10c, PULSE-121 M13). Category `site` (M13-b): a person who
	// * silenced site activity also silences these, accepted. Addressed to the
	// * person who STARTED the import, falling back to the site's
	// * integrations.manage members when that account is gone (M13-f).
	// *
	// * SiteImportCompleted fires for a PULL import only: an upload's own done
	// * screen is its receipt (Q-M13-2).
	SiteImportCompleted NotificationType = "site_import_completed"
	// * 🔴 "STOPPED", NEVER "FAILED", and the key is permanent. It covers an
	// * abandoned upload and a pull import waiting on a reconnect, both of which
	// * carry on once the reader acts (M13-a). §3.10's site_import_failed was
	// * superseded before it ever shipped.
	SiteImportStopped NotificationType = "site_import_stopped"
	// * A scheduled growth report was frozen (PULSE-134, design 28-09-2026 §7 P3,
	// * rulings D4 and D7). Product state, never marketing: it is the member's own site's
	// * report, which the member (or a teammate) asked for on Settings -> Export, and it goes
	// * to the team members the schedule names and nobody else. Category `site` (derived from
	// * the key), so a person who switches site activity off stops receiving it. ONE event per
	// * recipient per period, addressed by name (ProduceOpts.Recipients), never an org fan-out.
	SiteReportReady NotificationType = "site_report_ready"

	// * RETIRED 18-08-2026 — the constants stay, the producers are gone.
	// *
	// * internal/trafficchecker and internal/decaychecker were deleted because a
	// * production audit measured both as statistically invalid BY CONSTRUCTION,
	// * not merely mistuned. The drop detector compared a PARTIAL CURRENT_DATE
	// * against an average of seven COMPLETE days and only fired from 12:00 UTC,
	// * so a perfectly flat site sat at ratio ~0.5 at noon and tripped: 86.8% of
	// * its 68 production alerts would not have fired on closed data, and one
	// * external customer received 44 of them. The decay detector divided a
	// * 90-day raw count by a 30-day raw count with no per-day normalisation, so
	// * flat traffic scored exactly 66.7% "decay" against a <60% threshold —
	// * every percentage it ever displayed was inflated roughly 3x.
	// *
	// * THE CONSTANTS REMAIN ON PURPOSE. 92 events of these types are stored in
	// * production and still render in users' in-app inboxes; notification_events.type
	// * is a historical record, and RetiredTypes below is keyed on these values.
	// * Deleting them would leave the retirement set written out as bare strings.
	SiteTrafficSpike   NotificationType = "site_traffic_spike"
	SiteTrafficDrop    NotificationType = "site_traffic_drop"
	SiteContentDecay   NotificationType = "site_content_decay"
	TeamMemberInvited  NotificationType = "team_member_invited"
	TeamMemberJoined   NotificationType = "team_member_joined"
	TeamRoleChanged    NotificationType = "team_role_changed"
	SystemAnnouncement NotificationType = "system_announcement"
	SystemMaintenance  NotificationType = "system_maintenance"

	// LifecycleNoSite is the D7 nudge: a workspace that has existed for a few
	// days and still has no site, so nothing is being measured and nobody has
	// ever been told. Before this, nothing in the estate could contact a
	// site-less org at all.
	//
	// Its own `lifecycle` family rather than a site_* type, because the
	// CATEGORY is the unit of opt-out on both sides — iris keys
	// preference_modes on category_id and Category() below derives the same
	// word from this string. A person must be able to stop onboarding mail
	// without silencing site or uptime notifications. iris migration 026
	// seeds the matching category and type.
	LifecycleNoSite NotificationType = "lifecycle_no_site"

	// LifecycleFirstData fires ONCE per organization, the first time any of
	// its sites gets sites.first_event_at set from null to non-null. It is
	// the one moment in onboarding where the product has unambiguously good
	// news, and until 20-09-2026 it said nothing: a team that signed up on 19-09
	// installed the script, data landed, it used the product for two hours
	// and deleted everything, and no message of any kind ever reached it.
	//
	// Same `lifecycle` category and pulse_lifecycle opt-out class as
	// LifecycleNoSite, so no new category is minted and the boot-fatal
	// opt-out-class contract does not apply. iris migration 031 seeds it.
	//
	// ⚠️ Audience is ALL org members (ruling D10, 20-09-2026), unlike
	// LifecycleNoSite step 1 which is addressed to the owner alone. Adding a
	// site is an owner chore; "your data arrived" is news for everybody who
	// worked on the install.
	LifecycleFirstData NotificationType = "lifecycle_first_data"

	// LifecycleInstallStalled fires once per SITE that was added and has
	// never sent an event. It is the gap between the other two: no_site is
	// "there is nothing to measure", install_silent is "something was
	// measured and stopped", and this is "something was added and never
	// started". ListStalledSites structurally cannot see it — that query
	// requires first_event_at IS NOT NULL.
	//
	// ⚠️ Per SITE, not per org like its lifecycle siblings: a workspace can
	// add three sites and get exactly one of them wrong.
	LifecycleInstallStalled NotificationType = "lifecycle_install_stalled"

	// LifecycleInstallNote is the install note (05-11-2026): a site with no counted visit some days after it was
	// added gets a short note a person signs, answered by a reply. Production sends it on day 4, after the first
	// install email at 24 hours (the Infra manifest sets LIFECYCLE_INSTALL_NOTE_AFTER_DAYS=4 and
	// LIFECYCLE_INSTALL_STALLED_AFTER_HOURS=24, and Dittofeed's install journey waits 1 day and 4 days); the code
	// defaults in internal/config are day 7 and 48 hours. Per SITE, like install-stalled, with the same payload;
	// only Dittofeed's install journey asks for it (no job produces it).
	LifecycleInstallNote NotificationType = "lifecycle_install_note"

	// LifecycleInstallFinal is the last install reminder (25-11-2026, copy round 19): a site with no visit 14 days after
	// it was added, asked for by Dittofeed's one-step "Lifecycle: install, day 14" journey (entered on
	// pending_site_days >= 14, so a site already past day 14 when the journey starts is asked once). It shares
	// install-stalled's payload and checks, under install-stalled's switch, with its own per-site key.
	LifecycleInstallFinal NotificationType = "lifecycle_install_final"

	// LifecycleInstallLive and LifecycleInstallLast are the install reminders of day 30 and day 60 (28-11-2026, copy
	// round 22), for a site from which nothing at all has arrived (a site whose visits are all filtered has a working
	// script and gets neither, so day 14 stays its last). Each is asked for by a one-step Dittofeed journey on
	// pending_site_days ("Lifecycle: install, day 30" from 30 to 59, "Lifecycle: install, day 60" from 60), shares
	// install-stalled's payload and checks under install-stalled's switch, and has its own per-site key. Day 30 stands
	// down once day 60 is due; day 60 stands down where the inactive-workspace rule warns the workspace instead.
	LifecycleInstallLive NotificationType = "lifecycle_install_live"
	LifecycleInstallLast NotificationType = "lifecycle_install_last"

	// LifecycleWelcomeNote is the welcome note (06-11-2026, copy round 7): a personal welcome, a note signed
	// by a person, two hours after the workspace's owner joined. Per WORKSPACE, addressed to its first owner (the
	// person who signed up), once; only Dittofeed's welcome journey asks for it (no job produces it).
	LifecycleWelcomeNote NotificationType = "lifecycle_welcome_note"

	// LifecycleDormant fires once per (organization, window) when a workspace
	// that HAD data has gone quiet across every site it owns. The only type in
	// this family about something that worked and then stopped.
	//
	// 🔴 It coexists with install-silent by THRESHOLD SEPARATION rather than by
	// a runtime check: install-silent fires within 7 days per site, this at 60
	// across the org, so one silence episode cannot produce both on the same
	// org-day. pulse cannot check what iris already sent — migration 171
	// dropped every local notification table — so the separation has to be
	// structural, and lowering the threshold breaks it.
	LifecycleDormant NotificationType = "lifecycle_dormant"

	// SummaryWeekly is the weekly summary (05-11-2026, iris migration 045): on Mondays, one event per workspace,
	// fanned out to every member, with each site's week (visitors and pageviews against the week before, top pages,
	// top sources). Its own `summary` category and pulse_summary opt-out class (ruling W3), so turning it off never
	// silences site, team, system or getting-started mail. Produced only by internal/jobs/weekly_summary_job.go.
	SummaryWeekly NotificationType = "summary_weekly"

	// SummaryMonthly is the monthly summary: on the 1st of the month, one event per workspace, fanned out to every
	// member, with each site's calendar month (visitors and pageviews against the month before, top pages, top
	// sources). Its own `summary_monthly` category and opt-out class, so turning the weekly off never silences it and
	// the other way round. Produced only by internal/jobs/monthly_summary_job.go.
	SummaryMonthly NotificationType = "summary_monthly"

	// SummaryYearly is the yearly summary: on 1 January, one event per workspace, fanned out to every member, with each
	// site's calendar year (visitors, pageviews, top pages, top sources, and two optional facts: the first day its
	// numbers cover and its busiest month). No comparison with the year before. Its own `summary_yearly` category and
	// opt-out class. Produced only by internal/jobs/yearly_summary_job.go.
	SummaryYearly NotificationType = "summary_yearly"

	// SummaryDaily is the daily summary (iris migration 061; copy round 24, C24-1 A, 29-11-2026): each morning, one
	// event per workspace ADDRESSED to the members who switched it on, never fanned out (Iris writes an in-app copy of
	// every event it fans out, and the category starts off), with each site's day against the same weekday a week
	// before. Its own `summary_daily` category and opt-out class. Produced only by internal/jobs/daily_summary_job.go.
	SummaryDaily NotificationType = "summary_daily"

	// The Wave 1 service emails (iris migration 046; plan an internal note,
	// "Wave 1 types: the Iris contract" and "Wave 1 producers: the build"). Each states a state or a date that a
	// Dittofeed journey times; the lifecycle message path re-checks it and produces it (internal/jobs/wave1_deliver.go).
	// BillingPlanEnded alone is produced by the billing pass, at the moment the plan moves to free. Email only.
	SiteIntegrationStopped NotificationType = "site_integration_stopped"
	SiteIntegrationReady   NotificationType = "site_integration_ready"
	BillingPlanEnding      NotificationType = "billing_plan_ending"
	BillingPlanEnded       NotificationType = "billing_plan_ended"
	BillingRenewalUpcoming NotificationType = "billing_renewal_upcoming"
	BillingPaymentReminder NotificationType = "billing_payment_reminder"
	// SiteInstallStillSilent is a quiet episode's follow-up (day 14 since 12-11-2026, day 30 before): the "went quiet"
	// email's payload and schema
	// (pulse.site_install_silent.v1) under a type of its own, so each keeps its words and its dedup.
	SiteInstallStillSilent NotificationType = "site_install_still_silent"

	// The journeys' next steps (iris migration 049, copy round 8, ruled 07-11-2026; plan
	// an internal note). The two certificate steps are the uptime checker's,
	// beside the 14-day email (its payload and schema under a type each, for their words and dedup): three days before
	// NotAfter, and the day a check fails on the expired certificate. The monitor still down a day later is asked for by
	// Dittofeed and re-checked by the lifecycle message path (internal/jobs/uptime_deliver.go). Email only.
	UptimeSSLExpiringSoon  NotificationType = "uptime_ssl_expiring_soon"
	UptimeSSLExpired       NotificationType = "uptime_ssl_expired"
	UptimeMonitorStillDown NotificationType = "uptime_monitor_still_down"
	// UptimeDomainExpiring is a domain expiry check's warning (iris migration 066; the Uptime module's phase 3, its words
	// ruled 08-12-2026, R36 and R38): produced by the uptime checker once per check and expiry date, when the site days
	// left reach the check's warning (7, 14 or 30), from the facts its registry read kept (internal/uptime/domains.go).
	// Email only, beside the certificate emails in uptime.
	UptimeDomainExpiring NotificationType = "uptime_domain_expiring"
	// UptimeAlertsOff tells a team that Pulse switched one of a check's Slack, Discord or webhook destinations off after
	// 20 failed sends in a row (iris migration 067; the Uptime module's phase 7, its words ruled 09-12-2026, R49):
	// produced once per switch-off by the alerts' sender (internal/uptime/alerts.go), to the people who get the check's
	// outage emails, or the team's admins when those are off. Email only, beside the outage emails in uptime; straight to
	// Iris (not a Dittofeed wave: a switch-off is rare and has no journey to wait for).
	UptimeAlertsOff NotificationType = "uptime_alerts_off"
	// BillingCardExpiring: the card on file is valid only until a day before the next charge, 30 and 7 days ahead
	// (copy round 8 N4). Asked for by Dittofeed and re-checked by the lifecycle message path
	// (internal/jobs/wave1_deliver.go, deliverCardExpiring). Email only; billing, which nobody unsubscribes from.
	BillingCardExpiring NotificationType = "billing_card_expiring"

	// The moment emails of copy round 9 (iris migration 051, ruled 07-11-2026; plan
	// an internal note). Each is produced when pulse-backend sees the change and,
	// like every moved type, goes through Dittofeed's message path (jobs.messageWaves). SiteGoalFirstConversion: a goal's
	// first counted conversion after it was created (internal/jobs/goal_first_conversion_job.go). SiteShareLinkEnabled: a
	// site's dashboard shared by link (sites.is_public switched on, PUT /sites/:id), to the owner and admins; Iris files
	// it under security, so they cannot mute it. TeamRoleChanged (above, a seed type) is produced by the role change.
	SiteGoalFirstConversion NotificationType = "site_goal_first_conversion"
	SiteShareLinkEnabled    NotificationType = "site_share_link_enabled"

	// The engagement moments (iris migration 061; copy round 24, C24-2 A and C24-3 A, 29-11-2026), produced by
	// internal/jobs/site_moments_job.go from a site's closed days, fanned out to its workspace's members in Site
	// activity. SiteBestDay: a closed day with more visitors than every earlier one of the site. SiteVisitMilestone: the
	// site's visitors since its own tracking began passed 100, 1,000, 10,000, 100,000 or 1,000,000.
	SiteBestDay        NotificationType = "site_best_day"
	SiteVisitMilestone NotificationType = "site_visit_milestone"

	// The performance-report emails (plan an internal note, "Phase 2: the
	// report emails"; Iris seeds both in Site activity with the one schema pulse.performance_report.v1), produced by
	// internal/jobs/performance_report_job.go when a site's newest scheduled check run is complete, fanned out to its
	// workspace's members. SitePerformanceFirstReport: the site's first run (no ok check before it), once per site.
	// SitePerformanceReport: every later run, once per run. A manual "Run check" is never a report.
	SitePerformanceFirstReport NotificationType = "site_performance_first_report"
	SitePerformanceReport      NotificationType = "site_performance_report"

	// TeamMemberJoinedViaLink: someone joined a workspace through an invite link (iris migration 057, copy round 18), to
	// the owners and admins named one by one, never the person who joined (internal/api/member_joined_notify.go). A new
	// key: TeamMemberJoined (above) is retired in Iris (migration 032), and a retired key stays retired. Iris files it
	// under security, so they cannot mute it; through Dittofeed's message path like every moved type (jobs.messageWaves).
	TeamMemberJoinedViaLink NotificationType = "team_member_joined_via_link"

	// BillingPaymentMethodUpdated: a team's payment method changed, to everyone whose role grants billing.manage, named
	// one by one (never the team fan-out). Produced by the Mollie webhook once a card change is stored
	// (internal/api/billing_payment_method_notify.go), through Dittofeed's message path like every moved type
	// (jobs.messageWaves). Email only; billing, which nobody unsubscribes from.
	BillingPaymentMethodUpdated NotificationType = "billing_payment_method_updated"

	// BillingRetriesEnded: no automatic try of a failed payment is left (iris migration 068; design
	// an internal note, change 1). A renewal whose tries ended without a payment,
	// or that Mollie gave up on after the days for Pulse's tries, and an upgrade dropped after its retries. To the
	// team's owner by user id, as the payment-failed email it follows. Produced once per failed payment by the billing
	// pass (jobs.ProduceRetriesEndedNotices), through Dittofeed's message path like every moved type (jobs.messageWaves).
	// Email only; billing, which nobody unsubscribes from.
	BillingRetriesEnded NotificationType = "billing_retries_ended"

	// BillingOfferMade and BillingOfferEnding: Ciphera made a team an offer (a plan, a price and a last day to accept),
	// and the offer's last day is near (plan an internal note section 6c,
	// rulings D19 to D22 of copy round 28). Both go to everyone whose role grants billing.manage, named one by one,
	// never the team fan-out, under pulse.billing_offer.v1. BillingOfferMade is produced when the offer is stored
	// (internal/api/offer_emails_notify.go); BillingOfferEnding is asked for by Dittofeed, step 1 seven days and step 2
	// the day before the last day, and re-checked by the lifecycle message path (internal/jobs/offer_deliver.go). Both
	// ride Dittofeed's message path like every moved type (jobs.messageWaves, jobs.lifecycleSwitchFor). Email only;
	// billing, which nobody unsubscribes from.
	BillingOfferMade   NotificationType = "billing_offer_made"
	BillingOfferEnding NotificationType = "billing_offer_ending"

	// The inactive-workspace rule (Terms 14.3; plan an internal note):
	// a workspace with no member active and no data for 90 days is deleted. AccountInactiveWarning goes to every member,
	// named one by one with their own account_too, 30 days and 7 days before; AccountInactiveDeleted to the people who
	// were members, once it is gone. Both are produced by the inactivedeletion job, which owns the deletion date the
	// warnings announce, and go through Dittofeed like every Pulse email (jobs.messageWaves, wave 3). Email only, in
	// `account` (iris migration 055), which nobody can switch off.
	AccountInactiveWarning NotificationType = "account_inactive_warning"
	AccountInactiveDeleted NotificationType = "account_inactive_deleted"

	// AccountDataDeletionNotice is the notice before a site's oldest data is first deleted under its plan's period
	// (28-11-2026, round 23, D1 A and D2 A; plan an internal note, "The
	// data-deletion notice (R2)"): once per site, 30 days before the retention purge first removes its first counted
	// day, to the members who can export its data. Produced by the retentionnotice job, through Dittofeed like every
	// Pulse email (jobs.messageWaves, wave 3). Email only, in `account` (iris migration 060), which nobody can switch off.
	AccountDataDeletionNotice NotificationType = "account_data_deletion_notice"

	// IdentitySetupLink is the setup link (iris migration 065; an internal note,
	// section 7.5, E1 A): on a phone the setup offers "Email me the link", and Pulse emails the person's own address a
	// link back to the site's setup, to finish at a computer. Produced only by POST /api/v1/sites/:id/setup-link
	// (internal/api/setup_link_email.go), at the moment the person asks, addressed to that one person by id, never the
	// team. In Iris's `identity` (the first type there): the phone says the link is on its way, so it goes whatever the
	// person's email settings say, which `lifecycle` (switchable) could not promise. Never through Dittofeed (there is
	// nothing to time) and never spooled (database.Client.ProduceRequestedEvent).
	IdentitySetupLink NotificationType = "identity_setup_link"
)

type Category string

const (
	CategoryBilling  Category = "billing"
	CategoryUptime   Category = "uptime"
	CategorySecurity Category = "security"
	CategorySite     Category = "site"
	CategoryTeam     Category = "team"
	CategorySystem   Category = "system"
	// CategoryLifecycle is derived by Category() from the "lifecycle_" prefix.
	// Retention is Iris's registry now (unread_ttl/read_ttl per category); the
	// local retention table that used to have to mirror it was deleted with the
	// preference model on 21-09-2026.
	CategoryLifecycle Category = "lifecycle"
	// CategorySummary is derived by Category() from the "summary_" prefix (iris migration 045).
	CategorySummary Category = "summary"
	// CategorySummaryMonthly is the monthly summary's own category: its key is the whole type key, so Category()
	// names it before the prefix rule, which would file it with the weekly summary.
	CategorySummaryMonthly Category = "summary_monthly"
	// CategorySummaryYearly is the yearly summary's own category, named whole for the same reason.
	CategorySummaryYearly Category = "summary_yearly"
	// CategorySummaryDaily is the daily summary's own category, named whole for the same reason; the first that
	// starts off in Iris (default_delivery_mode in_app_only).
	CategorySummaryDaily Category = "summary_daily"
	// CategoryAccount is derived by Category() from the "account_" prefix (iris migration 055): always on, like billing.
	CategoryAccount Category = "account"
	// CategoryIdentity is derived by Category() from the "identity_" prefix (iris migration 065, the setup link): Iris's
	// critical, always-on category for an email a person asks for.
	CategoryIdentity Category = "identity"
)

func (t NotificationType) Category() Category {
	if t == SummaryMonthly {
		return CategorySummaryMonthly
	}
	if t == SummaryYearly {
		return CategorySummaryYearly
	}
	if t == SummaryDaily {
		return CategorySummaryDaily
	}
	parts := strings.SplitN(string(t), "_", 2)
	if len(parts) < 2 {
		return ""
	}
	return Category(parts[0])
}

func (c Category) IsCritical() bool {
	return c == CategoryBilling || c == CategorySecurity || c == CategoryAccount || c == CategoryIdentity
}

// Event is the stored notification row.
type Event struct {
	ID             string           `json:"id"`
	OrganizationID string           `json:"organization_id"`
	Type           NotificationType `json:"type"`
	Payload        json.RawMessage  `json:"payload"`
	LinkURL        *string          `json:"link_url,omitempty"`
	LinkLabelKey   *string          `json:"link_label_key,omitempty"`
	CreatedAt      time.Time        `json:"created_at"`
	ExpiresAt      time.Time        `json:"expires_at"`
}

// Receipt is one user's relationship to an event.
type Receipt struct {
	UserID      string     `json:"user_id"`
	EventID     string     `json:"event_id"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
	ReadAt      *time.Time `json:"read_at,omitempty"`
}

// HydratedReceipt joins a receipt with its underlying event for the read path.
type HydratedReceipt struct {
	Receipt
	Event Event `json:"event"`
}

// RetiredTypes are notification types whose PRODUCER has been deleted.
//
// 🔑 WHY THIS EXISTS AS AN INVARIANT RATHER THAN A ONE-OFF DATA CLEANUP.
// Deleting a detector stops NEW events. It does nothing about events already
// fanned out as receipts, which stay digest-eligible — so the first successful
// digest after any mail outage would deliver alerts for a feature that no
// longer exists. That is precisely the shape of the 18-08-2026 incident: the
// notification path had been failing for twenty days, and the moment it was
// repaired the pending queue was five items, ALL of them output of these two
// detectors, addressed to three users including the one real external customer.
//
// The rule this encodes: A RETIRED FEATURE'S HISTORICAL ALERTS MUST NEVER
// START ARRIVING BY EMAIL. Repairing a mail outage must not resurrect them.
//
// Deliberately NOT solved by deleting the rows. The events still render in the
// in-app inbox — notification_events.type is a historical record, and the
// frontend renderer is a consumer of stored data rather than of the detector.
// Suppressing at the send boundary keeps the history and stops the mail, needs
// no production data mutation, is reversible, and protects the next feature
// deletion for free.
var RetiredTypes = []NotificationType{
	SiteTrafficSpike,
	SiteTrafficDrop,
	SiteContentDecay,
	SiteAdded,
	SiteTrafficFell,
	SiteTrafficRose,
}

// IsRetired reports whether a type's producer has been deleted.
func IsRetired(t NotificationType) bool {
	for _, r := range RetiredTypes {
		if r == t {
			return true
		}
	}
	return false
}

// RetiredTypeStrings returns RetiredTypes for binding into SQL. Derived from
// the slice above rather than written out again, so the query and the Go check
// cannot disagree about which types are retired.
func RetiredTypeStrings() []string {
	out := make([]string, 0, len(RetiredTypes))
	for _, r := range RetiredTypes {
		out = append(out, string(r))
	}
	return out
}
