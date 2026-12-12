//go:build !community

package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/accounts"
	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/avatars"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataquality"
	"github.com/ciphera/pulse-backend/internal/demosite"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/dittofeed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/geoip"
	"github.com/ciphera/pulse-backend/internal/identity"
	"github.com/ciphera/pulse-backend/internal/inactivedeletion"
	"github.com/ciphera/pulse-backend/internal/ingestch"
	"github.com/ciphera/pulse-backend/internal/installhealth"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/odoosync"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/ciphera/pulse-backend/internal/spool"
	"github.com/ciphera/pulse-backend/internal/storage"
	"github.com/ciphera/pulse-backend/internal/usagechecker"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// What only Cloud's server wires: Ciphera's own services and operations (Community Edition plan, Phase 1). The
// Community Edition's counterparts are in community.go, with the same names.

// editionCHReadSurfaces are the ClickHouse read surfaces only Cloud has (knownCHReadSurfaceList): billing's usage
// count (internal/billing/usage_ch.go).
func editionCHReadSurfaces() []string { return []string{billing.CHUsageSurface} }

// wireBillingUsageCH installs the billing_usage surface's own ClickHouse arm config
// (internal/api/billing_usage_router.go). It reuses chEngineClient and the dashboard engine's own
// per-attempt budgets (DashboardCHTimeout/DashboardCHWatermarkBudget): billing usage introduces no
// second pair of knobs for an identically-shaped budget against the same single ClickHouse replica.
func wireBillingUsageCH(ch *chdash.Client, cfg *config.Config) {
	api.SetBillingUsageCHConfig(ch, cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget)
}

// cloudServices holds the clients of Ciphera's own services and what Cloud's own jobs build for Cloud's own routes.
// main builds each at its old place in the boot, by its own method, so the boot order is unchanged.
type cloudServices struct {
	relay             *relay.Client
	iris              *iris.Client
	identity          *identity.Client
	reauth            *identity.ReauthConsumer
	memberSync        *iris.MemberSync
	sos               *storage.SOSClient
	captcha           *client.Client
	odoo              *billing.OdooClient
	lifecycleRules    jobs.LifecycleMessageRules
	dailySummary      *jobs.DailySummaryJob
	lifecycleUpcoming *jobs.LifecycleUpcoming
	botfilterConsole  *api.BotfilterConsole
}

func (c *cloudServices) startRelay(cfg *config.Config) {
	// * Initialize Ciphera Relay notification client (replaces direct SMTP for all emails).
	// * When ENVOY_HMAC_SECRET is set, requests are HMAC-signed (Phase 3 T4);
	// * otherwise falls back to legacy X-API-Key (RELAY_API_KEY).
	c.relay = relay.New(cfg.RelayURL, cfg.RelayAPIKey, []byte(cfg.RelayHMACSecret))
	if c.relay != nil {
		authMode := "X-API-Key (legacy)"
		if cfg.RelayHMACSecret != "" {
			authMode = "HMAC-signed"
		}
		slog.Info("notification relay enabled", "url", cfg.RelayURL, "auth", authMode)
	}
}

// startNotificationSender: Cloud's notifications go to Iris, whose client startMessagingJobs builds and hands the
// chokepoint; the Community Edition builds its own sender here (community.go).
func (*cloudServices) startNotificationSender(context.Context, *database.Client, *config.Config, *distributed.Lock) {
}

// alertSender is the ops alerts' mail transport: the relay client, or a nil interface without one (a typed nil
// would read as configured).
func (c *cloudServices) alertSender() alerts.Sender {
	if c.relay == nil {
		return nil
	}
	return c.relay
}

func (c *cloudServices) startOperatorChecks(workerCtx context.Context, db *database.Client, cfg *config.Config, alerter *alerts.Alerter,
	pageviewLimiter *ratelimit.PageviewLimiter, distLock *distributed.Lock, chJobsClient *chdash.Client) {
	// * The Community Edition check-ins' purge (400 days; api.StartCEPingPurge).
	api.StartCEPingPurge(workerCtx, db.DB, distLock)
	// * Start usage checker (pageview limits - runs every 6 hours)
	// * chJobsClient (PULSE-236 Track H, billing_usage surface; the jobs pool since PUL-96): nil without
	// * the cut — see usagechecker.NewUsageChecker's own doc comment for why nil is a safe value here.
	// * 🔴 Cloud only: the Community Edition has no plan caps. Started there, this checker would mark a team over the
	// * free plan's hard ceiling and ingest would drop its events (internal/api/events.go, ReasonOverHardCeiling).
	usageChecker := usagechecker.NewUsageChecker(db, cfg, alerter, pageviewLimiter, distLock, 6*time.Hour, chJobsClient)
	go usageChecker.Start(workerCtx)

	// * Start install-health (dark-site) checker — operator-facing ops alert only,
	// * opt-in via INSTALL_HEALTH_ALERTS. Default OFF so it never pages from a
	// * staging deploy (which shares the production database).
	// * Cloud only: it alerts Ciphera's operators about the whole fleet.
	if cfg.InstallHealthAlerts {
		installHealthChecker := installhealth.New(db, alerter, distLock, 6*time.Hour)
		go installHealthChecker.Start(workerCtx)
		slog.Info("install-health alerting enabled")
	}
}

// startDayState: Cloud builds the per-day state in cmd/pulse-daystate, a Deployment of its own; the Community
// Edition's server runs the builder itself (community.go).
func (*cloudServices) startDayState(context.Context, *database.Client, *config.Config) {}

// frontDoor is the listener's handler: on Cloud the router itself. The dashboard is its own app, and the edge routes
// the paths between the two.
func (*cloudServices) frontDoor(router http.Handler, _ *config.Config) http.Handler { return router }

// metricsGuard: Cloud's /metrics is reached only inside the cluster (the edge refuses it), so nothing more runs.
func (*cloudServices) metricsGuard() gin.HandlerFunc { return func(c *gin.Context) { c.Next() } }

// siteLookupGuard: Cloud's sign-up page asks the public site look-up at any time, so its limiter is all that runs.
func (*cloudServices) siteLookupGuard(limit gin.HandlerFunc) gin.HandlerFunc { return limit }

func (c *cloudServices) startColumnFillCanary(workerCtx context.Context, db *database.Client, ingestCut bool, chJobsClient *chdash.Client,
	distLock *distributed.Lock) {
	// * Start the column-fill canary. It reports, hourly, what fraction of rows actually carry
	// * a value in each event column — the only signal that catches a writer silently dropping
	// * one. Both realised instances of that bug shipped with green CI and were found months
	// * later by querying the data.
	// * Phase 4 step 8: under the cut the events sample reads the system of record, ClickHouse
	// * pulse.events, as the dashboard identity (chJobsClient: SELECT ON pulse.*); Postgres
	// * `events` takes no writes there, so its sample went quietly dark. quarantined_events stays
	// * Postgres. The Postgres pool is resolved per call (db.GetDB), never the pool of the moment.
	var columnFillEvents dataquality.EventsColumnFill
	if ingestCut {
		columnFillEvents = chJobsClient
	}
	// * Cloud only: an operator's canary for Ciphera's own pipeline.
	columnFillCanary := dataquality.NewChecker(db.GetDB, columnFillEvents, distLock, time.Hour)
	go columnFillCanary.Start(workerCtx)
	slog.Info("column-fill canary started", "interval", "1h", "events_source", columnFillCanary.EventsSource())
}

