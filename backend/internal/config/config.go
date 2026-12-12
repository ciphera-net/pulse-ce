package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/edition"
)

// * todaySinglePassWorkMemPattern is TODAY_SINGLE_PASS_WORK_MEM's shape — a plain Postgres
// * `work_mem` literal (PULSE-224 spec §1.3), never an arbitrary operator-typed string: it is
// * composed into SQL as a bind parameter to `set_config`, but the value itself must still be
// * one Postgres' GUC parser accepts.
var todaySinglePassWorkMemPattern = regexp.MustCompile(`^[0-9]+(kB|MB)$`)

// * PULSE-236 — the pulse_dashboard profile's own hard constraints, measured directly against a
// * container running that exact production profile (Infra/Kubernetes/workloads/clickhouse/
// * clickhouse.yaml): `max_execution_time<=60`, `max_memory_usage<=1.5e9`, `max_threads<=4`. A
// * value past any of these three gets SETTING_CONSTRAINT_VIOLATION on every single query, not a
// * graceful downgrade, so Load() FATALs rather than letting an operator discover it at runtime.
const (
	clickHouseMaxExecutionTimeConstraint    = 60 * time.Second
	clickHouseMaxQueryMemoryBytesConstraint = 1_500_000_000
	clickHouseMaxQueryThreadsConstraint     = 4
)

