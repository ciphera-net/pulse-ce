package notifications

import "time"

type BillingPaymentFailedPayload struct {
	InvoiceID string    `json:"invoice_id"`
	Amount    int64     `json:"amount"`
	Currency  string    `json:"currency"`
	ErrorCode string    `json:"error_code"`
	RetryAt   time.Time `json:"retry_at"`
}

type BillingPlanRenewedPayload struct {
	PlanID        string    `json:"plan_id"`
	NextBillingAt time.Time `json:"next_billing_at"`
}

// BillingUsageLimitPayload carries a usage threshold crossing. LimitType is "event" since 07-11-2026 (every event
// counts, ruling D20; the type keys stay billing_pageview_*), "pageview" on notifications written before.
//
// Usage/PlanLimit/HardCeiling were added 15-08-2026 so the rendered copy can state
// what actually happens at 100%: the plan limit is a billing boundary, not a
// cut-off, and collection continues up to HardCeiling. They are omitempty because
// notifications written before that date have none — a consumer must treat 0 as
// "not recorded" and fall back to threshold-only copy, never as a real limit.
type BillingUsageLimitPayload struct {
	LimitType   string `json:"limit_type"`
	PercentUsed int    `json:"percent_used"`
	Usage       int64  `json:"usage,omitempty"`
	PlanLimit   int64  `json:"plan_limit,omitempty"`
	HardCeiling int64  `json:"hard_ceiling,omitempty"`
	// ResetsAt is when the usage count resets: the end of billing.UsageWindow, RFC3339 UTC. For a workspace with
	// no paid period (free, plan grants) that is the 1st of the next UTC month; otherwise the end of the paid
	// period. The email names this date instead of "your next billing period", which a free workspace does not
	// have (audit D5). Absent on events produced before 04-11-2026.
	ResetsAt string `json:"resets_at,omitempty"`
}

type BillingInvoiceSentPayload struct {
	InvoiceNumber string `json:"invoice_number"`
	Amount        string `json:"amount"`
	Currency      string `json:"currency"`
	PlanName      string `json:"plan_name"`
}

// BillingCreditNotePayload is a refund's in-app notification.
//
// 🔑 MINOR UNITS, NOT A PRE-FORMATTED STRING — and that is the whole reason
// this struct does not simply mirror the one above. BillingInvoiceSentPayload's
// `Amount` is documented (pulse.billing_invoice_sent.v1) as a bare decimal like
// "49.00", so the frontend renderer prefixes `Currency` onto it; this producer
// has always sent fmt.Sprintf("€%.2f", …). The two together printed
// "EUR €8.47" on a real customer's screen. Cents plus an ISO code cannot drift
// that way: the client owns presentation, as it already does for
// BillingPaymentFailedPayload.
//
// ⚠️ AmountCents is the POSITIVE magnitude. The invoice mirror stores a credit
// note negative and the caller negates it, the same choice the email made
// (03-09): a bare negative makes the reader work out which way it points.
//
// ⚠️ There is deliberately NO PlanName. It carried job.Description, the literal
// string "Refund", which the renderer turned into the sentence "Refund
// subscription".
type BillingCreditNotePayload struct {
	CreditNoteNumber string `json:"credit_note_number"`
	AmountCents      int64  `json:"amount_cents"`
	Currency         string `json:"currency"`
}

// The three uptime payloads and the two pagespeed payloads carry Domain so the
// email can name its site in the subject ("example.com is down") for a person
// with several sites. Optional on the wire (omitempty), as on
// SiteInstallSilentPayload: events created before 04-11-2026 have none, and
// the email then names no site.
type UptimeMonitorDownPayload struct {
	MonitorID  string `json:"monitor_id"`
	SiteID     string `json:"site_id"`
	StatusCode int    `json:"status_code"`
	Domain     string `json:"domain,omitempty"`
}

type UptimeMonitorRecoveredPayload struct {
	MonitorID       string `json:"monitor_id"`
	SiteID          string `json:"site_id"`
	DowntimeSeconds int    `json:"downtime_seconds"`
	Domain          string `json:"domain,omitempty"`
}

