//go:build community

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ciphera/pulse-backend/internal/accounts"
	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/avatars"
	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
	"github.com/ciphera/pulse-backend/internal/ceauth"
	"github.com/ciphera/pulse-backend/internal/ceping"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// What the Community Edition's server wires in place of Cloud's own services and operations (cloud.go has the same
// names). It has none of Ciphera's services: no relay, Iris, Ciphera ID, captcha, Dittofeed, Mollie, Odoo, invoice
// bucket, spool or Warden. So every start below starts nothing, every route group mounts nothing, and every
// accessor answers a nil interface, which the shared code reads as "not there". Its own accounts (Phase 2) take the
// places they leave, and in the paid edition its own sender (plan, Phase 3: community_mail_paid.go); the free edition
// sends no email (community_mail_free.go).

type cloudServices struct {
	// auth is the edition's own accounts (internal/ceauth), built by registerAccounts.
	auth *ceauth.Service
	// ceMail is the paid edition's email (the mailer and the notification sender); empty in the free edition.
	ceMail
}

// editionCHReadSurfaces: the Community Edition has no read surface of its own (knownCHReadSurfaceList).
func editionCHReadSurfaces() []string { return nil }

// wireBillingUsageCH: no billing.
func wireBillingUsageCH(*chdash.Client, *config.Config) {}

// attachEntitledLimit: no plans to pay for, so every site keeps the event rate limiter's flat floor.
func attachEntitledLimit(*ratelimit.EventRateLimiter, *database.Client) string { return "1000/min" }

// alertSender: no mail transport yet, so an ops alert is counted as skipped (internal/alerts).
func (*cloudServices) alertSender() alerts.Sender { return nil }

// startOperatorChecks: no plan caps (the usage checker) and no fleet to watch (install health).
func (*cloudServices) startOperatorChecks(ctx context.Context, db *database.Client, cfg *config.Config, _ *alerts.Alerter,
	_ *ratelimit.PageviewLimiter, lock *distributed.Lock, _ *chdash.Client) {
	// * The daily check-in (D7, D14; internal/ceping): on unless PULSE_TELEMETRY=off. Its answer is the update notice.
	if !cfg.Telemetry {
		slog.Info("ping: off (PULSE_TELEMETRY=off); nothing is sent and there is no update notice")
		return
	}
	url := cfg.PingURL
	if url == "" {
		url = ceping.DefaultURL
	}
	ceping.New(db.DB, url, api.Version, lock).Start(ctx)
}

// startColumnFillCanary: an operator's canary for Ciphera's own pipeline.
func (*cloudServices) startColumnFillCanary(context.Context, *database.Client, bool, *chdash.Client, *distributed.Lock) {
}

// startDayState builds the per-day state inside the server, where Cloud runs cmd/pulse-daystate as a Deployment of its
// own: on the server's Postgres pool and ClickHouse, with CLICKHOUSE_DAYSTATE_USERNAME's login when set and the
// server's otherwise. Ranges past DASHBOARD_CH_MAX_RANGE read this state, so a builder that cannot start, or stops,
// ends the process: the platform restarts it, which beats a dashboard whose long ranges have stopped moving.
func (*cloudServices) startDayState(ctx context.Context, db *database.Client, cfg *config.Config) {
	user, password := cfg.ClickHouseDaystateUsername, cfg.ClickHouseDaystatePassword
	if user == "" {
		user, password = cfg.ClickHouseUsername, cfg.ClickHousePassword
	}
	dcfg, err := daystatebuilder.ForServer(cfg.DatabaseURL, cfg.ClickHouseAddr, user, password, cfg.ClickHouseDatabase)
	if err != nil {
		log.Fatalf("FATAL: day-state builder: %v", err)
	}
	if err := daystatebuilder.Start(ctx, dcfg, db.GetDB, func(err error) {
		log.Fatalf("FATAL: the day-state builder stopped: %v", err)
	}); err != nil {
		log.Fatalf("FATAL: day-state builder: %v", err)
	}
	// This builder runs this binary's definition, so a day built under another one is a day it rebuilds: a long range
	// waiting for such days is answered "try again in a moment" (internal/api daystate_preparing.go).
	api.SetDaystateBuilderInProcess()
	slog.Info("day-state builder running in the server", "clickhouse_login", user,
		"open_day", dcfg.OpenDayEnabled, "backfill_days", dcfg.BackfillDays)
}

func (*cloudServices) startIdentityAndMessaging(*config.Config) {}

// avatarSeeds: no account service yet; everyone is drawn from their id.
func (*cloudServices) avatarSeeds() avatars.SeedSource { return nil }

// startMessagingJobs: no Iris. In the paid edition the edition's own sender takes its place at the notification
// chokepoint (startNotificationSender); the free edition sends no email, and the chokepoint drops every notification
// (internal/database). Inactive workspaces are never deleted.
func (*cloudServices) startMessagingJobs(context.Context, *database.Client, *config.Config, *alerts.Alerter,
	*distributed.Lock, features.Flags) {
}