// * Configuration struct
type Config struct {
	Port string
	Env  string

	// * The Community Edition only (community.go): the origin people open the dashboard at, and the networks
	// * trusted to forward the visitor's address. Empty and nil in Cloud.
	PublicURL string
	// * DashboardInternalURL is where the Community Edition's one listener passes every path that is not the server's own
	// * (cmd/server's front door): DASHBOARD_INTERNAL_URL, default the image's own dashboard on 127.0.0.1:3000; empty
	// * ("off") when another proxy routes the paths. Cloud's ingress routes them, and Cloud leaves it empty.
	DashboardInternalURL string
	TrustedProxies       []string
	// AllowSignup (ALLOW_SIGNUP, Community Edition only) lets anyone who can open the server make an account; off, the
	// default, joining needs an invite link.
	AllowSignup bool
	// SetupCode (SETUP_CODE, Community Edition only) is the code that makes the server's first account (review F1,
	// internal/ceauth/setupcode.go): setup.sh writes one into .env and prints the address that carries it. Empty when
	// unset: the accounts then make a code at each start, and the server logs the address with it.
	SetupCode string
	// Telemetry (PULSE_TELEMETRY, Community Edition only) is the daily ping: on unless set to off. PingURL
	// (PULSE_PING_URL) is where it goes, Ciphera's receiver unless set (for a test, or a proxy on a closed network).
	Telemetry bool
	PingURL   string
	// The answer Cloud's ping receiver gives (CE_LATEST_VERSION, CE_LATEST_SECURITY, CE_RELEASE_URL): the newest
	// Community Edition release. Unset, the receiver names none and no server shows an update notice.
	CELatestVersion  string
	CELatestSecurity bool
	CEReleaseURL     string
	// * The Community Edition's AI model (community.go): any OpenAI-compatible API. Empty in Cloud, which uses
	// * Infomaniak's AI Services (INFOMANIAK_AI_TOKEN, INFOMANIAK_AI_PRODUCT_ID).
	AICompletionsURL string
	AIAPIKey         string
	// * The paid self-hosted edition's email (community_mail_paid.go: Mail, what the operator connected, validated at
	// * boot by applyCommunityMail). The zero value in Cloud, which sends through Iris. The free Community Edition sends
	// * no email and has no such field (community_mail_free.go).
	mailSettings

	// * Database
	DatabaseURL string
	// * MigrateDatabaseURL is used by cmd/migrate to connect with a stable owner
	// * role (pulse_owner). Falls back to DatabaseURL when unset.
	MigrateDatabaseURL string

	JWTSecret string
	// SessionVerify selects how Ciphera ID session tokens are verified (SEC-7):
	// "local" (the default; HS256 with JWTSecret, what production does) or
	// "introspect" (ask id-backend's read-only /internal/identity-read/v1 about
	// every token, cached briefly). The staging twin uses "introspect" so it
	// never holds JWT_SECRET: whoever holds that key can mint a valid
	// PRODUCTION session for any account, since ID has no staging.
	SessionVerify string
	// LocalSecret signs what pulse-backend issues and checks ITSELF, which is
	// not a Ciphera ID session: share-link session cookies, the Search Console
	// OAuth state, and the master for visitor session/visitor id hashing. It
	// defaults to JWTSecret, so production is byte-for-byte unchanged (changing
	// it there would re-mint every visitor identity and drop every share
	// session); a staging twin in introspect mode sets PULSE_LOCAL_SECRET.
	LocalSecret string
	// IdentityHashSecret (IDENTITY_HASH_SECRET, SEC-10) is the dedicated master for
	// visitor session_id/visitor_id hashing and the realtime ticket key, so neither
	// descends from JWT_SECRET any more (rotating the session key used to re-mint every
	// visitor identity). NOT LocalSecret: that one also signs share-link sessions and the
	// Search Console OAuth state. Periods starting before the cutover (api.identityCutoverDay)
	// keep hashing with LocalSecret. Unset = LocalSecret throughout, as before.
	IdentityHashSecret string
	// DerivedKeys (Community Edition only) names the keys the server derived from SECRET_KEY because the operator did
	// not set them (community.go, applyCommunitySecretKey). Empty in Cloud.
	DerivedKeys             []string
	CORSOrigin              string
	RateLimitRequestsPerMin int
	CaptchaServiceURL       string
	RedisURL                string
	// * RealtimeStreamOrigins is the comma-separated origin allowlist for the realtime
	// * WebSocket. Kept separate from the REST CORS list on purpose: the stream lives on
	// * its own hostname and must not silently inherit a widening made for the API.
	RealtimeStreamOrigins string
	FrontendURL           string
	// * InternalSecretWarden and InternalSecretID are pulse-backend's OWN per-caller
	// * keys (SEC-14; Vault <secret path> and
	// * .../internal-secret-id, the <secret path> precedent). Each
	// * opens only its caller's routes: Warden's key /internal/admin/*, id-backend's
	// * key /internal/users/* and /internal/audit. Unset means that caller's routes
	// * refuse everything, never that they are open.
	InternalSecretWarden string
	InternalSecretID     string
	// * InternalSecretDittofeed is Dittofeed's key (<secret path>): it opens only
	// * /internal/lifecycle/*, the lifecycle messages Dittofeed decided are due. Dittofeed holds the same value as
	// * its webhook secret. Unset means those routes refuse everything.
	InternalSecretDittofeed string

	// * The edge spool (PUL-87): the bunny.net storage zone a standby keeps tracker requests in while this origin
	// * cannot be reached, its full-access password (the replay deletes what it replayed) and the key the standby signs
	// * each object with (Vault <secret path>). The replay (internal/spool) runs only when the
	// * zone, the password and the key are all set; otherwise it is off and pulse_spool_replay_configured is 0.
	SpoolStorageHost     string
	SpoolStorageZone     string
	SpoolStoragePassword string
	SpoolSigningKey      string

	// * InviteLinkHMACKey and InviteLinkEncryptionKey (PULSE-92, §5) are the
	// * keys the invite-link routes hash and encrypt codes with — NEW Pulse
	// * keys, never ciphera-id's shared ENCRYPTION_KEY (§6 decision 8: two
	// * services sharing one key is exactly the coupling this whole phase
	// * removes). Read from base64-encoded env vars and decoded to exactly 32
	// * raw bytes each; Pulse has been the sole writer of team membership
	// * since Phase 5 (PULSE-94 Phase 7), so both are REQUIRED — Load() below
	// * refuses to boot without them.
	InviteLinkHMACKey       []byte
	InviteLinkEncryptionKey []byte

	// Phase 2 (spec §3.2): the Iris producer credential — Iris's OWN secret
	// (<secret path>), never the shared one above; Iris minted its
	// own so a rotation of either never moves the other's surface.
	IrisURL            string
	IrisInternalSecret string
	// The lifecycle feed's Dittofeed settings (an internal note,
	// "Events in: the build"): the in-cluster URL, the workspace's write key token (<secret path>),
	// an admin API key of the same workspace (<secret path>) and Dittofeed's id for that workspace.
	// All four or none: none leaves the feed off, which is the state everywhere Dittofeed does not run.
	DittofeedURL         string
	DittofeedWriteKey    string
	DittofeedAdminKey    string
	DittofeedWorkspaceID string

	// Barry, the AI analyst (PUL-78, an internal note): an Infomaniak AI
	// Services token with only the ai-tools scope (<secret path>), the organisation's AI product id
	// and the chat model. Token and product id together or neither: neither leaves Barry's routes unmounted, which is
	// the state everywhere AI Services is not set up. BarryModel defaults to the model round 7's comparison chose
	// (an internal note; Gemma 4 31B before it).
	InfomaniakAIToken     string
	InfomaniakAIProductID string
	BarryModel            string
	// BarryFallbackModel answers the rest of a question after a call to BarryModel fails (BARRY_FALLBACK_MODEL, an
	// Infomaniak model on the same product; empty or the same as BarryModel means none). Qwen 3.5 397B by default
	// (12-11-2026, during a Kimi K2.6 outage on Infomaniak; the 11-11 comparison found it close to Kimi on some
	// questions and careless on others, which beats no answer).
	BarryFallbackModel string
	// Round 7 (plan §4b): the models a question can also go to through the evaluation switch
	// (features.BarryModelEval): Infomaniak model names on the same product (BARRY_EVAL_MODELS, comma-separated). None
	// of them changes what any other team's question goes to.
	BarryEvalModels []string
	// StaanAPIKey is Analyst's web search key (STAAN_API_KEY, <secret path>; plan §4c). Empty leaves the web
	// lookup off everywhere; set, the lookup is offered only to a team the flag barry-web is on for.
	StaanAPIKey string
	// CipheraIDURL is the identity provider's in-cluster base URL — the §9
	// ghost gate validates every mirrored member against it (positive
	// existence, never tombstone absence).
	CipheraIDURL string
	// IdentityReadSecret authenticates that lookup (SEC-7): id-backend's
	// /internal/identity-read/v1, which serves GET users/:id and nothing else.
	// It replaced the SHARED InternalSecret for this call, because that secret
	// also opens erasure, disable and session revoke on id-backend, and the
	// staging twin (which reaches production ID) held it. Deliberately not
	// required at load (it would have to be wired into every init container
	// that runs config.Load): unset makes UserExists fail loudly instead.
	IdentityReadSecret string
	// ReauthConsumeSecret authenticates POST /internal/reauth/consume on
	// ciphera-id, which spends a person's single-use re-auth token before a
	// team-names key is replaced (team names design §6.3). Its own key, never
	// IdentityReadSecret: that one opens reads and nothing else. Not required
	// at load: unset, cmd/server mounts none of the team-names and team-emails
	// routes, and nothing else changes.
	ReauthConsumeSecret string
	// InactivityEraseSecret authenticates ciphera-id's /internal/inactivity-erase/v1 (GET is the read-only preflight,
	// DELETE the erase), which the inactive-workspace rule (Terms 14.3) calls for a person it removed from every
	// workspace. Its own key, never one of the two above. Production only: the staging twin reaches production ID and
	// must never be able to erase an account. Not required at load: unset, the rule keeps every workspace whose
	// members' accounts are owed an erase, and says so at start and on every pass that reaches one.
	InactivityEraseSecret string
	// * HMACKey is the HMAC-SHA256 secret used to pseudonymize client IPs and
	// * other identifiers before persistence (rate-limit keys, cache keys).
	// * Without this, IP hashes fall back to plain SHA-256 which is rainbow-
	// * table reversible. Production MUST set HMAC_KEY in the deploy env vars.
	HMACKey string
	// * EnableDebugLog when true exposes POST /api/v1/debug-log for script instrumentation (Coolify-backed logging).
	EnableDebugLog bool
	// * InstallHealthAlerts enables the operator-facing dark-site checker. Default
	// * OFF: never pages from a staging deploy (which shares the prod database).
	InstallHealthAlerts bool
	// * The customer-facing install-silence notifier — internal/installsilent,
	// * an internal note §11b. Distinct from
	// * InstallHealthAlerts on purpose: that one pages an operator, this one
	// * tells the customer, and the two are stopped independently.
	// *
	// * 🔑 EVERY SENDING JOB IN THIS BLOCK (install-silent, page decay, rejected events,
	// * the four lifecycle jobs) always runs live. There is no ENABLED or MODE variable any more: each
	// * is stopped at runtime by its kill switch in Unleash and by the customer-email-disabled umbrella
	// * (internal/features, both fail closed). Shadow mode was never the off state: it writes the
	// * ledger, which suppresses a later real send. What stays here is each job's floor and tuning.
	// *
	// * RFC3339 floor: episodes OPENED before this are never announced. Required: main.go refuses
	// * to start the job without it — starting must not announce every historically silent site at
	// * once.
	InstallSilentNotifyNotBefore string

	// PageDecayWatchNotBefore is the content-decay detector's floor, RFC3339.
	// Required; the server refuses to start the detector without it. Compared
	// against an episode's opened_at, never its first_day — first_day can be
	// weeks old on the day the feature starts. (The FIRST attempt at this
	// feature scored a perfectly flat page at 66.7% "decay", forever.)
	PageDecayWatchNotBefore string

	// AnalystWatchNotBefore is Analyst's weekly watcher's floor, RFC3339 (internal/analystwatchjob). Without it the
	// job does not start; with it, it records from its first pass and tells nothing that opened before the floor, so a
	// floor set ahead is its shadow.
	AnalystWatchNotBefore string
	// * (No INSTALL_SILENT_AFTER_HOURS since 12-11-2026: each site's quiet threshold is measured from its rhythm,
	// * database.QuietAfterHours, and stored on the site.)

	// * The D7 lifecycle nudge: a workspace with no site, told so once after a
	// * delay. Every one of these is configuration rather than a constant
	// * because each is a value somebody will want to change without shipping
	// * new logic. See an internal note
	// * Its kill switch is lifecycle-nudge-disabled (Unleash).
	// * Days a workspace may sit with no site before it is told. Ruling
	// * 09-09-2026: 3.
	LifecycleNudgeAfterDays int
	// * How far past AfterDays a workspace stayed eligible for the job that
	// * selected by window: outage tolerance, and 🔴 what stopped a backfill
	// * blast (a bare "older than AfterDays" predicate fires on every
	// * historically site-less org on the first tick). Only the step-2 overlap
	// * rule reads it now.
	LifecycleNudgeWindowDays int
	// * The "only new workspaces" floor (ruling 09-09-2026: only new orgs get
	// * the nudge), RFC3339. No workspace whose owner joined before this is
	// * ever nudged, whatever a journey matches — so a segment widened later
	// * cannot silently re-open the blast radius. REQUIRED: empty or
	// * unparseable leaves the nudge unconfigured, and its messages are skipped.
	// * When the SECOND message goes out, counted the same way as AfterDays.
	// * Zero DISABLES step 2, which is the default: a second message to somebody
	// * who already ignored one is a decision, not something that begins the
	// * moment the code ships.
	// * 🔴 Must exceed AFTER_DAYS + WINDOW_DAYS or step 2 stays off: the windows
	// * would overlap and a workspace would be due both emails in one pass.
	LifecycleNudgeStep2AfterDays int
	LifecycleNudgeNotBefore      string
	// * Comma-separated owner user ids that must never be nudged. Ships EMPTY:
	// * the failure mode of an exclusion list is that nobody remembers it is
	// * there.
	LifecycleNudgeExcludedOwnerIDs string
	// * The "your first data arrived" notifier (internal/jobs, design
	// * an internal note §8
	// * step 2). Same not-before shape as the nudge above, minus an AfterDays:
	// * this message is about something that just happened, so delaying it works
	// * against the whole reason the type exists.
	// *
	// * 🔴 There is deliberately NO excluded-owner list. The audience is the
	// * whole organisation (ruling D10, 20-09-2026), so recipients are
	// * resolved inside iris from live membership and pulse cannot drop one
	// * member from an org-wide fan-out; an exclusion would have to skip the
	// * entire org, which is a different feature.
	// * How far back a workspace's first data may have landed for the message to
	// * go. This is the thing that stops a backfill blast at every organisation
	// * that has ever received data.
	LifecycleFirstDataWindowDays int
	// * The "only new data" floor, RFC3339. REQUIRED: without it main.go leaves
	// * the type unconfigured and its messages are skipped, exactly as for the
	// * nudge, because design §6.3 makes a NOT_BEFORE a build requirement for
	// * every lifecycle type rather than a suggestion.
	LifecycleFirstDataNotBefore string
	// * The "Pulse has not heard from your site" notifier (internal/jobs,
	// * design §8 step 5). Same shape as first-data, plus an AfterHours: this
	// * one MUST wait, because a site added at 14:00 and installed at 14:30 is
	// * somebody working rather than a stalled install.
	// * Hours a site may sit with no event before its owner is told. 48 by
	// * default: long enough that a normal setup finishes inside it.
	// * ⚠️ Production runs 24, not the default: the Infra manifest
	// * (Kubernetes/workloads/pulse-backend/pulse-backend.yaml) sets
	// * LIFECYCLE_INSTALL_STALLED_AFTER_HOURS=24, and Dittofeed's install journey waits 1 day.
	LifecycleInstallStalledAfterHours int
	// * Days after a site was added before the install note may go (05-11-2026), a message the install journey
	// * asks for; pulse-backend refuses it earlier. 7 by default. ⚠️ Production runs day 4: the Infra manifest
	// * sets LIFECYCLE_INSTALL_NOTE_AFTER_DAYS=4, and the journey waits 4 days.
	LifecycleInstallNoteAfterDays int
	// * Days after a site was added before the last install reminder may go (25-11-2026, copy round 19), a message
	// * the day-14 journey asks for; pulse-backend refuses it earlier. 14 by default.
	LifecycleInstallFinalAfterDays int
	// * Days after a site was added before the install reminders of day 30 and day 60 may go (28-11-2026, copy round
	// * 22), messages the day-30 and day-60 journeys ask for; pulse-backend refuses them earlier. 30 and 60 by default.
	LifecycleInstallLiveAfterDays int
	LifecycleInstallLastAfterDays int
	// * REQUIRED; without it the type is unconfigured and its messages are skipped.
	LifecycleInstallStalledNotBefore string
	// * The "your workspace has gone quiet" notifier (internal/jobs, design §8
	// * step 9 and §9b). The only lifecycle type about something that worked
	// * and then stopped.
	// * Days EVERY site in a workspace may be quiet before it is told. 60.
	// * 🔴 A CORRECTNESS CONSTRAINT, not a preference: install-silent fires
	// * within 7 days per site (database.QuietAfterMaxHours), and the gap is the
	// * only thing keeping one silence episode from producing two emails.
	// * Lowering it toward 7 re-opens the collision §9b forbids.
	LifecycleDormantAfterDays int
	// * REQUIRED; without it the type is unconfigured and its messages are skipped.
	LifecycleDormantNotBefore string
	// * The CUSTOMER-facing rejected-events notifier (internal/rejectedevents),
	// * Phase 2c of the same design. "Some of your events were not counted", one
	// * notification per run of alarming rejections. Same floor as the install
	// * watcher above, and for the same reason: starting must not be a blast.
	// * RFC3339 floor: episodes STARTED before this are never announced.
	// * Required. ⚠️ An episode's start here is when a pass first OBSERVED the
	// * condition, not when rejections began — a rolling window has no such
	// * instant. See internal/rejectedevents/job.go.
	RejectedEventsNotifyNotBefore string
	// WeeklySummaryNotBefore (env WEEKLY_SUMMARY_NOT_BEFORE, RFC3339) is the weekly summary's floor: no Monday slot
	// before it is ever sent (internal/jobs/weekly_summary_job.go). Required to start the job, like every sending
	// job's floor; the internal preview and test-send routes work without it.
	WeeklySummaryNotBefore string
	// MonthlySummaryNotBefore (env MONTHLY_SUMMARY_NOT_BEFORE, RFC3339) is the monthly summary's floor: no slot on the
	// 1st of a month before it is ever sent (internal/jobs/monthly_summary_job.go). Required to start the job, like
	// every sending job's floor; the internal preview and test-send routes work without it.
	MonthlySummaryNotBefore string
	// YearlySummaryNotBefore (env YEARLY_SUMMARY_NOT_BEFORE, RFC3339) is the yearly summary's floor: no slot on
	// 1 January before it is ever sent (internal/jobs/yearly_summary_job.go). Required to start the job, like every
	// sending job's floor; the internal preview and test-send routes work without it.
	YearlySummaryNotBefore string
	// DailySummaryNotBefore (env DAILY_SUMMARY_NOT_BEFORE, RFC3339) is the daily summary's floor: no morning slot
	// before it is ever sent (internal/jobs/daily_summary_job.go). Required to start the job, like every sending job's
	// floor; the internal preview and test-send routes work without it.
	DailySummaryNotBefore string
	// SiteMomentsNotBefore (env SITE_MOMENTS_NOT_BEFORE, RFC3339) is the best-day and visitor-milestone emails' floor:
	// no moment of a day that began before it is ever sent (internal/jobs/site_moments_job.go). Required to start the
	// job, like every sending job's floor.
	SiteMomentsNotBefore string
	// MonitoringDefaultMode (env MONITORING_DEFAULT_MODE: "shadow" or "live", default "shadow") is the
	// monitoring-on-by-default job's mode (internal/jobs/monitoring_default_job.go; monitoring_default_mode.go). The job
	// and GET /sites/:id/monitoring-default both take it from here, so the page and the job cannot disagree about whether
	// anything turns on by itself. Any other value stops the boot.
	MonitoringDefaultMode MonitoringDefaultMode
	// PerformanceReportNotBefore (env PERFORMANCE_REPORT_NOT_BEFORE, RFC3339) is the performance-report emails' floor: no
	// check run before it is ever reported (internal/jobs/performance_report_job.go). Required to start the job, like
	// every sending job's floor.
	PerformanceReportNotBefore string
	// PerformanceReportMode (env PERFORMANCE_REPORT_MODE: "shadow" or "live", default "shadow") is the performance-report
	// job's mode (performance_report_mode.go): shadow builds, logs and counts every report and sends none. Any other
	// value stops the boot.
	PerformanceReportMode PerformanceReportMode

	// * PulseAppURL (env PULSE_APP_URL) is the origin this API's own routes answer on, despite
	// * its name: the API host (pulse-api.ciphera.net) in production. An environment may name
	// * another origin that serves the same routes, so it is not always the API's public host.
	// * Use it only to build a URL the API itself answers: the OAuth redirect URIs Google sends
	// * a browser back to (the GA4 import's and Search Console's callbacks), and the Mollie
	// * webhook URL while MollieWebhookBaseURL is empty (see MollieWebhookURL). Never use it to
	// * build a link a human opens in the app; that is FrontendURL.
	PulseAppURL string

	// * MollieWebhookBaseURL (env MOLLIE_WEBHOOK_BASE_URL) is the origin Mollie POSTs payment and
	// * subscription updates to, for an environment where that is not PulseAppURL. Empty (the
	// * default, and production's setting) means PulseAppURL: read it through MollieWebhookURL,
	// * never directly. Load trims a trailing slash and refuses anything but a bare origin.
	// * Mollie stores the URL on each payment and subscription when it is created, and our
	// * UpdateSubscription sends none, so a new value reaches only what is created after it.
	MollieWebhookBaseURL string

	// * Mollie payment processing
	MollieAPIKey string
	// * MollieOrgToken is an organization-level (read-only) Mollie access token used
	// * by the balance-sync worker to mirror the org balance ledger and monthly fee
	// * invoices into Odoo. Empty (default) disables the worker entirely — no
	// * separate feature flag (design 16-07-2026 §7).
	MollieOrgToken string
	// * OdooMollieJournalCode is the code of the Odoo bank journal that mirrors the
	// * Mollie balance (default MOL1, the hand-seeded journal). Balance transactions
	// * are booked as statement lines in this journal.
	OdooMollieJournalCode string

	// * VATOSSDestinationRates, when true, charges each EU B2C customer their own
	// * country's standard VAT rate (OSS destination-rate scheme) instead of the
	// * flat Belgian rate. Default FALSE: flipping it requires OSS registration and
	// * accountant sign-off, so it stays off until that decision is made (design
	// * 15-07-2026 §5). When false, behaviour is exactly today's under-threshold
	// * flat BE 21%.
	VATOSSDestinationRates bool

	// * BillingDunningDays is how many days a subscription may stay past_due before
	// * the lifecycle worker cancels it and drops the org to the free tier. Default
	// * 14 (design 15-07-2026 §2 dunning window).
	BillingDunningDays int

	// * Odoo accounting (invoice generation)
	OdooURL    string
	OdooDB     string
	OdooAPIKey string
	OdooUID    int

	// * SOS invoice PDF storage
	SOSInvoicesEndpoint  string
	SOSInvoicesAccessKey string
	SOSInvoicesSecretKey string
	SOSInvoicesBucket    string
	SOSInvoicesRegion    string

	// AdminUserIDs was REMOVED in P3 (27-08-2026) with the /api/admin group it
	// gated. The console moved to Warden; a comma-separated env-var allowlist is
	// precisely the pattern Warden's `operators` table exists to retire.
	// 🔴 Delete the PULSE_ADMIN_USER_IDS key from Vault once this is deployed.
	// * TestTrafficDomains is a comma-separated allowlist of domains whose events
	// * are treated as synthetic verification/E2E traffic and DROPPED before
	// * persistence (see api.SetTestTrafficDomains). Empty in production ⇒ the
	// * feature is inert and nothing is ever dropped. This is the write-time
	// * safety net that keeps test traffic out of the shared prod dataset.
	TestTrafficDomains string
	// * AlertEmails is a comma-separated list of emails to receive internal developer alerts.
	AlertEmails      string
	AlertFromAddress string // * Configurable from-address for alert emails (default: alerts@example.invalid)

	// * GeoIPDBPath is the path to a GeoIP City MMDB file (DB-IP Lite or MaxMind GeoLite2) for city/region lookups.
	GeoIPDBPath string

	// * Google Search Console OAuth
	// * Google OAuth for Search Console. The GA4 import has its OWN app (GA4GoogleClient*), never this one.
	GoogleClientID     string
	GoogleClientSecret string
	// * GA4GoogleClientID / GA4GoogleClientSecret are the GA4 import's own Google OAuth client
	// * (GA4_GOOGLE_CLIENT_ID / GA4_GOOGLE_CLIENT_SECRET; ruling 29-09-2026, reversing D7's shared
	// * app). 🔴 Never a fallback to Search Console's: Google revokes a whole (account, client) grant by any
	// * of its tokens, so a GA4 import revoking through Search Console's client would cut that account's
	// * Search Console connection. Required in production and staging; elsewhere, without them, GA4 is
	// * not offered (GA4ClientConfigured). Who may use GA4 is the ga4-import beta in Unleash, per
	// * organisation (PULSE-140 M5-i, OPS-27): Google's 100-user lifetime cap on the unverified
	// * analytics.readonly scope is one-way, so GA4 reaches only the organisations enrolled in it. The GA4
	// * adapter stays registered whatever the beta says, so the worker can finish and the revoker revoke
	// * an import that exists.
	GA4GoogleClientID     string
	GA4GoogleClientSecret string
	EncryptionKey         string

	// * Self-hosted Lighthouse runner (enables Performance monitoring when the URL
	// * is set). This replaced the Google PageSpeed Insights API on 14-08-2026:
	// * PSI is itself Lighthouse, but its version floats, its results are a
	// * single noisy run, and it meant sending every customer's domain to a US
	// * API on a daily schedule. The runner is a cluster-internal Service with no
	// * ingress — see Infra/Kubernetes/workloads/lighthouse-runner/.
	LighthouseRunnerURL   string
	LighthouseRunnerToken string

	// * The uptime workers' tokens file (the Uptime module's phase 4): a JSON object of the places outside the cluster
	// * and their tokens, each the only credential of the worker that checks from there (cmd/uptime-worker; the routes
	// * and the file's shape in internal/api/uptime_workers.go and uptime_worker_tokens.go). Mounted from the Vault
	// * operator's copy of <secret path> and read again while the server runs, so the monthly swap of
	// * a token (ruling R40) needs no restart. Unset: the workers' routes are not mounted.
	UptimeWorkerTokensFile string

	// * The scan runner (18-11-2026): the cookie and tracker scanner and the analytics detector on
	// * pulse.ciphera.net/tools load strangers' homepages through it. A Deployment of its own, with a
	// * current Chrome and a token of its own (Infra/Kubernetes/workloads/scan-runner/;
	// * an internal note). Empty URL = the routes are not mounted.
	ScanRunnerURL   string
	ScanRunnerToken string

	// * The picture runner (05-12-2026): the first screen of a looked-up address, for the add-site screen and the
	// * sign-up page. A Deployment of its own from the scan runner's image, with a token of its own
	// * (Infra/Kubernetes/workloads/picture-runner/; an internal note).
	// * Empty URL = no pictures: the look-ups answer without one and the picture routes are not mounted.
	PictureRunnerURL   string
	PictureRunnerToken string

	// SiteLookupOrigins lists the origins that may ask POST /api/tools/site-lookup from a browser (the Pulse
	// sign-up page lives on the identity service's origin). Comma-separated; that route answers no other origin.
	SiteLookupOrigins string

	// * What's new (an internal note, "Phase 2"): the docs site's JSON feed of the
	// * changelog's Pulse posts, read server to server through internal/safehttp and cached per replica. The
	// * default is production's; a test or a staging override points it elsewhere.
	WhatsNewFeedURL string

	// * Feature flags (OPS-27): the estate's Unleash server, in-cluster only
	// * (Infra/Kubernetes/workloads/unleash/). UnleashAPIToken is a BACKEND token
	// * whose environment (production / development) is what separates prod from
	// * staging. Both are required in production and staging (see Load), so the
	// * LIGHTHOUSE_RUNNER_URL silent-off failure mode cannot happen here.
	UnleashURL      string
	UnleashAPIToken string

	// * The Pulse Analytics MCP server (an internal note).
	// * It is always mounted; the mcp-disabled kill switch in Unleash (internal/features) answers
	// * its paths with the router's 404 while engaged. There is no environment switch for it.
	// * MCPPublicBaseURL is the origin clients reach this API at — the OAuth
	// * issuer and the base of the protected-resource URL. It is PERMANENT once
	// * clients have connected (ChatGPT compares the issuer byte for byte), so
	// * it is configuration, never derived from a request's Host header.
	MCPPublicBaseURL string

	// * Analytics import (an internal note). Its routes and its
	// * worker are always on: the data-import-disabled kill switch in Unleash (internal/features)
	// * stops them at runtime, answering the routes with the router's 404 and keeping the worker
	// * from stepping imports. The worker's credential hygiene (the revocation queue, the expiry
	// * sweep) and its health gauges run whatever the switch says, so stopping it never strands a
	// * live grant. There is no environment switch; what the feature needs from the environment is
	// * ENCRYPTION_KEY (ImportKeyUsable).
	// * DBMaxOpenConns and DBMaxIdleConns size this process's Postgres pool (DB_MAX_OPEN_CONNS,
	// * DB_MAX_IDLE_CONNS; defaults 20 and 10). INFRA-52: postgres-main has 97 usable connections
	// * shared by every service, and at 60 open / 30 idle per pod a rollout's third pod pushed the
	// * cluster past it for a second at boot (workers refused, a false retention alert on every
	// * deploy). 20/10 per pod keeps a whole rollout inside the server; measured use at rest was
	// * 21 and 10 idle per pod. A value that is not a whole number of at least 1, or an idle count
	// * above the open one, refuses to boot rather than falling back to a default nobody chose.
	DBMaxOpenConns int
	DBMaxIdleConns int
	// * DatabaseReadURL is postgres-main's hot standby (PULSE-196): when set, the authenticated
	// * stats routes' plain reads go there (internal/database/replica.go). It is rendered into the
	// * same secrets file as DATABASE_URL, with the same rotated credentials, so switching routing
	// * off means rendering the line EMPTY (DATABASE_READ_URL=), not deleting it — godotenv.Overload
	// * never unsets a variable whose line was removed, it only leaves the process's existing value
	// * (or the real OS environment's) in place. Unset = off.
	DatabaseReadURL string
	// * The replica pool's size (DB_READ_MAX_OPEN_CONNS / DB_READ_MAX_IDLE_CONNS, defaults 10 / 5).
	// * It is the standby's own connection budget, not the primary's.
	DBReadMaxOpenConns int
	DBReadMaxIdleConns int
	// * MCPExcludedImportSources is the design's §2.3a hedge (M4-h): the import sources whose
	// * history the MCP tools must NOT serve, by source id (internal/dataimport/sourceid). Read
	// * once at boot from MCP_EXCLUDED_IMPORT_SOURCES, comma-separated, default empty; an unknown
	// * id refuses to boot, so a typo can never leave a source served that the setting meant to
	// * withhold. Enforced inside the read seam, never in a handler (database.WithReadSurface).
	MCPExcludedImportSources []string
	// * CerberusHoldsVisibilityOff is CERBERUS_HOLDS_VISIBILITY=off (Phase 3 read switch, design
	// * an internal note §6.1). Unset or "on" (the
	// * default) makes every analytics read on both engines hide every row of a held session
	// * (database.HeldSessionsExcludedCH / HeldSessionsExcludedPG); "off" renders every statement as
	// * it was before the switch. It is the rollback lever, so it is inverted: the zero value of a
	// * Config literal is the production default. database.NewClient applies it process-wide, so the
	// * server, pulse-daystate and every cmd/ tool read the same variable. Strict-parsed: anything but
	// * "", "on" or "off" refuses to start.
	CerberusHoldsVisibilityOff bool

	// * Ciphera Relay notification service (replaces direct SMTP for user-facing emails)
	RelayURL    string
	RelayAPIKey string
	// * Per-service HMAC secret shared with relay. When set, outbound
	// * requests to relay are signed (X-Service/X-Timestamp/X-Signature)
	// * instead of sending the static X-API-Key. Zero-downtime migration.
	RelayHMACSecret string // ENVOY_HMAC_SECRET — matches relay's ENVOY_HMAC_SECRET_PULSE

	// * Recipient inbox for /api/contact submissions (topic is carried in the
	// * subject line, same single-recipient model as website-backend).
	ContactRecipient string

	// * QuarantineRetentionMonths controls how many monthly partitions of
	// * quarantined_events are kept before drop_expired_partitions_quarantine()
	// * removes them. Default 3 months — long enough for forensic review of bot
	// * waves, short enough to honor GDPR data minimization.
	QuarantineRetentionMonths int

	// * APIKeyUsageRetentionDays controls how long api_key_usage rows are kept
	// * before retention.APIKeyUsagePurger deletes them. 0 or less disables the
	// * purge and keeps every row, the same convention sites.data_retention_months
	// * already uses.
	// *
	// * WHY 90 DAYS. The table (migration 113) is a customer-facing trail that
	// * answers "our key leaked — did anyone else pull our data, and what?", so the
	// * window has to outlive the DETECTION gap, not the request; a trail that
	// * expires before the customer notices the leak answers nothing. Two anchors
	// * put that at a quarter:
	// *   - Key lifetime. Keys are minted for 30, 90 or 365 days
	// *     (api.allowedKeyExpiryDays) and rotation is when a customer actually
	// *     looks. 90 covers a 30- or 90-day key's ENTIRE life, so the common case
	// *     is the whole history of the credential rather than a truncated slice.
	// *   - GDPR Art. 33. Scoping a breach needs the trail at the moment of
	// *     discovery, and the 72h clock starts at awareness — which routinely lags
	// *     the incident by weeks.
	// * And not longer, because this is personal data under the same minimisation
	// * duty as everything else here (raw events default to 6 months, migration
	// * 088), it is written once per API request so it grows faster than any table
	// * except events, and nothing financial depends on it — quota accounting is
	// * authoritative in Redis and invoices live in Odoo.
	APIKeyUsageRetentionDays int

	// * UptimeCheckRetentionDays controls how long uptime_checks rows are kept
	// * before retention.UptimeChecksPurger deletes them. 0 or less disables the
	// * purge and keeps every row — the same convention as
	// * APIKeyUsageRetentionDays and sites.data_retention_months.
	// *
	// * WHY THIS EXISTS AT ALL. uptime_checks (migration 029) takes one row per
	// * monitor per check interval — 288 rows/monitor/day at the default 300s — and
	// * had NO retention of any kind: not a purge job, not a partition drop, not an
	// * expiry column. A batched cleanup was written (CleanupOldUptimeChecks) and
	// * never called from anywhere, so the table has grown monotonically since the
	// * feature shipped.
	// *
	// * WHY 90 DAYS IS SAFE, NOT A GUESS. Nothing reads raw checks beyond a few
	// * days. There are exactly three readers, and all three are near-horizon:
	// *   - AggregateUptimeDailyStats, the only historical consumer, is invoked for
	// *     TODAY and YESTERDAY only (internal/uptime/checker.go). Everything the UI
	// *     draws over a long window comes from uptime_daily_stats, which this job
	// *     does not touch, so purging raw checks costs no chart history.
	// *   - GetConsecutiveUptimeResults reads a small LIMIT of the most recent rows.
	// *     - GetRecentUptimeChecks reads a caller-supplied LIMIT, newest first.
	// * 90 days therefore leaves ~88 days of margin over the furthest-back read, and
	// * matches API_KEY_USAGE_RETENTION_DAYS so operators have one number to reason
	// * about. It is not a GDPR window: a row is a machine-generated probe result
	// * (status, response time, HTTP code) against the CUSTOMER'S OWN url and holds
	// * no visitor data.
	UptimeCheckRetentionDays int

	// * IngestDropRetentionDays controls how long site_ingest_drops buckets are
	// * kept before retention.IngestDropsPurger deletes them. 0 or less disables
	// * the purge and keeps every row — the same convention as the two above.
	// *
	// * 90 DAYS, MATCHING ITS SIBLINGS ON PURPOSE. A drop bucket is an aggregate
	// * count for one (site, UTC hour, reason): no session id, no path, no
	// * address, no user agent. It is not visitor data, so it is deliberately NOT
	// * tied to sites.data_retention_months, and it is not a GDPR window. 90 days
	// * is chosen against the actual question it answers — "has this customer's
	// * tracking been getting refused, and since when?" — which a support person
	// * asks about the recent past, and it gives operators one number to reason
	// * about across api_key_usage, uptime_checks and this.
	// *
	// * The sweep ships in the SAME change as the table (migration 166),
	// * deliberately: the 28-08-2026 retention review found nine Pulse tables
	// * growing without limit because the purger was always going to be written
	// * later, and later never came.
	IngestDropRetentionDays int

	// * IngestDropFlushInterval is how often the in-memory recorder writes
	// * accumulated per-site counts. Nothing on the ingest hot path touches
	// * Postgres; this is the only writer.
	// *
	// * 30s trades a bounded amount of loss on an unclean shutdown (SIGKILL, not
	// * SIGTERM — Start drains on cancellation) against write volume. The counts
	// * are operational, not billing, so losing the last few seconds of them on a
	// * hard kill is acceptable in a way that losing an event would not be.
	IngestDropFlushInterval time.Duration

	// * RollupWriterEnabled (PULSE-182 integration) is the dashboard-rollups
	// * writer's kill switch. Default FALSE — this is a brand-new writer going
	// * into production against a site at 10-16M pageviews/month tonight, and
	// * "start it by default" means a bad rollup-cycle cost (lock contention,
	// * an unbounded dimension write, the hourly writer's extra pass) ships
	// * live the moment this build does. With it off, cmd/server never starts
	// * RollupWriter.Start at all — nothing else has to change for that to be
	// * safe, because every reader's dispatch is gated on rollup_confirmed_days
	// * (internal/database): with no rollup_state rows ever written, every
	// * request simply takes the raw path, exactly as it does today.
	// *
	// * Parsed STRICTLY: unset means false (so a fresh deploy with no env var
	// * set is off, not a startup failure), but a value that is SET and is
	// * neither "true" nor "false" fails Load() outright — a typo'd
	// * ROLLUP_WRITER_ENABLED=1 or =yes must not silently mean "off" (the
	// * loose truthy/falsy parsing every other *_ENABLED flag in this file
	// * uses would do exactly that, which is the wrong failure mode for a
	// * flag whose whole job is "do or do not run a writer against
	// * production" — a typo should stop the process, not run the opposite
	// * of what the operator typed).
	RollupWriterEnabled bool

	// * TodaySinglePass (PULSE-224) is the Today-dashboard single-statement build's kill
	// * switch: "on", "off" (default) or "shadow". Strict parse, like RollupWriterEnabled above
	// * -- a typo'd value fails Load() outright rather than silently taking one of the three
	// * meanings.
	// *
	// * 🔴 PULSE-236, 03-10-2026: default flipped from "on" to "off". A review of the PULSE-224
	// * rollout confirmed shipping this Postgres statement "on" by default was a blocker — it
	// * does not reduce load on postgres-main (it is still one more statement against the SAME
	// * primary/standby, just shaped differently), and the decided fix for Today-dashboard
	// * latency is the ClickHouse dashboard engine (DASHBOARD_ENGINE, internal/analytics/chdash),
	// * not this statement. The statement, its equivalence tests and its kill switch stay in the
	// * tree — turning it back on remains a config change, not a deploy — but it does not ship
	// * live. See an internal note
	TodaySinglePass string

	// * TodaySinglePassWorkMem is the literal passed to `SET LOCAL work_mem` inside the
	// * statement's read-only transaction. Validated against ^[0-9]+(kB|MB)$ at Load() --
	// * composed into SQL as a bind parameter, never a format string, but still never allowed to
	// * be an arbitrary operator-typed string.
	TodaySinglePassWorkMem string

	// * TodaySinglePassConcurrency sizes the pod-wide semaphore every build acquires BEFORE
	// * doing anything else (spec section 6.3) -- never <= 0 (database.SetTodaySinglePassConfig
	// * floors it to 1).
	TodaySinglePassConcurrency int

	// * TodaySinglePassTimeout bounds the statement with context.WithTimeout -- deliberately
	// * NOT database.WithRelaxedDeadline's floor (spec section 1.3): it must stay under
	// * Postgres' max_standby_streaming_delay (30s) regardless of what relaxed deadline a
	// * caller's own context carries (the warmer's 25s floor, for one). Default 25s -- Load()
	// * FATALs on anything <= 0 or >= 30s, so an operator-set value can never relax past the
	// * standby's own patience.
	TodaySinglePassTimeout time.Duration

	// * TodaySinglePassStatements selects Plan B (spec section 6.5, two statements run
	// * concurrently) when 2. NOT IMPLEMENTED in this change -- only 1 runs; a value of 2 is
	// * logged and treated as 1 (database.SetTodaySinglePassConfig), never a FATAL, because its
	// * only effect today is "use the one statement anyway."
	TodaySinglePassStatements int

	// * TodaySinglePassShadowSample is the fraction of eligible builds that, in shadow mode,
	// * additionally run the single pass off the response path for comparison (spec section 1.2).
	TodaySinglePassShadowSample float64

	// * DashboardEngine (PULSE-236) is the dashboard build's engine selector: "postgres"
	// * (default — the existing per-card fan-out, unchanged), "shadow" (serve Postgres, run
	// * ClickHouse on a sample off the response path and compare), or "clickhouse" (serve
	// * ClickHouse, falling back to Postgres on any ineligibility, error, timeout or stale
	// * watermark). Strict parse, like TodaySinglePass above.
	DashboardEngine string

	// * DashboardEngineSites restricts "shadow"/"clickhouse" to a comma-separated allowlist of
	// * site UUIDs. Empty (the default) means every site is eligible — this is the field to
	// * narrow BEFORE widening DASHBOARD_ENGINE itself, so a bad statement only ever reaches the
	// * sites named here.
	DashboardEngineSites string

	// * DashboardShadowSample is the fraction of ELIGIBLE builds that, in shadow mode,
	// * additionally run the ClickHouse engine off the response path for comparison. Default 1.0
	// * (compare every eligible build) — unlike TodaySinglePassShadowSample's conservative 0.1,
	// * this engine has never run in production and the whole point of shadow mode is to learn
	// * its failure modes as fast as possible before DASHBOARD_ENGINE=clickhouse ever serves a
	// * real response.
	DashboardShadowSample float64

	// * DashboardCHTimeout bounds one ClickHouse dashboard attempt (setup statements + the final
	// * query), via context.WithTimeout. Default 5s — this statement's own measured latency
	// * target (see an internal note "Dashboard
	// * engine") is well under 1s for a single busy day; 5s leaves headroom for a cold cache or a
	// * wider range before falling back, without making a user wait as long as the shelved
	// * Postgres single pass's own 25s ceiling.
	// *
	// * 🔴 Must be > 0 and <= 60s (Load() FATALs otherwise): 60s is the pulse_dashboard profile's
	// * own `max_execution_time` constraint, measured directly (Infra/Kubernetes/workloads/
	// * clickhouse/clickhouse.yaml). chdash never actually SENDS this value to the server as-is —
	// * clickhouse-go v2's own queryOptions() (vendor's context.go) unconditionally overwrites any
	// * max_execution_time carried in the protocol-level Settings block with
	// * `int(time.Until(ctx.Deadline()).Seconds()) + 5` whenever that ctx has more than 1s left,
	// * measured directly against a container running the production profile: a 40s ctx made the
	// * driver send 44, clobbering an explicit lower setting outright. chdash.Client works around
	// * this by splicing its own clamped value onto each statement's own SQL-text SETTINGS clause
	// * (proven to win over the protocol-level override in the same measurement) — but THIS field
	// * still bounds the real wall-clock budget every attempt gets, so it still needs its own
	// * ceiling: if it did not, an operator-set value near 60s would still, after the driver's
	// * own "+5", exceed the server's hard constraint on literally the first setup statement.
	DashboardCHTimeout time.Duration

	// * DashboardCHWatermarkBudget bounds GetDashboardCH's own wait for the CDC watermark to
	// * reach the request's snapshot (chdash.WaitForWatermark) — taken OUT of DashboardCHTimeout,
	// * never counted against it, so a slow-but-catching-up watermark cannot eat the budget the
	// * actual query needs. Default 5s since PUL-16 (was 1s, PULSE-236 step 3): a missed budget
	// * now fails the request instead of falling back to Postgres.
	DashboardCHWatermarkBudget time.Duration

	// * DashboardCHWatermarkTolerance is how far behind the request's snapshot the CDC watermark
	// * may be and still count as caught up (chdash.Config.WatermarkTolerance). Ruling
	// * 06-10-2026: a read may be a few seconds behind rather than wait. Measured before it: every
	// * ClickHouse read waited for a Postgres commit at or after its own start instant, ~2 in 5
	// * requests paid 1.1-1.4 s, and closed ranges paid it too. Default 3s; 0 restores the strict
	// * wait. A watermark further behind than this still waits up to DashboardCHWatermarkBudget and
	// * then fails the request (PUL-16: no Postgres fallback), so a genuinely lagging CDC is never
	// * served as fresh.
	DashboardCHWatermarkTolerance time.Duration

	// * ClickHouse connection settings for the dashboard engine (chdash.Config). Addr is
	// * comma-separated host:port pairs (native protocol) — empty means the engine is not
	// * configured, and Load() refuses "shadow"/"clickhouse" without it (a kill switch with
	// * nothing to switch to is a startup bug, not a runtime one).
	ClickHouseAddr            string
	ClickHouseDatabase        string
	ClickHouseUsername        string
	ClickHousePassword        string
	ClickHouseMaxOpenConns    int
	ClickHouseMaxIdleConns    int
	ClickHouseConnMaxLifetime time.Duration
	ClickHouseDialTimeout     time.Duration
	// * ClickHouseJobsMaxOpenConns (CLICKHOUSE_JOBS_MAX_OPEN_CONNS, PUL-96) is the second pool on the same user, for
	// * the in-process jobs that no customer request waits on (cmd/server's chJobsClient), and
	// * ClickHouseCerberusMaxOpenConns (CLICKHOUSE_CERBERUS_MAX_OPEN_CONNS) the third, for Cerberus's reads
	// * (chCerberusClient): open and idle alike.
	ClickHouseJobsMaxOpenConns     int
	ClickHouseCerberusMaxOpenConns int

	// * ClickHouseWriterUsername/Password (PUL-17 Phase 2) are pulse-backend's ClickHouse WRITE
	// * identity (internal/analytics/chwriter), CLICKHOUSE_WRITER_USERNAME / CLICKHOUSE_WRITER_PASSWORD,
	// * on the same server and database as the engine's read-only one above (pulse_dashboard is
	// * readonly=2: ClickHouse refuses its INSERTs and DDL whatever is granted). ONE identity for every
	// * table pulse-backend derives itself — pulse.page_daily (the legacy aggregator's dual write) and
	// * the Journeys tables (internal/analytics/chjourneys: INSERT, and ALTER … DELETE for retention
	// * and garbage collection, on pulse.journey_*) — granted per table in Infra's clickhouse.yaml.
	// * Unset (the default): the producers write Postgres only, as before, and cmd/server refuses
	// * CH_READ_JOURNEYS_READ (a read surface over tables nobody writes). Both or neither, and either
	// * needs CLICKHOUSE_ADDR: anything else is a typo'd deployment, refused at Load().
	ClickHouseWriterUsername string
	ClickHouseWriterPassword string

	// * ClickHouseIngestUsername/Password are the ingest hot path's OWN ClickHouse identity
	// * (CLICKHOUSE_INGEST_USERNAME / CLICKHOUSE_INGEST_PASSWORD, user pulse_ingest; an internal note
	// * 09-10-2026-phase4-ingest-design.md §4A.14, "the ingest identity"), on the same server and
	// * database as the two above. Everything internal/ingestch's lanes send goes through it — the event
	// * and engagement inserts, their dirty markers, the per-pod freshness row, the spool drain's
	// * re-inserts and the engagement key lookup — and nothing else does, so the writer identity's
	// * memory budget (shared by the rollups, the rewrite, deletions and resets) can never starve
	// * ingestion, nor ingestion it. Both or neither, and either needs CLICKHOUSE_ADDR, exactly like
	// * the writer pair. Required by cmd/server when INGEST_SHADOW, INGEST_ENGAGEMENT or
	// * INGEST_TARGET=clickhouse is on (ingestIdentityBootError), with no fallback to the writer.
	ClickHouseIngestUsername string
	ClickHouseIngestPassword string
	// * ClickHouseDaystateUsername/Password (CLICKHOUSE_DAYSTATE_USERNAME / _PASSWORD) are the login of the Community
	// * Edition's day-state builder, which runs inside its server (cmd/server/community.go startDayState): SELECT on
	// * pulse.events, INSERT/SELECT on pulse.ds_*, CREATE TEMPORARY TABLE, as Cloud's pulse_daystate. Both or neither;
	// * unset, the builder uses CLICKHOUSE_USERNAME's login, which on a one-login install holds every right. Cloud runs
	// * cmd/pulse-daystate with settings of its own and reads neither.
	ClickHouseDaystateUsername string
	ClickHouseDaystatePassword string

	// * IngestShadow is INGEST_SHADOW=off|on (Phase 4 step 2, an internal note
	// * ingest-design.md §4A.8). On, every committed eventbuffer flush is ALSO written to
	// * ClickHouse pulse.events_shadow as the ingest identity (internal/ingestch), spooled through
	// * Postgres ingest_spool while ClickHouse cannot take it. Postgres stays the system of record.
	// * Off (the default, including unset) writes nothing to ClickHouse and starts no drainer.
	// * Strict: anything but "", "off" or "on" refuses to start; "on" needs the ingest identity
	// * (CLICKHOUSE_INGEST_*), which cmd/server checks.
	IngestShadow bool
	// * ImportMirror (PUL-17, CH_IMPORT_MIRROR=off|on, strict: anything else stops startup) runs
	// * imported history's ClickHouse mirror (internal/analytics/chimport): a level-triggered
	// * reconciler that copies every visible import into pulse_imported.* as the writer identity
	// * above, which it therefore requires. Default off: nothing is copied, and CH_READ_IMPORTED must
	// * then stay off (cmd/server refuses to boot otherwise: a merge would read a copy nobody keeps).
	ImportMirror bool
	// * DemoSiteGenerator is DEMO_SITE_GENERATOR=off|on (PUL-34, an internal note
	// * generator-plan.md §5): On, this pod may run internal/demosite's worker, which writes the synthetic
	// * demo site's rows into every store its pages read, as the WRITER identity under the ingest cut. Off
	// * (the default, including unset) starts nothing. Strict, like INGEST_SHADOW: anything but "", "off" or
	// * "on" refuses to start, a typo must never quietly mean the other state. This only PARSES the flag:
	// * "on" needs INGEST_TARGET=clickhouse and CLICKHOUSE_WRITER_USERNAME, which cmd/server checks
	// * (demoSiteBootError). Staging's sidecar manifest (OPS-26) gives it both, and leaves the flag
	// * unset.
	DemoSiteGenerator bool

	// * IngestTarget is INGEST_TARGET=postgres|clickhouse (Phase 4, an internal note
	// * 09-10-2026-phase4-ingest-design.md §4A.6 and §4A.11): which store is the system of record for
	// * accepted events, and so which path every operation that CHANGES stored events takes. Unset or
	// * "postgres" (the default): events land in Postgres `events`, page-rule reprocessing rewrites
	// * them there and retention deletes them there, and pulse-cdc carries all three to ClickHouse.
	// * "clickhouse" is THE CUT (step 7, §4A.14), switching all of them together: the eventbuffer
	// * writes pulse.events through the ingest lane and Postgres `events` receives nothing, engagement
	// * goes to pulse.event_engagement only, the page-rule rewrite and the deletion primitive act on
	// * pulse.events (internal/eventstore), readers wait on the ingest watermark, and the session hold
	// * is the conviction. Rows written after the cut carry nanosecond versions, above every WAL LSN
	// * pulse-cdc ever wrote (~1.5e12 vs ~1.8e18), so the cut is a switch, never a dual write.
	// * ApplyIngestCut and cmd/server refuse every inconsistent combination.
	// * Strict-parsed: a typo must never quietly mean the other engine.
	IngestTarget string
	// * IngestDriftSince is INGEST_DRIFT_SINCE=YYYY-MM-DD (Phase 4 step 3, design §4A.9): the first
	// * UTC day the ingest drift check compares the accepted counter (ingest_accepted_daily) with the
	// * lane's target table. Set it to the first FULL day the lane wrote (the day after INGEST_SHADOW
	// * was switched on, or after any gap with it off): a day the lane missed part of reads as a loss.
	// * Zero (unset) runs no check. Strict: anything but a date refuses to start. With INGEST_SHADOW off
	// * it is ignored (cmd/server logs it), never fatal: the shadow's rollback (INGEST_SHADOW-) must not
	// * stop the next pods from starting because this one was left set.
	IngestDriftSince time.Time

	// * IngestEngagement is INGEST_ENGAGEMENT=off|on (Phase 4 step 4, an internal note
	// * phase4-ingest-design.md §4A.4, §4A.10). On, every committed engagement-buffer batch ALSO
	// * inserts the rows its Postgres UPDATE touched into ClickHouse pulse.event_engagement as the
	// * ingest identity (internal/ingestch's engagement lane, spooled through ingest_spool while
	// * ClickHouse cannot take them). The Postgres UPDATE stays, first and unchanged. Same strict
	// * parsing as INGEST_SHADOW, and "on" needs the ingest identity (CLICKHOUSE_INGEST_*).
	IngestEngagement bool

	// * CHEngagementRead is CH_ENGAGEMENT_READ=columns|join (Phase 4 step 4): where every ClickHouse
	// * reader of the four engagement measures takes them from (internal/analytics/chevents). columns
	// * (the default, including unset) is today's text byte for byte; join max-merges the event row's
	// * columns with pulse.event_engagement. Strict: anything else refuses to start.
	CHEngagementRead chevents.Mode

	// * ClickHouseMaxQueryThreads bounds `max_threads` on EVERY statement chdash.Client sends
	// * (setup stages AND the final query, filtered and unfiltered — chdash.withQuerySettings),
	// * strict-parsed like TodaySinglePass/DashboardEngine above: valid 1..4, FATAL outside that
	// * range. 4 is the pulse_dashboard profile's own `max_threads` constraint (production,
	// * measured directly against a container running that exact profile — see
	// * Infra/Kubernetes/workloads/clickhouse/clickhouse.yaml); a value this client sent ABOVE it
	// * would get SETTING_CONSTRAINT_VIOLATION on every single query, not a graceful downgrade.
	// * Default 2 — the profile's own default `max_threads`, so an operator who never sets this
	// * gets exactly what the server would have used anyway.
	ClickHouseMaxQueryThreads int

	// * ClickHouseMaxQueryMemoryBytes bounds EVERY statement chdash.Client sends (setup stages
	// * AND the final query) via a per-query `max_memory_usage` setting — PULSE-236 perf stream's
	// * own finding: the pinned production tag's measured 7-day-range cost (3.40 GiB for ONE
	// * setup stage alone) exceeds the ClickHouse pod's whole server cap (3Gi limit × 0.8 ratio =
	// * 2.4Gi, shared with CDC writes and every other dashboard build), so an unbounded query
	// * there does not fail gracefully — it can exhaust the SERVER, taking down every other
	// * build and the CDC consumer with it. Default 1 GiB (the task's own stated default).
	// * `max_bytes_before_external_group_by`/`max_bytes_before_external_sort` are derived as half
	// * of this (chdash.Client's own doc comment) rather than a second env var — ClickHouse's own
	// * documented guidance for the spill thresholds relative to the memory cap, and one knob is
	// * one fewer way for the two to drift apart.
	// *
	// * 🔴 Must be <= 1.5e9 (Load() FATALs above it): the pulse_dashboard profile's own
	// * `max_memory_usage` constraint, measured directly (Infra/Kubernetes/workloads/clickhouse/
	// * clickhouse.yaml) — a value above it gets SETTING_CONSTRAINT_VIOLATION on every query, not
	// * a graceful downgrade, and the profile ALSO makes `max_memory_usage_for_user` itself
	// * READONLY (any attempt to set it at all fails the same way), so there is no larger knob to
	// * reach for client-side — only the server operator can raise the ceiling. Zero (the
	// * documented "use the server default" case above) stays allowed; only a positive value
	// * above the constraint is rejected.
	ClickHouseMaxQueryMemoryBytes int

	// * DashboardCHMaxRange (PULSE-236 gate fixer) is the longest range chDashboardRangeEligible
	// * (internal/api/dashboard_engine_range.go) lets reach the ClickHouse engine, tonight's
	// * exactness-plus-cost limit — see that function's own doc comment for the two reasons (an
	// * HLL rollup day is a different number by construction; the 7-day range is 3.35 GiB and
	// * ~25s on the 10M fixture, over the pod's budget). Default 25h: one site-local day,
	// * INCLUDING a DST fall-back day (25 real hours), and the rolling 24h period all fit under
	// * it; 7d/30d do not. Zero or negative disables the range check entirely (never produced by
	// * Load() below, but a direct SetDashboardCHGateConfig caller — a test — may choose it).
	DashboardCHMaxRange time.Duration

	// * DashboardCHFilteredMaxScanRows (PUL-17, ruling Q5 Stage 1) lets a FILTERED range over
	// * DashboardCHMaxRange run the raw ClickHouse build when the site's row versions in range fit
	// * this many (internal/api/dashboard_engine_filtered_range.go; the filtered row guard,
	// * DashboardCHMaxRows, still bounds its memory). The raw filtered build's time tracks the
	// * rows in range, not the rows the filter keeps: `pulse.events FINAL` reads every column of
	// * every version before the filter applies (measured on production 10-10-2026, the largest
	// * site's 6.7 M versions: ~10 s whether the filter kept 0.19 % or 5 % of the pageviews).
	// * Default 10,000,000, ~15 s at the measured ~0.7 M versions a second, half of
	// * DASHBOARD_CH_TIMEOUT's 30 s. Zero or negative turns the shape off: a filtered range over the
	// * cap takes the per-card Postgres path, as before. Design:
	// * an internal note
	DashboardCHFilteredMaxScanRows int

	// * DashboardCHSharedBuildEnabled (PULSE-282 Track A F4, review blocker fix) gates whether
	// * cmd/server/main.go constructs a chdash.SharedBuildStore and wires it into
	// * DashboardEngineConfig.SharedBuilds at all. Default FALSE: the rollout ruling for this
	// * initiative is "deploy with every new flag OFF first, then shadow, nothing to on without a
	// * clean shadow" — but main.go used to build and wire SharedBuilds UNCONDITIONALLY, so F4's
	// * escalated-limit builds and cross-request singleflight coupling (chdash.SharedBuildStore's
	// * own doc comment) went live on the very next deploy, independent of any flag, on the one
	// * dashboard surface DASHBOARD_ENGINE=clickhouse already serves 100% of eligible traffic
	// * from. With this unset/false, api.DashboardEngineConfig.SharedBuilds stays nil and
	// * sharedBuildOrDirect's own nil branch runs every ClickHouse build directly and uncached, at
	// * exactly in.Limit — byte-for-byte this package's pre-F4 behaviour (dashboard_engine.go's
	// * own doc comment on that branch). Anything other than "true"/"false" FATALs rather than
	// * silently defaulting either way.
	DashboardCHSharedBuildEnabled bool

	// * ClickHouseLiveConcurrency (PULSE-236 gate fixer) sizes the pod-wide semaphore
	// * buildDashboardViaClickHouse's own ClickHouse query — never its concurrent realtime
	// * count, which takes its own unrelated siteSem/globalSem slots — acquires before running,
	// * for BOTH the request path and the warmer (dashboard_engine.go's own doc comment: today
	// * neither has any limit, unlike shadow mode's chDashboardShadowSem). Default 2: two pod
	// * replicas × 2 × the 1 GiB per-query cap stays inside both the ClickHouse server's own
	// * cap and pulse_dashboard's max_concurrent_queries_for_user (16).
	ClickHouseLiveConcurrency int

	// * DashboardCHQueueWait (PULSE-236 gate fixer) bounds how long a live build waits for a
	// * free ClickHouseLiveConcurrency slot before falling back to Postgres
	// * (pulse_dashboard_engine_fallback_total{reason="busy"}) — taken OUT of DashboardCHTimeout
	// * (acquireDashboardCHLiveSlot's own doc comment), the same "wait budget separate from the
	// * query budget" shape DashboardCHWatermarkBudget already uses. Default 500ms.
	DashboardCHQueueWait time.Duration

	// * DashboardCHMaxRows (PULSE-254) is the row-count cap chdash.Client.checkRowGuard refuses a
	// * build above — a range whose estimateRowCount result exceeds this never acquires the
	// * pinned connection or runs a setup stage; see chdash.ErrTooManyRows' own doc comment for
	// * the production incident that motivated it (a 1.11M-row 7-day range exceeded the
	// * per-query memory cap, code 241 MEMORY_LIMIT_EXCEEDED, ~2.4s and 1.40 GiB into the FIRST
	// * setup stage, four times in five minutes; a 510k-row single-day range succeeded at
	// * 731 MiB — roughly 1.4-1.5 KB per row in range either way: 1.40 GiB / 1.11M rows ≈ 1.26
	// * KB/row, 731 MiB / 510k rows ≈ 1.42 KB/row).
	// *
	// * Already resolved to its FINAL, usable meaning by resolveDashboardCHMaxRows below — this
	// * field is never re-interpreted downstream: <= 0 disables the guard outright (the whole
	// * estimate query never runs), and a positive value is the row cap chdash.Config.MaxRows
	// * carries unchanged.
	// *
	// * Chosen via DASHBOARD_CH_MAX_ROWS, THREE ways:
	// *   - unset or literally "0": DERIVE one from ClickHouseMaxQueryMemoryBytes (whatever it
	// *     ACTUALLY resolves to, not the profile's constraint ceiling — see below) at
	// *     chdashBytesPerRowEstimate (2,000) bytes/row. 🔴 With BOTH knobs left at their own
	// *     defaults — which is every deployed environment today: grep Infra/Kubernetes and every
	// *     .woodpecker/*.yml in this repo, neither is set — that is 536,870 rows, not 750,000:
	// *     ClickHouseMaxQueryMemoryBytes's own default is 1 GiB (1<<30 = 1,073,741,824 bytes, its
	// *     own doc comment), not the 1.5e9-byte profile constraint CEILING an operator would have
	// *     to deliberately dial CLICKHOUSE_MAX_QUERY_MEMORY_BYTES up to in order to reach 750,000
	// *     — 750,000 is what the SAME formula produces only at that explicit, non-default
	// *     configuration, never out of the box. This still leaves real margin over the 510k-row
	// *     reference above: the 2,000 bytes/row estimate is itself ~33-55% more conservative than
	// *     either measured rate (731 MiB / 510k rows ≈ 1,503 bytes/row; 1.40 GiB / 1.11M rows ≈
	// *     1,291 bytes/row), so the shipped 536,870-row cap corresponds to roughly 807 MiB of
	// *     ACTUAL ClickHouse memory at the worse measured rate — about 27% of headroom still unused
	// *     under the real 1 GiB per-query cap — even though it is only ~5% above the 510k-row
	// *     reference ITSELF in row-count terms. A site whose busiest day sits meaningfully above
	// *     536,870 rows (not merely 510,000) is the one this margin does not cover; raising
	// *     CLICKHOUSE_MAX_QUERY_MEMORY_BYTES (which this derives from) is the intended way to widen
	// *     it, not hand-editing DASHBOARD_CH_MAX_ROWS in isolation. A ClickHouseMaxQueryMemoryBytes
	// *     of 0 ("use ClickHouse's own server-side default" — that field's own doc comment) has
	// *     no byte budget to derive a row cap FROM, so this also resolves to 0 (guard disabled)
	// *     rather than guessing: the per-query memory setting itself is still the backstop that
	// *     aborts an oversized query either way, this guard simply has nothing to size itself
	// *     against.
	// *   - a positive integer: used AS-IS, overriding the derivation entirely.
	// *   - a negative integer: DISABLES the guard outright — every build runs exactly as it did
	// *     before PULSE-254, whatever ClickHouseMaxQueryMemoryBytes is set to.
	DashboardCHMaxRows int

	// * CHReadsEnabled (PULSE-236 Track F1) is the ClickHouse read router's GLOBAL kill switch,
	// * independent of DashboardEngine/DASHBOARD_ENGINE above: that field selects the DASHBOARD
	// * build's own engine; this one gates EVERY surface the router (internal/database's
	// * routeRead, driven by a CH_READ_<SURFACE> flag) might otherwise serve from ClickHouse.
	// * true (CH_READS unset or "on", the default) means routeRead honours each surface's own
	// * CH_READ_<SURFACE> flag; false (CH_READS=off) forces every surface straight to its
	// * Postgres leaf regardless of what any CH_READ_<SURFACE> flag says — one env var an
	// * operator flips during an incident instead of unsetting N per-surface flags one at a
	// * time. Strict-parsed like DashboardEngine: a value other than "on"/"off" is a boot-time
	// * FATAL, never a silent default. NON-NEGOTIABLE: this flag's own default ("on") changes
	// * nothing in production by itself — every CH_READ_<SURFACE> flag it would otherwise defer
	// * to still defaults to "off" (CHReadOff) until that surface is explicitly turned on.
	CHReadsEnabled bool

	// * CHReadShadowSample (PULSE-236 Track F2, plan doc
	// * an internal note §2 F2) is the fraction of a
	// * shadow-mode routeRead attempt (internal/database/chread_dispatch.go) that additionally
	// * runs the generic full-response comparison (ShadowDiff + ClassifyShadowDiff) once the
	// * ClickHouse arm has a result to diff against the served Postgres one. Parsed with
	// * getEnvFloat, the SAME non-strict convention TodaySinglePassShadowSample/
	// * DashboardShadowSample already use for their own *_SHADOW_SAMPLE env vars (an unset or
	// * unparseable value keeps the default; this is deliberately NOT a FATAL-on-typo flag like
	// * CHReadsEnabled above, matching its two siblings rather than introducing a third parsing
	// * convention for the same shape of value). Default 1.0 — compare every eligible shadow
	// * attempt — mirrors DashboardShadowSample's own default and reasoning (dashboard_engine.go:
	// * "ShadowSample is the fraction of eligible builds..."): this flag governs EVERY surface a
	// * future track migrates onto the router, each already gated by its own CH_READ_<SURFACE>
	// * flag and by chreadShadowSem (a bounded pod-wide semaphore), so turning a surface's own
	// * flag to "shadow" at all is the operator's consent to get full comparison coverage; this
	// * is for turning a NOISY surface down later, not a reason to ship diluted by default.
	CHReadShadowSample float64

	// * DashboardCHDaystate (PULSE-260, design an internal note
	// * multiday-design.md §4.1/§4.9 Phase 3) selects the day-state read path for a multi-day (or
	// * single-day Yesterday) unfiltered dashboard range: "off" (default — every such range still
	// * goes through the existing raw ClickHouse engine, row-guarded, then Postgres, exactly as
	// * before this flag existed), "shadow" (serve the current path unchanged; additionally merge
	// * day-state off the response path and diff the full result against what was actually
	// * served) or "on" (serve the merged day-state answer when eligible, falling back to the raw
	// * path then Postgres on any ineligibility or error). Independent of DashboardEngine above —
	// * a site can run DASHBOARD_ENGINE=clickhouse (Today) and DASHBOARD_CH_DAYSTATE=on
	// * (multi-day) at once, sharing the ONE ClickHouse client cmd/server opens. Strict-parsed,
	// * same discipline as DashboardEngine.
	DashboardCHDaystate string

	// * DaystateOpenDay (design §4.6/§4.9 Phase 4) decides whether the read path trusts an
	// * existing, fresh (<=60s old) open-day (today's) state row written by a BACKGROUND builder,
	// * or always runs its OWN per-request single-day build for the open day instead: "off"
	// * (default — there is no background builder daemon in this estate yet, so "off" is also the
	// * only value that can ever be correct until one exists) or "on". Strict-parsed like
	// * DashboardCHSharedBuildEnabled above (two valid values, FATAL on anything else) rather than a bare
	// * boolean env read, so a typo'd value stops boot instead of silently reading as off.
	DaystateOpenDay bool
}