type UptimeSSLExpiringPayload struct {
	MonitorID string    `json:"monitor_id"`
	SiteID    string    `json:"site_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Domain    string    `json:"domain,omitempty"`
}

// UptimeDomainExpiringPayload is pulse.uptime_domain_expiring.v1 (iris migration 066): the registered domain read, the
// day it expires in the site's time zone (YYYY-MM-DD), the site days left that day as measured when the warning was
// produced (0 to 30; Iris never recomputes them), and the registrar as the registry names it, omitted when it names none
// (Iris refuses an empty string; the email then says "your registrar").
type UptimeDomainExpiringPayload struct {
	SiteID    string `json:"site_id"`
	MonitorID string `json:"monitor_id"`
	Domain    string `json:"domain"`
	ExpiresOn string `json:"expires_on"`
	DaysLeft  int    `json:"days_left"`
	Registrar string `json:"registrar,omitempty"`
}

// UptimeAlertsOffPayload is pulse.uptime_alerts_off.v1 (iris migration 067): the check and its site, the kind of
// destination Pulse switched off, how many sends in a row failed, and the HTTP status the last one got, omitted when it
// reached nothing (Iris's schema requires 100 to 599 when present; the email then says Pulse could not reach the
// address).
type UptimeAlertsOffPayload struct {
	SiteID      string `json:"site_id"`
	MonitorID   string `json:"monitor_id"`
	Domain      string `json:"domain"`
	CheckName   string `json:"check_name"`
	Destination string `json:"destination"`
	Failures    int    `json:"failures"`
	LastStatus  *int   `json:"last_status,omitempty"`
}

// UptimeMonitorStillDownPayload is pulse.uptime_monitor_still_down.v1: the open incident a day after its down email.
// DownSince is the incident's start (uptime_incidents.started_at), which the email states as a day.
type UptimeMonitorStillDownPayload struct {
	MonitorID string    `json:"monitor_id"`
	SiteID    string    `json:"site_id"`
	DownSince time.Time `json:"down_since"`
	Domain    string    `json:"domain,omitempty"`
}

type SecurityNewDeviceLoginPayload struct {
	DeviceHint  string    `json:"device_hint"`
	CountryCode string    `json:"country_code"`
	At          time.Time `json:"at"`
}

type SecurityPasswordChangedPayload struct {
	At time.Time `json:"at"`
}

type Security2FAEnabledPayload struct {
	At time.Time `json:"at"`
}

type SecurityAPIKeyCreatedPayload struct {
	KeyID    string `json:"key_id"`
	NameHash string `json:"name_hash"`
}

type SiteAddedPayload struct {
	SiteID string `json:"site_id"`
}

// SiteInstallSilentPayload mirrors iris pulse.site_install_silent.v1. LastEventAt
// is the INSTANT of the last event (RFC3339), never a computed "N days": a
// notification read late still tells the truth. Domain is optional on the wire
// (omitempty) — the in-app renderer resolves a name from SiteID; the email
// renderer has no resolver and uses it when present.
type SiteInstallSilentPayload struct {
	SiteID      string `json:"site_id"`
	LastEventAt string `json:"last_event_at"`
	Domain      string `json:"domain,omitempty"`
}

// SiteInstallRecoveredPayload mirrors iris pulse.site_install_recovered.v1.
// SilentSeconds is the closed episode's length, like downtime_seconds.
// LifecycleFirstDataPayload mirrors iris pulse.lifecycle_first_data.v1.
//
// 🔴 NO WORKSPACE NAME in the payload. A workspace name reaches an email only
// as Iris's line above the heading, from Iris's own mirror, for a person in
// two or more workspaces (PUL-41; the member sync sends it). Corrected
// 04-11-2026: this said pulse cannot read the name, which stopped being true
// with migration 196 (26-09-2026). Domain is the only name this event
// carries, and it is optional on the wire for the same reason as
// SiteInstallSilentPayload.Domain: the in-app renderer resolves a name from
// SiteID, the email renderer has no resolver.
//
// 🔴 NO COUNT AND NO ELAPSED TIME. FirstEventAt is carried as measured so a
// notification read late still tells the truth, but it is a LOWER BOUND on
// lateness rather than the true first-event instant: sites.first_event_at is
// never backdated by quarantine promotion, so a first session held by
// Cerberus and released minutes later leaves the column matching the SECOND
// session (measured 19-09-2026). Membership of "this org has data" is right;
// the instant is not exact, so nothing may render a duration from it.
type LifecycleFirstDataPayload struct {
	SiteID       string `json:"site_id"`
	FirstEventAt string `json:"first_event_at"`
	Domain       string `json:"domain,omitempty"`
	// WeeklySummary is true when the weekly summary will reach the workspace (its kill switch not engaged); the email
	// then says a summary of the sites' week arrives every Monday (copy round 6, W1-g). Omitted otherwise: the email
	// says nothing about the summary.
	WeeklySummary bool `json:"weekly_summary,omitempty"`
	// OnlySiteDomain names the workspace's only live site, omitted when it has several (ask 18, 29-11-2026): the
	// summary sentence then reads "the week on example.com" (iris pulse.lifecycle_first_data.v1, added in place).
	OnlySiteDomain string `json:"only_site_domain,omitempty"`
}

// LifecycleWelcomeNotePayload mirrors iris pulse.lifecycle_welcome_note.v1 (migration 048): the workspace owner's
// join instant, carried as measured. The note's words never state it or an age from it; it records which sign-up
// the note answered.
type LifecycleWelcomeNotePayload struct {
	JoinedAt string `json:"joined_at"`
}

// LifecycleInstallStalledPayload mirrors iris pulse.lifecycle_install_stalled.v1, which every install email shares:
// lifecycle_install_note (the install note, day 4 in production, where the Infra manifest sets
// LIFECYCLE_INSTALL_NOTE_AFTER_DAYS=4; the code default is day 7) and the reminders of day 14, 30 and 60.
//
// 🔴 NO first_event_at, because there is none — that is the whole premise.
// A reader tempted to add one for symmetry with LifecycleFirstDataPayload
// should stop: it would be null on every row this type will ever produce.
//
// 🔴 AND NO AGE. SiteCreatedAt is carried as measured so a card read later
// still says something true; nothing may compute "waiting N days" from it,
// which would make a delayed send tell a different story than a prompt one.
type LifecycleInstallStalledPayload struct {
	SiteID        string `json:"site_id"`
	SiteCreatedAt string `json:"site_created_at"`
	Domain        string `json:"domain,omitempty"`
	// Traffic is what reached Pulse from the site: "none" (nothing did) or "filtered" (events arrived and
	// every one was filtered, so the snippet works). A site whose events the workspace's limit refused is
	// never sent this type. Absent on events produced before 04-11-2026.
	Traffic string `json:"traffic,omitempty"`
	// FilterReason narrows "filtered" when every dropped event shares one class: "automated" (Cerberus) or
	// "page_rules" (the site's own exclusions); "other" when they are mixed or unnamed. A deliberately coarse
	// vocabulary: site_ingest_drops' reason slugs are operator-only and never travel in a payload.
	FilterReason string `json:"filter_reason,omitempty"`
	// InactiveDeletionOn is the UTC day (YYYY-MM-DD) the inactive-workspace rule deletes the team with its sites if
	// nobody signs in (inactivedeletion.DeletionIfNobodySignsIn), measured when the day-60 reminder is produced. Set
	// only on lifecycle_install_last, only for a team on its way to that deletion; Iris then adds "If nobody signs in
	// to the team before <day>, Pulse deletes it with its sites." (ruling R158, W2 b, 07-12-2026). Optional in
	// the Iris schema since 07-12-2026, so Iris must accept it before this is produced.
	InactiveDeletionOn string `json:"inactive_deletion_on,omitempty"`
	// SiteKey is sites.site_key, so the script Iris prints carries data-site-key as the dashboard's does. Set only on
	// the reminders that print the script (day 1, 14, 30 and 60), only when nothing has arrived, and only for a team
	// with the setup-flow beta (08-12-2026). Optional in the Iris schema, which holds it to ^[0-9a-f]{16}$.
	SiteKey string `json:"site_key,omitempty"`
	// SiteLook is what Pulse found when it looked at the site before this reminder (internal/installlook), set on the
	// same reminders, for the same teams, only when the look settled something (08-12-2026). Iris says the state's
	// paragraph on day 1 and its first sentence on days 14, 30 and 60. Optional and closed in the Iris schema, so
	// Iris must accept it before this is produced.
	SiteLook *InstallSiteLook `json:"site_look,omitempty"`
}

// InstallSiteLook mirrors site_look in iris pulse.lifecycle_install_stalled.v1 (08-12-2026): codes and facts, never
// the page's own text. State is one of installlook.States; LookedAt the instant of the look that decided it (RFC 3339);
// each of the others is set only for the state whose words need it, as the schema requires: HTTPStatus for
// error_status (and not_let_in when the answer had one), FinalHost for redirects_elsewhere, Platform and PlatformName
// for platform, ScriptDomain for script_other_domain.
type InstallSiteLook struct {
	State        string `json:"state"`
	LookedAt     string `json:"looked_at"`
	HTTPStatus   int    `json:"http_status,omitempty"`
	FinalHost    string `json:"final_host,omitempty"`
	Platform     string `json:"platform,omitempty"`
	PlatformName string `json:"platform_name,omitempty"`
	ScriptDomain string `json:"script_domain,omitempty"`
}

// LifecycleDormantPayload mirrors iris pulse.lifecycle_dormant.v1.
//
// 🔴 NO SITE AND NO COUNT. This is about the WORKSPACE, which is exactly what
// separates it from install-silent; naming one site would invite the reader to
// fix that site and conclude they were done.
//
// WindowDays is carried because it is also in the dedup key: a later, longer
// window is a different verdict and a reader of the ledger must be able to tell
// them apart. ⚠️ It is a CORRECTNESS CONSTRAINT, not a label — see LifecycleDormantConfig.AfterDays in
// internal/jobs.
type LifecycleDormantPayload struct {
	LastEventAt string `json:"last_event_at"`
	WindowDays  int    `json:"window_days"`
	// OnlySiteDomain names the workspace's only live site, omitted when it has several (ask 18, 29-11-2026): the
	// email then says "example.com has gone quiet" (iris pulse.lifecycle_dormant.v1, added in place).
	OnlySiteDomain string `json:"only_site_domain,omitempty"`
}

type SiteInstallRecoveredPayload struct {
	SiteID        string `json:"site_id"`
	SilentSeconds int64  `json:"silent_seconds"`
	Domain        string `json:"domain,omitempty"`
}

// SiteEventsRejectedPayload mirrors iris pulse.site_events_rejected.v1.
//
// 🔴 Causes carries ONLY the three customer-facing strings — plan_ceiling,
// rate_limited, outdated_script — and never an internal drop-reason slug. The
// slugs are operator taxonomy (`quarantined` names a Cerberus outcome) and
// publishing one to a site owner is the 28-08-2026 quarantine-stats disclosure.
// ingestdrops.CustomerCauses is the only thing that fills this, and Iris's
// payload schema declares the enum, so a slug is refused at produce time by a
// gate that is not this comment.
//
// There is no count and no day series on purpose: a number invites "why three?"
// and the answer to that question is the taxonomy.
type SiteEventsRejectedPayload struct {
	SiteID string   `json:"site_id"`
	Causes []string `json:"causes"`
	Domain string   `json:"domain,omitempty"`
}

// SiteImportCompletedPayload mirrors iris pulse.site_import_completed.v1 (design
// §3.10c M13-g): a PULL import finished.
//
// 🔴 NO WORKSPACE NAME, and no site_id: the field list is exactly the schema's,
// which sets additionalProperties false, so a field added here is refused by
// Iris at produce time. Every value is AS MEASURED at completion, so a card
// read a week later still says something true. RangeStart/RangeEnd are days on
// the SOURCE's calendar (YYYY-MM-DD, inclusive), exactly data_imports' range.
// SourceName is the display name at produce time ("Matomo"), so Iris maps
// nothing.
type SiteImportCompletedPayload struct {
	Domain     string `json:"domain"`
	Source     string `json:"source"`
	SourceName string `json:"source_name"`
	RangeStart string `json:"range_start"`
	RangeEnd   string `json:"range_end"`
}

// SiteImportStoppedPayload mirrors iris pulse.site_import_stopped.v1 (design
// §3.10c M13-g): an import stopped, and the reader can make it carry on.
//
// Code is the stop's cause, one of the five the schema's enum closes the set
// to (upload_abandoned, reconnect_required, source_unavailable,
// connector_erased, user_metrics_disabled). StoppedOn is the day the stop was
// recorded on the SITE's calendar (YYYY-MM-DD), as measured, so a delayed send
// still names the true day.
//
// 🔴 Part/Parts MUST stay POINTERS, set only for upload_abandoned. A value
// type re-encodes as 0 where the input omitted the field, and ValidatePayload's
// round-trip field count then refuses the payload (the SystemMaintenancePayload
// trap); Iris's schema also requires minimum 1 whenever they are present.
type SiteImportStoppedPayload struct {
	Domain     string `json:"domain"`
	Source     string `json:"source"`
	SourceName string `json:"source_name"`
	Code       string `json:"code"`
	StoppedOn  string `json:"stopped_on"`
	Part       *int   `json:"part,omitempty"`
	Parts      *int   `json:"parts,omitempty"`
}

// SiteReportReadyPayload mirrors iris pulse.site_report_ready.v1 (PULSE-134): a scheduled
// growth report was frozen for the period that just ended.
//
// 🔴 NO WORKSPACE NAME in the payload: it reaches an email only as Iris's workspace line, from
// Iris's own mirror (see LifecycleFirstDataPayload); the site's domain is the only name carried. Every value is as frozen: URL is the report's own link,
// which never changes afterwards, and PeriodLabel is the period in words ("September 2026",
// "July to September 2026") so a card read later still says which report it is.
type SiteReportReadyPayload struct {
	ReportID    string `json:"report_id"`
	SiteID      string `json:"site_id"`
	SiteDomain  string `json:"site_domain"`
	ReportName  string `json:"report_name"`
	PeriodLabel string `json:"period_label"`
	URL         string `json:"url"`
}

type SiteExportReadyPayload struct {
	ExportID string `json:"export_id"`
	SiteID   string `json:"site_id"`
}

type TeamMemberInvitedPayload struct {
	InviterUserID string `json:"inviter_user_id"`
}

type TeamMemberJoinedPayload struct {
	UserID string `json:"user_id"`
}

// TeamRoleChangedPayload is pulse.team_role_changed.v1: the member whose role changed and the role slugs after and
// before the change, both read in the transaction that made it, with the day (UTC). PreviousRole and ChangedOn are
// additive and optional in the schema (iris migration 051): events produced before them carry neither.
type TeamRoleChangedPayload struct {
	UserID       string `json:"user_id"`
	NewRole      string `json:"new_role"`
	PreviousRole string `json:"previous_role,omitempty"`
	ChangedOn    string `json:"changed_on,omitempty"`
}

// TeamMemberJoinedViaLinkPayload is pulse.team_member_joined_via_link.v1 (iris migration 057, copy round 18): the member
// who joined through an invite link, the role the link gave them (admin or member: a link never makes an owner,
// migration 199) and the day (UTC). An id, never a name: Iris holds none, and nobody who shared the link is sent.
type TeamMemberJoinedViaLinkPayload struct {
	UserID   string `json:"user_id"`
	Role     string `json:"role"`
	JoinedOn string `json:"joined_on"`
}

// The announcement's CONTENT, not a reference to a record.
//
// This was `AnnouncementID string` until 29-08-2026, and nothing in the estate
// ever stored an announcement — so the in-app renderer could only ever produce
// "Announcement #<id>." and the email renderer "A new notification for your
// workspace." Meanwhile Warden has always posted {title, body}, which
// ValidatePayload rejected with `json: unknown field "body"`, so every
// broadcast reached nobody while the handler answered 201 and the console
// showed a green toast. Replacing the type outright is safe: there are zero
// system_* rows in notification_events in production or staging.
type SystemAnnouncementPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// 🔴 StartsAt/EndsAt MUST stay POINTERS. `omitempty` does not apply to structs,
// so a zero time.Time re-encodes as "0001-01-01T00:00:00Z" rather than being
// omitted — and ValidatePayload compares the FIELD COUNT of the input against
// the re-encoded output (registry.go). With value types, {"title","body"}
// round-trips to four fields and is rejected as "payload missing required
// fields": a different error on the same dead path. Measured, not assumed.
//
// The window is optional because the Warden composer collects no dates.
type SystemMaintenancePayload struct {
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	StartsAt *time.Time `json:"starts_at,omitempty"`
	EndsAt   *time.Time `json:"ends_at,omitempty"`
}

type BillingSubscriptionCanceledPayload struct {
	PlanID string `json:"plan_id"`
}

// Domain: see UptimeMonitorDownPayload.
type SitePagespeedDropPayload struct {
	SiteID       string `json:"site_id"`
	CategorySlug string `json:"category_slug"`
	ScoreBefore  int    `json:"score_before"`
	ScoreAfter   int    `json:"score_after"`
	Domain       string `json:"domain,omitempty"`
}

type SitePagespeedRecoveredPayload struct {
	SiteID       string `json:"site_id"`
	CategorySlug string `json:"category_slug"`
	ScoreBefore  int    `json:"score_before"`
	ScoreAfter   int    `json:"score_after"`
	Domain       string `json:"domain,omitempty"`
}

type SiteTrafficAnomalyPayload struct {
	SiteID           string  `json:"site_id"`
	SiteDomain       string  `json:"site_domain"`
	CurrentVisitors  int64   `json:"current_visitors"`
	BaselineVisitors int64   `json:"baseline_visitors"`
	ChangePercent    float64 `json:"change_percent"`
}

type SiteContentDecayPayload struct {
	SiteID string      `json:"site_id"`
	Domain string      `json:"domain"`
	Pages  []DecayPage `json:"pages"`
}

type DecayPage struct {
	Path         string `json:"path"`
	PeakViews    int    `json:"peak_views"`
	CurrentViews int    `json:"current_views"`
	DecayPct     int    `json:"decay_pct"`
}

// LifecycleNoSitePayload is deliberately tiny, and the absences are the
// interesting part: there is no workspace name, no domain and no org
// creation date. A site-less workspace has no domain; the workspace name
// reaches an email only as Iris's workspace line, from its own mirror
// (PUL-41); and the age counts from the owner's membership (below).
// Corrected 04-11-2026: this said pulse cannot supply a name or a creation
// date, which stopped being true with migration 196 (26-09-2026).
//
// ⚠️ ValidatePayload would not have stopped us adding them. Its guarantee is
// structural (DisallowUnknownFields plus a round-trip field-count check), not
// a PII content filter — the real guard on this file is review.
type LifecycleNoSitePayload struct {
	// DaysSinceCreated counts from organization_members.joined_at for the
	// OWNER (ListSiteLessOrgOwners says why that, not created_at). For an
	// auto-provisioned workspace that is 7-8 seconds after signup; for one
	// whose membership was mirrored later it is not, which is why the field
	// is named for what it measures rather than for signup.
	DaysSinceCreated int `json:"days_since_created"`
	// Step is which message in the sequence this is. Exactly one exists today
	// (ruling 09-09-2026: day 3, once). The field is what lets a second
	// one be added later as a render case and a dedup-key suffix rather than a
	// second iris migration, and it is also why no copy anywhere may promise
	// this is the only message the reader will get.
	Step int `json:"step"`
}

// SitePagesDecayedPayload mirrors iris pulse.site_pages_decayed.v1.
//
// 🔴 ONE EVENT PER SITE, CARRYING A LIST. Not one per page, and this is the
// shape the backtest asked for: it found FIVE decayed pages on ONE site, which
// is one thing a customer acts on. The episode ledger dedups per (site, path)
// so a page already announced never returns here; this payload batches the
// episodes that OPENED in a single pass.
//
// 🔴 Recent and Baseline are MEDIANS, and the SAME statistic on both sides. The
// first version of this detector compared a recent median against a 90th
// percentile and fired on 39 of 48 judged production paths — including a page
// whose two windows held identical medians. The field is Baseline and not Peak
// because it is not a peak.
//
// Day is carried rather than derived from the event's timestamp, for the same
// reason as the traffic payload: the detector runs after the SITE's local 06:00
// and a reader elsewhere would compute a different date.
type SitePagesDecayedPayload struct {
	SiteID string        `json:"site_id"`
	Day    string        `json:"day"`
	Pages  []DecayedPage `json:"pages"`
	Domain string        `json:"domain,omitempty"`
}

// DecayedPage is one page inside SitePagesDecayedPayload.
type DecayedPage struct {
	Path     string  `json:"path"`
	Recent   float64 `json:"recent"`
	Baseline float64 `json:"baseline"`
}

// SiteTrafficChangePayload mirrors iris pulse.site_traffic_change.v1. ONE
// payload for BOTH site_traffic_fell and site_traffic_rose, exactly as the
// retired pair shared site_traffic_anomaly. Both types are retired (06-11-2026,
// with the traffic watcher that produced them); the schema stays because their
// stored events still render.
//
// 🔴 Day, Observed and Expected are AS MEASURED when the judgement was made,
// and Day is carried rather than derived from the event's timestamp: the
// watcher fires after the SITE's local 06:00 on the following day, so a reader
// in another zone would compute a different date — and a retroactive Cerberus
// conviction can change a day's figures after it was judged, so a card that
// recomputed them would silently become a claim nobody can reproduce.
//
// Direction duplicates the type key on purpose: the KEY is what a consumer
// routes on and what RetiredTypes matches, this field is what Iris's payload
// schema validates. They must agree.
type SiteTrafficChangePayload struct {
	SiteID    string  `json:"site_id"`
	Direction string  `json:"direction"`
	Day       string  `json:"day"`
	Observed  float64 `json:"observed"`
	Expected  float64 `json:"expected"`
	Domain    string  `json:"domain,omitempty"`
}

// SummaryWeeklyPayload mirrors iris pulse.summary_weekly.v1 (migration 045): a workspace's week, the sites that had
// visits that week, most visitors first, at most ten.
//
// 🔴 NO WORKSPACE NAME and no top-level domain: Iris prints the workspace line itself for a person in several
// workspaces, and a top-level `domain` would add " · <domain>" to that line for a multi-site email. Every count is
// as measured; the percentage on the week before is computed by Iris, once, from the two counts.
//
// 🔴 TopPages and TopSources are never nil: Iris's schema wants arrays, and a nil slice marshals as null.
type SummaryWeeklyPayload struct {
	WeekStart    string              `json:"week_start"` // the week's Monday, YYYY-MM-DD
	WeekEnd      string              `json:"week_end"`   // its Sunday
	Sites        []SummaryWeeklySite `json:"sites"`
	MoreSites    int                 `json:"more_sites"` // sites with visits beyond the ones listed
	DashboardURL string              `json:"dashboard_url"`
	// AnalystChanges is the changes in visitors Analyst's weekly watcher noticed in this week (options round B4,
	// ruled 14-11-2026), at most ten, oldest first. 🔴 omitempty is load-bearing: Iris's schema is closed, so an Iris
	// release older than the field 422s any payload that carries it, and an empty list is never sent.
	AnalystChanges []SummaryWeeklyAnalystChange `json:"analyst_changes,omitempty"`
}

// SummaryWeeklyAnalystChange is one change the summary states under its heading: only what the watcher measured, and
// the link to Analyst's explanation on the site's Analyst page (ruling W3, E1: the explanation never travels in the
// email). Iris computes the percentage from Visitors and Usual, once, for the HTML and the plain text.
type SummaryWeeklyAnalystChange struct {
	SiteID    string  `json:"site_id"`
	Domain    string  `json:"domain"`
	Direction string  `json:"direction"` // "fall" or "rise"
	Visitors  int64   `json:"visitors"`
	Usual     float64 `json:"usual"` // the median of the four weeks before; may end in .5
	URL       string  `json:"url"`   // FRONTEND_URL/sites/<id>/analyst?finding=<id>, absolute
}

// SummaryWeeklySite is one site's week in the summary.
type SummaryWeeklySite struct {
	SiteID            string                `json:"site_id"`
	Domain            string                `json:"domain"`
	URL               string                `json:"url"` // the site's dashboard for the week, absolute
	Visitors          int64                 `json:"visitors"`
	VisitorsPrevious  int64                 `json:"visitors_previous"`
	Pageviews         int64                 `json:"pageviews"`
	PageviewsPrevious int64                 `json:"pageviews_previous"`
	TopPages          []string              `json:"top_pages"`
	TopSources        []SummaryWeeklySource `json:"top_sources"`
	// The site's lines (copy round 24, C24-4 A; iris migration 061 and iris#155), only for a workspace in the
	// summary-lines beta (jobs.SummaryLinesReader). 🔴 omitempty is load-bearing on every one: Iris's schema is closed,
	// so a key it does not know is a 422, and a line with nothing to say must be absent, never zero or empty.
	Search           *SummarySearch `json:"search,omitempty"`
	AutomatedKeptOut int64          `json:"automated_kept_out,omitempty"`
	Funnel           *SummaryFunnel `json:"funnel,omitempty"`
}

// SummarySearch is the weekly summary's Google line: clicks over Google's last seven whole days, Start to End (Search
// Console's own days, YYYY-MM-DD; End is its newest day for the site, never after the week's Sunday), against the seven
// days before (copy round 25, C25-1 A). Iris draws nothing unless End is six days after Start.
type SummarySearch struct {
	Start          string `json:"start"`
	End            string `json:"end"`
	Clicks         int64  `json:"clicks"`
	ClicksPrevious int64  `json:"clicks_previous"`
	TopQuery       string `json:"top_query,omitempty"` // what searchers typed: at most 200 characters
}

// SummaryFunnel is the weekly summary's funnel line: the site's funnel with the most entries that week, and the same
// funnel the week before. Iris computes both completion rates.
type SummaryFunnel struct {
	Name              string `json:"name"` // as the team named it: at most 100 characters
	Entered           int64  `json:"entered"`
	Completed         int64  `json:"completed"`
	EnteredPrevious   int64  `json:"entered_previous"`
	CompletedPrevious int64  `json:"completed_previous"`
}

// SummaryWeeklySource is one of a site's top sources. Kind picks its icon in the email: "favicon" (Domain's),
// "direct", "shared_link" or "other" (the neutral glyph).
type SummaryWeeklySource struct {
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Domain   string `json:"domain"`
	Visitors int64  `json:"visitors"`
}

// SummaryMonthlyPayload mirrors iris pulse.summary_monthly.v1: a workspace's calendar month, the sites that had visits
// in it, most visitors first, at most ten. The weekly's payload with the month's first and last day in place of the
// week's, and the same site items; the two 🔴 notes of SummaryWeeklyPayload hold here as they do there: no workspace
// name and no top-level domain, and TopPages and TopSources never nil. Every count is as measured; the percentage on
// the month before is computed by Iris, once, from the two counts.
type SummaryMonthlyPayload struct {
	MonthStart   string               `json:"month_start"` // the month's first day, YYYY-MM-DD
	MonthEnd     string               `json:"month_end"`   // its last day
	Sites        []SummaryMonthlySite `json:"sites"`
	MoreSites    int                  `json:"more_sites"` // sites with visits beyond the ones listed
	DashboardURL string               `json:"dashboard_url"`
}

// SummaryMonthlySite is one site's month in the summary.
type SummaryMonthlySite struct {
	SiteID            string                 `json:"site_id"`
	Domain            string                 `json:"domain"`
	URL               string                 `json:"url"` // the site's dashboard for the month, absolute
	Visitors          int64                  `json:"visitors"`
	VisitorsPrevious  int64                  `json:"visitors_previous"`
	Pageviews         int64                  `json:"pageviews"`
	PageviewsPrevious int64                  `json:"pageviews_previous"`
	TopPages          []string               `json:"top_pages"`
	TopSources        []SummaryMonthlySource `json:"top_sources"`
	// The site's lines (copy round 24, C24-4 A), only for a workspace in the summary-lines beta; omitempty as on the
	// weekly's.
	Uptime  *SummaryUptime  `json:"uptime,omitempty"`
	TookOff *SummaryTookOff `json:"took_off,omitempty"`
}

// SummaryUptime is the monthly summary's uptime line: the share of the month the site's monitors saw it answer, as
// the uptime card counts it, the outages that started in the month and their length within it.
type SummaryUptime struct {
	UpPercent   float64 `json:"up_percent"`
	Outages     int64   `json:"outages"`
	DownSeconds int64   `json:"down_seconds"`
}

// SummaryTookOff is the monthly summary's page that took off: the largest rise in visitors against the month before,
// at least 50 and at least twice the month before's (0 for a page the month before did not see).
type SummaryTookOff struct {
	Path             string `json:"path"`
	Visitors         int64  `json:"visitors"`
	VisitorsPrevious int64  `json:"visitors_previous"`
}

// SummaryMonthlySource is one of a site's top sources, as SummaryWeeklySource: Kind picks its icon in the email.
// Its fields are the weekly's on purpose (the job converts one to the other), so a change to either fails to compile
// until the other follows.
type SummaryMonthlySource struct {
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Domain   string `json:"domain"`
	Visitors int64  `json:"visitors"`
}

// SummaryDailyPayload mirrors iris pulse.summary_daily.v1 (iris migration 061): a workspace's day, the sites that had
// visits that day, most visitors first, at most ten, each against the same weekday a week before. The weekly's site
// items on a single day; the 🔴 notes of SummaryWeeklyPayload hold: no workspace name and no top-level domain, and
// TopPages and TopSources never nil. It carries none of the weekly's optional lines: Iris's schema for the day refuses
// them, so the site type is its own and cannot grow one by accident.
type SummaryDailyPayload struct {
	Day          string             `json:"day"` // the day summarised, YYYY-MM-DD in each site's own timezone
	Sites        []SummaryDailySite `json:"sites"`
	MoreSites    int                `json:"more_sites"` // sites with visits beyond the ones listed
	DashboardURL string             `json:"dashboard_url"`
}

// SummaryDailySite is one site's day in the summary.
type SummaryDailySite struct {
	SiteID            string                `json:"site_id"`
	Domain            string                `json:"domain"`
	URL               string                `json:"url"` // the site's dashboard for the day, absolute
	Visitors          int64                 `json:"visitors"`
	VisitorsPrevious  int64                 `json:"visitors_previous"` // the same weekday a week before
	Pageviews         int64                 `json:"pageviews"`
	PageviewsPrevious int64                 `json:"pageviews_previous"`
	TopPages          []string              `json:"top_pages"`
	TopSources        []SummaryWeeklySource `json:"top_sources"`
}

// SummaryYearlyPayload mirrors iris pulse.summary_yearly.v1: a workspace's calendar year, the sites that had visits in
// it, most visitors first, at most ten. The monthly's shape for a year with NO comparison with the year before (no
// *_previous keys), and two optional facts per site. The 🔴 notes of SummaryWeeklyPayload hold: no workspace name and
// no top-level domain, and TopPages and TopSources never nil.
type SummaryYearlyPayload struct {
	YearStart    string              `json:"year_start"` // 1 January, YYYY-MM-DD
	YearEnd      string              `json:"year_end"`   // 31 December
	Sites        []SummaryYearlySite `json:"sites"`
	MoreSites    int                 `json:"more_sites"` // sites with visits beyond the ones listed
	DashboardURL string              `json:"dashboard_url"`
}

// SummaryYearlySite is one site's year in the summary. FirstDay and BusiestMonth are optional and omitted when absent
// (a pointer and omitempty, never a sentinel): Iris's schema is closed, so a key it does not know is refused.
type SummaryYearlySite struct {
	SiteID       string                `json:"site_id"`
	Domain       string                `json:"domain"`
	URL          string                `json:"url"` // the site's dashboard for the year, absolute
	Visitors     int64                 `json:"visitors"`
	Pageviews    int64                 `json:"pageviews"`
	TopPages     []string              `json:"top_pages"`
	TopSources   []SummaryYearlySource `json:"top_sources"`
	FirstDay     *string               `json:"first_day,omitempty"`     // YYYY-MM-DD, only when the numbers start after 1 January
	BusiestMonth *SummaryYearlyBusiest `json:"busiest_month,omitempty"` // only when two or more months had visitors
}

// SummaryYearlyBusiest is the month of the year with the most visitors.
type SummaryYearlyBusiest struct {
	Month    string `json:"month"` // the month's first day, YYYY-MM-DD
	Visitors int64  `json:"visitors"`
}

// SummaryYearlySource is one of a site's top sources, as SummaryWeeklySource: Kind picks its icon in the email. Its
// fields are the weekly's on purpose (the job converts one to the other).
type SummaryYearlySource struct {
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Domain   string `json:"domain"`
	Visitors int64  `json:"visitors"`
}

// The Wave 1 payloads mirror iris pulse.<type>.v1 (iris migration 046). Dates are civil days (YYYY-MM-DD) as the
// email states them, never an age; no name, address or person id.

// SiteIntegrationStoppedPayload: Integration is search_console, bing or bunny; Reason key_rejected (the provider
// refused the credentials) or unreachable (stopped after its last retry for any other failure); StoppedOn the day
// it parked in the site's calendar; Step 1 that day, 2 the reminder once it has been stopped 3 days.
type SiteIntegrationStoppedPayload struct {
	SiteID      string `json:"site_id"`
	Domain      string `json:"domain,omitempty"`
	Integration string `json:"integration"`
	Reason      string `json:"reason"`
	StoppedOn   string `json:"stopped_on"`
	Step        int    `json:"step"`
}

// SiteIntegrationReadyPayload: the first and last day of data the first complete sync stored.
type SiteIntegrationReadyPayload struct {
	SiteID      string `json:"site_id"`
	Domain      string `json:"domain,omitempty"`
	Integration string `json:"integration"`
	From        string `json:"from"`
	To          string `json:"to"`
}

// BillingPlanEndingPayload: EndsOn is the day the plan ends (a cancellation's effective day, or a grant's last
// day); Reason canceled or grant.
type BillingPlanEndingPayload struct {
	EndsOn string `json:"ends_on"`
	Reason string `json:"reason"`
	// OfferAcceptBy and OfferPlanID travel together, only while the workspace has an open offer that is not expired
	// (ruling D19, copy round 28): the plan-ending email then names the offer and its last day instead of a separate
	// reminder.
	OfferAcceptBy string `json:"offer_accept_by,omitempty"`
	OfferPlanID   string `json:"offer_plan_id,omitempty"`
	PlanEndRetention
}

// BillingPlanEndedPayload: the day the workspace moved to the free plan.
type BillingPlanEndedPayload struct {
	EndedOn string `json:"ended_on"`
	PlanEndRetention
}

// PlanEndRetention is what both plan-end emails say about the data and the free plan (28-11-2026, round 23, D3 A):
// the last day of the 30-day hold (D16), whether a site holds visits older than the free plan's period on that day,
// and the free plan as billing counts it. Optional on the wire (pulse.billing_plan_ending.v1 and _ended.v1, added in
// place): without them Iris says the data stays and prints its own fallbacks. HoldUntil travels only with OlderData.
type PlanEndRetention struct {
	HoldUntil           string `json:"hold_until,omitempty"`
	OlderData           bool   `json:"older_data,omitempty"`
	FreeEventLimit      int64  `json:"free_event_limit,omitempty"`
	FreeEventCeiling    int64  `json:"free_event_ceiling,omitempty"`
	FreeRetentionMonths int    `json:"free_retention_months,omitempty"`
	// FreeSiteLimit is how many sites the free plan allows (plans.SiteLimit): Iris words it in the free plan's line
	// ("10,000 events a month and five sites") and falls back to its own 5 without it (Iris accepts 1 and more; 0 is
	// left out).
	FreeSiteLimit int `json:"free_site_limit,omitempty"`
	// OnlySiteDomain names the workspace's only live site, omitted when it has several (ask 18, 29-11-2026): "example.com
	// and its data stay in place" (iris pulse.billing_plan_ending.v1 and _ended.v1, added in place).
	OnlySiteDomain string `json:"only_site_domain,omitempty"`
}

// BillingRenewalUpcomingPayload: RenewsOn is Mollie's next charge date for a yearly plan. AmountCents (net of VAT)
// and Currency travel together, and only where the price catalog knows what renews; absent, the email names no
// amount.
type BillingRenewalUpcomingPayload struct {
	RenewsOn    string `json:"renews_on"`
	AmountCents int64  `json:"amount_cents,omitempty"`
	Currency    string `json:"currency,omitempty"`
}

// BillingPaymentReminderPayload: the day the renewal payment failed and the last day the workspace keeps its plan
// unless the payment goes through.
type BillingPaymentReminderPayload struct {
	FailedOn string `json:"failed_on"`
	Deadline string `json:"deadline"`
}

// The kinds of BillingRetriesEndedPayload.
const (
	RetriesEndedRenewal = "renewal"
	RetriesEndedUpgrade = "upgrade"
)

// BillingRetriesEndedPayload is pulse.billing_retries_ended.v1: which charge's automatic tries ended (Kind), what it
// asked for (AmountCents in Currency), and for a renewal the day it failed, the day the plan ends without a payment
// (civil days, UTC) and who charged it again: Pulse's own tries (PulseTried true), only Mollie's retries (PulseTried
// false), or nobody (NobodyTried true, sent without PulseTried: Iris then reads NobodyTried alone). An upgrade carries
// none of those four. No name, no address, no plan name.
type BillingRetriesEndedPayload struct {
	Kind        string `json:"kind"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	FailedOn    string `json:"failed_on,omitempty"`
	Deadline    string `json:"deadline,omitempty"`
	PulseTried  *bool  `json:"pulse_tried,omitempty"`
	NobodyTried *bool  `json:"nobody_tried,omitempty"`
}

