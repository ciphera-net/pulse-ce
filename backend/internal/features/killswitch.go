package features

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// The kill switches (an internal note). Each is an
// Unleash flag whose ON state STOPS something, so the normal state is off and the flag is switched
// on only to stop the thing. Asked with Flags.Disabled(name, failMode); the table below is the one
// place that says how each fails, and the call site passes the same mode.

// How a kill switch fails while the rules have never loaded (Unleash unreachable since boot).
const (
	// FailOpen: not engaged, the feature runs. For a surface that serves customers.
	FailOpen = false
	// FailClosed: engaged, the feature does not act until the rules load. For anything that sends.
	FailClosed = true
)

const (
	// MCPDisabled answers the whole MCP surface (/mcp, its discovery documents, /oauth/*, the consent
	// API) like an unmounted path. Grants and tokens are kept; the daily purger runs regardless.
	MCPDisabled = "mcp-disabled"
	// BarryDisabled answers Barry's routes (the AI analyst, PUL-78) like an unmounted path. Notes and
	// history are kept; the daily history purge runs regardless.
	BarryDisabled = "barry-disabled"
	// DataImportDisabled answers the analytics-import routes like an unmounted path, and the worker
	// stops stepping imports and purging cancelled ones. Credential hygiene (expiry, revocation) and
	// the health gauges run regardless.
	DataImportDisabled = "data-import-disabled"
	// DashboardWarmerDisabled stops the background warmer of open "Today" dashboards.
	DashboardWarmerDisabled = "dashboard-warmer-disabled"
	// ReportSchedulesDisabled skips the scheduled growth-report tick.
	ReportSchedulesDisabled = "report-schedules-disabled"
	// SiteScanDisabled stops the cookie and tracker scanner and the analytics detector (pulse.ciphera.net/tools,
	// 18-11-2026, an internal note): POST /api/tools/site-scan answers "paused" and no
	// stranger's page is loaded. Scans already running finish. It fails closed: a scan loads a page a stranger chose,
	// which cannot be undone once it has run.
	SiteScanDisabled = "site-scan-disabled"
	// SiteLookupDisabled stops the look at a typed address on the Pulse sign-up page (the site is asked for before
	// there is an account; an internal note): POST /api/tools/site-lookup
	// answers "paused" and no stranger's page is read. The sign-up page then offers to go on with the typed address,
	// so signing up never depends on it. It fails closed for the scan's reason: the read cannot be undone.
	// The app's look-up for a signed-in person who adds a site (POST /api/v1/sites/lookup, 03-12-2026) makes the
	// same look behind this same switch: engaged, it still says what adding the address would do for the team (no
	// page is read for that) and answers the look as unchecked, "paused".
	SiteLookupDisabled = "site-lookup-disabled"
	// SpoolReplayDisabled stops the edge spool's replay (internal/spool, PUL-87): what the bunny.net standby kept while
	// the origin was unreachable then waits in its storage zone, kept for 24 h, instead of being fed into ingest.
	SpoolReplayDisabled = "spool-replay-disabled"
	// SiteKeyDisabled returns ingest to matching a visit by its address alone
	// (an internal note): the site key a tag carries (data-site-key) is not read, so a
	// visit whose claimed domain names no site that admits its page is refused as before the key existed, and the page host
	// of a refused visit is no longer recorded (internal/sitesightings). What was recorded stays and is still shown.
	// It fails open: reading the key reaches nothing outside, and a visit it would have saved is lost while it is
	// engaged.
	SiteKeyDisabled = "site-key-disabled"
	// SitePictureDisabled stops the picture of a looked-up address (05-12-2026,
	// an internal note): no first screen is drawn for the add-site
	// screen or the sign-up page, and every ticket answers that no picture will come, so the pages keep the site's
	// icon and name. Pictures already kept lapse within their 30 minutes. site-lookup-disabled stops it too. It fails
	// closed for the scan's reason: a picture loads a stranger's page from our servers, which cannot be undone.
	SitePictureDisabled = "site-picture-disabled"
	// InstallReminderLooksDisabled stops the look before an install reminder (08-12-2026,
	// an internal note): the job reads no homepage and runs no test browser
	// for a site, and the reminders carry no finding, so they say what they said before the look existed. Fails closed:
	// the job reads pages from our servers, and a finding goes into an email, neither of which can be recalled.
	InstallReminderLooksDisabled = "install-reminder-looks-disabled"
	// WordPressConnectDisabled stops "Connect to Pulse" in the WordPress plugin (08-12-2026,
	// an internal note §2.13): GET /oauth/wordpress/authorize sends the
	// browser to Pulse's "not taking new connections" card, and every other route of the surface (the card's routes, the
	// code swap, the status read, the plugin's revoke) answers like an unmounted path. Connections and their tokens are
	// kept, and answer again once it is released. It fails open: the surface sends nothing, and a status read that
	// fails leaves the plugin's page on its last state.
	WordPressConnectDisabled = "wordpress-connect-disabled"

	// CustomerEmailDisabled is the umbrella over every automated customer email: while it is engaged
	// none of the jobs below sends, and neither do the scheduled reports (MaySend).
	CustomerEmailDisabled = "customer-email-disabled"
	// The jobs that send, one switch each, beside the umbrella.
	InstallSilentNotifyDisabled = "install-silent-notify-disabled"
	PageDecayWatchDisabled      = "page-decay-watch-disabled"
	// AnalystWatchDisabled stops Analyst's weekly watcher whole (internal/analystwatchjob): no week is judged.
	AnalystWatchDisabled            = "analyst-watch-disabled"
	RejectedEventsNotifyDisabled    = "rejected-events-notify-disabled"
	LifecycleNudgeDisabled          = "lifecycle-nudge-disabled"
	LifecycleFirstDataDisabled      = "lifecycle-first-data-disabled"
	LifecycleInstallStalledDisabled = "lifecycle-install-stalled-disabled"
	LifecycleDormantDisabled        = "lifecycle-dormant-disabled"
	DataImportNotifyDisabled        = "data-import-notify-disabled"
	WeeklySummaryDisabled           = "weekly-summary-disabled"
	MonthlySummaryDisabled          = "monthly-summary-disabled"
	YearlySummaryDisabled           = "yearly-summary-disabled"
	// DailySummaryDisabled stops the daily summary whole (internal/jobs/daily_summary_job.go): no day is read or sent.
	DailySummaryDisabled = "daily-summary-disabled"
	// SiteMomentsDisabled stops the best-day and visitor-milestone emails (internal/jobs/site_moments_job.go): no closed
	// day is read and nothing is sent; the days are read when it is lifted, and only the last week's moments are sent.
	SiteMomentsDisabled = "site-moments-disabled"
	// PerformanceReportsDisabled stops the performance-report emails (internal/jobs/performance_report_job.go): no run is
	// read and nothing is sent, and a report still in Dittofeed stays unsent (jobs.messageSwitches). After the release a
	// run is reported only while it is within 48 hours of its check.
	PerformanceReportsDisabled = "performance-reports-disabled"
	// PlanEmailsDisabled stops Wave 1's plan emails asked for by Dittofeed: the plan ending a week before, the
	// yearly renewal and the payment reminder on day 10. The email on the day a plan moves to free is the billing pass's,
	// as the email it replaced was, and no switch stops it.
	PlanEmailsDisabled = "plan-emails-disabled"
	// IntegrationEmailsDisabled stops Wave 1's integration emails asked for by Dittofeed: a connection stopped (and
	// its reminder) and a first sync done.
	IntegrationEmailsDisabled = "integration-emails-disabled"
	// LifecycleWelcomeDisabled stops the welcome note asked for by Dittofeed (a personal welcome, two hours after
	// sign-up).
	LifecycleWelcomeDisabled = "lifecycle-welcome-disabled"
	// MonitorStillDownDisabled stops the reminder Dittofeed asks for a day after a monitor's down email, while that
	// outage is still open (copy round 8, N3). The down and recovered emails are the checker's and stay.
	MonitorStillDownDisabled = "monitor-still-down-disabled"
	// UptimeAlertsDisabled stops the sender of a check's Slack, Discord and webhook alerts (the Uptime module's phase 7,
	// internal/uptime/alerts.go): nothing is posted, not even a test, and the deliveries written meanwhile wait; one older
	// than 12 hours when the switch is released is dropped unsent, so an outage long over is never posted as news. The
	// checker still writes them and the team's emails still go out.
	UptimeAlertsDisabled = "uptime-alerts-disabled"
	// GoalFirstConversionDisabled stops the sweep that emails a goal's first conversion (copy round 9, N5): no goal is
	// read and none recorded, so a goal that converts while it is engaged is emailed after the release.
	GoalFirstConversionDisabled = "goal-first-conversion-disabled"
	// InactiveDeletionDisabled stops the inactive-workspace rule (Terms 14.3; internal/inactivedeletion): no warning is
	// sent, no workspace is deleted and no Ciphera ID account is erased while it is engaged, and the job only reads and
	// logs what it would do. The umbrella stops it too: a deletion is announced by email, so while customer email is
	// off nothing is deleted either.
	InactiveDeletionDisabled = "inactive-deletion-disabled"
	// DataDeletionNoticeDisabled stops the notice before a site's oldest data is first deleted (internal/retentionnotice,
	// 28-11-2026): no notice is produced, and one still in Dittofeed stays unsent (jobs.messageSwitches). The retention
	// purge itself is not stopped by it: the switch is about the email, and the period is in the Terms and Privacy.
	DataDeletionNoticeDisabled = "data-deletion-notice-disabled"

	// LifecycleFeedDisabled stops the lifecycle feed: no workspace's traits are sent to Dittofeed and no
	// deleted workspace or stray user is erased there until it is released. It sends no email, so the umbrella
	// does not stop it; it fails closed like everything that sends, and the next pass after a release catches up
	// whole (the feed is level-triggered).
	LifecycleFeedDisabled = "lifecycle-feed-disabled"

	// DittofeedBypass routes every message that moves to Dittofeed straight to Iris instead, as before it moved
	// (plan "Phase 5 step 2 and Waves 2–3: the build"; ruled 05-11-2026: a bypass switch, for a Dittofeed backlog
	// past its budget). It fails closed, which here means straight to Iris: until the rules load, every message
	// takes today's path. Messages already routed are still delivered (by Dittofeed, or by the safety net).
	DittofeedBypass = "dittofeed-bypass"
)