// chdashBytesPerRowEstimate is the per-row memory budget resolveDashboardCHMaxRows derives
// DashboardCHMaxRows' default from — see that field's own doc comment for the production
// measurement (~1.26-1.42 KB/row across the two incident data points) this leaves margin over,
// and for one row carrying more columns through the setup stages' window functions than either
// sample did. 🔴 This is a fixed per-row estimate, not a fixed RESULTING row cap: the cap it
// derives (DashboardCHMaxRows) still moves with whatever ClickHouseMaxQueryMemoryBytes actually
// resolves to, which is 1 GiB by default — NOT the profile's 1.5e9-byte constraint ceiling — so
// quoting "750,000 rows" as if it were the default without naming that dependency describes a
// configuration nothing ships with.
const chdashBytesPerRowEstimate = 2000

// resolveDashboardCHMaxRows turns the raw DASHBOARD_CH_MAX_ROWS value (as getEnvInt read it) into
// the cap chdash.Config.MaxRows actually uses, given the resolved ClickHouseMaxQueryMemoryBytes
// setting to derive from. See DashboardCHMaxRows' own doc comment for the three cases this
// implements; kept as its own pure function (rather than inlined into Load()) so it has exactly
// one thing to get right and a unit test can cover all three cases without booting the rest of
// Load().
func resolveDashboardCHMaxRows(raw, maxQueryMemoryBytes int) int {
	switch {
	case raw > 0:
		return raw
	case raw < 0:
		return raw
	default:
		if maxQueryMemoryBytes <= 0 {
			return 0
		}
		return maxQueryMemoryBytes / chdashBytesPerRowEstimate
	}
}