func (c *cloudServices) startIdentityAndMessaging(cfg *config.Config) {
	// ── Phase 2 R1: notifications produce to IRIS (spec §4/§15 S7) ──────────
	//
	// The local pipeline that lived here — the notifications purge ticker, the
	// email immediate dispatcher, the digest ticker — is DELETED, not
	// bypassed: Iris owns fan-out, dispatch, digest and purge now, and a
	// half-alive second path would only drift. What replaces it in this
	// process is the producer client, its durable outbox drainer, and the
	// membership-mirror feed (§9).
	c.iris = iris.New(cfg.IrisURL, cfg.IrisInternalSecret)
	c.identity = identity.New(cfg.CipheraIDURL, cfg.IdentityReadSecret)
	// * SEC-7: in SESSION_VERIFY=introspect (the staging twin) AuthMiddleware verifies sessions
	// * through this same read-only client; config.Load has already refused to start without it.
	api.SetSessionIntrospector(c.identity)
	if c.identity != nil && cfg.IdentityReadSecret == "" {
		slog.Error("IDENTITY_READ_PULSE_SECRET is unset: every identity lookup (Iris member sync, ownership transfer, a first team key sent without a proof) will fail until it is set")
	}
	// * Team names (design §6.3, §17.6): a key is stored only after ciphera-id spends the person's single-use
	// * re-auth token (POST /internal/reauth/v1/consume), through its own key, REAUTH_CONSUME_PULSE_SECRET
	// * (never the read-only one above, never the shared INTERNAL_SECRET): purpose tmk for a reset, tkp for a
	// * first key. A first key without a token is taken only while the read-only identity read above says the
	// * account has no vault-proof key. Unset, the team-names and team-emails routes are not mounted at all (below).
	c.reauth = identity.NewReauthConsumer(cfg.CipheraIDURL, cfg.ReauthConsumeSecret)
}

// avatarSeeds is where other people's avatar seeds come from: Ciphera ID (avatars.New reads a nil client as none).
func (c *cloudServices) avatarSeeds() avatars.SeedSource {
	if c.identity == nil {
		return nil
	}
	return c.identity
}

func (c *cloudServices) startMessagingJobs(workerCtx context.Context, db *database.Client, cfg *config.Config, alerter *alerts.Alerter,
	distLock *distributed.Lock, featureFlags features.Flags) {
	// * The inactive-workspace rule (internal/inactivedeletion; Terms 14.3, in force since 12-11-2026 23:28 UTC): a
	// * workspace with no member active and no data for 90 days is deleted after two warnings, then each member gets a
	// * confirmation and, once it has left Iris, ciphera-id erases the account of a member who belongs to no other
	// * workspace. Hourly, stopped by its own kill switch inactive-deletion-disabled and the umbrella
	// * customer-email-disabled (both fail closed): engaged, a pass only reads and logs. It deletes through the same
	// * cascade as a team deleting itself, recorded as "inactivity". The erase key, INACTIVITY_ERASE_PULSE_SECRET, is
	// * production's alone; without it no workspace whose members' accounts are owed an erase is deleted.
	// * Cloud only, twice over: the Community Edition's flags keep its switch engaged, and it is not even started there.
	// * Deleting inactive workspaces is Ciphera's rule for its own service, never a self-hosted install's.
	inactivedeletion.Start(workerCtx, db, distLock, inactivedeletion.Config{
		Flags: featureFlags,
		Delete: func(ctx context.Context, orgID string) error {
			_, err := api.DeleteTeamCascade(ctx, api.TeamDeleteDeps{DB: db, Cfg: cfg, Alerter: alerter, Messaging: c.iris},
				orgID, api.TeamDeleteOpts{AuditReason: "inactivity"})
			return err
		},
		Handoffs: c.iris,
		Eraser:   identity.NewInactivityEraser(cfg.CipheraIDURL, cfg.InactivityEraseSecret),
	})
	c.memberSync = &iris.MemberSync{Source: db, Iris: c.iris, Identity: c.identity}
	if c.iris.Enabled() {
		db.SetIrisProducer(c.iris)
		slog.Info("iris producer configured", "url", cfg.IrisURL)
	} else {
		// The config loader refuses this state in production (R1's boot
		// contract). Reaching it means local development without Iris —
		// produces will error visibly, never silently no-op.
		slog.Warn("IRIS_URL not set — notification produces will fail loudly (production refuses to boot in this state)")
	}
	// * The Community Edition has no Iris: its notifications stay in the outbox for the Community Edition's own mail
	// * sender (plan, Phase 3) instead of being drained to a service that is not there.
	jobs.StartIrisOutboxDrainer(workerCtx, db, c.iris, distLock)
	jobs.StartIrisMembershipReconcile(workerCtx, db, c.iris, c.identity, distLock)
}