// BillingOfferPayload is pulse.billing_offer.v1 (copy round 28, rulings D19 to D22), the payload of billing_offer_made
// and billing_offer_ending: the offer's terms as stored. Prices are EUR cents with Belgian VAT included; AcceptBy is
// the last day to accept, a civil day (YYYY-MM-DD). SiteLimit is the team's own limit and travels only when the offer
// sets one. No team name, no person and no address ever travels.
type BillingOfferPayload struct {
	PlanID            string `json:"plan_id"`
	EventLimit        int64  `json:"event_limit"`
	SiteLimit         *int   `json:"site_limit,omitempty"`
	BillingInterval   string `json:"billing_interval"`
	FirstPriceCents   int64  `json:"first_price_cents"`
	RenewalPriceCents int64  `json:"renewal_price_cents"`
	Currency          string `json:"currency"`
	AcceptBy          string `json:"accept_by"`
}

// BillingCardExpiringPayload is pulse.billing_card_expiring.v1: the card's last valid day and the next charge after
// it, both civil days (YYYY-MM-DD). Dates only: no card number, brand or holder ever travels.
type BillingCardExpiringPayload struct {
	CardExpiresOn string `json:"card_expires_on"`
	NextChargeOn  string `json:"next_charge_on"`
}

// SiteGoalFirstConversionPayload is pulse.site_goal_first_conversion.v1: the goal, its site and the day of its first
// counted conversion in the site's timezone (YYYY-MM-DD). The goal's name is the team's own label (at most
// api.MaxGoalNameLen characters); nothing about the visitor who converted travels.
type SiteGoalFirstConversionPayload struct {
	SiteID      string `json:"site_id"`
	Domain      string `json:"domain"`
	GoalID      string `json:"goal_id"`
	GoalName    string `json:"goal_name"`
	ConvertedOn string `json:"converted_on"`
}