// * Load configuration from environment variables
func Load() (*Config, error) {
	loadEnvFiles()

	// * The edition cross-check (Community Edition plan, Phase 1): PULSE_EDITION must name the edition compiled into
	// * this binary, and empty means Cloud. A Community Edition binary in a Cloud pod, or a Cloud binary started by the
	// * Community Edition's compose file, stops here instead of starting up as the wrong product.
	if err := edition.CheckEnv(os.Getenv("PULSE_EDITION")); err != nil {
		return nil, err
	}
	if err := refuseCommunityFixedSettings(); err != nil {
		return nil, err
	}

	rateLimit := getEnvInt("RATE_LIMIT_REQUESTS_PER_MINUTE", 1000)

	// * Read as raw base64 text here so the FATAL error below can say WHICH
	// * setting is unusable; decoded into cfg.InviteLink{HMAC,Encryption}Key
	// * once the struct exists.
	inviteLinkHMACKeyRaw := getEnv("INVITE_LINK_HMAC_KEY", "")
	inviteLinkEncryptionKeyRaw := getEnv("INVITE_LINK_ENCRYPTION_KEY", "")

	// * Read raw (not the loose "true"/"1" OR-chain every other *_ENABLED flag
	// * in this file uses) so the strict-parse FATAL check below can tell an
	// * unset env var (default "false", fine) apart from one that is SET to
	// * something that is neither "true" nor "false" (a typo, must stop
	// * startup) — see RollupWriterEnabled's own doc comment on the struct.
	// * The Community Edition runs the writer, as production does (community.go, "ANALYTICS LIVE IN CLICKHOUSE").
	rollupWriterEnabledRaw := getEnv("ROLLUP_WRITER_ENABLED", editionDefault("false", "true"))

	// * Same strict-raw-read discipline as rollupWriterEnabledRaw above — TodaySinglePass has
	// * three valid values, not two, so the FATAL check below has to compare against all three.
	// * Default "off" (PULSE-236, 03-10-2026) — see TodaySinglePass's struct doc comment.
	todaySinglePassRaw := getEnv("TODAY_SINGLE_PASS", "off")
	todaySinglePassWorkMem := getEnv("TODAY_SINGLE_PASS_WORK_MEM", "16MB")
	todaySinglePassConcurrency := getEnvInt("TODAY_SINGLE_PASS_CONCURRENCY", 2)
	// * 25s, not the original 15s: the statement's measured time under ordinary load sits at or
	// * above 15s (PULSE-224 review major 2), so that default would fall back to the per-card
	// * path on every build under any real load — "on" would cost a timeout every time instead
	// * of nothing. 25s leaves 5s of headroom under max_standby_streaming_delay (30s); see the
	// * FATAL check below, which refuses anything that would not.
	todaySinglePassTimeout := getEnvDuration("TODAY_SINGLE_PASS_TIMEOUT", 25*time.Second)
	todaySinglePassStatements := getEnvInt("TODAY_SINGLE_PASS_STATEMENTS", 1)
	todaySinglePassShadowSample := getEnvFloat("TODAY_SINGLE_PASS_SHADOW_SAMPLE", 0.1)

	// * PULSE-236 — the ClickHouse dashboard engine's own kill switch, strict-parsed like
	// * TodaySinglePass above.
	dashboardEngineRaw := getEnv("DASHBOARD_ENGINE", editionDefault("postgres", "clickhouse"))
	dashboardEngineSites := getEnv("DASHBOARD_ENGINE_SITES", "")
	dashboardShadowSample := getEnvFloat("DASHBOARD_SHADOW_SAMPLE", 1.0)
	dashboardCHTimeout := getEnvDuration("DASHBOARD_CH_TIMEOUT", 5*time.Second)
	// * PUL-16: 5s, was 1s. With no Postgres fallback a watermark that misses the budget fails the
	// * request, so the budget covers measured CDC lag (09-10-2026, 24 h: p99 2.1 s, max 6.4 s;
	// * with the 3s tolerance a lag up to 8 s still serves).
	dashboardCHWatermarkBudget := getEnvDuration("DASHBOARD_CH_WATERMARK_BUDGET", 5*time.Second)
	dashboardCHWatermarkTolerance := getEnvDuration("DASHBOARD_CH_WATERMARK_TOLERANCE", 3*time.Second)
	clickHouseAddr := getEnv("CLICKHOUSE_ADDR", "")
	clickHouseDatabase := getEnv("CLICKHOUSE_DATABASE", "pulse")
	clickHouseUsername := getEnv("CLICKHOUSE_USERNAME", "default")
	clickHousePassword := getEnv("CLICKHOUSE_PASSWORD", "")
	// The dashboard pool is the one bound every ClickHouse read of this process passes through (about 75 call sites in
	// internal/analytics/chdash, plus the in-process jobs on the same user), so it is sized to the SERVER's cap, not to
	// demand: the pulse_dashboard profile allows 16 queries at once for all pods together, and a query over it is refused
	// on the spot (code 202) instead of waiting. 2 pods x 7 = 14, two under the cap; a query past a pod's 7 waits in the
	// pod for a free connection (database/sql), bounded by its own context. It was 10, so 2 pods could send 20 and the
	// cap refused reads whenever both were busy (PUL-93, an internal note).
	// PUL-96 split the 7 in three pools on the same user: 4 for customer requests (this one), 2 for the in-process jobs
	// no request waits on (CLICKHOUSE_JOBS_MAX_OPEN_CONNS: the rollup, page_daily and Journeys writers, the hourly
	// checks) and 1 for Cerberus (CLICKHOUSE_CERBERUS_MAX_OPEN_CONNS). A job can no longer hold a connection a
	// customer's read waits for, and Cerberus's delayed queue, which drops an event it could not read for 30 minutes,
	// can no longer be starved by writers holding the jobs pool. A function that serves both a customer and a job (the
	// dashboard engine, which the warmer and the report schedules also build through) stays on this one.
	// ⚠️ Replicas x (the three pools) must stay at or under 16: raise the profile's cap before adding a pod or raising
	// any. A rolling deploy runs a third pod for a moment (maxSurge 1).
	clickHouseMaxOpenConns := getEnvInt("CLICKHOUSE_MAX_OPEN_CONNS", 4)
	clickHouseMaxIdleConns := getEnvInt("CLICKHOUSE_MAX_IDLE_CONNS", 4)
	clickHouseJobsMaxOpenConns := getEnvInt("CLICKHOUSE_JOBS_MAX_OPEN_CONNS", 2)
	clickHouseCerberusMaxOpenConns := getEnvInt("CLICKHOUSE_CERBERUS_MAX_OPEN_CONNS", 1)
	clickHouseConnMaxLifetime := getEnvDuration("CLICKHOUSE_CONN_MAX_LIFETIME", 30*time.Minute)
	clickHouseDialTimeout := getEnvDuration("CLICKHOUSE_DIAL_TIMEOUT", 5*time.Second)
	clickHouseMaxQueryThreads := getEnvInt("CLICKHOUSE_MAX_QUERY_THREADS", 2)
	clickHouseMaxQueryMemoryBytes := getEnvInt("CLICKHOUSE_MAX_QUERY_MEMORY_BYTES", 1<<30)
	clickHouseWriterUsername := getEnv("CLICKHOUSE_WRITER_USERNAME", "")
	clickHouseWriterPassword := getEnv("CLICKHOUSE_WRITER_PASSWORD", "")
	clickHouseIngestUsername := getEnv("CLICKHOUSE_INGEST_USERNAME", "")
	clickHouseIngestPassword := getEnv("CLICKHOUSE_INGEST_PASSWORD", "")
	clickHouseDaystateUsername := getEnv("CLICKHOUSE_DAYSTATE_USERNAME", "")
	clickHouseDaystatePassword := getEnv("CLICKHOUSE_DAYSTATE_PASSWORD", "")
	importMirrorRaw := getEnv("CH_IMPORT_MIRROR", editionDefault("off", "on"))

	// * PULSE-260 — the day-state read path's own kill switch, strict-parsed like
	// * dashboardEngineRaw above, and DAYSTATE_OPEN_DAY's boolean twin. The Community Edition defaults both to
	// * production's "on": its server builds the per-day state itself (startDayState).
	dashboardCHDaystateRaw := getEnv("DASHBOARD_CH_DAYSTATE", editionDefault("off", "on"))
	daystateOpenDayRaw := getEnv("DAYSTATE_OPEN_DAY", editionDefault("off", "on"))

	// * PULSE-236 gate fixer — eligibility (range) and live concurrency. (Its raw-only half,
	// * DASHBOARD_CH_RAW_ONLY, gated the engine away from days the Postgres per-card path served
	// * from an HLL rollup; it went with the dashboard rollups, PUL-17 Phase 2, and the variable is
	// * no longer read.)
	// * The Community Edition's default is production's 745 h (a 30-day view, read raw); longer ranges read the
	// * per-day state its server builds.
	dashboardCHMaxRange := getEnvDuration("DASHBOARD_CH_MAX_RANGE", editionDuration(25*time.Hour, 745*time.Hour))
	dashboardCHFilteredMaxScanRows := getEnvInt("DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS", 10_000_000)
	// * PULSE-282 Track A F4 review blocker: OFF by default (the rollout ruling's own "every new
	// * flag OFF first" — see the field's own doc comment on DashboardCHSharedBuildEnabled above).
	dashboardCHSharedBuildEnabledRaw := getEnv("DASHBOARD_CH_SHARED_BUILD_ENABLED", "false")
	clickHouseLiveConcurrency := getEnvInt("CLICKHOUSE_LIVE_CONCURRENCY", 2)
	// * PUL-16: 5s, was 500ms. With no Postgres fallback a build that finds no free live slot within
	// * this wait fails as "busy"; measured 09-10-2026 (24 h) every acquired slot came within 1 s and
	// * the 145 busy fallbacks were bursts against the old 500 ms ceiling.
	dashboardCHQueueWait := getEnvDuration("DASHBOARD_CH_QUEUE_WAIT", 5*time.Second)

	// * PULSE-254 — the row-count guard. Resolved below (resolveDashboardCHMaxRows), once
	// * clickHouseMaxQueryMemoryBytes itself has passed its own FATAL check, so the derivation
	// * never runs against a value Load() was about to reject anyway.
	dashboardCHMaxRowsRaw := getEnvInt("DASHBOARD_CH_MAX_ROWS", 0)

	// * PULSE-236 Track F1 — the ClickHouse read router's global kill switch, strict-raw-read
	// * like rollupWriterEnabledRaw above: default "on" (every per-surface flag still defaults
	// * to off on its own, so this default changes nothing by itself), and anything other than
	// * "on"/"off" must FATAL rather than silently mean either one.
	chReadsRaw := getEnv("CH_READS", "on")

	cfg := &Config{
		Port:                    getEnv("PORT", "8082"),
		Env:                     getEnv("ENV", "development"),
		JWTSecret:               getEnv("JWT_SECRET", randomDevSecret()),
		CORSOrigin:              getEnv("CORS_ORIGIN", "http://localhost:3000,https://pulse.ciphera.net"),
		RateLimitRequestsPerMin: rateLimit,
		CaptchaServiceURL:       getEnv("CAPTCHA_SERVICE_URL", "http://localhost:8083/api/v1"),
		RedisURL:                getEnv("REDIS_URL", "redis://localhost:6379/0"),
		RealtimeStreamOrigins:   getEnv("REALTIME_STREAM_ORIGINS", ""),
		FrontendURL:             getEnv("FRONTEND_URL", "http://localhost:3000"),
		InternalSecretWarden:    getEnv("INTERNAL_SECRET_WARDEN", ""),
		IdentityHashSecret:      getEnv("IDENTITY_HASH_SECRET", ""),
		InternalSecretID:        getEnv("INTERNAL_SECRET_ID", ""),
		InternalSecretDittofeed: getEnv("INTERNAL_SECRET_DITTOFEED", ""),
		SpoolStorageHost:        getEnv("SPOOL_STORAGE_HOST", ""),
		SpoolStorageZone:        getEnv("SPOOL_STORAGE_ZONE", ""),
		SpoolStoragePassword:    getEnv("SPOOL_STORAGE_PASSWORD", ""),
		SpoolSigningKey:         getEnv("SPOOL_SIGNING_KEY", ""),
		IrisURL:                 getEnv("IRIS_URL", ""),
		IrisInternalSecret:      getEnv("IRIS_INTERNAL_SECRET", ""),
		DittofeedURL:            getEnv("DITTOFEED_URL", ""),
		DittofeedWriteKey:       getEnv("DITTOFEED_WRITE_KEY", ""),
		DittofeedAdminKey:       getEnv("DITTOFEED_ADMIN_KEY", ""),
		DittofeedWorkspaceID:    getEnv("DITTOFEED_WORKSPACE_ID", ""),
		InfomaniakAIToken:       getEnv("INFOMANIAK_AI_TOKEN", ""),
		InfomaniakAIProductID:   getEnv("INFOMANIAK_AI_PRODUCT_ID", ""),
		BarryModel:              getEnv("BARRY_MODEL", "moonshotai/Kimi-K2.6"),
		BarryFallbackModel:      getEnv("BARRY_FALLBACK_MODEL", "Qwen/Qwen3.5-397B-A17B-FP8"),
		BarryEvalModels:         splitList(getEnv("BARRY_EVAL_MODELS", "")),
		StaanAPIKey:             strings.TrimSpace(getEnv("STAAN_API_KEY", "")),
		CipheraIDURL:            getEnv("CIPHERA_ID_URL", "http://id-backend.internal.invalid"),
		IdentityReadSecret:      getEnv("IDENTITY_READ_PULSE_SECRET", ""),
		ReauthConsumeSecret:     getEnv("REAUTH_CONSUME_PULSE_SECRET", ""),
		InactivityEraseSecret:   getEnv("INACTIVITY_ERASE_PULSE_SECRET", ""),
		HMACKey:                 getEnv("HMAC_KEY", ""),
		EnableDebugLog:          getEnv("ENABLE_DEBUG_LOG", "") == "true" || getEnv("ENABLE_DEBUG_LOG", "") == "1",

		PulseAppURL:                   getEnv("PULSE_APP_URL", "https://pulse.ciphera.net"),
		MollieWebhookBaseURL:          strings.TrimRight(getEnv("MOLLIE_WEBHOOK_BASE_URL", ""), "/"),
		MollieAPIKey:                  getEnv("MOLLIE_API_KEY", ""),
		MollieOrgToken:                getEnv("MOLLIE_ORG_TOKEN", ""),
		OdooMollieJournalCode:         getEnv("ODOO_MOLLIE_JOURNAL_CODE", "MOL1"),
		VATOSSDestinationRates:        getEnv("VAT_OSS_DESTINATION_RATES", "") == "true" || getEnv("VAT_OSS_DESTINATION_RATES", "") == "1",
		BillingDunningDays:            getEnvInt("BILLING_DUNNING_DAYS", 14),
		OdooURL:                       getEnv("ODOO_URL", ""),
		OdooDB:                        getEnv("ODOO_DB", ""),
		OdooAPIKey:                    getEnv("ODOO_API_KEY", ""),
		OdooUID:                       getEnvInt("ODOO_UID", 2),
		SOSInvoicesEndpoint:           getEnv("SOS_INVOICES_ENDPOINT", "https://sos-ch-dk-2.exo.io"),
		SOSInvoicesAccessKey:          getEnv("SOS_INVOICES_ACCESS_KEY", ""),
		SOSInvoicesSecretKey:          getEnv("SOS_INVOICES_SECRET_KEY", ""),
		SOSInvoicesBucket:             getEnv("SOS_INVOICES_BUCKET", ""),
		SOSInvoicesRegion:             getEnv("SOS_INVOICES_REGION", "ch-dk-2"),
		TestTrafficDomains:            getEnv("TEST_TRAFFIC_DOMAINS", ""),
		InstallHealthAlerts:           getEnv("INSTALL_HEALTH_ALERTS", "") == "true" || getEnv("INSTALL_HEALTH_ALERTS", "") == "1",
		InstallSilentNotifyNotBefore:  getEnv("INSTALL_SILENT_NOTIFY_NOT_BEFORE", ""),
		PageDecayWatchNotBefore:       getEnv("PAGE_DECAY_WATCH_NOT_BEFORE", ""),
		AnalystWatchNotBefore:         getEnv("ANALYST_WATCH_NOT_BEFORE", ""),
		RejectedEventsNotifyNotBefore: getEnv("REJECTED_EVENTS_NOTIFY_NOT_BEFORE", ""),
		WeeklySummaryNotBefore:        getEnv("WEEKLY_SUMMARY_NOT_BEFORE", ""),
		MonthlySummaryNotBefore:       getEnv("MONTHLY_SUMMARY_NOT_BEFORE", ""),
		YearlySummaryNotBefore:        getEnv("YEARLY_SUMMARY_NOT_BEFORE", ""),
		DailySummaryNotBefore:         getEnv("DAILY_SUMMARY_NOT_BEFORE", ""),
		SiteMomentsNotBefore:          getEnv("SITE_MOMENTS_NOT_BEFORE", ""),
		PerformanceReportNotBefore:    getEnv("PERFORMANCE_REPORT_NOT_BEFORE", ""),

		LifecycleNudgeAfterDays:           getEnvInt("LIFECYCLE_NUDGE_AFTER_DAYS", 3),
		LifecycleNudgeWindowDays:          getEnvInt("LIFECYCLE_NUDGE_WINDOW_DAYS", 4),
		LifecycleNudgeStep2AfterDays:      getEnvInt("LIFECYCLE_NUDGE_STEP2_AFTER_DAYS", 0),
		LifecycleNudgeNotBefore:           getEnv("LIFECYCLE_NUDGE_NOT_BEFORE", ""),
		LifecycleNudgeExcludedOwnerIDs:    getEnv("LIFECYCLE_NUDGE_EXCLUDED_OWNER_IDS", ""),
		LifecycleFirstDataWindowDays:      getEnvInt("LIFECYCLE_FIRST_DATA_WINDOW_DAYS", 2),
		LifecycleFirstDataNotBefore:       getEnv("LIFECYCLE_FIRST_DATA_NOT_BEFORE", ""),
		LifecycleInstallStalledAfterHours: getEnvInt("LIFECYCLE_INSTALL_STALLED_AFTER_HOURS", 48), // production: 24 (Infra manifest)
		LifecycleInstallNoteAfterDays:     getEnvInt("LIFECYCLE_INSTALL_NOTE_AFTER_DAYS", 7),      // production: 4 (Infra manifest)
		LifecycleInstallFinalAfterDays:    getEnvInt("LIFECYCLE_INSTALL_FINAL_AFTER_DAYS", 14),
		LifecycleInstallLiveAfterDays:     getEnvInt("LIFECYCLE_INSTALL_LIVE_AFTER_DAYS", 30),
		LifecycleInstallLastAfterDays:     getEnvInt("LIFECYCLE_INSTALL_LAST_AFTER_DAYS", 60),
		LifecycleInstallStalledNotBefore:  getEnv("LIFECYCLE_INSTALL_STALLED_NOT_BEFORE", ""),
		LifecycleDormantAfterDays:         getEnvInt("LIFECYCLE_DORMANT_AFTER_DAYS", 60),
		LifecycleDormantNotBefore:         getEnv("LIFECYCLE_DORMANT_NOT_BEFORE", ""),
		AlertEmails:                       getEnv("ALERT_EMAILS", ""),
		AlertFromAddress:                  getEnv("ALERT_FROM_ADDRESS", ""),
		GeoIPDBPath:                       getEnv("GEOIP_DB_PATH", "./GeoLite2-City.mmdb"),

		GoogleClientID:     getEnv("GOOGLE_CLIENT_ID", ""),
		GoogleClientSecret: getEnv("GOOGLE_CLIENT_SECRET", ""),

		GA4GoogleClientID:     getEnv("GA4_GOOGLE_CLIENT_ID", ""),
		GA4GoogleClientSecret: getEnv("GA4_GOOGLE_CLIENT_SECRET", ""),
		EncryptionKey:         getEnv("ENCRYPTION_KEY", ""),

		LighthouseRunnerURL:   getEnv("LIGHTHOUSE_RUNNER_URL", ""),
		UnleashURL:            getEnv("UNLEASH_URL", ""),
		UnleashAPIToken:       getEnv("UNLEASH_API_TOKEN", ""),
		MCPPublicBaseURL:      strings.TrimRight(getEnv("MCP_PUBLIC_BASE_URL", ""), "/"),
		LighthouseRunnerToken: getEnv("LIGHTHOUSE_RUNNER_TOKEN", ""),
		ScanRunnerURL:         getEnv("SCAN_RUNNER_URL", ""),
		ScanRunnerToken:       getEnv("SCAN_RUNNER_TOKEN", ""),
		PictureRunnerURL:      getEnv("PICTURE_RUNNER_URL", ""),
		PictureRunnerToken:    getEnv("PICTURE_RUNNER_TOKEN", ""),
		SiteLookupOrigins:     getEnv("SITE_LOOKUP_ORIGINS", "https://id.ciphera.net"),
		WhatsNewFeedURL:       getEnv("WHATS_NEW_FEED_URL", "https://docs.ciphera.net/changelog/feed/pulse.json"),

		// * The uptime workers' tokens file (see the field).
		UptimeWorkerTokensFile: getEnv("UPTIME_WORKER_TOKENS_FILE", ""),

		// * Default "true": unset means ON. Only an explicit "false" or "0" turns it off —
		// * see the field comment for why that is load-bearing here.

		RelayURL:        getEnv("RELAY_URL", ""),     // legacy env var name
		RelayAPIKey:     getEnv("RELAY_API_KEY", ""), // legacy env var name
		RelayHMACSecret: getEnv("RELAY_HMAC_SECRET", ""),

		ContactRecipient: getEnv("CONTACT_RECIPIENT", "hello@ciphera.net"),

		QuarantineRetentionMonths: getEnvInt("QUARANTINE_RETENTION_MONTHS", 3),
		APIKeyUsageRetentionDays:  getEnvInt("API_KEY_USAGE_RETENTION_DAYS", 90),
		UptimeCheckRetentionDays:  getEnvInt("UPTIME_CHECK_RETENTION_DAYS", 90),
		CELatestVersion:           getEnv("CE_LATEST_VERSION", ""),
		CELatestSecurity:          getEnv("CE_LATEST_SECURITY", "") == "true",
		CEReleaseURL:              getEnv("CE_RELEASE_URL", ""),
		IngestDropRetentionDays:   getEnvInt("INGEST_DROP_RETENTION_DAYS", 90),
		IngestDropFlushInterval:   time.Duration(getEnvInt("INGEST_DROP_FLUSH_SECONDS", 30)) * time.Second,
	}

	// * Strict parse for the rollup writer's kill switch — see
	// * RollupWriterEnabled's own doc comment for why this is strict where
	// * every other *_ENABLED flag above is loose.
	switch rollupWriterEnabledRaw {
	case "true":
		cfg.RollupWriterEnabled = true
	case "false":
		cfg.RollupWriterEnabled = false
	default:
		return nil, fmt.Errorf(
			"FATAL: ROLLUP_WRITER_ENABLED must be exactly %q or %q, got %q",
			"true", "false", rollupWriterEnabledRaw)
	}

	// * Strict parse for the Today single-pass kill switch (PULSE-224) — same discipline as
	// * ROLLUP_WRITER_ENABLED above, three valid values instead of two.
	switch todaySinglePassRaw {
	case "on", "off", "shadow":
		cfg.TodaySinglePass = todaySinglePassRaw
	default:
		return nil, fmt.Errorf(
			"FATAL: TODAY_SINGLE_PASS must be exactly %q, %q or %q, got %q",
			"on", "off", "shadow", todaySinglePassRaw)
	}
	if !todaySinglePassWorkMemPattern.MatchString(todaySinglePassWorkMem) {
		return nil, fmt.Errorf(
			"FATAL: TODAY_SINGLE_PASS_WORK_MEM must match %s, got %q",
			todaySinglePassWorkMemPattern.String(), todaySinglePassWorkMem)
	}
	// * Must stay strictly under Postgres' max_standby_streaming_delay (30s): a timeout at or
	// * above it would let the statement outlive the standby's own patience, which cancels it
	// * with a recovery conflict instead of this context ever getting the chance to. Must also be
	// * strictly positive — <= 0 is not "no timeout", it is every call failing at the first
	// * context check.
	if todaySinglePassTimeout <= 0 || todaySinglePassTimeout >= 30*time.Second {
		return nil, fmt.Errorf(
			"FATAL: TODAY_SINGLE_PASS_TIMEOUT must be > 0 and < 30s (max_standby_streaming_delay), got %s",
			todaySinglePassTimeout)
	}
	cfg.TodaySinglePassWorkMem = todaySinglePassWorkMem
	cfg.TodaySinglePassConcurrency = todaySinglePassConcurrency
	cfg.TodaySinglePassTimeout = todaySinglePassTimeout
	cfg.TodaySinglePassStatements = todaySinglePassStatements
	cfg.TodaySinglePassShadowSample = todaySinglePassShadowSample

	// * Strict parse for the ClickHouse dashboard engine's kill switch (PULSE-236) — same
	// * discipline as TODAY_SINGLE_PASS above.
	switch dashboardEngineRaw {
	case "postgres", "shadow", "clickhouse":
		cfg.DashboardEngine = dashboardEngineRaw
	default:
		return nil, fmt.Errorf(
			"FATAL: DASHBOARD_ENGINE must be exactly %q, %q or %q, got %q",
			"postgres", "shadow", "clickhouse", dashboardEngineRaw)
	}
	// * A kill switch with nothing to switch to is a startup bug: "shadow" and "clickhouse" both
	// * need a live ClickHouse to reach, so either one set without CLICKHOUSE_ADDR fails Load()
	// * outright rather than falling back to Postgres silently forever at runtime.
	if cfg.DashboardEngine != "postgres" && clickHouseAddr == "" {
		return nil, fmt.Errorf(
			"FATAL: DASHBOARD_ENGINE=%q requires CLICKHOUSE_ADDR to be set", cfg.DashboardEngine)
	}

	// * PULSE-260 — same strict-parse and "nothing to switch to" discipline as DASHBOARD_ENGINE
	// * immediately above, independently: a site can run DASHBOARD_ENGINE=postgres (Today stays
	// * per-card) with DASHBOARD_CH_DAYSTATE=on (multi-day reads the day-state merge), so this
	// * flag's own CLICKHOUSE_ADDR requirement is checked on its own, never inferred from the
	// * other flag's value.
	switch dashboardCHDaystateRaw {
	case "off", "shadow", "on":
		cfg.DashboardCHDaystate = dashboardCHDaystateRaw
	default:
		return nil, fmt.Errorf(
			"FATAL: DASHBOARD_CH_DAYSTATE must be exactly %q, %q or %q, got %q",
			"off", "shadow", "on", dashboardCHDaystateRaw)
	}
	if cfg.DashboardCHDaystate != "off" && clickHouseAddr == "" {
		return nil, fmt.Errorf(
			"FATAL: DASHBOARD_CH_DAYSTATE=%q requires CLICKHOUSE_ADDR to be set", cfg.DashboardCHDaystate)
	}
	switch daystateOpenDayRaw {
	case "on":
		cfg.DaystateOpenDay = true
	case "off":
		cfg.DaystateOpenDay = false
	default:
		return nil, fmt.Errorf(
			"FATAL: DAYSTATE_OPEN_DAY must be exactly %q or %q, got %q",
			"on", "off", daystateOpenDayRaw)
	}

	// * DASHBOARD_CH_TIMEOUT must be > 0 and <= 60s — the pulse_dashboard profile's own
	// * `max_execution_time` constraint (clickHouseMaxExecutionTimeConstraint's own doc comment).
	// * A value at or past it would leave chdash.Client's own per-request clamp as the ONLY thing
	// * standing between the operator's intent and SETTING_CONSTRAINT_VIOLATION on every single
	// * ClickHouse-engine query — this FATAL is the fail-at-boot half of that guarantee.
	if dashboardCHTimeout <= 0 || dashboardCHTimeout > clickHouseMaxExecutionTimeConstraint {
		return nil, fmt.Errorf(
			"FATAL: DASHBOARD_CH_TIMEOUT must be > 0 and <= %s (the ClickHouse pulse_dashboard profile's max_execution_time constraint), got %s",
			clickHouseMaxExecutionTimeConstraint, dashboardCHTimeout)
	}
	// * CLICKHOUSE_MAX_QUERY_THREADS must be 1..4 — the profile's own `max_threads` constraint.
	// * Zero/negative is not "use the server default" here (unlike the memory setting below):
	// * max_threads is sent on EVERY statement regardless (chdash.withQuerySettings), so an
	// * out-of-range value is simply a typo'd config, not a meaningful "off".
	if clickHouseMaxQueryThreads < 1 || clickHouseMaxQueryThreads > clickHouseMaxQueryThreadsConstraint {
		return nil, fmt.Errorf(
			"FATAL: CLICKHOUSE_MAX_QUERY_THREADS must be between 1 and %d (the ClickHouse pulse_dashboard profile's max_threads constraint), got %d",
			clickHouseMaxQueryThreadsConstraint, clickHouseMaxQueryThreads)
	}
	// * CLICKHOUSE_MAX_QUERY_MEMORY_BYTES: zero stays allowed ("use the server default" —
	// * ClickHouseMaxQueryMemoryBytes's own struct doc comment); only a POSITIVE value above the
	// * profile's own `max_memory_usage` constraint is rejected — the profile also makes
	// * `max_memory_usage_for_user` itself READONLY, so there is no larger per-query knob to
	// * widen into even if an operator wanted to.
	if clickHouseMaxQueryMemoryBytes < 0 || clickHouseMaxQueryMemoryBytes > clickHouseMaxQueryMemoryBytesConstraint {
		return nil, fmt.Errorf(
			"FATAL: CLICKHOUSE_MAX_QUERY_MEMORY_BYTES must be between 0 and %d (the ClickHouse pulse_dashboard profile's max_memory_usage constraint), got %d",
			clickHouseMaxQueryMemoryBytesConstraint, clickHouseMaxQueryMemoryBytes)
	}
	cfg.DashboardEngineSites = dashboardEngineSites
	cfg.DashboardShadowSample = dashboardShadowSample
	cfg.DashboardCHTimeout = dashboardCHTimeout
	cfg.DashboardCHWatermarkBudget = dashboardCHWatermarkBudget
	cfg.DashboardCHWatermarkTolerance = dashboardCHWatermarkTolerance
	cfg.ClickHouseAddr = clickHouseAddr
	cfg.ClickHouseDaystateUsername = clickHouseDaystateUsername
	cfg.ClickHouseDaystatePassword = clickHouseDaystatePassword
	cfg.ClickHouseDatabase = clickHouseDatabase
	cfg.ClickHouseUsername = clickHouseUsername
	cfg.ClickHousePassword = clickHousePassword
	cfg.ClickHouseMaxOpenConns = clickHouseMaxOpenConns
	cfg.ClickHouseMaxIdleConns = clickHouseMaxIdleConns
	cfg.ClickHouseJobsMaxOpenConns = clickHouseJobsMaxOpenConns
	cfg.ClickHouseCerberusMaxOpenConns = clickHouseCerberusMaxOpenConns
	// * database/sql reads a pool size of 0 or less as "no limit": the one thing these bounds exist to prevent.
	if clickHouseMaxOpenConns < 1 || clickHouseJobsMaxOpenConns < 1 || clickHouseCerberusMaxOpenConns < 1 {
		return nil, fmt.Errorf("CLICKHOUSE_MAX_OPEN_CONNS (%d), CLICKHOUSE_JOBS_MAX_OPEN_CONNS (%d) and CLICKHOUSE_CERBERUS_MAX_OPEN_CONNS (%d) must each be at least 1: database/sql reads 0 as no limit",
			clickHouseMaxOpenConns, clickHouseJobsMaxOpenConns, clickHouseCerberusMaxOpenConns)
	}
	cfg.ClickHouseConnMaxLifetime = clickHouseConnMaxLifetime
	cfg.ClickHouseDialTimeout = clickHouseDialTimeout
	// * PUL-17: the writer identity is both-or-neither, and needs the server it writes to.
	if (clickHouseWriterUsername == "") != (clickHouseWriterPassword == "") {
		return nil, fmt.Errorf(
			"FATAL: CLICKHOUSE_WRITER_USERNAME and CLICKHOUSE_WRITER_PASSWORD must be set together (got only one)")
	}
	if clickHouseWriterUsername != "" && clickHouseAddr == "" {
		return nil, fmt.Errorf("FATAL: CLICKHOUSE_WRITER_USERNAME requires CLICKHOUSE_ADDR to be set")
	}
	// * The Community Edition runs on one ClickHouse login: unset, the writer pair is CLICKHOUSE_USERNAME's
	// * (community.go, oneClickHouseLogin). After the checks above, which are about what the operator set.
	clickHouseWriterUsername, clickHouseWriterPassword = oneClickHouseLogin(clickHouseWriterUsername,
		clickHouseWriterPassword, clickHouseUsername, clickHousePassword)
	cfg.ClickHouseWriterUsername = clickHouseWriterUsername
	cfg.ClickHouseWriterPassword = clickHouseWriterPassword
	// * The ingest identity: the same both-or-neither and CLICKHOUSE_ADDR rules as the writer pair.
	// * Which flags need it is cmd/server's boot rule (ingestIdentityBootError), not a Load() check.
	if (clickHouseDaystateUsername == "") != (clickHouseDaystatePassword == "") {
		return nil, fmt.Errorf(
			"FATAL: CLICKHOUSE_DAYSTATE_USERNAME and CLICKHOUSE_DAYSTATE_PASSWORD must be set together (got only one)")
	}
	if (clickHouseIngestUsername == "") != (clickHouseIngestPassword == "") {
		return nil, fmt.Errorf(
			"FATAL: CLICKHOUSE_INGEST_USERNAME and CLICKHOUSE_INGEST_PASSWORD must be set together (got only one)")
	}
	if clickHouseIngestUsername != "" && clickHouseAddr == "" {
		return nil, fmt.Errorf("FATAL: CLICKHOUSE_INGEST_USERNAME requires CLICKHOUSE_ADDR to be set")
	}
	clickHouseIngestUsername, clickHouseIngestPassword = oneClickHouseLogin(clickHouseIngestUsername,
		clickHouseIngestPassword, clickHouseUsername, clickHousePassword)
	cfg.ClickHouseIngestUsername = clickHouseIngestUsername
	cfg.ClickHouseIngestPassword = clickHouseIngestPassword
	ingestShadow, ingestShadowErr := ParseIngestShadow(os.Getenv("INGEST_SHADOW"))
	if ingestShadowErr != nil {
		return nil, ingestShadowErr
	}
	cfg.IngestShadow = ingestShadow
	demoSiteGenerator, demoSiteGeneratorErr := ParseDemoSiteGenerator(os.Getenv("DEMO_SITE_GENERATOR"))
	if demoSiteGeneratorErr != nil {
		return nil, demoSiteGeneratorErr
	}
	cfg.DemoSiteGenerator = demoSiteGenerator
	// * PUL-17: strict, like every other mode flag here; the mirror writes as the writer identity.
	switch importMirrorRaw {
	case "off":
	case "on":
		if clickHouseWriterUsername == "" {
			return nil, fmt.Errorf("FATAL: CH_IMPORT_MIRROR=on requires CLICKHOUSE_WRITER_USERNAME (the mirror writes pulse_imported.* as pulse-backend's ClickHouse writer)")
		}
		cfg.ImportMirror = true
	default:
		return nil, fmt.Errorf("FATAL: CH_IMPORT_MIRROR must be exactly \"off\" or \"on\", got %q", importMirrorRaw)
	}
	ingestDriftSince, ingestDriftSinceErr := ParseIngestDriftSince(os.Getenv("INGEST_DRIFT_SINCE"))
	if ingestDriftSinceErr != nil {
		return nil, ingestDriftSinceErr
	}
	cfg.IngestDriftSince = ingestDriftSince
	ingestEngagement, ingestEngagementErr := ParseIngestEngagement(os.Getenv("INGEST_ENGAGEMENT"))
	if ingestEngagementErr != nil {
		return nil, ingestEngagementErr
	}
	cfg.IngestEngagement = ingestEngagement
	chEngagementRead, chEngagementReadErr := chevents.ParseMode(os.Getenv(chevents.EnvVar))
	if chEngagementReadErr != nil {
		return nil, fmt.Errorf("FATAL: %w", chEngagementReadErr)
	}
	cfg.CHEngagementRead = chEngagementRead
	ingestTarget, ingestTargetErr := ParseIngestTarget(os.Getenv("INGEST_TARGET"))
	if ingestTargetErr != nil {
		return nil, ingestTargetErr
	}
	cfg.IngestTarget = ingestTarget
	if cfg.IngestTarget == IngestTargetClickHouse && clickHouseWriterUsername == "" {
		return nil, fmt.Errorf("FATAL: INGEST_TARGET=clickhouse requires CLICKHOUSE_WRITER_USERNAME (the identity page-rule rewrites, deletions, site resets and quarantine restores act on pulse.events as)")
	}
	if err := ApplyIngestCut(cfg, os.Getenv("INGEST_ENGAGEMENT"), os.Getenv(chevents.EnvVar)); err != nil {
		return nil, err
	}
	cfg.ClickHouseMaxQueryThreads = clickHouseMaxQueryThreads
	cfg.ClickHouseMaxQueryMemoryBytes = clickHouseMaxQueryMemoryBytes
	cfg.DashboardCHMaxRange = dashboardCHMaxRange
	cfg.DashboardCHFilteredMaxScanRows = dashboardCHFilteredMaxScanRows
	switch dashboardCHSharedBuildEnabledRaw {
	case "true":
		cfg.DashboardCHSharedBuildEnabled = true
	case "false":
		cfg.DashboardCHSharedBuildEnabled = false
	default:
		return nil, fmt.Errorf(
			"FATAL: DASHBOARD_CH_SHARED_BUILD_ENABLED must be exactly %q or %q, got %q",
			"true", "false", dashboardCHSharedBuildEnabledRaw)
	}
	cfg.ClickHouseLiveConcurrency = clickHouseLiveConcurrency
	cfg.DashboardCHQueueWait = dashboardCHQueueWait
	cfg.DashboardCHMaxRows = resolveDashboardCHMaxRows(dashboardCHMaxRowsRaw, clickHouseMaxQueryMemoryBytes)
	chReadsEnabled, err := ParseCHReads(chReadsRaw)
	if err != nil {
		return nil, err
	}
	cfg.CHReadsEnabled = chReadsEnabled
	cfg.CHReadShadowSample = getEnvFloat("CH_READ_SHADOW_SAMPLE", 1.0)
	monitoringDefaultMode, err := ParseMonitoringDefaultMode(os.Getenv("MONITORING_DEFAULT_MODE"))
	if err != nil {
		return nil, err
	}
	cfg.MonitoringDefaultMode = monitoringDefaultMode
	performanceReportMode, err := ParsePerformanceReportMode(os.Getenv("PERFORMANCE_REPORT_MODE"))
	if err != nil {
		return nil, err
	}
	cfg.PerformanceReportMode = performanceReportMode

	if err := applyDatabaseFields(cfg); err != nil {
		return nil, err
	}

	// * The Community Edition's settings, before anything below reads the addresses it fills in (community.go).
	if err := applyCommunity(cfg); err != nil {
		return nil, err
	}

	if err := applySessionVerification(cfg); err != nil {
		return nil, err
	}

	// * Security check — require explicit HMAC_KEY in any non-dev environment.
	// * Without it privacy.HashIdentifier silently falls back to plain SHA-256, which
	// * is rainbow-table reversible across the whole IPv4 space. That turns the
	// * "identifiers are pseudonymized" claim into a false one with no signal at all:
	// * the service starts, serves traffic, and stores reversible digests. A missing
	// * key must stop the process, not produce a log line nobody reads.
	if cfg.Env != "development" && cfg.HMACKey == "" {
		return nil, fmt.Errorf("FATAL: HMAC_KEY environment variable is required in %s environment "+
			"(without it identifiers are hashed with plain SHA-256, which is reversible)", cfg.Env)
	}

	// 🔴 The MCP resource's public origin is IDENTITY, not a convenience: it names
	// the resource and, from M3, the OAuth issuer, which clients compare byte for
	// byte on every response forever. A default would let a staging pod that
	// forgot the variable claim production's identity, so there is none outside
	// development. The MCP surface is always mounted (its kill switch stops it at
	// runtime, it does not unmount it), so this is checked unconditionally: a pod
	// without the variable does not boot.
	if cfg.MCPPublicBaseURL == "" && cfg.Env == "development" {
		cfg.MCPPublicBaseURL = "http://localhost:" + cfg.Port
	}
	if err := validateMCPPublicBaseURL(cfg.MCPPublicBaseURL, cfg.Env); err != nil {
		return nil, fmt.Errorf("FATAL: MCP_PUBLIC_BASE_URL is unusable: %w", err)
	}

	// * The Mollie webhook base is optional (empty falls back to PULSE_APP_URL, which is how
	// * production runs), but a value is put in front of a path and handed to Mollie, which
	// * stores it on every payment and subscription it creates. One that is not a bare origin
	// * would be stored as a callback nothing answers, and nothing would say so until a payment
	// * never settled.
	if cfg.MollieWebhookBaseURL != "" {
		if err := validateBareOrigin(cfg.MollieWebhookBaseURL, cfg.Env); err != nil {
			return nil, fmt.Errorf("FATAL: MOLLIE_WEBHOOK_BASE_URL is unusable: %w", err)
		}
	}

	// 🔴 A live import's credential is sealed under ENCRYPTION_KEY. The import routes and worker are
	// always on now (their kill switch stops them at runtime, it does not unmount them), so in
	// production and staging a pod without a usable key does not boot: every import would fail
	// reconnect_required the moment it ran, a misconfiguration that must stop the boot and not
	// surface as customer failures. Elsewhere (development, tools such as the migrate init
	// container, which runs with ENV unset) Load succeeds and the server leaves analytics import
	// unavailable with a warning (ImportKeyUsable).
	if (cfg.Env == "production" || cfg.Env == "staging") && !cfg.ImportKeyUsable() {
		return nil, fmt.Errorf("FATAL: ENCRYPTION_KEY must be a 32-byte key in %s environment "+
			"(analytics import seals every connected source's credential under it)", cfg.Env)
	}
	// 🔴 GA4's connect IS a Google OAuth round trip: on without the client, the first customer to
	// try would meet a 503 — a misconfiguration that must stop the boot instead.
	// * GA4's own client only: Search Console's is never a fallback.
	if edition.IsCloud() && (cfg.Env == "production" || cfg.Env == "staging") && !cfg.GA4ClientConfigured() {
		return nil, fmt.Errorf("FATAL: GA4_GOOGLE_CLIENT_ID and GA4_GOOGLE_CLIENT_SECRET must be set in %s environment "+
			"(the GA4 import's own Google client; its routes are a beta in Unleash, ga4-import)", cfg.Env)
	}

	// 🔴 R1's boot contract (spec §3.2 item 4): the notification pipeline does
	// not get the LIGHTHOUSE_RUNNER_URL silent-off failure mode. Half a
	// credential pair is always a misconfiguration; in production the pair is
	// REQUIRED outright — a pulse that cannot produce notifications must not
	// boot looking healthy.
	if (cfg.IrisURL == "") != (cfg.IrisInternalSecret == "") {
		return nil, fmt.Errorf("IRIS_URL and IRIS_INTERNAL_SECRET must be set together (got url=%t secret=%t)",
			cfg.IrisURL != "", cfg.IrisInternalSecret != "")
	}
	// * The lifecycle feed: half a Dittofeed configuration is a misconfiguration, never a quiet "off". The write
	// * key without the admin key would feed Dittofeed and never erase a deleted workspace from it.
	// * Barry: a token without its product (or the reverse) is a misconfiguration, never a quiet "off".
	if set := countSet(cfg.InfomaniakAIToken, cfg.InfomaniakAIProductID); set == 1 {
		return nil, fmt.Errorf("INFOMANIAK_AI_TOKEN and INFOMANIAK_AI_PRODUCT_ID must be set together")
	}
	if set := countSet(cfg.DittofeedURL, cfg.DittofeedWriteKey, cfg.DittofeedAdminKey, cfg.DittofeedWorkspaceID); set != 0 && set != 4 {
		return nil, fmt.Errorf("DITTOFEED_URL, DITTOFEED_WRITE_KEY, DITTOFEED_ADMIN_KEY and DITTOFEED_WORKSPACE_ID must be set together (%d of 4 set)", set)
	}
	if edition.IsCloud() && (cfg.Env == "production" || cfg.Env == "staging") && cfg.IrisURL == "" {
		return nil, fmt.Errorf("IRIS_URL/IRIS_INTERNAL_SECRET are required in %s from release R1 — the notification pipeline produces to Iris", cfg.Env)
	}

	// 🔴 Feature flags (OPS-27) get the same contract. Every flag falls back to OFF, so a pulse
	// booted without Unleash looks healthy while every beta is silently closed: half a pair is
	// always a misconfiguration, and in production and staging the pair is required outright.
	// Only the CONFIGURATION is required at boot, never the server: an unreachable Unleash
	// leaves the flags off and the process up.
	if (cfg.UnleashURL == "") != (cfg.UnleashAPIToken == "") {
		return nil, fmt.Errorf("UNLEASH_URL and UNLEASH_API_TOKEN must be set together (got url=%t token=%t)",
			cfg.UnleashURL != "", cfg.UnleashAPIToken != "")
	}
	if edition.IsCloud() && (cfg.Env == "production" || cfg.Env == "staging") && cfg.UnleashURL == "" {
		return nil, fmt.Errorf("UNLEASH_URL/UNLEASH_API_TOKEN are required in %s (OPS-27): without them every feature flag is off", cfg.Env)
	}

	// * INVITE_LINK_HMAC_KEY / INVITE_LINK_ENCRYPTION_KEY (§5): base64, must
	// * decode to exactly 32 raw bytes, and REQUIRED — Pulse has been the sole
	// * writer of team membership since Phase 5 (PULSE-94 Phase 7), so every
	// * invite-link write route is live from boot.
	if inviteLinkHMACKeyRaw != "" {
		decoded, err := base64.StdEncoding.DecodeString(inviteLinkHMACKeyRaw)
		if err != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("FATAL: INVITE_LINK_HMAC_KEY must be base64-encoded and decode to exactly 32 bytes")
		}
		cfg.InviteLinkHMACKey = decoded
	}
	if inviteLinkEncryptionKeyRaw != "" {
		decoded, err := base64.StdEncoding.DecodeString(inviteLinkEncryptionKeyRaw)
		if err != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("FATAL: INVITE_LINK_ENCRYPTION_KEY must be base64-encoded and decode to exactly 32 bytes")
		}
		cfg.InviteLinkEncryptionKey = decoded
	}
	if len(cfg.InviteLinkHMACKey) != 32 {
		return nil, fmt.Errorf("FATAL: INVITE_LINK_HMAC_KEY is required (base64, 32 bytes)")
	}
	if len(cfg.InviteLinkEncryptionKey) != 32 {
		return nil, fmt.Errorf("FATAL: INVITE_LINK_ENCRYPTION_KEY is required (base64, 32 bytes)")
	}

	if err := validateInternalSecrets(cfg); err != nil {
		return nil, err
	}
	if err := validateIdentityHashSecret(cfg); err != nil {
		return nil, err
	}
	// * Not in the Community Edition: it mounts no /internal route, and both secrets are Cloud-only settings there.
	if cfg.InternalSecretWarden == "" && cfg.InternalSecretID == "" && !edition.IsCommunity() {
		slog.Warn("INTERNAL_SECRET_WARDEN and INTERNAL_SECRET_ID are both empty — every /internal route will refuse")
	}

	if cfg.EncryptionKey != "" && len(cfg.EncryptionKey) != 32 {
		slog.Warn("ENCRYPTION_KEY must be exactly 32 bytes for AES-256", "component", "config", "length", len(cfg.EncryptionKey))
	}

	return cfg, nil
}