func (c *cloudServices) startLifecycle(workerCtx context.Context, db *database.Client, cfg *config.Config, distLock *distributed.Lock,
	featureFlags features.Flags) {
	// * ── The four lifecycle emails: Dittofeed's journeys decide when, since 05-11-2026 ──
	// * Dittofeed's journeys replaced the nudge, first-data, install-stalled and dormant JOBS in one step (ruling
	// * J4, 05-11-2026; plan an internal note, "Phase 3
	// * design"), and the jobs' code is deleted. What stays is each type's configuration, as c.lifecycleRules: a
	// * message a journey asks for (POST /internal/lifecycle/v1/messages) is judged by its floor, minimum delay,
	// * recency and exclusions, and produced under the dedup key the type has always had. A type whose floor is
	// * unset or unparseable leaves its entry nil, and its messages are skipped.
	// *
	// * 🔴 An unparseable LIFECYCLE_NUDGE_NOT_BEFORE leaves the nudge unconfigured rather than defaulting to
	// * "no floor". The floor is what makes "only new workspaces" true (ruling 09-09-2026), and the
	// * failure it guards against — nudging every historically site-less org at once — is exactly the kind
	// * that a silent zero-value default would cause. Design and every number:
	// * an internal note
	if notBefore, ok := lifecycleRuleFloor("lifecycle nudge", "LIFECYCLE_NUDGE_NOT_BEFORE", cfg.LifecycleNudgeNotBefore); ok {
		var excluded []string
		for _, id := range strings.Split(cfg.LifecycleNudgeExcludedOwnerIDs, ",") {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				excluded = append(excluded, trimmed)
			}
		}
		nudge := jobs.LifecycleNudgeConfig{
			AfterDays:        cfg.LifecycleNudgeAfterDays,
			Step2AfterDays:   cfg.LifecycleNudgeStep2AfterDays,
			WindowDays:       cfg.LifecycleNudgeWindowDays,
			NotBefore:        notBefore,
			ExcludedOwnerIDs: excluded,
		}
		c.lifecycleRules.Nudge = &nudge
	}

	// * "Your first data arrived". Same not-before discipline as the nudge above and for a stronger reason:
	// * without a floor a journey could ask for it for every organisation that has ever received data, from
	// * the identity that also carries OTP and payment-failed mail.
	if notBefore, ok := lifecycleRuleFloor("lifecycle first-data", "LIFECYCLE_FIRST_DATA_NOT_BEFORE", cfg.LifecycleFirstDataNotBefore); ok {
		firstData := jobs.LifecycleFirstDataConfig{
			WindowDays: cfg.LifecycleFirstDataWindowDays,
			NotBefore:  notBefore,
		}
		c.lifecycleRules.FirstData = &firstData
	}

	// * "Pulse has not heard from your site" — a site added and never installed. Same not-before discipline.
	if notBefore, ok := lifecycleRuleFloor("lifecycle install-stalled", "LIFECYCLE_INSTALL_STALLED_NOT_BEFORE", cfg.LifecycleInstallStalledNotBefore); ok {
		installStalled := jobs.LifecycleInstallStalledConfig{
			AfterHours:     cfg.LifecycleInstallStalledAfterHours,
			NotBefore:      notBefore,
			NoteAfterDays:  cfg.LifecycleInstallNoteAfterDays,
			FinalAfterDays: cfg.LifecycleInstallFinalAfterDays,
			LiveAfterDays:  cfg.LifecycleInstallLiveAfterDays,
			LastAfterDays:  cfg.LifecycleInstallLastAfterDays,
		}
		c.lifecycleRules.InstallStalled = &installStalled
	}

	// * "Your workspace has gone quiet" — a workspace that had data and stopped.
	// * 🔴 Its AfterDays must stay well clear of install-silent's 14, which is
	// * the only thing keeping one silence from producing two emails (§9b).
	if notBefore, ok := lifecycleRuleFloor("lifecycle dormant", "LIFECYCLE_DORMANT_NOT_BEFORE", cfg.LifecycleDormantNotBefore); ok {
		dormant := jobs.LifecycleDormantConfig{
			AfterDays: cfg.LifecycleDormantAfterDays,
			NotBefore: notBefore,
		}
		c.lifecycleRules.Dormant = &dormant
	}

	// * W1-f, a quiet episode's day-14 step (day 30 before 12-11-2026, timing round 16), asked for by Dittofeed's
	// * "tracking quiet" journey and counted from the site's last event. The "went quiet" email comes at most 7 days
	// * after that event (database.QuietAfterMaxHours), so this one always comes a week or more after it. It speaks
	// * only of episodes first seen after the "went quiet" email's own floor, so the two never disagree about what is
	// * news. 🔴 Move it BEFORE the journey's wait (df_lifecycle_journeys.py), never after: an ask before this minimum
	// * is skipped too_early and never asked again.
	if notBefore, ok := lifecycleRuleFloor("install still-silent", "INSTALL_SILENT_NOTIFY_NOT_BEFORE", cfg.InstallSilentNotifyNotBefore); ok {
		c.lifecycleRules.InstallStillSilent = &jobs.LifecycleStillSilentConfig{AfterDays: 14, NotBefore: notBefore}
	}
	// * W1-a and W1-b, the integration emails: their floor is a constant (the day they shipped), so nothing that
	// * stopped or connected before it is ever announced.
	c.lifecycleRules.IntegrationsNotBefore = jobs.IntegrationEmailsNotBefore
	// * The welcome note (copy round 7): a constant floor too, so nobody who signed up before it shipped gets it.
	c.lifecycleRules.WelcomeNotBefore = jobs.WelcomeNoteNotBefore
	// * W1-e, the payment reminder: the dunning window it names the end of, as the billing pass reads it.
	c.lifecycleRules.DunningDays = cfg.BillingDunningDays
	if c.lifecycleRules.DunningDays <= 0 {
		c.lifecycleRules.DunningDays = 14
	}
	logLifecycleRules(c.lifecycleRules)

	// * The lifecycle feed: every workspace's lifecycle facts, told to Dittofeed, which decides when a lifecycle
	// * message is due (an internal note, "Events in: the build").
	// * Off, with one boot line, wherever the four DITTOFEED_* settings are unset; config.Load refuses a part.
	var dittofeedClient *dittofeed.Client
	if cfg.DittofeedURL != "" {
		c, err := dittofeed.New(dittofeed.Config{
			URL:         cfg.DittofeedURL,
			WriteKey:    cfg.DittofeedWriteKey,
			AdminKey:    cfg.DittofeedAdminKey,
			WorkspaceID: cfg.DittofeedWorkspaceID,
		})
		if err != nil {
			slog.Error("lifecycle feed: Dittofeed client refused its configuration", "error", err)
			os.Exit(1)
		}
		dittofeedClient = c
	}
	jobs.StartLifecycleFeed(workerCtx, db, distLock, jobs.LifecycleFeedConfig{
		Dittofeed: dittofeedClient,
		Flags:     featureFlags,
	})
	// * The routed sends (plan "The four direct billing emails through Dittofeed"): the invoice, credit-note and
	// * dunning emails pulse-backend sends itself, sent by these when Dittofeed hands them back. Registered before the
	// * path starts, so a send handed back (or picked up by the safety net) always finds its sender. The Odoo client
	// * is read at send time: it is initialised further down.
	sendRoutedInvoice := func(ctx context.Context, m *database.DittofeedMessage) error {
		engine := odoosync.Deps{DB: db, Cfg: cfg, OdooClient: billing.GlobalOdooClient(), Relay: c.relay}
		return engine.SendRoutedInvoiceEmail(ctx, m)
	}
	db.SetRoutedSender(database.SendInvoiceEmail, sendRoutedInvoice)
	db.SetRoutedSender(database.SendCreditNoteEmail, sendRoutedInvoice)
	db.SetRoutedSender(database.SendPaymentFailedEmail, api.RoutedDunningEmailSender(db, c.relay, cfg.FrontendURL))
	// * A Warden broadcast (13-11-2026): the one Iris admin broadcast call, made when Dittofeed hands it back.
	db.SetRoutedSender(database.SendSystemBroadcast, api.RoutedBroadcastSender(db, c.iris))
	// * A programme email to an applicant (14-11-2026): sent, and an approval's claim token minted, when handed back.
	db.SetRoutedSender(database.SendProgrammeEmail, api.RoutedProgrammeEmailSender(db, c.relay, cfg.FrontendURL, cfg.ContactRecipient))
	// * The path every moved email takes through Dittofeed (plan "Phase 5 step 2 and Waves 2–3: the build"): the
	// * outbox drainer, the latency probe, the safety net, and the chokepoint's router. Without Dittofeed nothing
	// * starts and every message goes straight to Iris.
	jobs.StartDittofeedPath(workerCtx, db, dittofeedClient, distLock, featureFlags)
}

// startInstallLooks starts the look before an install reminder (08-12-2026, the setup-flow beta;
// an internal note): a background job that reads the homepage of a site a few
// hours before each of its install reminders and keeps what it found, which the reminder says. It times its looks by
// the install reminders' own configuration (startLifecycle), so without that configuration it does not start; without a
// browser runner it reads the page and its HTML only.
func (c *cloudServices) startInstallLooks(workerCtx context.Context, db *database.Client, runner *performance.Runner,
	distLock *distributed.Lock, featureFlags features.Flags) {
	if c.lifecycleRules.InstallStalled == nil {
		slog.Info("install looks are off: the install reminders are not configured")
		return
	}
	var verifier jobs.InstallVerifier
	if runner != nil {
		verifier = runner // * a nil *Runner held in the interface would read as a runner that fails every check
	}
	job := jobs.NewInstallLookJob(db, jobs.DefaultInstallPageReader, verifier, distLock, *c.lifecycleRules.InstallStalled, time.Now)
	jobs.StartInstallLooks(workerCtx, job, featureFlags)
}

func (c *cloudServices) startObjectStorage(cfg *config.Config) {
	// * Initialize SOS client for invoice PDF caching (no-op if credentials not set). The growth
	// * reports' PDFs are cached in the same bucket under reports/<id>/<theme>.pdf (PULSE-133).
	c.sos = storage.NewSOSClient(cfg.SOSInvoicesEndpoint, cfg.SOSInvoicesRegion, cfg.SOSInvoicesAccessKey, cfg.SOSInvoicesSecretKey, cfg.SOSInvoicesBucket)
}

// reportPDFCache is the growth reports' PDF cache: the SOS bucket, or a nil interface without one.
func (c *cloudServices) reportPDFCache() api.ReportPDFCache {
	if c.sos == nil {
		return nil
	}
	return c.sos
}

func (c *cloudServices) startWorkspaceTraffic(workerCtx context.Context, db *database.Client, summaryReader *api.SummaryReader,
	distLock *distributed.Lock, featureFlags features.Flags) {
	// * The segment facts "size" and "custom events in use" (migration 261): once a day, every live site's last 30 days
	// * through the same reads as the weekly summary, kept for the lifecycle feed.
	var reachReader jobs.WorkspaceReachReader
	if c.iris.Enabled() {
		reachReader = c.iris
	}
	jobs.StartWorkspaceTraffic(workerCtx, db, summaryReader, reachReader, distLock, featureFlags)
}