// The Dittofeed routing waves: release flags, not kill switches. ON moves that wave's types to Dittofeed (unless
// DittofeedBypass is engaged); off, unknown or not yet loaded keeps them on today's path. Global, never per team.
const (
	DittofeedRouteWave2 = "dittofeed-route-wave-2"
	DittofeedRouteWave3 = "dittofeed-route-wave-3"
	// DittofeedRouteWave4 is the urgent types (monitor down and recovered, certificate expiring, payment failed,
	// API key created): on only after the probe held its budget for a week, by an explicit release (05-11-2026).
	DittofeedRouteWave4 = "dittofeed-route-wave-4"
	// DittofeedRouteWave5 is the routed sends (09-11-2026): the invoice, credit-note and dunning emails pulse-backend
	// sends itself. Released only once every replica can deliver a send, so a replica still on the previous build
	// never receives one it would read as an event.
	DittofeedRouteWave5 = "dittofeed-route-wave-5"
)

// GA4Import is a beta, not a kill switch: the Google Analytics 4 import, on per organisation. A
// route behind it is closed with api.RequireFeature, and it is off for every organisation not
// enrolled in Unleash.
const GA4Import = "ga4-import"

// YearlySummary is a beta: the email on 1 January with each workspace's year (internal/jobs/yearly_summary_job.go), on
// per organisation (the Ciphera workspace and every workspace with beta features on). Off for an organisation means its
// yearly pass is skipped, with no row recorded; the kill switch YearlySummaryDisabled stops it for everyone.
const YearlySummary = "yearly-summary"