// * loadEnvFiles layers the mounted env files over the process environment, in the
// * same order for every loader: DB credentials, app secrets, the Vault-rendered file,
// * then a local .env for development.
func loadEnvFiles() {
	_ = godotenv.Overload("/secrets/db.env")
	_ = godotenv.Overload("/secrets/app.env")
	_ = godotenv.Overload("/vault-secrets/env")
	_ = godotenv.Load()
}

// * applyDatabaseFields sets every field database.NewClient reads, and nothing else.
// * Load and LoadDatabase both call it, so there is ONE parser for the DSN, the pool
// * and the import-source list — a tool and the server can never disagree about them.
// * ⚠️ If NewClient starts reading another cfg field, set it HERE, or every cmd/ tool
// * gets its zero value while the server gets the real one.
func applyDatabaseFields(cfg *Config) error {
	cfg.DatabaseURL = getEnv("DATABASE_URL", "")
	cfg.DatabaseReadURL = getEnv("DATABASE_READ_URL", "")
	cfg.MigrateDatabaseURL = getEnv("MIGRATE_DATABASE_URL", "")
	// * Fall back to DatabaseURL when no separate migration DSN is configured
	if cfg.MigrateDatabaseURL == "" {
		cfg.MigrateDatabaseURL = cfg.DatabaseURL
	}

	var err error
	if cfg.DBMaxOpenConns, cfg.DBMaxIdleConns, err = parseDBPool(
		os.Getenv("DB_MAX_OPEN_CONNS"), os.Getenv("DB_MAX_IDLE_CONNS")); err != nil {
		return fmt.Errorf("FATAL: %w", err)
	}
	// * The replica pool: the same validation, its own defaults (10 / 5).
	if cfg.DBReadMaxOpenConns, cfg.DBReadMaxIdleConns, err = parseDBPoolWithDefaults(
		"DB_READ_MAX_OPEN_CONNS", os.Getenv("DB_READ_MAX_OPEN_CONNS"),
		"DB_READ_MAX_IDLE_CONNS", os.Getenv("DB_READ_MAX_IDLE_CONNS"), 10, 5); err != nil {
		return fmt.Errorf("FATAL: %w", err)
	}

	excluded, err := parseImportSourceList(getEnv("MCP_EXCLUDED_IMPORT_SOURCES", ""))
	if err != nil {
		return fmt.Errorf("FATAL: MCP_EXCLUDED_IMPORT_SOURCES is unusable: %w", err)
	}
	cfg.MCPExcludedImportSources = excluded

	if cfg.CerberusHoldsVisibilityOff, err = ParseCerberusHoldsVisibilityOff(os.Getenv("CERBERUS_HOLDS_VISIBILITY")); err != nil {
		return err
	}
	return nil
}