func (c *cloudServices) startDailySummary(workerCtx context.Context, db *database.Client, cfg *config.Config, summaryReader *api.SummaryReader,
	distLock *distributed.Lock, featureFlags features.Flags) {
	// * The daily summary (29-11-2026, plan "Ask 17: engagement emails", E1): each morning at 08:00 in each workspace's
	// * oldest site's timezone, one email per workspace with its sites' day before, ADDRESSED to the members who switched
	// * it on (Iris answers who; the category starts off). A beta (daily-summary in Unleash, per workspace), stopped by
	// * daily-summary-disabled and the customer-email-disabled umbrella (both fail closed). The job object is built
	// * either way, for the internal preview and test-send routes; only a valid DAILY_SUMMARY_NOT_BEFORE with Iris
	// * configured starts the loop, and never a nil *iris.Client in the interface (a typed nil the job would call).
	dailySummaryFloor, dailySummaryFloorOK := jobFloor("daily summary", "DAILY_SUMMARY_NOT_BEFORE", cfg.DailySummaryNotBefore)
	var dailySummaryOptedIn jobs.DailySummaryOptedIn
	if c.iris.Enabled() {
		dailySummaryOptedIn = c.iris
	}
	c.dailySummary = jobs.NewDailySummaryJob(db, summaryReader, dailySummaryOptedIn, distLock,
		jobs.DailySummaryConfig{NotBefore: dailySummaryFloor, FrontendURL: cfg.FrontendURL}, time.Now)
	c.dailySummary.SetFlags(featureFlags)
	switch {
	case dailySummaryFloorOK && dailySummaryOptedIn != nil:
		jobs.StartDailySummary(workerCtx, c.dailySummary, featureFlags)
	case dailySummaryFloorOK:
		slog.Warn("daily summary: not started, Iris is not configured and it is what answers who switched the daily summary on")
	}
}

func (c *cloudServices) buildLifecycleUpcoming(db *database.Client, weeklySummary *jobs.WeeklySummaryJob, monthlySummary *jobs.MonthlySummaryJob,
	yearlySummary *jobs.YearlySummaryJob, featureFlags features.Flags) {
	// * The operator's view of the lifecycle emails about to go (GET /internal/admin/lifecycle/upcoming): read-only,
	// * computed from the lifecycle feed's own facts, the weekly summary's slots and the report schedules, under the
	// * same kill switches and lifecycle rules the senders use. Built even where the feed does not run.
	c.lifecycleUpcoming = jobs.NewLifecycleUpcoming(db, weeklySummary, monthlySummary, featureFlags, c.lifecycleRules, time.Now)
	c.lifecycleUpcoming.SetYearly(yearlySummary)
}

// startCaptcha builds the captcha client: each call carries a traceparent header (INFRA-96, newCaptchaClient).
func (c *cloudServices) startCaptcha(cfg *config.Config) {
	c.captcha = newCaptchaClient(cfg.CaptchaServiceURL)
}

// shareChallenge is a share link's password challenge: the captcha (api.NewCaptchaShareChallenge).
func (c *cloudServices) shareChallenge() api.ShareChallenge {
	return api.NewCaptchaShareChallenge(c.captcha)
}

// membershipPusher is the fast path that keeps Iris's member mirror current, or a nil interface without Iris.
func (c *cloudServices) membershipPusher() api.MembershipPusher {
	if c.memberSync == nil || !c.iris.Enabled() {
		return nil
	}
	return c.memberSync
}

// messagingEraser erases a person's or a team's data in Iris, or is a nil interface without Iris.
func (c *cloudServices) messagingEraser() api.MessagingEraser {
	if !c.iris.Enabled() {
		return nil
	}
	return c.iris
}

// accountDirectory answers whether an account exists: Ciphera ID. A nil client stays inside the interface on purpose:
// its UserExists answers an error, which the ownership transfer turns into a 503, as before.
func (c *cloudServices) accountDirectory() accounts.Directory { return c.identity }

// buildBotfilterConsole assembles Warden's bot-filter page over the settle loop's status store and connection (both
// may be nil: no Redis, no writer identity).
func (c *cloudServices) buildBotfilterConsole(db *database.Client, bots *botfilter.Lists, status botfiltersettle.StatusStore, conn chdriver.Conn) {
	c.botfilterConsole = &api.BotfilterConsole{DB: botfiltersettle.NewConsoleDB(db.GetDB), Lists: bots, Audit: db, Status: status}
	if conn != nil {
		c.botfilterConsole.CH = botfiltersettle.NewConsole(conn)
	}
}

// * The per-site cap scales with the site's organization entitlement instead
// * of a flat 1000/min (PULSE-166) — a 20M-pageview/month plan averages
// * ~463/min before custom events and is refused at the flat floor. See
// * internal/ratelimit/entitled_limit.go for the formula and the cache/TTL/
// * fail-open design, and api.EntitlementLimitLoader for the one billing read
// * it makes on a cache miss.
func attachEntitledLimit(erl *ratelimit.EventRateLimiter, db *database.Client) string {
	erl.WithEntitledLimit(api.EntitlementLimitLoader(db))
	return "entitled (floor 1000/min)"
}

// * The demo site's generator (PUL-34 PR 3b, an internal note §5): it writes
// * the synthetic Halden Cycles site into every store the public demo's pages read. OFF unless DEMO_SITE_GENERATOR=on,
// * and then nothing below is opened or started; demoSiteBootError has already refused "on" without the ingest cut or
// * the writer identity. Here, after the realtime hub and the cut sinks, because it scores presence through
// * realtimeTracker. A writer that cannot be built is logged and the generator stays off: the demo must never stop the
// * server, and its never-succeeded alert (deploy/demo-site-rules.yml) says it is not running: DemoSiteEnabled is set
// * first, so a generator that is on but never starts, or fails every tick from its first, is told apart from one
// * that is off (both keep the heartbeat at 0).
// It returns what closes the generator's writer and surfaces at shutdown (main defers it).
func (c *cloudServices) startDemoSite(workerCtx context.Context, db *database.Client, cfg *config.Config, realtimeTracker *realtime.Tracker,
	agg *aggregator.Aggregator, chJobsClient *chdash.Client, distLock *distributed.Lock) (stop func()) {
	var closers []func()
	if cfg.DemoSiteGenerator {
		metrics.DemoSiteEnabled.Set(1)
		if demoWriter, err := ingestch.OpenWriter(demoSiteWriterConfig(cfg)); err != nil {
			slog.Error("demo-site generator: failed to open its ClickHouse writer; the generator is not started", "error", err)
		} else {
			closers = append(closers, func() { demoWriter.Close() })
			// * An untyped nil when Redis is off: a nil *realtime.Tracker inside the interface would not be nil.
			var presence demosite.PresenceTracker
			if realtimeTracker != nil {
				presence = realtimeTracker
			}
			traffic, err := demosite.NewTraffic(demosite.TrafficDeps{
				DB:        db,
				Events:    demoWriter,
				Presence:  presence,
				PageDaily: agg,
				DayState:  chJobsClient,
				// * Lazy: the place index may still be building at boot, and main must not wait for it.
				Places: func() demosite.PlaceResolver { return geoip.WaitForPlaceIndex() },
			})
			if err != nil {
				slog.Error("demo-site generator: its traffic writer is not wired; the generator is not started", "error", err)
			} else {
				surfaces := demosite.NewSurfaces(db)
				closers = append(closers, func() { surfaces.Close() })
				demosite.Start(workerCtx, demosite.Deps{DB: db, Lock: distLock, Traffic: traffic, Surfaces: surfaces},
					demosite.Config{Enabled: cfg.DemoSiteGenerator})
			}
		}
	}
	return func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
}