// SiteBestDayPayload is pulse.site_best_day.v1 (iris migration 061): a site's record day and the record it beat, civil
// days in the site's timezone (YYYY-MM-DD), and the day's top source as the dashboard names it. TopSource and
// TopSourceVisitors are optional and travel together (pointers and omitempty: Iris's schema is closed); Iris says
// "Most came from" only when that source brought more than half the day.
type SiteBestDayPayload struct {
	SiteID            string  `json:"site_id"`
	Domain            string  `json:"domain"`
	Day               string  `json:"day"`
	Visitors          int64   `json:"visitors"`
	PreviousRecord    int64   `json:"previous_record"`
	PreviousRecordDay string  `json:"previous_record_day"`
	FirstDay          string  `json:"first_day"`
	TopSource         *string `json:"top_source,omitempty"`
	TopSourceVisitors *int64  `json:"top_source_visitors,omitempty"`
}

// SiteVisitMilestonePayload is pulse.site_visit_milestone.v1 (iris migration 061): the mark a site's visitors passed,
// the closed day they passed it and the site's first day of its own tracking (YYYY-MM-DD, the site's timezone).
type SiteVisitMilestonePayload struct {
	SiteID    string `json:"site_id"`
	Domain    string `json:"domain"`
	Mark      int64  `json:"mark"`
	ReachedOn string `json:"reached_on"`
	FirstDay  string `json:"first_day"`
}