// IngestTargetPostgres and IngestTargetClickHouse are the two values of INGEST_TARGET.
const (
	IngestTargetPostgres   = "postgres"
	IngestTargetClickHouse = "clickhouse"
)

// * ApplyIngestCut settles the flags INGEST_TARGET=clickhouse decides (Phase 4 step 7, the cut,
// * an internal note §4A.14). After the cut ClickHouse is the system
// * of record, so three combinations are inconsistent and refuse to start:
// *   - INGEST_SHADOW=on: the shadow copies what Postgres committed, and Postgres commits nothing;
// *   - INGEST_ENGAGEMENT=off: Postgres' UPDATE stops, so the engagement lane is the ONLY write of an
// *     event's measures (left unset it is switched on here);
// *   - CH_ENGAGEMENT_READ=columns: a new row's engagement columns are NULL (the lean writer never
// *     writes them), so a reader must take the measures from pulse.event_engagement (left unset it is
// *     join here).
// * rawEngagement and rawRead are the variables' raw values: an explicit value is a statement of intent
// * that must agree; an unset one takes the cut's.
func ApplyIngestCut(cfg *Config, rawEngagement, rawRead string) error {
	if cfg.IngestTarget != IngestTargetClickHouse {
		return nil
	}
	if cfg.IngestShadow {
		return fmt.Errorf("FATAL: INGEST_TARGET=clickhouse with INGEST_SHADOW=on: the shadow copies Postgres' committed rows, and after the cut Postgres commits none (unset INGEST_SHADOW)")
	}
	if strings.TrimSpace(rawEngagement) == "off" {
		return fmt.Errorf("FATAL: INGEST_TARGET=clickhouse with INGEST_ENGAGEMENT=off: after the cut the engagement lane is the only write of an event's measures")
	}
	cfg.IngestEngagement = true
	if strings.TrimSpace(rawRead) == chevents.Columns.String() {
		return fmt.Errorf("FATAL: INGEST_TARGET=clickhouse with %s=columns: a row written after the cut carries its measures in pulse.event_engagement only", chevents.EnvVar)
	}
	cfg.CHEngagementRead = chevents.Join
	return nil
}