func (c *cloudServices) startSpoolReplay(workerCtx context.Context, cfg *config.Config, eventsHandler, engagementHandler gin.HandlerFunc,
	distLock *distributed.Lock, featureFlags features.Flags) {
	// * The edge spool's replay (PUL-87, internal/spool): what the bunny.net standby kept while this origin could
	// * not be reached, handed in-process to the SAME two handlers above (api.ReplayIngest), one replica at a time,
	// * stopped at runtime by the spool-replay-disabled kill switch. Off, with pulse_spool_replay_configured 0,
	// * until the spool's zone, password and signing key are configured.
	if cfg.SpoolStorageZone != "" && cfg.SpoolStoragePassword != "" && cfg.SpoolSigningKey != "" {
		replayer := spool.NewReplayer(spool.NewBunnyStore(cfg.SpoolStorageHost, cfg.SpoolStorageZone, cfg.SpoolStoragePassword),
			[]byte(cfg.SpoolSigningKey), api.ReplayIngest(eventsHandler, engagementHandler))
		spool.StartReplay(workerCtx, replayer, distLock, featureFlags)
	} else {
		metrics.SpoolReplayConfigured.Set(0)
		slog.Info("spool replay off: SPOOL_STORAGE_ZONE, SPOOL_STORAGE_PASSWORD or SPOOL_SIGNING_KEY is unset")
	}
}

// registerDebugRoutes mounts the debug routes (ENABLE_DEBUG_LOG): the debug log, the address echo and a test email.
func (c *cloudServices) registerDebugRoutes(eventsGroup *gin.RouterGroup, cfg *config.Config) {
	if cfg.EnableDebugLog {
		eventsGroup.POST("/debug-log", api.DebugLogHandler())
		eventsGroup.GET("/debug/ip", api.DebugIPHandler())
		eventsGroup.POST("/debug/send-test-email", api.SendTestEmailHandler(c.relay))
	}
}

func (c *cloudServices) registerProgrammeIntake(public *gin.RouterGroup, db *database.Client, rdb *redis.Client, cfg *config.Config) {
	// * Open Source programme intake — anonymous by ruling
	// * (02-09-2026), so it belongs on THIS group and nowhere else: the
	// * group carries the public-surface marker and the general limit, and
	// * the "expensive" tier goes on top because this route writes a row
	// * and sends an email. It is registered here rather than through
	// * RegisterPublicShareRoutes on purpose — that function's four-entry
	// * list is a closed decision about what a share LINK may read, and a
	// * write endpoint has no business growing it.
	public.POST("/opensource-applications",
		api.TieredRateLimitMiddleware(rdb, cfg, "expensive"),
		api.OpenSourceApplicationHandler(db, c.relay, cfg, c.captcha))
}

func (c *cloudServices) startBilling(workerCtx context.Context, db *database.Client, cfg *config.Config, alerter *alerts.Alerter,
	distLock *distributed.Lock, pageviewLimiter *ratelimit.PageviewLimiter, gscTriggerSync func(string), featureFlags features.Flags) {
	// * Initialize Mollie payment client
	billing.NewMollieClient(cfg.MollieAPIKey)
	// * The webhook URL Mollie stores on every payment and subscription created from here on. Logged
	// * once so a wrong MOLLIE_WEBHOOK_BASE_URL (or PULSE_APP_URL) is visible at boot, not as webhooks
	// * that never arrive.
	slog.Info("billing: Mollie webhook URL", "url", cfg.MollieWebhookURL())

	// * Initialize Mollie organization client (no-op if MOLLIE_ORG_TOKEN empty).
	// * Drives the balance-sync worker below.
	billing.InitMollieOrgClient(cfg.MollieOrgToken)

	// * Initialize Odoo accounting client (no-op if URL/API key not set)
	billing.InitOdoo(cfg.OdooURL, cfg.OdooDB, cfg.OdooAPIKey, cfg.OdooUID)
	c.odoo = billing.GlobalOdooClient()

	// * c.sos (invoice PDFs, and since PULSE-133 the report PDFs) is built above, with the
	// * report service that shares it.

	// * Start billing lifecycle worker (hourly): finalizes at-period-end
	// * cancellations, expires dunning past BILLING_DUNNING_DAYS (canceling the
	// * Mollie subscription), and runs the weekly OSS threshold check. Uses the
	// * distributed lock so only one instance runs it when horizontally scaled.
	// * Cloud only, like the two billing workers below: the Community Edition has no billing.
	// * It is handed the payment webhook's own code, with the webhook's collaborators (registerBillingRoutes), to apply
	// * a renewal try whose webhook never came from Mollie's record of it.
	molliePayments := api.NewMolliePaymentProcessor(db, cfg, alerter, c.odoo, c.relay, c.sos, gscTriggerSync, pageviewLimiter)
	billingLifecycle := jobs.NewBillingLifecycleWorker(db, cfg, alerter, distLock, 1*time.Hour, molliePayments, featureFlags)
	go billingLifecycle.Start(workerCtx)
	slog.Info("billing lifecycle worker started", "interval", "1h")

	// * Start billing Odoo-sync worker (5 min): retries invoice/credit-note syncs
	// * for mirror rows left pending/failed by the request-path attempt, honouring
	// * the per-row exponential backoff, and pages ops after repeated failures.
	// * Drives the same durable odoosync engine the webhook/handler paths use.
	odooSyncEngine := odoosync.Deps{DB: db, Cfg: cfg, OdooClient: c.odoo, Relay: c.relay, SOS: c.sos, Alerter: alerter}
	billingOdooSync := jobs.NewBillingOdooSyncWorker(db, odooSyncEngine, alerter, distLock, 5*time.Minute)
	go billingOdooSync.Start(workerCtx)
	slog.Info("billing odoo sync worker started", "interval", "5m")

	// * Start Mollie balance-sync worker (6h): mirrors the Mollie organization
	// * balance ledger into a local table, books each transaction into the Odoo
	// * MOL1 bank journal, and files Mollie's monthly fee invoices as draft vendor
	// * bills. No-ops entirely when MOLLIE_ORG_TOKEN is empty or Odoo is
	// * unconfigured. Uses the distributed lock so only one instance runs it when
	// * horizontally scaled.
	mollieBalanceSync := jobs.NewMollieBalanceSyncWorker(db, cfg, alerter, distLock, 6*time.Hour)
	go mollieBalanceSync.Start(workerCtx)
	slog.Info("mollie balance sync worker started", "interval", "6h")
}