// SitePerformanceReportPayload is pulse.performance_report.v1, the payload of both performance-report emails
// (SitePerformanceFirstReport and SitePerformanceReport; plan an internal note,
// "Phase 2: the report emails"). Every value is what the run's checks stored, never recomputed at render, and nothing
// names the workspace or a person. "phone" is the mobile check, "computer" the desktop one.
//
// 🔴 EVERY KEY IS ALWAYS ON THE WIRE. Iris's schema is closed (additionalProperties false) and lists each key, with null
// where there is nothing: previous_checked_on and previous_scores are null when the site has no earlier complete run
// (always, on a first report), and a score or timing Lighthouse did not measure is null, never 0. So no field carries
// omitempty, the nullable ones are pointers, and ValidatePayload's round trip counts the keys. Fixes is never nil (an
// empty list is [], which the schema's array accepts; null it does not).
type SitePerformanceReportPayload struct {
	SiteID    string `json:"site_id"`
	Domain    string `json:"domain"`
	Frequency string `json:"frequency"` // "weekly" or "monthly"
	// CheckedOn is the run's day in the site's timezone (YYYY-MM-DD); PreviousCheckedOn the previous complete run's.
	CheckedOn         string                   `json:"checked_on"`
	PreviousCheckedOn *string                  `json:"previous_checked_on"`
	Scores            PerformanceReportScores  `json:"scores"`
	PreviousScores    *PerformanceReportScores `json:"previous_scores"`
	Timings           PerformanceReportTimings `json:"timings"`
	// Fixes is what slows the page down on a phone: at most three, in the order the Performance page lists them.
	Fixes []PerformanceReportFix `json:"fixes"`
}