// startLifecycle: no Dittofeed, so no lifecycle emails and no routed sends.
func (*cloudServices) startLifecycle(context.Context, *database.Client, *config.Config, *distributed.Lock, features.Flags) {
}

// startInstallLooks: the look before an install reminder serves Cloud's lifecycle email, which the Community Edition
// does not send.
func (*cloudServices) startInstallLooks(context.Context, *database.Client, *performance.Runner, *distributed.Lock, features.Flags) {
}

func (*cloudServices) startObjectStorage(*config.Config) {}

// startWorkspaceTraffic: its facts are for the lifecycle feed only.
func (*cloudServices) startWorkspaceTraffic(context.Context, *database.Client, *api.SummaryReader, *distributed.Lock,
	features.Flags) {
}

// startDailySummary: it is addressed through Iris's opt-ins until the edition keeps its own (plan, Phase 3).
func (*cloudServices) startDailySummary(context.Context, *database.Client, *config.Config, *api.SummaryReader,
	*distributed.Lock, features.Flags) {
}

// buildLifecycleUpcoming: Warden's view.
func (*cloudServices) buildLifecycleUpcoming(*database.Client, *jobs.WeeklySummaryJob, *jobs.MonthlySummaryJob,
	*jobs.YearlySummaryJob, features.Flags) {
}

func (*cloudServices) startCaptcha(*config.Config) {}

// shareChallenge: no captcha, so a share link's password gets the per-site attempt limit instead (internal/api).
func (*cloudServices) shareChallenge() api.ShareChallenge { return nil }

// membershipPusher: no member mirror to keep current.
func (*cloudServices) membershipPusher() api.MembershipPusher { return nil }

// messagingEraser: nothing is held outside Pulse's own database.
func (*cloudServices) messagingEraser() api.MessagingEraser { return nil }

// accountDirectory: the edition's own accounts (registerAccounts runs first). A nil service is answered as a nil
// interface, never as a typed nil the shared code would read as present.
func (c *cloudServices) accountDirectory() accounts.Directory {
	if c.auth == nil {
		return nil
	}
	return c.auth
}

// registerAccounts mounts the edition's own accounts under /api/v1/auth: the calls the dashboard sends to Ciphera
// ID in Cloud (internal/ceauth; plan §13).
func (c *cloudServices) registerAccounts(router *gin.Engine, db *database.Client, cfg *config.Config, rdb *redis.Client,
	sessionMarks redis.Cmdable, alerter *alerts.Alerter, importNotifier *dataimport.Notifier) {
	var marks redis.Cmdable
	if rdb != nil {
		marks = rdb
	}
	// * The account emails: the paid edition's sender when email is connected (accountMail,
	// * community_mail_paid.go); the free edition sends none.
	c.auth = ceauth.New(db.DB, marks, cfg.JWTSecret, cfg.PublicURL, []byte(cfg.EncryptionKey), ceauth.Options{
		AllowSignup: cfg.AllowSignup,
		Invites:     inviteCheck{db: db, key: cfg.InviteLinkHMACKey},
		Erase:       newInProcessEraser(api.InternalEraseUserHandler(db, c.messagingEraser(), alerter, importNotifier)),
		MailOptions: c.accountMail(),
		AppURL:      strings.TrimRight(cfg.FrontendURL, "/"),
		SetupCode:   cfg.SetupCode,
	})
	g := router.Group("/api/v1/auth")
	g.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	c.auth.Mount(g, api.AuthMiddleware(cfg, sessionMarks), api.RequireAuth())
	// * While the server has no account, the address that creates the first one goes in the log (review F1): the first
	// * run sends a person who opened the server without the code to look for it here.
	c.auth.LogSetupAddress(context.Background())

	// * The update notice for the server's admins (internal/ceping): the version running, the newest one the daily
	// * check-in last heard of, and whether the check-in is on at all.
	router.GET("/api/v1/ce/update", api.AuthMiddleware(cfg, sessionMarks), api.RequireAuth(), func(ctx *gin.Context) {
		admin, err := c.auth.IsInstanceAdmin(ctx.Request.Context(), ctx.GetString("userID"))
		if err != nil {
			slog.Error("update notice: look up the person", "error", err)
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong."})
			return
		}
		if !admin {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "Only the server's admins see the update notice."})
			return
		}
		n, err := ceping.ReadNotice(ctx.Request.Context(), db.DB, api.Version)
		if err != nil {
			slog.Error("update notice: read", "error", err)
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong."})
			return
		}
		ctx.Header("Cache-Control", "no-store")
		ctx.JSON(http.StatusOK, gin.H{"current_version": n.CurrentVersion, "latest_version": n.LatestVersion,
			"update_available": n.UpdateAvailable, "security": n.Security, "release_url": n.ReleaseURL,
			"checked_at": n.CheckedAt, "checks_on": cfg.Telemetry})
	})
}

// buildBotfilterConsole: Warden's page.
func (*cloudServices) buildBotfilterConsole(*database.Client, *botfilter.Lists, botfiltersettle.StatusStore, chdriver.Conn) {
}