func (c *cloudServices) registerBillingRoutes(router *gin.Engine, db *database.Client, cfg *config.Config, rdb *redis.Client,
	sessionMarks redis.Cmdable, requirePerm func(permissions.Permission) gin.HandlerFunc, alerter *alerts.Alerter,
	pageviewLimiter *ratelimit.PageviewLimiter, gscTriggerSync func(string), featureFlags features.Flags) {
	// * Billing endpoints (protected, require organization context)
	billingGroup := router.Group("/api/billing")
	billingGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	billingGroup.Use(api.RequireAuth())
	billingGroup.Use(api.CSRFMiddleware())
	billingGroup.Use(api.RequireJSONContentType())
	// * PULSE-89: ResolveTeam/RequireTeam sit immediately BEFORE the existing
	// * RequireOrganization — in header mode RequireOrganization then sees
	// * whatever ResolveTeam resolved (or nothing, which RequireTeam has
	// * already turned into a 403); in claim mode both are no-ops and
	// * RequireOrganization is unchanged.
	billingGroup.Use(api.ResolveTeam(db))
	billingGroup.Use(api.RequireTeam())
	billingGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		billingGroup.GET("/subscription", requirePerm(permissions.BillingView), api.GetSubscriptionHandler(db, cfg.BillingDunningDays))
		// The team's open offer, if one can still be accepted (migration 286); accepted through /checkout with offer_id.
		billingGroup.GET("/offer", requirePerm(permissions.BillingView), api.GetBillingOfferHandler(db))
		billingGroup.POST("/checkout", requirePerm(permissions.BillingManage), api.CreateCheckoutHandler(db, cfg))
		billingGroup.POST("/portal", requirePerm(permissions.BillingManage), api.CreatePortalHandler(db, cfg))
		// The open-source programme's claim leg (design doc §4c): burns the
		// mailed single-use token and grants the plan to the caller's org.
		// BillingManage because it changes the workspace's plan.
		billingGroup.POST("/claim-opensource", requirePerm(permissions.BillingManage), api.ClaimOpenSourceApplicationHandler(db))
		billingGroup.POST("/cancel", requirePerm(permissions.BillingManage), api.CancelSubscriptionHandler(db, pageviewLimiter))
		billingGroup.POST("/resume", requirePerm(permissions.BillingManage), api.ResumeSubscriptionHandler(db, cfg, alerter))
		billingGroup.POST("/change-plan", requirePerm(permissions.BillingManage), api.ChangePlanHandler(db, cfg, c.odoo, alerter, gscTriggerSync, pageviewLimiter))
		billingGroup.POST("/estimate-change", requirePerm(permissions.BillingView), api.EstimateChangePlanHandler(db, cfg))
		billingGroup.GET("/invoices", requirePerm(permissions.BillingView), api.GetInvoicesHandler(db))
		billingGroup.GET("/invoices/:invoiceId/pdf", requirePerm(permissions.BillingView), api.GetInvoicePDFHandler(db, c.odoo, c.sos))
		billingGroup.POST("/calculate-vat", requirePerm(permissions.BillingView), api.CalculateVATHandler(db, cfg))
		billingGroup.PATCH("/settings", requirePerm(permissions.BillingManage), api.UpdateBillingSettingsHandler(db))
		billingGroup.POST("/update-payment-method", requirePerm(permissions.BillingManage), api.UpdatePaymentMethodHandler(db, cfg))
		// * A past-due team's open amount paid in one click with the saved payment method (ruling R164, migration 321),
		// * or Mollie's checkout for it: the owner's, as the card change is. A paid one is applied through the payment
		// * webhook's own code before the answer. Open to every team since ruling R238 (no beta gate).
		billingGroup.POST("/pay-now", requirePerm(permissions.BillingManage), api.PayNowHandler(db, cfg,
			api.NewMolliePaymentProcessor(db, cfg, alerter, c.odoo, c.relay, c.sos, gscTriggerSync, pageviewLimiter)))
		// * What became of that update, asked by the Billing page on its return from Mollie before it says anything.
		billingGroup.GET("/payment-method-update", requirePerm(permissions.BillingManage), api.PaymentMethodUpdateStatusHandler(db))
	}

	// * Mollie webhook (public — Mollie POSTs payment status updates here; no auth
	// * middleware). Rate-limited on the "cheap" tier (1000/min), whose key includes
	// * the request path and is IP-keyed for unauthenticated callers. This keeps a
	// * bound so unauthenticated POSTs can't fan out unbounded Mollie API calls
	// * (P2-15) WITHOUT sharing the 300/min general IP bucket — which Mollie's own
	// * burst + retry traffic would otherwise trip.
	router.POST("/api/webhooks/mollie",
		api.TieredRateLimitMiddleware(rdb, cfg, "cheap"),
		api.MollieWebhookHandler(db, cfg, alerter, c.odoo, c.relay, c.sos, gscTriggerSync, pageviewLimiter))
}

func (c *cloudServices) registerMarketingRoutes(router *gin.Engine, db *database.Client, cfg *config.Config, rdb *redis.Client,
	featureFlags features.Flags) {
	// * The Community Edition's daily check-in (api.CEPingHandler): a self-hosted server's version and install id, answered
	// * with the newest release. Public, limited per caller like the contact form.
	router.POST("/api/v1/ce/ping", api.RateLimitMiddleware(rdb, cfg, "general"), api.CEPingHandler(api.RecordCEPing(db.DB), cfg))

	// * Prices endpoint (public, no auth required)
	router.GET("/api/billing/prices", api.GetPricesHandler())
	router.GET("/api/billing/catalog", api.GetCatalogHandler())

	// * Contact form endpoint (public marketing surface) — IP rate-limited,
	// * captcha-gated in the handler, delivered via Relay only.
	router.POST("/api/contact", api.RateLimitMiddleware(rdb, cfg, "general"), api.ContactHandler(c.relay, cfg, c.captcha))

	// * The cookie and tracker scanner and the analytics detector (pulse.ciphera.net/tools, 18-11-2026,
	// * an internal note): public, captcha-gated, limited per visitor and per
	// * day, behind the kill switch site-scan-disabled (fails closed). Mounted only with a scan runner configured.
	if scanRunner := sitescan.NewRunner(cfg.ScanRunnerURL, cfg.ScanRunnerToken); scanRunner != nil {
		api.MountSiteScan(router, featureFlags, rdb, scanRunner, c.captcha, nil, api.RateLimitMiddleware(rdb, cfg, "general"))
	}
}

// registerAccounts: Cloud's people sign in at Ciphera ID, which answers /api/v1/auth itself.
func (*cloudServices) registerAccounts(*gin.Engine, *database.Client, *config.Config, *redis.Client, redis.Cmdable,
	*alerts.Alerter, *dataimport.Notifier) {
}

func (c *cloudServices) registerNotificationPreferences(router *gin.Engine, cfg *config.Config, rdb *redis.Client, sessionMarks redis.Cmdable) {
	// * Notification preferences (protected; user-scoped)
	notificationsGroup := router.Group("/api/v1/notifications")
	notificationsGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	notificationsGroup.Use(api.RequireAuth())
	notificationsGroup.Use(api.CSRFMiddleware())
	notificationsGroup.Use(api.RequireJSONContentType())
	notificationsGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		// §7.3: both handlers PROXY to Iris. Pulse notifications are email-only
		// since 20-10-2026: the six in-app inbox routes (list, read, unread,
		// read-all, dismiss, deliveries) went with the bell, and what is left is
		// the per-category email switch of Account → Notifications.
		notificationsGroup.GET("/preferences", api.GetPrefsHandler(c.iris))
		notificationsGroup.PUT("/preferences", api.UpdatePrefsHandler(c.iris, c.relay))
	}
}

func (c *cloudServices) mountTeamNames(workerCtx context.Context, meGroup, organizationsGroup *gin.RouterGroup, rdb *redis.Client, db *database.Client) {
	// * End-to-end encrypted team names (design an internal note §6.2):
	// * /api/v1/me/team-key and team-names, and /api/v1/organizations/:id/team-names, on the two groups above
	// * and their middleware. The team routes answer a member of the PATH's team, the person routes any
	// * signed-in person; DELETE /api/v1/me/team-names asks for no membership.
	if c.reauth.Configured() {
		api.MountTeamNames(meGroup, organizationsGroup, rdb, &api.TeamNamesRoutes{DB: db, Reauth: c.reauth, Identity: c.identity})
		// * Team members' email addresses for owners and admins (design §16): GET and PUT
		// * /api/v1/organizations/:id/team-emails, for a member of the PATH's team, and DELETE
		// * /api/v1/me/team-emails, which asks for no membership. Beside the team-names routes and under their
		// * condition: the keys these rows are sealed to are published there (/api/v1/me/team-key).
		api.MountTeamEmails(meGroup, organizationsGroup, rdb, &api.TeamEmailsRoutes{DB: db})
		// * The three size gauges (design §6.5): one count statement every 5 minutes, only where the
		// * routes run.
		go jobs.StartTeamNamesGauges(workerCtx, db)
	} else {
		slog.Warn("REAUTH_CONSUME_PULSE_SECRET is unset: the team-names and team-emails routes are not mounted (no key could be reset without it)")
	}
}