// PerformanceReportScores is one run's category scores on each device.
type PerformanceReportScores struct {
	Phone    PerformanceReportCategoryScores `json:"phone"`
	Computer PerformanceReportCategoryScores `json:"computer"`
}

// PerformanceReportCategoryScores is one check's four Lighthouse category scores, 0 to 100, rounded as the Performance
// page's gauge rounds them; null for a category the check has no score for.
type PerformanceReportCategoryScores struct {
	Performance   *int `json:"performance"`
	Accessibility *int `json:"accessibility"`
	BestPractices *int `json:"best_practices"`
	SEO           *int `json:"seo"`
}

// PerformanceReportTimings is one run's lab timings on each device.
type PerformanceReportTimings struct {
	Phone    PerformanceReportDeviceTimings `json:"phone"`
	Computer PerformanceReportDeviceTimings `json:"computer"`
}

// PerformanceReportDeviceTimings is one check's five lab timings as stored: whole milliseconds, and Cumulative Layout
// Shift as Lighthouse's unitless number; null for one Lighthouse did not measure.
type PerformanceReportDeviceTimings struct {
	FCPMs *int     `json:"fcp_ms"`
	LCPMs *int     `json:"lcp_ms"`
	TBTMs *int     `json:"tbt_ms"`
	CLS   *float64 `json:"cls"`
	SIMs  *int     `json:"si_ms"`
}