// DailySummary is a beta: the morning email with each site's day before (internal/jobs/daily_summary_job.go), for the
// members who switched it on, on per organisation (the Ciphera team and every team with beta features on). Off for an
// organisation means its day is skipped, with no row recorded, whoever switched it on; the kill switch
// DailySummaryDisabled stops it for everyone.
const DailySummary = "daily-summary"

// SiteMoments is a beta: the best-day and visitor-milestone emails (internal/jobs/site_moments_job.go), on per
// organisation (the Ciphera team and every team with beta features on). Off for an organisation means its sites are
// not read and nothing is recorded; the kill switch SiteMomentsDisabled stops them for everyone.
const SiteMoments = "site-moments"

// SummaryLines is a beta: the weekly and monthly summaries' lines under each site (copy round 24, C24-4 A; the
// summaries' jobs ask jobs.SummaryLinesReader), on per organisation (the Ciphera team and every team with beta features
// on). Off for an organisation means its summaries go out exactly as before. It has no kill switch of its own: the
// weekly and monthly summaries' switches stop the emails that carry the lines.
const SummaryLines = "summary-lines"

// BarryWatchers is a beta: Analyst tells a team about a change its weekly watcher noticed (PUL-78, design
// an internal note §12): the explanation it writes by itself, the list on the
// Analyst page and the opened change. On per organisation (the Ciphera team and every team with beta features on).
// Off for an organisation means its weeks are still judged and recorded, never explained or shown.
const BarryWatchers = "barry-watchers"