// * ParseIngestTarget strict-parses INGEST_TARGET (see Config.IngestTarget): "postgres" is the Postgres system of
// * record, "clickhouse" is ClickHouse, anything else refuses to start. Unset is Postgres in Cloud and ClickHouse in
// * the Community Edition, whose analytics live in ClickHouse from the first event (community.go); every reader of
// * the variable (Load, the operator tools' cut checks) parses it here, so they cannot disagree.
func ParseIngestTarget(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "":
		return editionDefault(IngestTargetPostgres, IngestTargetClickHouse), nil
	case IngestTargetPostgres:
		return IngestTargetPostgres, nil
	case IngestTargetClickHouse:
		return IngestTargetClickHouse, nil
	default:
		return "", fmt.Errorf("FATAL: INGEST_TARGET must be exactly \"postgres\", \"clickhouse\" or empty, got %q", raw)
	}
}

// * ParseCerberusHoldsVisibilityOff strict-parses CERBERUS_HOLDS_VISIBILITY (see
// * Config.CerberusHoldsVisibilityOff): "" and "on" hide held sessions (false), "off" is the rollback
// * state (true), anything else refuses to start — a typo on a rollback lever must not quietly leave
// * one process in the other mode.
func ParseCerberusHoldsVisibilityOff(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "on":
		return false, nil
	case "off":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: CERBERUS_HOLDS_VISIBILITY must be exactly \"on\", \"off\" or empty, got %q", raw)
	}
}