func (c *cloudServices) registerInternalRoutes(router *gin.Engine, db *database.Client, cfg *config.Config, alerter *alerts.Alerter,
	importNotifier *dataimport.Notifier, featureFlags features.Flags, featuresView features.AdminView,
	weeklySummary *jobs.WeeklySummaryJob, monthlySummary *jobs.MonthlySummaryJob, yearlySummary *jobs.YearlySummaryJob) {
	// * Internal service-to-service endpoints. Auth is enforced by the groups, not per
	// * handler — a route added here is authenticated by construction rather than by
	// * the author remembering to check.
	// *
	// * SEC-14: two callers, each with its own key that opens only its own group.
	// * 🔴 Register every route on internalID or internalAdmin, NEVER on internalGroup
	// * itself: a route there would accept any caller's key, which is the shared
	// * secret's blast radius this split exists to remove.
	internalGroup := router.Group("/internal")
	internalGroup.Use(api.InternalAuthMiddleware(cfg))
	{
		// * ── ciphera-id's surface (id-backend's account-erasure cascade) ──
		internalID := internalGroup.Group("", api.RequireInternalCaller("users", api.InternalCallerID))
		internalID.POST("/audit", api.InternalAuditHandler(db, cfg))
		internalID.POST("/users/:user_id/scrub-notifications", api.InternalScrubUserNotificationsHandler(db, cfg, c.iris))
		// P6 (28-08-2026): the FULL per-user cascade. scrub-notifications above
		// reaches two tables; this reaches memberships, preferences, digest claims,
		// the plaintext actor_email in org_audit_log and org-less sites, and writes
		// the tombstone that stops a still-valid session JWT re-creating the
		// membership it just deleted. Same nil-actor /internal contract — there is
		// no operator behind a ciphera-id service call.
		internalID.POST("/users/:user_id/erase", api.InternalEraseUserHandler(db, c.iris, alerter, importNotifier))
		// PULSE-91 (design §7 Phase 4): ciphera-id's read before it gates
		// DELETE /api/v1/auth/user or Warden's operator erase — the
		// sole-owner rule now lives here, where the teams do.
		internalID.GET("/users/:user_id/erase-blockers", api.InternalErasureBlockersHandler(db))
		// PULSE-94 Phase 7: every other /internal/organizations/* route is
		// gone — DELETE /:id, POST/DELETE .../members, .../transfer-ownership
		// and GET .../summary — Pulse has been the sole writer of team
		// membership since Phase 5, and ciphera-id no longer calls any of
		// them. /organizations/:id/notify is gone too: nothing ever called
		// it (an internal note).

		// * ── Warden's admin surface ────────────────────────────────────────
		// * THE ONLY admin surface, since P3 deleted /api/admin (27-08-2026).
		// * Behind Warden's own key (INTERNAL_SECRET_WARDEN) so Warden drives it
		// * without a user session.
		// *
		// * These were mounted here in P2 while /api/admin was still live,
		// * deliberately rather than teaching that group a second credential —
		// * which would have meant threading a "skip me" flag through
		// * AuthMiddleware -> RequireAuth -> CSRF -> AdminMiddleware, i.e.
		// * making CSRF conditional on a header in a live, security-sensitive
		// * chain. Mounting a second group instead is what turned P3 from a
		// * migration into a deletion.
		// *
		// * ⚠️ Writes here need X-Operator-Id (see api.adminActor) because
		// * there is no authenticated user to attribute them to.
		// * ── Dittofeed's surface: lifecycle messages it decided are due ──────
		// * Behind Dittofeed's own key (INTERNAL_SECRET_DITTOFEED, its webhook secret). Dittofeed decides WHEN;
		// * jobs.DeliverLifecycleMessage re-checks the fact against Pulse's own tables, applies the kill
		// * switches and produces to Iris under the lifecycle types' dedup keys (plan
		// * an internal note, "Message path: the build").
		internalLifecycle := internalGroup.Group("/lifecycle/v1", api.RequireInternalCaller("lifecycle", api.InternalCallerDittofeed))
		internalLifecycle.POST("/messages", api.LifecycleMessagesHandler(func(ctx context.Context, m jobs.LifecycleMessage) (jobs.LifecycleDelivery, error) {
			return jobs.DeliverLifecycleMessage(ctx, db, featureFlags, c.lifecycleRules, m, time.Now())
		}))

		internalAdmin := internalGroup.Group("/admin", api.RequireInternalCaller("admin", api.InternalCallerWarden))
		{
			internalAdmin.GET("/orgs", api.ListAdminOrgsHandler(db))
			internalAdmin.GET("/orgs/:id", api.GetAdminOrgHandler(db))
			internalAdmin.GET("/orgs/:id/members", api.AdminOrgMembersHandler(db))
			// Warden's events history: a team's billed events per calendar month, the last 12 (28-11-2026).
			internalAdmin.GET("/orgs/:id/usage/history", api.AdminOrgUsageHistoryHandler(db))
			// OPS-16: every membership at once, for Warden's people list.
			internalAdmin.GET("/memberships", api.AdminMembershipsHandler(db))
			internalAdmin.GET("/orgs/:id/audit", api.AdminOrgAuditHandler(db))
			// Payments and credit notes. "I was charged twice" is a question
			// about a LIST, and organization_billing holds one payment id.
			internalAdmin.GET("/orgs/:id/invoices", api.AdminOrgInvoicesHandler(db))
			internalAdmin.POST("/orgs/:id/grant-plan", api.GrantPlanHandler(db))
			// Offers (migration 286): a price agreed with one team, accepted through the normal checkout. Making and
			// withdrawing one require X-Operator-Id; the preview stores nothing.
			internalAdmin.GET("/orgs/:id/offers", api.AdminListOffersHandler(db))
			internalAdmin.POST("/orgs/:id/offers", api.AdminMakeOfferHandler(db, cfg))
			internalAdmin.POST("/orgs/:id/offers/preview", api.AdminPreviewOfferHandler(db, cfg))
			internalAdmin.POST("/orgs/:id/offers/:offerId/withdraw", api.AdminWithdrawOfferHandler(db))
			// Refunds money at Mollie. The credit note is booked by Mollie's own
			// refund webhook, through the same per-refund path a dashboard refund
			// takes — one writer for one economic object.
			internalAdmin.POST("/orgs/:id/refund", api.AdminRefundPaymentHandler(db))
			// PULSE-92 Phase 5 (§3, §4): Warden's operator-initiated ownership
			// transfer, moved here from ciphera-id (internal_warden_org_transfer.go).
			internalAdmin.POST("/orgs/:id/transfer-ownership", api.AdminTransferOwnershipHandler(db, cfg))
			// * D5 (28-08-2026): per-site ingest drops. 🔴 OPERATOR-ONLY —
			// * the `reason` slugs are the internal drop taxonomy and must
			// * never be reachable from a customer route. Mounted here and
			// * nowhere else; a route test asserts that.
			internalAdmin.GET("/sites/:id/ingest-drops", api.AdminSiteIngestDropsHandler(db))
			// * The previous bot filter's console (/quarantine/*, /cerberus/*, /reputation*) went with its code on
			// * 26-11-2026 (Cerberus v2).
			// * The bot filter's page (Cerberus v2, design §7 phase 4b): two reads and the one write. Operator-only:
			// * TestAdminBotfilterConsole_IsMountedOnlyOnTheInternalAdminSurface pins each.
			internalAdmin.GET("/botfilter/overview", api.AdminBotfilterOverviewHandler(c.botfilterConsole))
			internalAdmin.GET("/botfilter/sites/:id/samples", api.AdminBotfilterSamplesHandler(c.botfilterConsole))
			internalAdmin.POST("/botfilter/sites/:id/sessions/:session/release", api.AdminBotfilterReleaseHandler(c.botfilterConsole))
			internalAdmin.POST("/notifications/audience", api.AdminBroadcastAudienceHandler(db))
			internalAdmin.POST("/notifications/broadcast", api.AdminBroadcastNotificationHandler(db, c.iris))
			// * The weekly summary: what a workspace's week would send (read-only), and one member's test send
			// * through the real path (X-Operator-Id required; the recipient must be a member).
			internalAdmin.GET("/weekly-summary/preview", api.AdminWeeklySummaryPreviewHandler(weeklySummary))
			internalAdmin.POST("/weekly-summary/test-send", api.AdminWeeklySummaryTestSendHandler(weeklySummary))
			// * The monthly summary's two: what a workspace's month would send, and one member's test send.
			internalAdmin.GET("/monthly-summary/preview", api.AdminMonthlySummaryPreviewHandler(monthlySummary))
			internalAdmin.POST("/monthly-summary/test-send", api.AdminMonthlySummaryTestSendHandler(monthlySummary))
			// * The yearly summary's two: what a workspace's year would send, and one member's test send.
			internalAdmin.GET("/yearly-summary/preview", api.AdminYearlySummaryPreviewHandler(yearlySummary))
			internalAdmin.POST("/yearly-summary/test-send", api.AdminYearlySummaryTestSendHandler(yearlySummary))
			internalAdmin.GET("/daily-summary/preview", api.AdminDailySummaryPreviewHandler(c.dailySummary))
			internalAdmin.POST("/daily-summary/test-send", api.AdminDailySummaryTestSendHandler(c.dailySummary))
			// * The lifecycle emails that go out next, per workspace and when (read-only; workspace names and email
			// * types only, never a person, an address or a domain).
			internalAdmin.GET("/lifecycle/upcoming", api.AdminLifecycleUpcomingHandler(c.lifecycleUpcoming))
			// * The inactive-workspace rule as the operator sees it (Warden's Inactivity page): every workspace's quiet,
			// * the days its warnings and deletion fall on, its members and whose account goes too, and whether a kill
			// * switch stops the job. Read-only; workspace names and account ids, never an address.
			internalAdmin.GET("/inactivity", api.AdminInactivityHandler(db, featureFlags))
			// * Billing as the operator sees it (Warden's Billing page, 30-11-2026): this month's and last month's revenue,
			// * the paying teams, the failed and overdue payments, the scheduled changes, the grants and the money going
			// * back. Read-only; team names, amounts and days, never an address or a VAT number.
			internalAdmin.GET("/billing", api.AdminBillingHandler(db, cfg))
			// * How new teams heard about Pulse (Warden's weekly page, rulings R166 to R169): per ISO week of a team's
			// * creation and per answer, the teams created and how many of them pay today. Read-only; counts only, never
			// * a team's id, name or slug, nor the words a team added under Other.
			internalAdmin.GET("/heard-from/weekly", api.AdminHeardFromWeeklyHandler(db))
			// * Every live site (Warden's Sites page): its team, install state, last event, uptime monitors, newest
			// * performance check per strategy and billed events this UTC month. Read-only; site ids, domains, team
			// * names, statuses and counts, never an address.
			internalAdmin.GET("/sites", api.AdminSitesHandler(db))
			// * Every kill switch as this replica acts on it now (Warden's Switches and betas page): engaged, released,
			// * or unknown before the rules load, with what engaging each one stops; and every beta in Pulse's list with
			// * its state and the teams that have it on (team ids read from Postgres, evaluated in memory), plus the
			// * flags Unleash treats as betas that the list does not name. Read-only; flag names and counts only. A
			// * switch is turned on or off, and a beta released, in Unleash, never here. Read through featuresView,
			// * never featureFlags, so it counts no use in Unleash.
			internalAdmin.GET("/switches", api.AdminSwitchesHandler(featuresView, db))
			// * Who uses the public API and which AI assistants are connected (Warden's API and MCP page, 30-11-2026):
			// * every key and connection with its state and what the usage trail recorded, never a key, a token or a
			// * hash. The revoke ends one connection by the same revoke Settings → MCP uses, reason 'operator', with
			// * the operator resolved from X-Operator-Id before anything changes.
			internalAdmin.GET("/api-usage", api.AdminAPIUsageHandler(db, cfg.APIKeyUsageRetentionDays))
			internalAdmin.POST("/mcp/grants/:id/revoke", api.AdminRevokeMCPGrantHandler(db))
			// * Open Source programme queue (02-09-2026). The decide is a
			// * PROGRAMME decision, not a billing one — the grant is still
			// * POST /orgs/:id/grant-plan above, deliberately separate, because
			// * an anonymous applicant has no organisation to grant to yet.
			internalAdmin.GET("/opensource-applications", api.AdminListOpenSourceApplicationsHandler(db))
			internalAdmin.POST("/opensource-applications/:id/decide", api.AdminDecideOpenSourceApplicationHandler(db, c.relay, cfg))
			internalAdmin.POST("/opensource-applications/:id/resend-claim", api.AdminResendOpenSourceClaimLinkHandler(db, c.relay, cfg))
		}
	}
}