// BotsWidget is a beta: the Bots widget on the site dashboard, what the bot filter kept out of the site's numbers over
// the dashboard's range (Cerberus v2 ask 15, an internal note). On per organisation
// (the Ciphera team and every team with beta features on). Off for an organisation means GET /sites/:id/bot-filter/range
// answers as unmounted, for its members and on its share links, and the dashboard does not offer the widget.
const BotsWidget = "bots-widget"

// MonitoringOnByDefault is a beta: a site's uptime monitoring and weekly performance checks switch on by themselves once
// the site has sent its first event (internal/jobs/monitoring_default_job.go), on per organisation (the Ciphera team and
// every team with beta features on). Off for an organisation means its sites are left as they are, GET
// /sites/:id/monitoring-default answers as unmounted, and its performance checks can still be set to daily. It has no
// kill switch of its own: switching the flag off in Unleash stops the job for every team at the next rules refresh, and
// MONITORING_DEFAULT_MODE=shadow (the default) keeps the job from writing anything.
const MonitoringOnByDefault = "monitoring-on-by-default"

// NewSearch is a beta: the rebuilt Search page (an internal note), on per
// organisation (the Ciphera team and every team with beta features on). Off for an organisation means the dashboard
// shows today's Search page and the reads under /sites/:id/gsc/v2/ answer as unmounted. The sync's finer tables and the
// daily index check run for every connection whatever the flag says: the page reads them from its first day.
const NewSearch = "new-search"

// SetupFlow is a beta: the new setup screens, drawn by the dashboard (the question, then the steps beside the person's
// own site), and on the server the picture of a site asked for right after the site is added or its address changes
// (api.SitePictureTrigger; ruling R63, 04-12-2026). On per organisation (the Ciphera team and every team with beta
// features on). Off for an organisation means its new sites wait for the capture sweep's next round, as before.
const SetupFlow = "setup-flow"

// UptimeModule is a beta: the rebuilt Uptime module (an internal note): several
// checks a site of seven kinds, each with its own interval and places within the team's plan limits (R33), and the
// page drawn in the overhaul's rounds (an internal note). On per organisation (the
// Ciphera team and every team with beta features on). Off for an organisation means the dashboard shows today's Uptime
// page and the routes that add, change or delete a check answer as unmounted; the checker keeps checking every
// enabled check whatever the flag says.
const UptimeModule = "uptime-module"

// BarryModelEval is not a beta: it lets a team name the model a question goes to (the X-Analyst-Model header), so
// the candidate models can be compared on real questions before one is chosen (round 7, plan §4b). On for the
// Ciphera team only; for every other team the header means nothing.
const BarryModelEval = "barry-model-eval"

// BarryWeb is not a beta yet: it offers Analyst its web lookup (search_web, through Staan; plan §4c). On for the
// Ciphera team only until Staan's EU-only routing, its DPA and its log retention are settled and Staan is on the
// published sub-processor list, because a question's search words then leave for Staan; after that it becomes a beta
// like Barry. Off, or with no STAAN_API_KEY, the lookup is not offered at all.
const BarryWeb = "barry-web"

// KillSwitch names one kill switch, how it fails, and what engaging it stops.
type KillSwitch struct {
	Flag       string
	FailClosed bool
	// Stops says in plain words what engaging the switch stops, for the operator's page (Warden's Switches and betas,
	// GET /internal/admin/switches). A person reads it, so it follows the house rules for public text: a subject in
	// every sentence, straight quotes, no dashes (TestEveryKillSwitchSaysWhatEngagingItStops).
	Stops string
}