// * ParseIngestShadow strict-parses INGEST_SHADOW (see Config.IngestShadow): "" and "off" are off,
// * "on" is on, anything else is a startup error.
func ParseIngestShadow(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: INGEST_SHADOW must be exactly \"off\", \"on\" or empty, got %q", raw)
	}
}

// * ParseDemoSiteGenerator strict-parses DEMO_SITE_GENERATOR (see Config.DemoSiteGenerator), exactly as
// * ParseIngestShadow parses INGEST_SHADOW: surrounding whitespace is trimmed, "" and "off" are off, "on"
// * is on, and anything else ("true", "1", "On", "ON", a typo) is a startup error.
func ParseDemoSiteGenerator(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: DEMO_SITE_GENERATOR must be exactly \"off\", \"on\" or empty, got %q", raw)
	}
}

// * ParseIngestDriftSince strict-parses INGEST_DRIFT_SINCE (see Config.IngestDriftSince): "" is no
// * check, a YYYY-MM-DD date is the first UTC day checked, anything else is a startup error.
func ParseIngestDriftSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	day, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("FATAL: INGEST_DRIFT_SINCE must be a date (YYYY-MM-DD) or empty, got %q", raw)
	}
	return day.UTC(), nil
}

// * ParseIngestEngagement strict-parses INGEST_ENGAGEMENT (see Config.IngestEngagement), exactly as
// * ParseIngestShadow parses INGEST_SHADOW.
func ParseIngestEngagement(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: INGEST_ENGAGEMENT must be exactly \"off\", \"on\" or empty, got %q", raw)
	}
}

// * LoadDatabase is the loader for the cmd/ operator tools: the database, and — since the
// * round-3 pre-deploy review (02-10-2026) — REDIS_URL.
// *
// * 🔴 WHY IT EXISTS (PULSE-137, 29-09-2026). Every cmd/ tool called Load() only to hand
// * the result to database.NewClient. When PULSE-94 made the invite-link keys mandatory
// * in Load() — correct for the SERVER, which serves invite links from boot — every one
// * of those tools started exiting `FATAL: INVITE_LINK_HMAC_KEY is required`, including
// * the pulse-daily-stats-drift CronJob, whose only secret is a database credential.
// * Drift detection went blind and nothing about the tools had changed.
// *
// * A tool must not need a secret it never uses, and mounting the invite-link keys into
// * a drift check to satisfy the server's boot rules would widen what that pod can read.
// * So the server's requirements stay in Load(), and a tool asks only for this.
// * cmd/server and cmd/migrate keep their own loaders on purpose.
// *
// * 🔴 RedisURL has NO default, unlike Load()'s "redis://localhost:6379/0" (round-3 review,
// * 02-10-2026, CRITICAL). Before this, LoadDatabase never populated RedisURL at all, so
// * cmd/recompute-daily-stats's -rollups -apply path — which calls holdWriterLock(cfg.RedisURL)
// * to pause the live RollupWriter before it writes beside it — always received "", and every
// * production run of "-rollups -apply" exited 1 with "parse REDIS_URL: redis: invalid URL
// * scheme". Reading it here fixes that, but a missing-value DEFAULT would trade one silent
// * failure for another: a tool whose whole job is coordinating against the live Redis must fail
// * loudly ("REDIS_URL is not set", from holdWriterLock) when it cannot find one, not quietly
// * target localhost and either fail to connect or — worse, on a box that happens to run some
// * other Redis — take a lock that means nothing to the live writer.
func LoadDatabase() (*Config, error) {
	loadEnvFiles()

	// * The edition cross-check (Community Edition plan, Phase 1): PULSE_EDITION must name the edition compiled into
	// * this binary, and empty means Cloud. A Community Edition binary in a Cloud pod, or a Cloud binary started by the
	// * Community Edition's compose file, stops here instead of starting up as the wrong product.
	if err := edition.CheckEnv(os.Getenv("PULSE_EDITION")); err != nil {
		return nil, err
	}
	if err := refuseCommunityFixedSettings(); err != nil {
		return nil, err
	}
	cfg := &Config{
		Env:      getEnv("ENV", "development"),
		RedisURL: getEnv("REDIS_URL", ""),
	}
	if err := applyDatabaseFields(cfg); err != nil {
		return nil, err
	}
	if err := checkCommunityRetention(); err != nil {
		return nil, err
	}
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("FATAL: DATABASE_URL is required")
	}
	return cfg, nil
}

// * Get environment variable with default value
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// * randomDevSecret generates a random 32-byte hex string for use as a development-only
// * JWT secret. This replaces the previous static default ("super-secret-key-change-me")
// * which is a well-known value that could leak into staging if ENV isn't set correctly.
// * NOTE: This means local dev sessions invalidate on server restart, which is fine.
func randomDevSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "dev-fallback-insecure-" + fmt.Sprintf("%d", os.Getpid())
	}
	return hex.EncodeToString(b)
}

// * Get environment variable as integer with default value
func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		var result int
		if _, err := fmt.Sscanf(value, "%d", &result); err == nil {
			return result
		}
	}
	return defaultValue
}

// * getEnvDuration parses a Go duration string (e.g. "15s"); an unset or unparseable value
// * keeps defaultValue. PULSE-224's TODAY_SINGLE_PASS_TIMEOUT is this file's first setting
// * expressed this way (every pre-existing *_SECONDS setting is a plain int) because the spec
// * it implements names the env var and its default in duration-string form.
func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		if d, err := time.ParseDuration(value); err == nil {
			return d
		}
	}
	return defaultValue
}

// * getEnvFloat parses a decimal fraction (e.g. "0.1"); an unset or unparseable value keeps
// * defaultValue.
func getEnvFloat(key string, defaultValue float64) float64 {
	if value := os.Getenv(key); value != "" {
		var result float64
		if _, err := fmt.Sscanf(value, "%g", &result); err == nil {
			return result
		}
	}
	return defaultValue
}

// * parseDBPool reads the pool limits (INFRA-52). Empty means the default (20 open, 10 idle); any
// * other value must be a whole number of at least 1, and idle may not exceed open, or boot stops.
func parseDBPool(openRaw, idleRaw string) (open, idle int, err error) {
	return parseDBPoolWithDefaults("DB_MAX_OPEN_CONNS", openRaw, "DB_MAX_IDLE_CONNS", idleRaw, 20, 10)
}

// * parseDBPoolWithDefaults is parseDBPool for any named pair (the primary pool, the replica pool).
func parseDBPoolWithDefaults(openName, openRaw, idleName, idleRaw string, openDef, idleDef int) (open, idle int, err error) {
	parse := func(name, raw string, def int) (int, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return def, nil
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("%s must be a whole number of at least 1, got %q", name, raw)
		}
		return n, nil
	}
	if open, err = parse(openName, openRaw, openDef); err != nil {
		return 0, 0, err
	}
	if idle, err = parse(idleName, idleRaw, idleDef); err != nil {
		return 0, 0, err
	}
	if idle > open {
		return 0, 0, fmt.Errorf("%s (%d) may not exceed %s (%d)", idleName, idle, openName, open)
	}
	return open, idle, nil
}

// * parseImportSourceList reads a comma-separated list of import source ids. Blanks around and
// * between entries are ignored and a repeat is kept once; an id that is not a known source is an
// * error naming it and the known ones. Empty input is no sources (nil).
func parseImportSourceList(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		if !sourceid.Known(id) {
			return nil, fmt.Errorf("%q is not an import source id (known: %s)", id, strings.Join(sourceid.All(), ", "))
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// GA4ClientConfigured reports whether the GA4 import's own Google client is set. Production and
// staging refuse to boot without it (Load); elsewhere GA4 is then not offered at all.
func (c *Config) GA4ClientConfigured() bool {
	return c.GA4GoogleClientID != "" && c.GA4GoogleClientSecret != ""
}

// ImportKeyUsable reports whether ENCRYPTION_KEY is a 32-byte key, which is all that analytics
// import needs from the environment: every connected source's credential is sealed under it.
// Production and staging refuse to boot without one (Load), so there it is always true; in
// development without one the server does not mount the import routes.
func (c *Config) ImportKeyUsable() bool { return len(c.EncryptionKey) == 32 }

// MollieWebhookURL is the webhookUrl Mollie is handed for every payment and subscription this
// process creates: MollieWebhookBaseURL when set, else PulseAppURL, then the route's path. The
// fallback is the expression every call site used before MollieWebhookBaseURL existed (PulseAppURL
// as written, never trimmed), so an environment that leaves MOLLIE_WEBHOOK_BASE_URL unset
// (production) hands Mollie exactly the URL it always did.
func (c *Config) MollieWebhookURL() string {
	base := c.MollieWebhookBaseURL
	if base == "" {
		base = c.PulseAppURL
	}
	return base + "/api/webhooks/mollie"
}

// * validateMCPPublicBaseURL requires the MCP origin to be set, and to be a bare origin.
func validateMCPPublicBaseURL(raw, env string) error {
	if raw == "" {
		return fmt.Errorf("it is not set")
	}
	return validateBareOrigin(raw, env)
}

// * validateBareOrigin accepts only a bare origin — scheme and host, no
// * path, query, fragment or credentials — over https outside development.
func validateBareOrigin(raw, env string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("it does not parse: %v", err)
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q is not a bare origin (scheme://host)", raw)
	}
	if u.Scheme != "https" && !(env == "development" && u.Scheme == "http") {
		return fmt.Errorf("%q must use https", raw)
	}
	return nil
}

// applySessionVerification settles SessionVerify and LocalSecret, and enforces what each mode
// needs (SEC-7). Local mode needs an explicit JWT_SECRET outside development, as before.
// Introspect mode needs the read-only ID key and its own local secret, and REFUSES to start with
// JWT_SECRET present: the point of the mode is that this process does not hold that key, so a
// leftover env var is a misconfiguration to fail on, not something to ignore.
func applySessionVerification(cfg *Config) error {
	cfg.SessionVerify = strings.ToLower(strings.TrimSpace(getEnv("SESSION_VERIFY", "local")))
	cfg.LocalSecret = os.Getenv("PULSE_LOCAL_SECRET")
	switch cfg.SessionVerify {
	case "local":
		// * The Community Edition may derive it from SECRET_KEY instead (applyCommunitySecretKey, which ran first).
		if cfg.Env != "development" && os.Getenv("JWT_SECRET") == "" && !slices.Contains(cfg.DerivedKeys, "JWT_SECRET") {
			return fmt.Errorf("FATAL: JWT_SECRET environment variable is required in %s environment", cfg.Env)
		}
		if cfg.LocalSecret == "" {
			cfg.LocalSecret = cfg.JWTSecret
		}
	case "introspect":
		if os.Getenv("JWT_SECRET") != "" {
			return fmt.Errorf("FATAL: SESSION_VERIFY=introspect must not be given JWT_SECRET; removing that key is what the mode is for")
		}
		cfg.JWTSecret = ""
		if cfg.IdentityReadSecret == "" || cfg.CipheraIDURL == "" {
			return fmt.Errorf("FATAL: SESSION_VERIFY=introspect needs CIPHERA_ID_URL and IDENTITY_READ_PULSE_SECRET")
		}
		if len(cfg.LocalSecret) < 32 {
			return fmt.Errorf("FATAL: SESSION_VERIFY=introspect needs PULSE_LOCAL_SECRET (at least 32 characters)")
		}
	default:
		return fmt.Errorf("FATAL: SESSION_VERIFY must be \"local\" or \"introspect\", got %q", cfg.SessionVerify)
	}
	return nil
}

// * validateInternalSecrets refuses a per-caller key that is short or equal to the
// * other one. Two equal per-caller keys are one credential with two names, which
// * makes the per-route scoping a fiction. (The estate-wide INTERNAL_SECRET is no
// * longer read at all since SEC-14 step 6.) Short is refused for the
// * reason id-backend refuses a short INTERNAL_SECRET.
func validateInternalSecrets(cfg *Config) error {
	keys := []struct{ name, value string }{
		{"INTERNAL_SECRET_WARDEN", cfg.InternalSecretWarden},
		{"INTERNAL_SECRET_ID", cfg.InternalSecretID},
		{"INTERNAL_SECRET_DITTOFEED", cfg.InternalSecretDittofeed},
	}
	for _, k := range keys {
		if k.value == "" {
			continue
		}
		if len(k.value) < 32 {
			return fmt.Errorf("%s must be at least 32 characters, got %d", k.name, len(k.value))
		}
	}
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if keys[i].value != "" && keys[i].value == keys[j].value {
				return fmt.Errorf("%s and %s must differ: each opens a different set of routes", keys[i].name, keys[j].name)
			}
		}
	}
	return nil
}

// * validateIdentityHashSecret refuses a dedicated identity key that is short or equal
// * to a key it exists to be separate from (SEC-10).
func validateIdentityHashSecret(cfg *Config) error {
	v := cfg.IdentityHashSecret
	if v == "" {
		if cfg.Env == "production" {
			slog.Warn("IDENTITY_HASH_SECRET is unset — visitor identities are hashed with the session key (SEC-10)")
		}
		return nil
	}
	if len(v) < 32 {
		return fmt.Errorf("IDENTITY_HASH_SECRET must be at least 32 characters, got %d", len(v))
	}
	if v == cfg.JWTSecret || v == cfg.LocalSecret {
		return fmt.Errorf("IDENTITY_HASH_SECRET must differ from JWT_SECRET and PULSE_LOCAL_SECRET: it exists to be separate from them")
	}
	return nil
}

// countSet counts the values that are not empty, for settings that must be given together.
// splitList reads a comma-separated list: blanks around and between entries are ignored and a repeat is kept once.
// Empty input is nil.
func splitList(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func countSet(values ...string) int {
	n := 0
	for _, v := range values {
		if v != "" {
			n++
		}
	}
	return n
}