// lifecycleRuleFloor parses a lifecycle email's NOT_BEFORE floor for the message path's rules. The four
// lifecycle emails are no longer jobs (Dittofeed's journeys decide when, 05-11-2026), so a missing or
// non-RFC3339 floor starts nothing and stops nothing: it leaves that type unconfigured, and every message a
// journey asks for is skipped (not_configured), loudly, rather than judged with no floor.
func lifecycleRuleFloor(kind, env, value string) (time.Time, bool) {
	if value == "" {
		slog.Error(kind + " messages are skipped — " + env + " is required")
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		slog.Error(kind+" messages are skipped — "+env+" is not RFC3339", "value", value, "error", err)
		return time.Time{}, false
	}
	return t, true
}

// logLifecycleRules prints, once at boot, every rule the lifecycle message path judges by, the nudge's excluded
// owners in full. The jobs printed theirs when they started; with them gone nothing else does, and an exclusion
// list nobody can see is how a rule quietly stops doing what it claims. A type left unconfigured by its floor is
// false here and has already logged why (lifecycleRuleFloor).
func logLifecycleRules(r jobs.LifecycleMessageRules) {
	attrs := []any{"nudge", r.Nudge != nil, "first_data", r.FirstData != nil,
		"install_stalled", r.InstallStalled != nil, "dormant", r.Dormant != nil,
		"install_still_silent", r.InstallStillSilent != nil}
	if n := r.Nudge; n != nil {
		attrs = append(attrs, "nudge_not_before", n.NotBefore.Format(time.RFC3339), "nudge_after_days", n.AfterDays,
			"nudge_step2_after_days", n.Step2AfterDays, "nudge_window_days", n.WindowDays,
			"nudge_excluded_owner_ids", n.ExcludedOwnerIDs)
	}
	if f := r.FirstData; f != nil {
		attrs = append(attrs, "first_data_not_before", f.NotBefore.Format(time.RFC3339), "first_data_window_days", f.WindowDays)
	}
	if i := r.InstallStalled; i != nil {
		attrs = append(attrs, "install_stalled_not_before", i.NotBefore.Format(time.RFC3339),
			"install_stalled_after_hours", i.AfterHours, "install_note_after_days", i.NoteAfterDays,
			"install_final_after_days", i.FinalAfterDays, "install_live_after_days", i.LiveAfterDays,
			"install_last_after_days", i.LastAfterDays)
	}
	if d := r.Dormant; d != nil {
		attrs = append(attrs, "dormant_not_before", d.NotBefore.Format(time.RFC3339), "dormant_after_days", d.AfterDays)
	}
	if q := r.InstallStillSilent; q != nil {
		attrs = append(attrs, "install_still_silent_not_before", q.NotBefore.Format(time.RFC3339),
			"install_still_silent_after_days", q.AfterDays)
	}
	if !r.IntegrationsNotBefore.IsZero() {
		attrs = append(attrs, "integrations_not_before", r.IntegrationsNotBefore.Format(time.RFC3339))
	}
	if !r.WelcomeNotBefore.IsZero() {
		attrs = append(attrs, "welcome_not_before", r.WelcomeNotBefore.Format(time.RFC3339))
	}
	attrs = append(attrs, "dunning_days", r.DunningDays)
	slog.Info("lifecycle message rules", attrs...)
}