// PerformanceReportFix is one thing that slows the page down on a phone: Lighthouse's own English title, as the page
// shows it, and the estimate the page shows beside it. The producer sets exactly one of the two (performance.ReportFixes):
// the time an opportunity would save, or the bytes or time an insight's estimate states.
type PerformanceReportFix struct {
	Title        string `json:"title"`
	SavingsMs    *int64 `json:"savings_ms"`
	SavingsBytes *int64 `json:"savings_bytes"`
}

// SiteShareLinkEnabledPayload is pulse.site_share_link_enabled.v1: the site whose dashboard was shared by link and the
// day (YYYY-MM-DD, the site's timezone). Who switched it on is never sent: Iris holds no names.
type SiteShareLinkEnabledPayload struct {
	SiteID    string `json:"site_id"`
	Domain    string `json:"domain"`
	EnabledOn string `json:"enabled_on"`
}

// BillingPaymentMethodUpdatedPayload is pulse.billing_payment_method_updated.v1: the civil day (YYYY-MM-DD, UTC) the
// payment method changed. Dates only: no card number, brand, holder or mandate id ever travels, and nobody is named.
type BillingPaymentMethodUpdatedPayload struct {
	ChangedOn string `json:"changed_on"`
}

// AccountInactiveWarningPayload is pulse.account_inactive_warning.v1: the day the workspace will be deleted, the last day
// a member used Pulse, the last day a site received data (omitted when no site ever did: the schema has no null), and
// whether this person's Ciphera ID account goes too. Civil days (YYYY-MM-DD, UTC) and one flag: no workspace name, site,
// address or count travels.
type AccountInactiveWarningPayload struct {
	DeletionOn   string `json:"deletion_on"`
	LastActiveOn string `json:"last_active_on"`
	LastDataOn   string `json:"last_data_on,omitempty"`
	AccountToo   bool   `json:"account_too"`
}