// killSwitches is every kill switch. A surface that serves customers fails open; whatever sends
// fails closed, because an email that went out cannot be recalled.
var killSwitches = []KillSwitch{
	{MCPDisabled, FailOpen, "The MCP server and its sign-in routes answer as if they did not exist, so no assistant " +
		"can read a site; grants and tokens are kept."},
	// * Barry fails closed although it serves customers: a question sends the site's figures to an outside model
	// * and spends credits, and neither can be recalled, like an email.
	{BarryDisabled, FailClosed, "Analyst's routes answer as if they did not exist, so no question reaches the outside " +
		"model; notes and history are kept."},
	{DataImportDisabled, FailOpen, "Imports from other analytics tools pause: their routes answer as if they did not " +
		"exist, and the worker stops stepping them and purging cancelled ones."},
	{DashboardWarmerDisabled, FailOpen, "Open Today dashboards stop being kept warm in the background, so a load can " +
		"wait while its numbers are built."},
	{ReportSchedulesDisabled, FailClosed, "Scheduled growth reports stop, because the tick that builds and emails " +
		"them is skipped."},
	// * The replay writes events, which cannot be recalled once a dashboard shows them.
	{SpoolReplayDisabled, FailClosed, "Events the bunny.net standby kept while the origin was down stay in its " +
		"storage zone and do not reach ingest; they are kept there for 24 hours."},
	// * A scan loads a stranger's page from our servers: it fails closed like everything that sends.
	{SiteScanDisabled, FailClosed, "The scanner on pulse.ciphera.net/tools answers \"paused\" and loads no page; scans " +
		"already running finish."},
	// * The look-up reads a stranger's page from our servers too.
	{SiteLookupDisabled, FailClosed, "The sign-up page and the app's add-site look-up stop looking at the address " +
		"a person types and read no page; people go on with the address as they typed it."},
	// * A picture loads a stranger's page in a browser from our servers.
	{SitePictureDisabled, FailClosed, "The sign-up page and the add-site screen get no picture of the site a person " +
		"looked up, so they keep its icon and name, and no page is loaded for one."},
	// * The look reads a site's homepage and runs a test browser on it from our servers, and what it found goes into an
	// * email.
	{InstallReminderLooksDisabled, FailClosed, "Pulse stops looking at a site's homepage before its install " +
		"reminders, so no page is read and no test browser runs for them, and the reminders go out with their general words."},
	// * Ingest serves the tracker: it fails open, and engaged it is exactly the ingest of before the key.
	{SiteKeyDisabled, FailOpen, "Ingest stops reading the site key on a script tag and stops recording where a " +
		"refused script ran, so a visit is matched by its address alone; hosts already recorded stay."},
	// * A surface that serves the plugin and the approval card, and sends nothing.
	{WordPressConnectDisabled, FailOpen, "The WordPress plugin's Connect to Pulse stops: the approval page says Pulse " +
		"is not taking new connections, and the plugin's routes answer as if they did not exist; connections are kept."},
	{CustomerEmailDisabled, FailClosed, "Every automated email to customers stops, and so do the inactive-workspace " +
		"deletions, which are announced by email."},
	{InstallSilentNotifyDisabled, FailClosed, "The emails about a site whose script went quiet stop going out, and so " +
		"do their reminders and the email saying it is back."},
	{PageDecayWatchDisabled, FailClosed, "The email about pages that get far fewer visitors than they used to stops " +
		"going out."},
	{AnalystWatchDisabled, FailClosed, "Analyst's weekly watcher stops, so no site's week is judged or recorded."},
	{RejectedEventsNotifyDisabled, FailClosed, "The email telling a team that some of its events were not counted " +
		"stops going out."},
	{LifecycleNudgeDisabled, FailClosed, "The nudge to a workspace that still has no site a few days after sign-up " +
		"stops going out."},
	{LifecycleFirstDataDisabled, FailClosed, "The email sent when a workspace's first data arrives stops going out."},
	{LifecycleInstallStalledDisabled, FailClosed, "The install emails and reminders for a site that has sent no data " +
		"since it was added stop going out."},
	{LifecycleDormantDisabled, FailClosed, "The email to a workspace whose sites all went quiet after receiving data " +
		"stops going out."},
	{DataImportNotifyDisabled, FailClosed, "Pulse sends no email when an import finishes or stops."},
	{WeeklySummaryDisabled, FailClosed, "The weekly summary email stops going out."},
	{MonthlySummaryDisabled, FailClosed, "The monthly summary email stops going out."},
	{YearlySummaryDisabled, FailClosed, "The yearly summary email, sent on 1 January, stops going out."},
	{DailySummaryDisabled, FailClosed, "The daily summary email stops going out, and no day is read for it."},
	{SiteMomentsDisabled, FailClosed, "The best-day and visitor-milestone emails stop going out; after the release " +
		"only the last week's moments are sent."},
	{PerformanceReportsDisabled, FailClosed, "The performance report emails stop going out; after the release only " +
		"the reports of the last 48 hours are sent."},
	{PlanEmailsDisabled, FailClosed, "The plan emails Dittofeed asks for stop going out: a plan ending in a week, the " +
		"yearly renewal, the payment reminder and the expiring card. The email on the day a plan moves to free still " +
		"goes out."},
	{IntegrationEmailsDisabled, FailClosed, "The emails about a stopped integration, its reminder and a finished " +
		"first sync stop going out."},
	{LifecycleWelcomeDisabled, FailClosed, "The personal welcome note sent two hours after sign-up stops going out."},
	{UptimeAlertsDisabled, FailClosed, "Pulse posts no Slack, Discord or webhook alert for a check, tests included; " +
		"the alerts wait, and one older than 12 hours is dropped once the switch is released. The emails still go out."},
	{MonitorStillDownDisabled, FailClosed, "The reminder sent a day into a monitor's outage stops going out; the down " +
		"and recovered emails still go out."},
	{GoalFirstConversionDisabled, FailClosed, "The email about a goal's first conversion stops going out; a goal that " +
		"converts meanwhile is emailed after the release."},
	{InactiveDeletionDisabled, FailClosed, "The inactive-workspace job only reads and logs what it would do, so no " +
		"workspace is warned or deleted and no account is erased."},
	{DataDeletionNoticeDisabled, FailClosed, "The notice before a site's oldest data is first deleted stops going " +
		"out; the retention purge itself goes on."},
	{LifecycleFeedDisabled, FailClosed, "Pulse stops sending workspace facts to Dittofeed and erasing deleted " +
		"workspaces there; the next pass after the release catches up."},
	{DittofeedBypass, FailClosed, "Messages that moved to Dittofeed stop going through it and go straight to Iris, " +
		"as they did before the move."},
}