// startDemoSite: the public demo is Cloud's marketing.
func (*cloudServices) startDemoSite(context.Context, *database.Client, *config.Config, *realtime.Tracker,
	*aggregator.Aggregator, *chdash.Client, *distributed.Lock) func() {
	return func() {}
}

// startSpoolReplay: no edge spool.
func (*cloudServices) startSpoolReplay(context.Context, *config.Config, gin.HandlerFunc, gin.HandlerFunc,
	*distributed.Lock, features.Flags) {
}

// registerDebugRoutes: Cloud's debug routes.
func (*cloudServices) registerDebugRoutes(*gin.RouterGroup, *config.Config) {}

// registerProgrammeIntake: Ciphera's programmes.
func (*cloudServices) registerProgrammeIntake(*gin.RouterGroup, *database.Client, *redis.Client, *config.Config) {
}

func (*cloudServices) startBilling(context.Context, *database.Client, *config.Config, *alerts.Alerter, *distributed.Lock,
	*ratelimit.PageviewLimiter, func(string), features.Flags) {
}

// registerBillingRoutes: no billing.
func (*cloudServices) registerBillingRoutes(*gin.Engine, *database.Client, *config.Config, *redis.Client, redis.Cmdable,
	func(permissions.Permission) gin.HandlerFunc, *alerts.Alerter, *ratelimit.PageviewLimiter, func(string), features.Flags) {
}

// registerMarketingRoutes: Ciphera's prices, contact form and public scanner.
func (*cloudServices) registerMarketingRoutes(*gin.Engine, *database.Client, *config.Config, *redis.Client, features.Flags) {
}

// mountTeamNames: the encrypted team names and member emails are keyed through Ciphera ID's re-auth; the Community
// Edition stores them readable (plan §9) and answers them itself: GET /api/v1/organizations/:id/people, on the same
// group as Cloud's team-names routes (internal/ceauth/people.go).
func (c *cloudServices) mountTeamNames(_ context.Context, _ *gin.RouterGroup, organizationsGroup *gin.RouterGroup, _ *redis.Client,
	_ *database.Client) {
	if c.auth == nil {
		slog.Error("accounts are not set up before the team routes: GET /api/v1/organizations/:id/people is not mounted")
		return
	}
	c.auth.MountTeamPeople(organizationsGroup)
}

// registerInternalRoutes: no Ciphera ID, Dittofeed or Warden to call /internal.
func (*cloudServices) registerInternalRoutes(*gin.Engine, *database.Client, *config.Config, *alerts.Alerter,
	*dataimport.Notifier, features.Flags, features.AdminView, *jobs.WeeklySummaryJob, *jobs.MonthlySummaryJob,
	*jobs.YearlySummaryJob) {
}

// inviteCheck answers whether an invite link's code may still be used, with the same rules and words as the invite
// link's own preview (internal/api.GetInviteLinkPreviewHandler), for sign-up by invite (internal/ceauth).
type inviteCheck struct {
	db  *database.Client
	key []byte
}

func (i inviteCheck) UsableInvite(ctx context.Context, code string) error {
	link, err := i.db.GetInviteLinkByCode(ctx, code, i.key)
	if errors.Is(err, database.ErrInviteLinkNotFound) {
		return &ceauth.InviteError{Reason: "not_found", Message: "Invite link not found."}
	}
	if err != nil {
		return err
	}
	switch {
	case !link.IsActive:
		return &ceauth.InviteError{Reason: "revoked", Message: "This invite link is no longer valid."}
	case link.ExpiresAt.Before(time.Now()):
		return &ceauth.InviteError{Reason: "expired", Message: "This invite link has expired."}
	case link.MaxUses != nil && link.UseCount >= *link.MaxUses:
		return &ceauth.InviteError{Reason: "exhausted", Message: "This invite link has reached its use limit."}
	}
	return nil
}

// inProcessEraser runs Pulse's erasure of a person for an account deletion (internal/ceauth): the handler Ciphera ID
// calls over the internal network in Cloud (POST /internal/users/:user_id/erase), called here inside the process
// with the same body, so the Community Edition erases exactly what Cloud erases.
type inProcessEraser struct{ engine *gin.Engine }

func newInProcessEraser(h gin.HandlerFunc) inProcessEraser {
	engine := gin.New()
	engine.POST("/erase/:user_id", h)
	return inProcessEraser{engine: engine}
}

func (e inProcessEraser) EraseUser(ctx context.Context, userID string, confirmed []string) (int, []byte, error) {
	body, err := json.Marshal(map[string]any{"confirmed_organization_ids": confirmed})
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/erase/"+url.PathEscape(userID), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	rec := &bufferedResponse{header: http.Header{}, status: http.StatusOK}
	e.engine.ServeHTTP(rec, req)
	return rec.status, rec.body.Bytes(), nil
}

// bufferedResponse keeps a handler's answer in memory (inProcessEraser).
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.wrote = true
	return b.body.Write(p)
}

func (b *bufferedResponse) WriteHeader(status int) {
	if !b.wrote {
		b.status = status
		b.wrote = true
	}
}