// AccountDataDeletionNoticePayload is pulse.account_data_deletion_notice.v1: the site, the UTC day the retention purge
// first deletes its data (DeletesFrom), the first counted day it removes (OldestDay), and the plan's period in months,
// each as measured when the notice is produced. No plan name and no count of days travels.
type AccountDataDeletionNoticePayload struct {
	SiteID          string `json:"site_id"`
	Domain          string `json:"domain"`
	DeletesFrom     string `json:"deletes_from"`
	OldestDay       string `json:"oldest_day"`
	RetentionMonths int    `json:"retention_months"`
}

// AccountInactiveDeletedPayload is pulse.account_inactive_deleted.v1: the day the workspace was deleted, the days of the
// two warnings, the last activity and data days as in the warning, and whether this person's Ciphera ID account went too
// (only then does the email say it is the last one).
type AccountInactiveDeletedPayload struct {
	DeletedOn       string `json:"deleted_on"`
	FirstWarningOn  string `json:"first_warning_on"`
	SecondWarningOn string `json:"second_warning_on"`
	LastActiveOn    string `json:"last_active_on"`
	LastDataOn      string `json:"last_data_on,omitempty"`
	AccountToo      bool   `json:"account_too"`
}

// IdentitySetupLinkPayload is pulse.identity_setup_link.v1 (iris migration 065): the site's domain, as stored, and the
// display name of its platform from the fixed list pulse-backend owns (detect.FrameworkName of the platform stored on
// the site), omitted when Pulse knows none: Iris refuses an empty string, and the email then says "your platform".
// Nothing the person typed travels, and no team name: pulse-backend cannot read one. The link is the event's link_url.
type IdentitySetupLinkPayload struct {
	Domain   string `json:"domain"`
	Platform string `json:"platform,omitempty"`
}