// KillSwitches returns every kill switch, in the order the gauge lists them.
func KillSwitches() []KillSwitch { return append([]KillSwitch(nil), killSwitches...) }

// IsKillSwitch reports whether flag names a kill switch.
func IsKillSwitch(flag string) bool {
	for _, k := range killSwitches {
		if k.Flag == flag {
			return true
		}
	}
	return false
}

// killSwitchEngaged is pulse_feature_kill_switch_engaged. It lives here, not in internal/metrics
// with the other feature-flag metrics, because its value is the answer of the Flags this process
// runs, read at scrape time: nothing is refreshed, so nothing can be stale, and a flip in Unleash
// shows on the next scrape after the rules refresh (15 s).
var killSwitchEngaged = prometheus.NewDesc(
	"pulse_feature_kill_switch_engaged",
	"1 when the kill switch is engaged as this process sees it (a fail-closed switch counts as engaged until the first rules load), else 0",
	[]string{"flag"}, nil)

func init() {
	prometheus.MustRegister(prometheus.CollectorFunc(collectKillSwitches))
}

// collectKillSwitches emits one series per kill switch, always, whatever state the process is in:
// an alert written against a series that is absent matches nothing.
func collectKillSwitches(ch chan<- prometheus.Metric) {
	f := boundFlags()
	for _, k := range killSwitches {
		v := 0.0
		if f != nil && f.Disabled(k.Flag, k.FailClosed) {
			v = 1
		}
		ch <- prometheus.MustNewConstMetric(killSwitchEngaged, prometheus.GaugeValue, v, k.Flag)
	}
}

// The Flags the gauge reports on: the one New returned last, until it is closed. A process makes
// one; tests make many, one after another.
var (
	boundMu sync.RWMutex
	bound   Flags
)

func bind(f Flags) {
	boundMu.Lock()
	defer boundMu.Unlock()
	bound = f
}

// unbind releases f if it is the bound one, so the gauge never reads a closed client.
func unbind(f Flags) {
	boundMu.Lock()
	defer boundMu.Unlock()
	if bound == f {
		bound = nil
	}
}

func boundFlags() Flags {
	boundMu.RLock()
	defer boundMu.RUnlock()
	return bound
}
