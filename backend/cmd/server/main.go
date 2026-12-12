package main

import (
	"context"
	"crypto/x509"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/chimport"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/avatars"
	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/cerberus/ipclass"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/ga4"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/matomo"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/engagementbuffer"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/geoip"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/identitykey"
	"github.com/ciphera/pulse-backend/internal/ingestch"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/journeys"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/partition"
	"github.com/ciphera/pulse-backend/internal/pathcardinality"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/realtimehub"
	"github.com/ciphera/pulse-backend/internal/retention"
	"github.com/ciphera/pulse-backend/internal/safehttp"
	"github.com/ciphera/pulse-backend/internal/sendonce"
	"github.com/ciphera/pulse-backend/internal/sitepicture"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
	"github.com/ciphera/pulse-backend/internal/tracing"
	"github.com/ciphera/pulse-backend/internal/whatsnew"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

func main() {
	// * Armed first, disarmed once the listener is bound: a boot that stalls anywhere below logs one
	// * FATAL line naming the last stage, every goroutine's stack, and exits (boot_watchdog.go).
	boot := startBootWatchdog(bootDeadline(), logBootStallAndExit)

	// * Read version from VERSION file
	if v, err := os.ReadFile("VERSION"); err == nil {
		api.Version = strings.TrimSpace(string(v))
	}

	// * Load configuration
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	// * Which product this binary is (internal/edition): fixed when it was built, and already cross-checked against
	// * PULSE_EDITION by config.Load. Logged at once so that every boot says which edition started.
	slog.Info("pulse-backend edition", "edition", edition.Name, "paid_features", edition.PaidFeatures)
	// * OpenTelemetry tracing (INFRA-96, internal/tracing: the estate's shared setup with pulse's
	// * own INFRA-77 sampler), right after the config and before anything that makes a span or
	// * defers a stop (the feature-flag client below included). A missing or malformed
	// * OTEL_EXPORTER_OTLP_ENDPOINT is a refusal to start, not a silent no-op (bootTracing says why).
	// * The stop is deferred HERE, as main's first defer, so it runs LAST: after the event and
	// * engagement buffers' final flushes deferred below have recorded their spans. Bounded to
	// * tracerStopBudget. TestMainBootsTracingFirstAndStopsItLast pins all of this.
	stopTracing, err := bootTracing(cfg)
	if err != nil {
		slog.Error("tracing could not be initialised — refusing to start", "error", err)
		os.Exit(1)
	}
	defer stopTracing()
	// * OPS-27: feature flags (internal/features). Never waits for Unleash: until its first rules
	// * land, and whenever it is unreachable, every flag is off. config.Load has already refused a
	// * half or missing pair outside development. HOSTNAME is the pod name, so Unleash's
	// * Applications view tells the two replicas apart.
	// * The teams that switched beta features on (Settings → Team → Beta, migration 247): filled from
	// * Postgres once the database is open (betaOptIns.Run below), and sent to Unleash as betaFeatures.
	betaOptIns := &features.OptIns{}
	var featureFlags features.Flags
	if edition.IsCommunity() {
		// * Which keys came from SECRET_KEY (config.applyCommunitySecretKey): names only, never a value. A key an
		// * operator later sets by hand stops being derived, which this line shows.
		slog.Info("keys derived from SECRET_KEY", "keys", strings.Join(cfg.DerivedKeys, ","))
		// * The Community Edition has no Unleash and no flags for operators: fixed answers, decided when its release
		// * was cut (internal/features/community.go). Cloud-only jobs stay stopped there by their switches.
		featureFlags = features.Community(features.CommunityBetas())
	} else {
		featureFlags, err = features.New(features.Config{
			URL: cfg.UnleashURL, Token: cfg.UnleashAPIToken, InstanceID: os.Getenv("HOSTNAME"), OptIns: betaOptIns,
		})
		if err != nil {
			slog.Error("FATAL: " + err.Error())
			os.Exit(1)
		}
	}
	defer featureFlags.Close()
	// * Warden's Switches and betas page reads the rules through a second client of the same server, token and app
	// * name, with metrics off (features.NewAdminView, instance "<pod>-admin-view"): the page evaluates every beta for
	// * every team on every refresh, and through the counting client above that would mark every flag as used in
	// * Unleash. lastSeenAt is what is read before a flag no code reads any more is archived.
	featuresView, err := features.NewAdminView(features.Config{
		URL: cfg.UnleashURL, Token: cfg.UnleashAPIToken, InstanceID: os.Getenv("HOSTNAME"),
	})
	if err != nil {
		slog.Error("FATAL: " + err.Error())
		os.Exit(1)
	}
	defer featuresView.Close()
	// * Phase 4 step 4: where every ClickHouse reader of the engagement measures takes them from
	// * (CH_ENGAGEMENT_READ, internal/analytics/chevents). Set once, before anything reads.
	chevents.SetCurrent(cfg.CHEngagementRead)
	slog.Info("ClickHouse engagement read mode", "mode", cfg.CHEngagementRead.String())
	// * The ingest hot path writes ClickHouse as its OWN identity (CLICKHOUSE_INGEST_*, design
	// * §4A.14), never the writer identity: refused here when a lane is on and it is not configured.
	if err := ingestIdentityBootError(cfg); err != nil {
		slog.Error("FATAL: " + err.Error())
		os.Exit(1)
	}
	// * 🔴 INGEST_TARGET=clickhouse is THE CUT (Phase 4 step 7, an internal note
	// * 09-10-2026-phase4-ingest-design.md §4A.14): ClickHouse pulse.events is the system of record.
	// * Accepted events are written there by the ingest lane and never to Postgres `events`; engagement
	// * goes to pulse.event_engagement only; readers and the per-day state builder wait on the ingest
	// * watermark; page-rule rewrites, retention, site deletions and resets act on ClickHouse
	// * (internal/eventstore); quarantine restores write ClickHouse; the session hold is the conviction.
	// * Every combination that would leave some of that on Postgres refuses to start here
	// * (ingestCutProblems), so the cut is all or nothing.
	ingestCut := cfg.IngestTarget == config.IngestTargetClickHouse
	if ingestCut {
		if problems := ingestCutProblems(cfg); len(problems) > 0 {
			for _, p := range problems {
				slog.Error("FATAL: INGEST_TARGET=clickhouse: " + p)
			}
			os.Exit(1)
		}
		// * Cut gates 8 and 9: from here on no analytics read may answer from Postgres `events`. A
		// * read whose only implementation is Postgres (the dashboard's per-card path, an ineligible
		// * shape, a routed read ClickHouse declined) is refused with a classified error instead.
		// * The same declaration makes every event-changing write that needs a cut sink refuse until
		// * that sink is installed, instead of falling back to Postgres (ingest_cut_boot.go).
		declareIngestCut()
	}
	// * DEMO_SITE_GENERATOR=on writes the synthetic demo site into the cut's ClickHouse as the writer
	// * identity (PUL-34 PR 3b), so it refuses to start where either is missing, before anything
	// * starts (demoSiteBootError). Staging's sidecar manifest (OPS-26) gives it both: there it would
	// * fill only the pod's own ClickHouse.
	if err := demoSiteBootError(cfg, ingestCut); err != nil {
		slog.Error("FATAL: " + err.Error())
		os.Exit(1)
	}

	// * Initialize HMAC key for IP / identifier pseudonymization. Without this,
	// * privacy.HashIdentifier falls back to plain SHA-256, which is rainbow-table
	// * reversible against the IPv4 address space.
	// *
	// * config.Load now refuses to start without HMAC_KEY outside development, so
	// * the fallback below is reachable only on a developer machine.
	if cfg.HMACKey != "" {
		privacy.SetHMACKey([]byte(cfg.HMACKey))
		slog.Info("HMAC_KEY configured: identifiers HMAC-hashed for storage")
	} else {
		slog.Warn("HMAC_KEY not set — identifiers use plain SHA-256 (rainbow-table reversible). " +
			"Development only; any other environment fails to start without it.")
	}

	// * Install the test-traffic domain allowlist (write-time exclusion). Empty
	// * in production ⇒ inert: no event is ever flagged or dropped.
	api.SetTestTrafficDomains(strings.Split(cfg.TestTrafficDomains, ","))
	if strings.TrimSpace(cfg.TestTrafficDomains) != "" {
		slog.Warn("test-traffic exclusion ACTIVE — events for these domains are dropped before persistence",
			"domains", cfg.TestTrafficDomains)
	}

	// * Initialize DB-IP GeoIP database for city/region lookups
	geoip.Init(cfg.GeoIPDBPath)
	// * The place-name index an imported region code or city id resolves through (PULSE-113, M6-b):
	// * built once in the background from the same file, never on a request path. An import batch
	// * that needs it waits for it; everything else runs meanwhile. GEONAMES_DIR (the Community
	// * Edition's image sets /app/geonames) is GeoNames' own place list, read instead when the file
	// * names no place by GeoNames id or ISO code (DB-IP's free Lite database names none). Cloud
	// * leaves it unset and resolves through its own database.
	geoip.StartPlaceIndexBuild(cfg.GeoIPDBPath, strings.TrimSpace(os.Getenv("GEONAMES_DIR")))
	defer geoip.Close()

	// * Configure structured logging
	logLevel := slog.LevelInfo
	if cfg.Env == "development" {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})))

	// * Set Gin mode
	if cfg.Env == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	// * Initialize database client
	db, err := database.NewClient(cfg)
	if err != nil {
		slog.Error("failed to initialize database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	// * PULSE-236 — the ClickHouse dashboard engine's client. Only opened when DASHBOARD_ENGINE
	// * needs one (config.Load already FATALs at startup if "shadow"/"clickhouse" is set with no
	// * CLICKHOUSE_ADDR, so reaching here with Mode != "postgres" and no Addr cannot happen).
	// * It FAILS OPEN: an unreachable ClickHouse at boot is logged at ERROR (configured on but
	// * unreachable is an incident — chdash.Client.setAvailable's own doc comment) but never
	// * fatal. chdash.Open dials lazily, so the engine starts answering once ClickHouse does.
	// *
	// * 🔴 task 4 (completeness): StartAvailabilityProbe, not a one-off boot Ping — the one-off
	// * Ping used to be the only signal, which meant every eligible request kept dialing (and
	// * waiting out a connection timeout on) an unreachable ClickHouse forever, logged per
	// * request. The background probe keeps Available() current (checked by
	// * internal/api.chDashboardEligible before ever attempting a build) and IS this engine's
	// * own first probe — no separate boot Ping call needed alongside it. Close() (deferred)
	// * stops the probe and waits for its goroutine to exit before releasing the pool.
	// * 🔴 Phase 4 §4A.15: opened ONLY under the cut. pulse-cdc is retired, so without the cut nothing
	// * copies Postgres `events` into ClickHouse and the only watermark left (the ingest writer's) does
	// * not move: every ClickHouse read refuses to boot without the cut (DASHBOARD_ENGINE, DASHBOARD_CH_
	// * DAYSTATE and every CH_READ_ surface, clickHouseWithoutTheCutProblems), and with it
	// * DASHBOARD_ENGINE=clickhouse is required (ingestCutProblems). Staging and local development (no
	// * cut, every read on Postgres) open no ClickHouse reader at all.
	// * PUL-96: and chJobsClient and chCerberusClient, the same user with pools of their own
	// * (CLICKHOUSE_JOBS_MAX_OPEN_CONNS, CLICKHOUSE_CERBERUS_MAX_OPEN_CONNS) for the in-process jobs no customer
	// * request waits on and for Cerberus, so a job never holds a connection a customer's read waits for and a
	// * writer never starves Cerberus's queue. Opened together, so all are nil or none is. The three pools
	// * together are a pod's share of the pulse_dashboard profile's cap (config.go, CLICKHOUSE_MAX_OPEN_CONNS).
	var chEngineClient, chJobsClient, chCerberusClient *chdash.Client
	if ingestCut {
		chEngineClient = chdash.Open(dashboardCHConfig(cfg, cfg.ClickHouseMaxOpenConns, cfg.ClickHouseMaxIdleConns))
		chEngineClient.StartAvailabilityProbe(chdash.DefaultAvailabilityProbeInterval, chdash.DefaultAvailabilityProbeTimeout)
		defer chEngineClient.Close()
		chJobsClient = chdash.Open(dashboardCHConfig(cfg, cfg.ClickHouseJobsMaxOpenConns, cfg.ClickHouseJobsMaxOpenConns))
		chJobsClient.StartAvailabilityProbe(chdash.DefaultAvailabilityProbeInterval, chdash.DefaultAvailabilityProbeTimeout)
		defer chJobsClient.Close()
		chCerberusClient = chdash.Open(dashboardCHConfig(cfg, cfg.ClickHouseCerberusMaxOpenConns, cfg.ClickHouseCerberusMaxOpenConns))
		chCerberusClient.StartAvailabilityProbe(chdash.DefaultAvailabilityProbeInterval, chdash.DefaultAvailabilityProbeTimeout)
		defer chCerberusClient.Close()
		// * Each pool's bound, use and waits for a free connection (PUL-96): with three pools on one user, a pool's
		// * waits say whether it is too small for what runs on it, and nothing else shows them.
		for _, p := range []struct {
			name   string
			client *chdash.Client
		}{{"customer", chEngineClient}, {"jobs", chJobsClient}, {"cerberus", chCerberusClient}} {
			if err := p.client.RegisterPoolMetrics(prometheus.DefaultRegisterer, p.name); err != nil {
				slog.Error("ClickHouse pool metrics not registered", "pool", p.name, "error", err)
			}
		}
		// * PULSE-260: pulse-backend does NOT create the ds_* tables. It connects as pulse_dashboard
		// * (readonly=2), which ClickHouse refuses DDL and INSERT whatever is granted, so a boot-time
		// * ApplyDaystateSchema only ever logged an error. The pulse-daystate builder owns the schema
		// * (it creates every ds_* table at boot); a read before any build fails open to the raw
		// * ClickHouse path / Postgres like any other day-state error.
	}
	// * PUL-17 Phase 2 — pulse-backend's ClickHouse WRITE identity (internal/analytics/chwriter,
	// * CLICKHOUSE_WRITER_*), separate from the engine's read-only pulse_dashboard above. Set, the
	// * legacy aggregator writes page_daily to pulse.page_daily — its only store since the Postgres
	// * table was retired — which the Pages trend and the decay watcher read with CH_READ_PAGE_TRENDS
	// * / CH_READ_PAGE_DECAY on (an internal note). Like the
	// * engine it dials lazily and FAILS OPEN at boot: an unreachable ClickHouse costs each day's
	// * write an error (the day stays due and is retried), never the process. Unset (staging, local
	// * development): page_daily is written nowhere, said loudly.
	var chWriterClient *chwriter.Client
	if cfg.ClickHouseWriterUsername != "" {
		w, werr := chwriter.Open(chwriter.Config{
			Addr:        strings.Split(cfg.ClickHouseAddr, ","),
			Database:    cfg.ClickHouseDatabase,
			Username:    cfg.ClickHouseWriterUsername,
			Password:    cfg.ClickHouseWriterPassword,
			DialTimeout: cfg.ClickHouseDialTimeout,
		})
		if werr != nil {
			slog.Error("failed to open the ClickHouse writer", "error", werr)
			os.Exit(1)
		}
		defer w.Close()
		chWriterClient = w
		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := w.ApplySchema(schemaCtx); err != nil {
			slog.Error("ClickHouse writer: schema not applied at boot; each table's is retried on its first write", "error", err)
		}
		schemaCancel()
		database.SetPageDailyCHWriter(w)
		slog.Info("page_daily writer ON (pulse.page_daily, its only store)", "user", cfg.ClickHouseWriterUsername)
		// * PUL-17 Phase 2: the funnels rollup writer writes pulse.funnel_daily — its only store since
		// * the Postgres table was retired — inside its own transaction, ClickHouse first
		// * (database/funnel_daily_ch.go): a refused write fails the day and rollup_state does not
		// * move. The writer user needs its funnel_daily grant
		// * (an internal note, rollout step 1); without it
		// * every funnels rollup write fails (pulse_funnel_daily_ch_write_failures_total) and the
		// * saved-funnel readers compute the unconfirmed days live.
		database.SetFunnelDailyCHWriter(w)
		slog.Info("funnel_daily writer ON (pulse.funnel_daily, its only store)", "user", cfg.ClickHouseWriterUsername)
	} else {
		slog.Warn("page_daily writer OFF: CLICKHOUSE_WRITER_USERNAME unset, page_daily is not written anywhere and the Pages trend and decay watcher have nothing to read")
		slog.Warn("funnel_daily writer OFF: CLICKHOUSE_WRITER_USERNAME unset, funnel_daily is not written anywhere: a funnels rollup day with a funnel fails instead of being confirmed, and a saved-funnel view of a day confirmed earlier answers an error")
	}

	// * PULSE-282 Track A F4 (review blocker fix) — the shared ClickHouse dashboard build cache
	// * (chdash.SharedBuildStore's own doc comment) is now gated on DASHBOARD_CH_SHARED_BUILD_ENABLED
	// * (config.DashboardCHSharedBuildEnabled, default false) rather than built and wired
	// * UNCONDITIONALLY. The removed comment here used to argue "harmless... nothing calls
	// * GetOrBuild when the engine is never eligible" — true only on DASHBOARD_ENGINE=postgres;
	// * production already runs DASHBOARD_ENGINE=clickhouse, so the old unconditional wiring put
	// * every one of F4's behaviour changes (the escalated-limit builds, the cross-request
	// * singleflight coupling) live on this file's very next deploy, independent of any flag — the
	// * rollout ruling for this initiative ("deploy with every new flag OFF first, then shadow,
	// * nothing to on without a clean shadow") requires exactly the opposite. SharedBuilds stays
	// * nil below when the flag is off: sharedBuildOrDirect's own nil branch (dashboard_engine.go)
	// * then runs every ClickHouse build directly and uncached, at exactly in.Limit —
	// * byte-for-byte this package's pre-F4 behaviour, already covered by its own unit tests. Flip
	// * the flag live (kubectl set env, -c server) only after a clean shadow period confirms
	// * ClickHouse cost/latency at the busiest site's shape is acceptable; this needs a pod
	// * restart to take effect (read once, here, at boot — not re-read per request like Mode).
	var chSharedBuilds *chdash.SharedBuildStore
	if cfg.DashboardCHSharedBuildEnabled {
		chSharedBuilds = chdash.NewSharedBuildStore()
	}
	metrics.WarmDashboardSharedBuild()
	api.SetDashboardEngineConfig(api.DashboardEngineConfig{
		Mode:            cfg.DashboardEngine,
		Sites:           api.ParseDashboardEngineSites(cfg.DashboardEngineSites),
		ShadowSample:    cfg.DashboardShadowSample,
		CHTimeout:       cfg.DashboardCHTimeout,
		WatermarkBudget: cfg.DashboardCHWatermarkBudget,
		Client:          chEngineClient,
		SharedBuilds:    chSharedBuilds,
	})
	// * PULSE-236 gate fixer: range/exactness eligibility + the live concurrency gate — its own
	// * config object, deliberately separate from DashboardEngineConfig above (see
	// * dashboard_engine_range.go's top comment).
	api.SetDashboardCHGateConfig(cfg.DashboardCHMaxRange,
		cfg.ClickHouseLiveConcurrency, cfg.DashboardCHQueueWait)
	// * PUL-17 (ruling Q5, Stage 1): a filtered range over DASHBOARD_CH_MAX_RANGE on the raw build,
	// * under its own scan budget (0 = off: such a range keeps the per-card Postgres path).
	api.SetDashboardCHFilteredMaxScanRows(int64(cfg.DashboardCHFilteredMaxScanRows))

	// * PULSE-260 — the day-state read path's own config, independent of DashboardEngineConfig
	// * above: reuses the SAME chEngineClient (one pool to one ClickHouse replica) when either
	// * flag needed one opened; nil when neither did, which leaves daystateShapeEligible false
	// * unconditionally (dashboard_engine_daystate.go's own doc comment).
	openDayMode := "off"
	if cfg.DaystateOpenDay {
		openDayMode = "on"
	}
	api.SetDaystateEngineConfig(api.DaystateEngineConfig{
		Mode:        cfg.DashboardCHDaystate,
		OpenDayMode: openDayMode,
		Client:      chEngineClient,
	})
	// * Which (site, day)s the day-state builder builds, read with the builder's own reader (the same
	// * DAYSTATE_* variables and defaults): a long range whose missing days it has still to build is
	// * answered "try again in a moment", one it never will keeps its 422 (internal/api
	// * daystate_preparing.go). The Community Edition's builder runs in this process on these values.
	builderSchedule, err := daystatebuilder.ScheduleFromEnv()
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	api.SetDaystateBuilderSchedule(builderSchedule)

	// * PULSE-236 Track F1 — the ClickHouse read router (plan doc
	// * an internal note §2 F1). Reuses chEngineClient
	// * as-is (nil if DASHBOARD_ENGINE=postgres never opened one) rather than opening a SECOND
	// * pool to the same single ClickHouse replica (R1, plan §5) — chread.Client.CHClient's own
	// * doc comment. knownCHReadSurfaces names every surface a track has migrated onto the
	// * router so far — Track C (plan §3, issue #970) adds "event_properties" (flag
	// * CH_READ_EVENT_PROPERTIES) and Track H (issue #971) adds "billing_usage"
	// * (CH_READ_BILLING_USAGE); PULSE-282 Track A6 adds "lists" (CH_READ_LISTS) for the 13
	// * full-list dimension routes (internal/api/chread_lists.go); PULSE-282 Track A5/A13 adds
	// * "series" (CH_READ_SERIES) for GetDailyStatsHandler's own time-series leaf
	// * (internal/api/chread_series.go) — the shared handler behind both `/sites/:id/daily`
	// * (Peak Hours) and `/public/sites/:id/daily` (the share surface); PULSE-282 Track A4/A13
	// * adds "stats" (CH_READ_STATS) for the previous-period KPI route and its share twin
	// * (internal/api/chread_stats.go); PULSE-282 Track A7 adds "campaigns" (CH_READ_CAMPAIGNS,
	// * internal/api/chread_campaigns.go) and Track A10 adds "goals" (CH_READ_GOALS,
	// * internal/api/chread_goals.go); PULSE-298 Track G adds one surface per CONSUMER of those
	// * same arms — "public_api" (CH_READ_PUBLIC_API), "mcp" (CH_READ_MCP), "export"
	// * (CH_READ_EXPORT), "reports" (CH_READ_REPORTS), internal/api/chread_consumers.go; a later
	// * track adds its own surface's name here, one entry per surface, and nothing else about
	// * this wiring changes.
	knownCHReadSurfaces := knownCHReadSurfaceList()
	chReadSurfaceModes := make(map[string]config.CHReadMode, len(knownCHReadSurfaces))
	for _, surface := range knownCHReadSurfaces {
		mode, modeErr := chread.ResolveSurfaceMode(surface)
		if modeErr != nil {
			slog.Error("chread: failed to resolve surface mode at boot", "surface", surface, "error", modeErr)
			os.Exit(1)
		}
		chReadSurfaceModes[surface] = mode
	}
	// * PUL-17: the page_daily readers read a table only the ClickHouse writer fills. A reader on
	// * (or in shadow) with no writer would serve a table frozen at whatever it last held — a
	// * kill switch with nothing behind it, refused at boot like DASHBOARD_ENGINE without an addr.
	// * And since the Postgres page_daily was retired a reader that is NOT on has no implementation
	// * at all (its router leaf is database.ErrPageDailyNotOnPostgres), so with the writer installed
	// * both must be on: turning one off is no longer a rollback, it is an outage of that reader,
	// * refused here rather than discovered as empty sparklines or a watcher failing every site.
	for _, surface := range []string{database.CHPageTrendsSurface, database.CHPageDecaySurface} {
		mode := chReadSurfaceModes[surface]
		if mode != config.CHReadOff && chWriterClient == nil {
			slog.Error("CH_READ_"+strings.ToUpper(surface)+" is not off but CLICKHOUSE_WRITER_USERNAME is unset: pulse.page_daily would not be written",
				"surface", surface, "mode", mode)
			os.Exit(1)
		}
		if mode != config.CHReadOn && chWriterClient != nil {
			slog.Error("CH_READ_"+strings.ToUpper(surface)+" must be on while the page_daily writer is installed: page_daily is a ClickHouse table only, so the reader has no other implementation",
				"surface", surface, "mode", mode)
			os.Exit(1)
		}
	}
	// * The same refusal for the saved-funnel readers, and its converse: since the Postgres
	// * funnel_daily was retired the reader has no implementation but ClickHouse, so with the writer
	// * installed it must be on (funnel_rollup_guard.go).
	if err := funnelRollupBootError(chReadSurfaceModes[database.CHFunnelRollupSurface], chWriterClient != nil); err != nil {
		slog.Error(err.Error(), "mode", chReadSurfaceModes[database.CHFunnelRollupSurface])
		os.Exit(1)
	}
	// * PUL-17: a merge reads pulse_imported.*, which only the mirror (CH_IMPORT_MIRROR) keeps
	// * equal to Postgres. CH_READ_IMPORTED on without it would merge a copy nobody maintains —
	// * frozen at whatever it last held, or empty — refused at boot like the page_daily readers.
	if chReadSurfaceModes[api.CHImportedSurface] != config.CHReadOff && !cfg.ImportMirror {
		slog.Error("CH_READ_IMPORTED is not off but CH_IMPORT_MIRROR is off: pulse_imported.* would have no writer",
			"mode", chReadSurfaceModes[api.CHImportedSurface])
		os.Exit(1)
	}
	// * Phase 4 step 5: an anchor surface that is not off with no engine to read would be served
	// * by Postgres while its flag says otherwise (chread.Client reads it as off). Refused here.
	if err := database.RequireIdentityAnchorEngine(chReadSurfaceModes[database.CHIdentityAnchorSurface], chEngineClient != nil); err != nil {
		slog.Error("FATAL: " + err.Error())
		os.Exit(1)
	}
	// * Phase 4 §4A.15: pulse-cdc is retired, so a ClickHouse read before the cut would serve a copy
	// * frozen at its retirement. Without the cut every read must be Postgres's.
	if problems := clickHouseWithoutTheCutProblems(cfg, ingestCut, knownCHReadSurfaces, chReadSurfaceModes); len(problems) > 0 {
		for _, p := range problems {
			slog.Error("FATAL: " + p)
		}
		os.Exit(1)
	}
	// * Phase 4 step 7: after the cut Postgres `events` receives nothing, so a surface left off or in
	// * shadow would be served from a table frozen at the cut. Every surface must be on.
	if ingestCut {
		if notOn := ingestCutSurfacesNotOn(knownCHReadSurfaces, chReadSurfaceModes); len(notOn) > 0 {
			slog.Error("FATAL: INGEST_TARGET=clickhouse: every ClickHouse read surface must be on (Postgres `events` is frozen at the cut)", "not_on", strings.Join(notOn, ", "))
			os.Exit(1)
		}
		// * The rollup writer keeps running after the cut, for the funnels kind only, and never on
		// * Postgres `events` (§4A.14, "The funnels rollup kind after the cut").
		if problems := ingestCutRollupWriterProblems(cfg.RollupWriterEnabled, chReadSurfaceModes); len(problems) > 0 {
			for _, p := range problems {
				slog.Error("FATAL: INGEST_TARGET=clickhouse: " + p)
			}
			os.Exit(1)
		}
	}
	chReadClient := chread.NewClient(chread.Config{
		Client:       chEngineClient,
		KillSwitch:   !cfg.CHReadsEnabled,
		Surfaces:     chReadSurfaceModes,
		ShadowSample: cfg.CHReadShadowSample,
	})
	database.SetCHReadModeResolver(chReadClient)
	metrics.WarmAnalyticsRead(knownCHReadSurfaces)
	api.WarmImportedReadMetrics()

	// * PUL-17 — the Journeys writer (internal/analytics/chjourneys): the producer writes each day
	// * to the ClickHouse Journeys store — the only store of Journeys since the Postgres
	// * session_flows / path_transitions were retired — as CLICKHOUSE_WRITER_USERNAME, pulse-backend's
	// * one ClickHouse WRITE identity (pulse_dashboard is readonly=2). Unset (staging, local
	// * development): Journeys are stored nowhere and the producer does not start (below). The schema
	// * is applied here and again by the first write if this boot could not reach ClickHouse; neither
	// * failure is fatal (a write that cannot reach ClickHouse fails the day, which the producer
	// * offers again next cycle).
	if cfg.ClickHouseWriterUsername != "" {
		journeysStore, err := chjourneys.Open(chjourneys.Config{
			Addr:        strings.Split(cfg.ClickHouseAddr, ","),
			Database:    cfg.ClickHouseDatabase,
			Username:    cfg.ClickHouseWriterUsername,
			Password:    cfg.ClickHouseWriterPassword,
			DialTimeout: cfg.ClickHouseDialTimeout,
		})
		if err != nil {
			slog.Error("chjourneys: failed to open the journeys writer", "error", err)
			os.Exit(1)
		}
		defer journeysStore.Close()
		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := journeysStore.ApplySchema(schemaCtx); err != nil {
			slog.Error("chjourneys: could not apply the journeys schema at boot; the first write retries it", "error", err)
		}
		schemaCancel()
		chjourneys.SetWriter(journeysStore)
	}
	// * 🔴 CH_READ_JOURNEYS_READ must match the writer: not off without one (a read surface over
	// * tables nobody writes would serve a frozen copy with no error at all), and on with one (the
	// * Journeys store is ClickHouse only, so any other mode is an outage of the tab, not a
	// * rollback). Refuse either at boot rather than discover it on the Journeys tab.
	if err := chjourneys.RequireReadsMatchWriter(string(chReadSurfaceModes[database.CHJourneysReadSurface]), chjourneys.CurrentWriter()); err != nil {
		slog.Error("FATAL: " + err.Error())
		os.Exit(1)
	}
	// * Same *chread.Client, handed to internal/api too: the mode/availability DECISION is read
	// * through the small CHReadModeResolver interface in internal/database (above); the actual
	// * *chdash.Client to QUERY is read here, by whichever package builds a real surface's own
	// * ClickHouse arm (internal/api today — chread.Client.CHClient's own doc comment).
	api.SetCHReadRouterClient(chReadClient)
	// * PULSE-236 Track D: the funnel reads route their live scans inside internal/database
	// * (funnels_ch_seam.go), which cannot import chdash — so its ClickHouse arm is installed here,
	// * with the dashboard engine's own per-attempt budgets. A nil engine leaves it uninstalled
	// * (every funnel read stays on Postgres, as with CH_READ_FUNNELS off).
	if chEngineClient != nil {
		installClickHouseArms(chEngineClient, chJobsClient, cfg)
	}

	// * PULSE-236 Track H — the billing_usage surface's own ClickHouse arm config (Cloud only:
	// * wireBillingUsageCH, cloud.go).
	wireBillingUsageCH(chEngineClient, cfg)

	// * 🔴 THE CUT'S SINKS, INSTALLED BEFORE ANY WORKER STARTS (Phase 4 design §4A.14, boot order).
	// * Every background worker below can reach one of these within its first tick — the aggregator's
	// * self-heal (the conviction spans), the retention purger's first pass deletes (the event store) —
	// * so they are installed here, before the first `go`. Until 11-10-2026 they were installed at the END of boot, after
	// * those workers had started: a conviction in that window took the Postgres path, read no rows
	// * from the frozen `events`, and recorded a conviction that hid nothing. The declaration at the
	// * top (declareIngestCut) is the second half: a write that still runs before its sink is here
	// * refuses (database.ErrIngestCutNotWired, eventstore.ErrNotInstalled) and is retried, never
	// * falls back. TestBootInstallsTheCutSinksBeforeAnyWorkerStarts pins this order.
	// * The event store and the restore writer connect as the WRITER identity (maintenance, never the
	// * ingest budget): eventStoreConfig (§4A.14).
	if ingestCut {
		if chEngineClient == nil {
			slog.Error("FATAL: INGEST_TARGET=clickhouse: no ClickHouse dashboard client for the conviction spans")
			os.Exit(1)
		}
		// * The ClickHouse system of record for every change to stored events (step 6): page-rule
		// * rewrites, retention, whole-site deletions and site resets take the eventstore path.
		store, err := eventstore.Open(eventStoreConfig(cfg))
		if err != nil {
			slog.Error("ingest cut: failed to open the event store", "error", err)
			os.Exit(1)
		}
		defer store.Close()
		eventstore.SetTarget(store)

		// * The aggregator's self-heal reads which sessions' holds changed, and their spans, from ClickHouse.
		database.SetConvictionSpans(chCerberusClient)
	}

	boot.SetStage("databases and cut sinks ready")

	// * Initialize permission resolver (checks org membership and roles)
	permResolver := permissions.NewResolver(db)

	// * Health check database connection
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.HealthCheck(ctx); err != nil {
		slog.Error("database health check failed", "error", err)
		os.Exit(1)
	}

	// * Cancellable context for background workers — cancelled on SIGTERM/SIGINT
	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()

	// * Initialize shared Redis client (single connection pool for all components)
	var rdb *redis.Client
	if cfg.RedisURL != "" {
		opt, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			slog.Error("failed to parse redis url", "error", err)
			os.Exit(1)
		}
		if opt.TLSConfig != nil {
			if caCert, err := os.ReadFile("/vault-secrets/tls/ca.pem"); err == nil {
				pool := x509.NewCertPool()
				pool.AppendCertsFromPEM(caCert)
				opt.TLSConfig.RootCAs = pool
			}
		}
		rdb = redis.NewClient(opt)
		// * Spans carry no command arguments: tracing.InstrumentRedis says what they used to leak.
		if err := tracing.InstrumentRedis(rdb); err != nil {
			slog.Warn("failed to instrument redis tracing", "error", err)
		}

		// * Test connection
		redisCtx, redisCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer redisCancel()
		if err := rdb.Ping(redisCtx).Err(); err != nil {
			slog.Error("failed to connect to redis", "error", err)
			os.Exit(1)
		}
		slog.Info("shared redis client initialized", "mode", "single connection pool")
		defer rdb.Close()
	}

	// * Where Ciphera ID records ended sessions (internal/sessionmark), read by every
	// * AuthMiddleware below. An interface holding a nil *redis.Client is not nil, so
	// * it is set only when Redis is configured; nil turns the check off.
	var sessionMarks redis.Cmdable
	if rdb != nil {
		sessionMarks = rdb
	}

	// * Initialize Pageview Limiter (Redis flag checked on every event, set by billing checker)
	var pageviewLimiter *ratelimit.PageviewLimiter
	if rdb != nil {
		pageviewLimiter = ratelimit.NewPageviewLimiter(rdb)
	}

	// * The opted-in teams, re-read every 15 s (the Unleash rules' cadence) and whenever the bus says a team's
	// * switch changed on any replica (R68's new teams, Settings → Beta); a failed read keeps the last set.
	betaOptInBus := features.NewOptInBus(rdb, cfg.Env)
	go betaOptInBus.Listen(workerCtx, betaOptIns)
	go betaOptIns.Run(workerCtx, db.BetaFeatureTeamIDs, 15*time.Second)

	// * The network classifier. ipclass is the four-value table: `unknown` is a real answer
	// * rather than a synonym for "residential", which is what the incumbent boolean made it.
	// * The artefact is a file mounted into the pod, built weekly OUTSIDE the request path; the
	// * embedded list is the boot fallback so a missing mount degrades to slightly stale rather
	// * than to "the whole internet is unclassified".
	// * Nothing at ingest reads it since the previous bot filter's asn_class column stopped being
	// * written (28-11-2026). It is still loaded because its load is the watchdog of the artefact the
	// * bot filter's network list reads (botfilter.LoadLists, below): PulseCerberusIPClassLoadFailing
	// * fires within the hour when the init container left no artefact, PulseCerberusIPClassStale
	// * when the weekly build stopped.
	ipclass.Init(os.Getenv("CERBERUS_IPCLASS_ARTEFACT"))
	slog.Info("network classifier loaded",
		"prefixes", ipclass.Current().Len(),
		"built_at", ipclass.Current().BuiltAt().Format(time.RFC3339),
		"age", ipclass.Age(time.Now()).Round(time.Hour).String())

	// * Quarantine retention is handled by drop_expired_partitions_quarantine()
	// * invoked from the partition manager — see internal/partition/partition_manager.go

	// * The bot filter's request-time lists: the embedded crawler and referrer-spam lists, and the
	// * network list from the weekly artefact mounted for ipclass (same format; only its datacenter
	// * class is read), with the embedded copy as the fallback. A failed load keeps a usable list and is
	// * reported; the reload loop picks up a new artefact when the mount changes.
	botNetworkArtefact := os.Getenv("CERBERUS_IPCLASS_ARTEFACT")
	bots, err := botfilter.LoadLists(botNetworkArtefact)
	if bots == nil {
		slog.Error("FATAL: bot filter lists", "error", err)
		os.Exit(1)
	}
	if err != nil {
		slog.Error("bot filter: network artefact not loaded; using the embedded list", "error", err)
	}
	go reloadBotNetwork(workerCtx, bots, botNetworkArtefact)
	info := bots.Network()
	slog.Info("bot filter lists loaded", "network_source", info.Source, "network_spans", info.Spans,
		"network_built_at", info.BuiltAt.Format(time.RFC3339))

	// * Initialize Distributed Lock Manager for horizontal scaling (Fix 8.1)
	// * This ensures only one instance runs scheduled jobs when multiple instances are deployed
	var distLock *distributed.Lock
	if rdb != nil {
		lockCfg := distributed.DefaultLockConfig(rdb)
		distLock, err = distributed.NewLock(lockCfg)
		if err != nil {
			slog.Warn("distributed lock initialization failed, continuing in single instance mode", "error", err)
			distLock = nil
		} else {
			slog.Info("distributed lock manager initialized", "backend", "redis")
			defer distLock.Close()
		}
	}

	// * Start aggregation worker (runs every minute)
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	var agg *aggregator.Aggregator
	if distLock != nil {
		agg = aggregator.NewAggregatorWithLock(db, time.Minute, distLock)
		slog.Info("aggregation worker initialized", "mode", "distributed locking")
	} else {
		agg = aggregator.NewAggregator(db, time.Minute)
		slog.Info("aggregation worker initialized", "mode", "single instance")
	}
	go agg.Start(workerCtx)

	// * Start the dashboard-rollups writer (PULSE-182 fix-round, 01-10-2026) — its OWN loop,
	// * OWN distributed lock key, DECOUPLED from the 1-minute legacy cycle above (page_daily since D2; it was daily_stats when
	// * this was written): a rollup write is materially more expensive than that cycle's own UPSERT, so riding that cycle
	// * meant every site paid the rollup cost every 60s regardless of whether anything had
	// * changed (migrations/207_dashboard_rollups.sql's rollup_state comment has the full
	// * reasoning). 45s matches the writer's own per-pass start-budget (rollup_writer.go) —
	// * ticking any faster would mean most passes find nothing new to start.
	// *
	// * 🔴 KILL SWITCH (PULSE-182 integration; safety corrected by L5, disk-saturation audit
	// * 04-10-2026 §5/§6 D7): gated on cfg.RollupWriterEnabled, default false. When off,
	// * NOTHING ELSE in the request path changes — every reader's rollup dispatch is gated on
	// * the shared confirmed-day gate (internal/database/rollup_confirmed.go), so with no
	// * rollup_state rows ever written every read simply takes the raw path, exactly as it does
	// * today. This is the rollback lever for a bad rollup-writer cost in production:
	// * `kubectl -n apps set env deploy/pulse-backend -c server ROLLUP_WRITER_ENABLED=false`
	// * stops the writer on the next rollout with no other change required.
	// *
	// * ⚠️ Before L5 this claim held ONLY while rollup_state was empty: the gate used to confirm
	// * a day off `computed_at IS NOT NULL` alone, so a day the writer was mid-rewriting when the
	// * switch flipped off froze as "confirmed" at whatever PRE-CLOSE value it last wrote — wrong
	// * and silent, forever, since nothing will ever write that row again (audit §5 L13: "do not
	// * use ROLLUP_WRITER_ENABLED=false as a load lever" until this shipped). L5 makes the gate
	// * require a write AT OR AFTER the day's own site-local end, so the one day open at flip-off
	// * time simply never confirms (no further write is coming) and reads raw forever for that
	// * single day — the SAME "simply takes the raw path" behaviour this comment claims, now true
	// * unconditionally rather than only when no rows exist yet.
	if cfg.RollupWriterEnabled {
		var rollupWriter *aggregator.RollupWriter
		if distLock != nil {
			rollupWriter = aggregator.NewRollupWriterWithLock(db, 45*time.Second, distLock)
			slog.Info("rollup writer initialized", "mode", "distributed locking", "kinds", aggregator.RegisteredRollupKinds())
		} else {
			rollupWriter = aggregator.NewRollupWriter(db, 45*time.Second)
			slog.Info("rollup writer initialized", "mode", "single instance", "kinds", aggregator.RegisteredRollupKinds())
		}
		go rollupWriter.Start(workerCtx)
	} else {
		slog.Info("dashboard rollup writer DISABLED (ROLLUP_WRITER_ENABLED is not true) — readers take the raw path for every request")
	}

	// * Start flow aggregator (processes session journeys hourly) — only with the journeys writer
	// * installed: the ClickHouse Journeys store is where its days go, and without it every day
	// * would fail (writeDayCH refuses, never recording a day complete that is stored nowhere).
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	if chjourneys.CurrentWriter() == nil {
		slog.Warn("flow aggregator NOT started: CLICKHOUSE_WRITER_USERNAME is unset, so Journeys have no store")
	} else {
		var flowAgg *journeys.FlowAggregator
		if distLock != nil {
			flowAgg = journeys.NewFlowAggregatorWithLock(db, 1*time.Hour, distLock)
			slog.Info("flow aggregator initialized", "mode", "distributed locking")
		} else {
			flowAgg = journeys.NewFlowAggregator(db, 1*time.Hour)
			slog.Info("flow aggregator initialized", "mode", "single instance")
		}
		go flowAgg.Start(workerCtx)
	}

	// * Start the path-cardinality learning job (processes sites hourly, PULSE-128): for every
	// * site with auto_group_dynamic_paths on, learns which parent paths hold mostly opaque ids
	// * as children and grows sites.learned_dynamic_parents.
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	var pathCardinalityJob *pathcardinality.Job
	if distLock != nil {
		pathCardinalityJob = pathcardinality.NewWithLock(db, 1*time.Hour, distLock)
		slog.Info("path cardinality job initialized", "mode", "distributed locking")
	} else {
		pathCardinalityJob = pathcardinality.New(db, 1*time.Hour)
		slog.Info("path cardinality job initialized", "mode", "single instance")
	}
	go pathCardinalityJob.Start(workerCtx)

	// * Ciphera's own services, Cloud only (cloud.go; the Community Edition has none, community.go). Each client is
	// * built at its old place in this boot, by its own method.
	cloud := &cloudServices{}
	// * The paid features (paid.go in Cloud and the paid edition; free.go, which wires none of them, in the free
	// * Community Edition).
	paid := &paidFeatures{}
	// * The relay client (Ciphera Relay: the ops alerts' and the programme and contact forms' mail).
	cloud.startRelay(cfg)
	// * The Community Edition's own notification sender (community.go): it takes Iris's place at the notification
	// * chokepoint and fills the sending jobs' unset start dates, so it runs before any job that produces. Cloud: none.
	cloud.startNotificationSender(workerCtx, db, cfg, distLock)

	// * Initialize developer alert system
	//
	// The start-up "Pulse backend started" email was removed 04-08-2026. It was 40 of the
	// 43 alert emails production sent in 18 days — 93% of the entire channel — one per pod
	// start, and with 2 replicas plus staging that is 3 per deploy round. A server that
	// came up is not news; a server that did not is, and that is covered by EndpointDown,
	// ServiceDown, SksDeploymentNoReplicasAvailable and SksWorkloadCrashLooping. The log
	// line below still records the boot.
	alerter := alerts.New(cloud.alertSender(), cfg)
	if len(cfg.AlertEmails) > 0 && cloud.alertSender() != nil {
		slog.Info("developer alerts enabled", "recipients", cfg.AlertEmails)
	}

	// * The uptime checker (polls every 30 seconds for monitors due for checking): the paid editions only (paid.go).
	paid.startUptimeChecker(workerCtx, db, distLock)

	// * The browser runner (LIGHTHOUSE_RUNNER_URL): the page picture and the install check in every edition, and in
	// * the paid ones the page speed checks and the report PDFs. NewRunner returns nil without a URL, which is the
	// * same feature-disable gate the PSI API key used to provide.
	lighthouseRunner := performance.NewRunner(cfg.LighthouseRunnerURL, cfg.LighthouseRunnerToken)
	paid.startIncidentPictures(workerCtx, db, lighthouseRunner)
	// * A check's Slack, Discord and webhook alerts (the Uptime module, phase 7): the sender of what the checker writes.
	paid.startUptimeAlerts(workerCtx, db, cfg, featureFlags)
	// * The page speed checker (polls every 5 minutes for sites due for checking): the paid editions only (paid.go).
	paid.startPerformanceChecker(workerCtx, db, lighthouseRunner, alerter, distLock)
	// * A site's picture right after it is added or its address changes, drawn by the capture sweep itself
	// * (api.SitePictureTrigger), for the teams with the setup flow's beta only (ruling R63). nil without a runner:
	// * the sweep's next round draws it, as it does without one.
	var sitePictureTrigger *api.SitePictureTrigger
	if lighthouseRunner != nil {
		// * The capture sweep keeps site_captures fresh for EVERY active site —
		// * independent of performance_config (the scroll-depth card's imagery
		// * is core analytics, not a Performance feature). Same runner, same
		// * gate: without a runner there is nothing to render with.
		var captureSweep *performance.CaptureSweep
		if distLock != nil {
			captureSweep = performance.NewCaptureSweepWithLock(db, 15*time.Minute, lighthouseRunner, distLock)
			slog.Info("capture sweep initialized", "mode", "distributed locking")
		} else {
			captureSweep = performance.NewCaptureSweep(db, 15*time.Minute, lighthouseRunner)
			slog.Info("capture sweep initialized", "mode", "single instance")
		}
		go captureSweep.Start(workerCtx)
		sitePictureTrigger = api.NewSitePictureTrigger(captureSweep, rdb, api.SetupFlowTeams(featureFlags))
	} else {
		slog.Info("capture sweep disabled (no LIGHTHOUSE_RUNNER_URL)")
	}

	// * Monitoring on by default (the monitoring-on-by-default beta): the paid editions only (paid.go).
	paid.startMonitoringDefault(workerCtx, db, distLock, cfg, featureFlags)

	// * The picture of a looked-up address (05-12-2026, an internal note):
	// * the first screen of a site's home page for the add-site screen and the sign-up page, drawn by the picture
	// * runner (a Deployment of its own, Infra/Kubernetes/workloads/picture-runner/) only when a page asks, kept 30
	// * minutes in Redis, behind the kill switch site-picture-disabled (fails closed). No runner configured = no pictures,
	// * and the look-ups answer as before.
	var sitePictures *sitepicture.Service
	if pictureRunner := sitepicture.NewRunner(cfg.PictureRunnerURL, cfg.PictureRunnerToken); pictureRunner != nil {
		sitePictures = sitepicture.New(rdb, featureFlags, pictureRunner)
		go sitePictures.Run(workerCtx)
	} else {
		slog.Warn("site pictures are OFF: PICTURE_RUNNER_URL is unset")
	}

	// * The usage checker (pageview limits) and the install-health fleet alerts: Cloud only (cloud.go).
	cloud.startOperatorChecks(workerCtx, db, cfg, alerter, pageviewLimiter, distLock, chJobsClient)

	// * The CUSTOMER-facing install-silence notifier and content-decay detector: the paid editions only (paid.go). The
	// * free Community Edition sends no email, so none of the jobs that send runs there.
	paid.startInstallSilent(workerCtx, db, distLock, cfg, featureFlags, chJobsClient)
	paid.startPageDecayWatch(workerCtx, db, distLock, cfg, featureFlags)

	// * The bot filter's held visits (Cerberus v2), read on the customer pool by the Settings page's counts and by
	// * Analyst's get_excluded_traffic. Without ClickHouse both say so (503, a failed read). A nil client stays a nil
	// * interface: never a typed nil a caller would call.
	var botFilterHolds api.BotFilterSummaryHolds
	if chEngineClient != nil {
		botFilterHolds = chEngineClient
	}
	// * The Bots widget's read (Cerberus v2 ask 15, the beta bots-widget): what the bot filter kept out over the
	// * dashboard's range, mounted for the team and on the public share surface (decision of 01-12-2026: the widget shows
	// * wherever it is placed). Without ClickHouse it answers 503; a nil client stays a nil interface.
	var botFilterRangeHolds api.BotFilterRangeHolds
	if chEngineClient != nil {
		botFilterRangeHolds = chEngineClient
	}
	botFilterRange := api.BotFilterRangeHandler(db, db, db, botFilterRangeHolds, featureFlags, time.Duration(cfg.IngestDropRetentionDays)*24*time.Hour, time.Now)
	// * Analyst's weekly watcher: the paid editions only (paid.go). It is handed to the weekly summary below.
	paid.startAnalystWatch(workerCtx, db, cfg, featureFlags, botFilterHolds, distLock)

	// * The CUSTOMER-facing rejected-events notifier: the paid editions only (paid.go).
	paid.startRejectedEvents(workerCtx, db, distLock, cfg, featureFlags)

	// * The column-fill canary, an operator's canary for Ciphera's own pipeline: Cloud only (cloud.go).
	cloud.startColumnFillCanary(workerCtx, db, ingestCut, chJobsClient, distLock)
	// * The per-day state long ranges read: the Community Edition's server builds it itself (community.go).
	cloud.startDayState(workerCtx, db, cfg)

	// * The Search Console data syncer: the paid editions only (paid.go).
	paid.startGSCSync(workerCtx, db, cfg, distLock, alerter)

	// * The CDN (BunnyCDN) data syncer: the paid editions only (paid.go).
	paid.startCDNSync(workerCtx, db, cfg, distLock, alerter)

	// * The Bing Webmaster syncer: the paid editions only (paid.go).
	paid.startBingSync(workerCtx, db, cfg, distLock, alerter)

	// * Start data retention purger (deletes expired raw events daily)
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	var retentionPurger *retention.Purger
	if distLock != nil {
		retentionPurger = retention.NewPurgerWithLock(db, 24*time.Hour, distLock, alerter)
		slog.Info("retention purger initialized", "mode", "distributed locking")
	} else {
		retentionPurger = retention.NewPurger(db, 24*time.Hour, alerter)
		slog.Info("retention purger initialized", "mode", "single instance")
	}
	go retentionPurger.Start(workerCtx)

	// * The retention mirror: sites.data_retention_months follows each site's plan, for pulse-daystate and
	// * the retention sweeps, which read that column and cannot read the plan (database.SyncSiteRetentionMirror).
	go retention.NewRetentionMirror(db, retention.RetentionMirrorInterval).Start(workerCtx)
	slog.Info("retention mirror started", "interval", retention.RetentionMirrorInterval)

	// * Iris (notifications) and Ciphera ID (accounts): Cloud only (cloud.go). The Community Edition's notifications
	// * stay in the outbox for its own sender (plan, Phase 3), and its accounts are its own (Phase 2).
	cloud.startIdentityAndMessaging(cfg)
	// PUL-21 step 2: other people's avatar seeds for the members, audit and
	// connected-apps routes. Nil without an account service (everyone drawn from their id).
	api.SetAvatarResolver(avatars.New(cloud.avatarSeeds(), rdb))

	// * The data-deletion notice (round 23): the paid editions only (paid.go).
	paid.startRetentionNotice(workerCtx, db, distLock, featureFlags)

	// * The inactive-workspace rule, the Iris producer, its outbox drainer and the membership mirror: Cloud only (cloud.go).
	cloud.startMessagingJobs(workerCtx, db, cfg, alerter, distLock, featureFlags)

	// * The lifecycle emails through Dittofeed and the routed sends: Cloud only (cloud.go).
	cloud.startLifecycle(workerCtx, db, cfg, distLock, featureFlags)
	// * The look before an install reminder (the setup-flow beta), timed by the install reminders' configuration that
	// * startLifecycle just read: Cloud only (cloud.go).
	cloud.startInstallLooks(workerCtx, db, lighthouseRunner, distLock, featureFlags)

	// * Analytics import (PULSE-83; an internal note).
	// * The registry holds one adapter per PULL source (uploads have none). The worker always runs; the
	// * data-import-disabled kill switch (Unleash) only stops it stepping imports. Every path that stops
	// * holding a credential (finish, fail, cancel, a site/org/account delete, erasure) queues it
	// * in the database, and the worker's revocation drain, expiry sweep and health gauges must
	// * keep running whatever the switch says, or engaging it strands a live grant.
	// * Matomo (PULSE-117) registers unconditionally, like every non-Google source (design §3.12c
	// * amendment 3: no per-source flag): its routes mount with the import surface.
	// * GA4 (PULSE-140, M5) registers unconditionally too: the ga4-import beta (Unleash, per
	// * organisation) gates its ROUTES and its sources entry (M5-i), never the adapter, which the worker
	// * needs to finish a GA4 import and the revoker to revoke its grant whatever the beta says. GA4 has
	// * its OWN Google client, never Search Console's (ruling 29-09-2026, reversing D7):
	// * api.GA4OAuthClient.
	importRegistry := dataimport.NewRegistry(matomo.New(db), ga4.New(db, api.GA4OAuthClient(cfg)))
	// * M13 (design §3.10c): the import's inline notifications, the paid editions only (paid.go): the free Community
	// * Edition sends no email, so its worker and the erasure handler below get none (a nil notifier sends nothing).
	importNotifier := paid.importNotifier(db, featureFlags, cfg)
	go dataimport.NewWorker(db, distLock, importRegistry, cfg.EncryptionKey, featureFlags).
		WithNotifier(importNotifier).Start(workerCtx)
	// * PUL-17: imported history's ClickHouse mirror (internal/analytics/chimport; design
	// * an internal note §3.3, as built). A
	// * level-triggered reconciler in every replica, one working at a time under the Redis lock
	// * `dataimport:mirror`; an idle pass (every visible import already copied) takes no lock. It
	// * starts two minutes after boot and copies as pulse-backend's ClickHouse writer, whose grant
	// * covers pulse_imported.* (Infra's clickhouse.yaml). Off by default.
	if cfg.ImportMirror {
		mirrorStore, merr := chimport.Open(chimport.StoreConfig{
			Addr:        strings.Split(cfg.ClickHouseAddr, ","),
			Username:    cfg.ClickHouseWriterUsername,
			Password:    cfg.ClickHouseWriterPassword,
			DialTimeout: cfg.ClickHouseDialTimeout,
		})
		if merr != nil {
			slog.Error("failed to open the imported-history mirror's ClickHouse writer", "error", merr)
			os.Exit(1)
		}
		defer mirrorStore.Close()
		go chimport.NewReconciler(db, mirrorStore, distLock, chimport.Config{StartDelay: chimport.DefaultStartDelay}).Start(workerCtx)
		slog.Info("imported history mirror ON (pulse_imported.*)", "user", cfg.ClickHouseWriterUsername)
	} else {
		slog.Info("imported history mirror OFF (CH_IMPORT_MIRROR unset): imported history is read from Postgres")
	}

	// * The SOS client (invoice PDFs, and the growth reports' PDF cache): Cloud only (cloud.go).
	cloud.startObjectStorage(cfg)

	// * Growth reports (PULSE-133) and their schedules (PULSE-134): the paid editions only (paid.go).
	paid.startReports(workerCtx, db, cfg, lighthouseRunner, cloud, rdb, distLock, featureFlags)
	// * The summaries' reader: a site's day, week, month and year, a goal's conversions and a site's traffic, read the
	// * way the dashboard reads them, for the summary emails and their sibling jobs.
	summaryReader := api.NewSummaryReader(db)

	// * The segment facts "size" and "custom events in use", for the lifecycle feed: Cloud only (cloud.go).
	cloud.startWorkspaceTraffic(workerCtx, db, summaryReader, distLock, featureFlags)
	// * A goal's first conversion and the weekly, monthly and yearly summaries: the paid editions only (paid.go). The
	// * three summary jobs come back for Cloud's operator views and internal routes below (nil in the free edition).
	weeklySummary, monthlySummary, yearlySummary := paid.startSummaries(workerCtx, db, cfg, summaryReader, botFilterHolds,
		distLock, featureFlags)
	// * The daily summary, addressed through Iris's opt-ins: Cloud only (cloud.go).
	cloud.startDailySummary(workerCtx, db, cfg, summaryReader, distLock, featureFlags)
	// * The best-day and visitor-milestone emails: the paid editions only (paid.go).
	paid.startSiteMoments(workerCtx, db, cfg, distLock, featureFlags)
	// * The performance-report emails (the monitoring-on-by-default beta): the paid editions only (paid.go).
	paid.startPerformanceReports(workerCtx, db, distLock, cfg, featureFlags)
	// * The operator's view of the lifecycle emails about to go: Cloud only (cloud.go).
	cloud.buildLifecycleUpcoming(db, weeklySummary, monthlySummary, yearlySummary, featureFlags)

	// * Soft-delete purger: permanently remove sites after 7-day grace period
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	var softDeletePurger *retention.SoftDeletePurger
	if distLock != nil {
		softDeletePurger = retention.NewSoftDeletePurgerWithLock(db, 24*time.Hour, distLock)
	} else {
		softDeletePurger = retention.NewSoftDeletePurger(db, 24*time.Hour)
	}
	go softDeletePurger.Start(workerCtx)
	slog.Info("soft-delete purger started", "interval", "24h")

	// * API key usage purger: api_key_usage takes one row per public-API request and
	// * is not partitioned, so it is the only table here with no bound of its own.
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	var apiKeyUsagePurger *retention.APIKeyUsagePurger
	if distLock != nil {
		apiKeyUsagePurger = retention.NewAPIKeyUsagePurgerWithLock(db, 24*time.Hour, cfg.APIKeyUsageRetentionDays, distLock, alerter)
		slog.Info("api key usage purger initialized", "mode", "distributed locking", "retention_days", cfg.APIKeyUsageRetentionDays)
	} else {
		apiKeyUsagePurger = retention.NewAPIKeyUsagePurger(db, 24*time.Hour, cfg.APIKeyUsageRetentionDays, alerter)
		slog.Info("api key usage purger initialized", "mode", "single instance", "retention_days", cfg.APIKeyUsageRetentionDays)
	}
	go apiKeyUsagePurger.Start(workerCtx)

	// * MCP purger: expired tokens, long-dead connections and unused DCR
	// * registrations (migration 192). Runs whether or not MCP is enabled — the
	// * tables exist either way, and a flag flip must not strand what is there.
	go retention.NewMCPPurger(db, 24*time.Hour, distLock).Start(workerCtx)
	// * Site connections (migration 318, the WordPress plugin's "Connect to Pulse"): a revoked connection is deleted
	// * 30 days after it was revoked. Runs whatever the wordpress-connect-disabled switch says.
	go retention.NewSiteConnectionsPurger(db, 24*time.Hour, distLock).Start(workerCtx)
	// * Analyst's history and the uptime checks' raw rows have purgers of their own: the paid editions only (paid.go).
	paid.startPurgers(workerCtx, db, distLock, cfg, alerter)

	// * Start the per-site ingest-drop recorder (D5, 28-08-2026) and its purger.
	// *
	// * The recorder accumulates refused-event counts in memory and flushes them in
	// * one batched transaction per interval — nothing on the ingest hot path
	// * writes to Postgres. It answers the support question `install_status` cannot:
	// * "never installed" and "arriving and being refused" both read as absence
	// * without it.
	ingestDropRecorder := ingestdrops.New(db, cfg.IngestDropFlushInterval)
	go ingestDropRecorder.Start(workerCtx)

	// * Start the script sightings recorder (03-12-2026, an internal note): where a
	// * site's tracking script ran while ingest refused its visits (the page is outside the site's address tree), per
	// * site, for the install status to show. Like the drop recorder it keeps the ingest path off Postgres: a refusal
	// * touches a map, and one transaction per interval writes what is pending. It deletes its own old rows (30 days).
	scriptSightings := sitesightings.New(db, sitesightings.DefaultFlushInterval)
	go scriptSightings.Start(workerCtx)

	var ingestDropsPurger *retention.IngestDropsPurger
	if distLock != nil {
		ingestDropsPurger = retention.NewIngestDropsPurgerWithLock(db, 24*time.Hour, cfg.IngestDropRetentionDays, distLock, alerter)
		slog.Info("ingest drops purger initialized", "mode", "distributed locking", "retention_days", cfg.IngestDropRetentionDays)
	} else {
		ingestDropsPurger = retention.NewIngestDropsPurger(db, 24*time.Hour, cfg.IngestDropRetentionDays, alerter)
		slog.Info("ingest drops purger initialized", "mode", "single instance", "retention_days", cfg.IngestDropRetentionDays)
	}
	go ingestDropsPurger.Start(workerCtx)

	// * Start partition manager (creates new partitions monthly, drops expired ones)
	// * Uses distributed lock if available (only one instance runs when horizontally scaled)
	var partitionManager *partition.Manager
	if distLock != nil {
		partitionManager = partition.NewManagerWithLock(db, 24*time.Hour, alerter, distLock, cfg.QuarantineRetentionMonths)
		slog.Info("partition manager initialized", "mode", "distributed locking", "quarantine_retention_months", cfg.QuarantineRetentionMonths)
	} else {
		partitionManager = partition.NewManager(db, 24*time.Hour, alerter, cfg.QuarantineRetentionMonths)
		slog.Info("partition manager initialized", "mode", "single instance", "quarantine_retention_months", cfg.QuarantineRetentionMonths)
	}
	go partitionManager.Start(workerCtx)

	// * The bot filter's end-of-visit loop (an internal note): every
	// * five minutes it judges the visits that have been quiet for 30 minutes and hides the filtered
	// * ones with a hold in pulse.conviction_holds, which every read already leaves out. It needs
	// * ClickHouse as the store (the ingest cut) and the writer identity; BOTFILTER_SETTLE=off stops it.
	// * The operator page (Warden) reads the same pool, so it opens whenever the writer identity exists, and
	// * BOTFILTER_SETTLE=off stops only the loop. Each pass's outcome goes to Redis, so the page shows the
	// * loop whichever replica holds its lease.
	var settleStatus botfiltersettle.StatusStore
	if rdb != nil {
		settleStatus = botfiltersettle.NewRedisStatus(rdb)
	}
	// * The settle loop's connection, for Cloud's operator page too (buildBotfilterConsole, cloud.go).
	var settleConn chdriver.Conn
	if ingestCut && cfg.ClickHouseWriterUsername != "" {
		settleCH, err := botfiltersettle.OpenClickHouse(botfiltersettle.Config{
			Addr: clickHouseAddrs(cfg), Database: cfg.ClickHouseDatabase,
			Username: cfg.ClickHouseWriterUsername, Password: cfg.ClickHouseWriterPassword,
		})
		if err != nil {
			slog.Error("bot filter settle loop not started: cannot open ClickHouse", "error", err)
		} else {
			defer settleCH.Close()
			settleConn = settleCH
			if os.Getenv("BOTFILTER_SETTLE") != "off" {
				settler := botfiltersettle.New(settleCH, botfiltersettle.SitesToSkip(db.GetDB), botfiltersettle.Released(db.GetDB))
				settler.Cities = botfiltersettle.CitiesKept(db.GetDB)
				settler.Status = settleStatus
				go settler.Run(workerCtx, distLock)
				slog.Info("bot filter settle loop started", "interval", botfiltersettle.Interval, "quiet", botfiltersettle.Quiet)
			}
		}
	}
	// * Warden's bot-filter page over the same status and connection: Cloud only (cloud.go).
	cloud.buildBotfilterConsole(db, bots, settleStatus, settleConn)

	// The 6-hourly infrastructure monitor (disk usage + SSL certs) was removed 04-08-2026.
	// It was un-lock-guarded, so every replica ran its own copy.
	//
	//   disk: it statfs'd "/" from inside the container — the node overlay filesystem,
	//   which is exactly what DiskSpaceLow / DiskSpaceCritical / DiskWillFillIn24Hours
	//   already watch node-wide, with three tiers and a predictive rung against this
	//   one 85% threshold.
	//
	//   certs: SSLCertExpiringSoon covers pulse.ciphera.net and id.ciphera.net from the
	//   blackbox probes at 14 days, against 7 here. The third host it checked,
	//   drop.ciphera.net, HAS NO DNS RECORD — that service is gone, so every 6h this
	//   dialled a dead name and logged an error nobody read.
	//
	//   It was also broken: CheckSSLCert set no DedupeKey, so all three hosts shared one
	//   state key, and its healthy branch called Resolve() unconditionally — which DELETES
	//   the state. A genuinely expiring cert therefore produced one FIRED and one RESOLVED
	//   email in the same second, every 6h, forever, with the 1h cooldown never engaging.
	//
	// See an internal note §3.1 and §5.1.

	// * The captcha client: Cloud only (cloud.go); each call carries a traceparent header (INFRA-96).
	cloud.startCaptcha(cfg)

	// * Initialize Dashboard Cache (Redis-based caching for dashboard data)
	var dashboardCache *cache.DashboardCache
	if rdb != nil {
		dashboardCache = cache.NewDashboardCache(rdb)
		slog.Info("dashboard cache initialized", "backend", "redis")
		defer dashboardCache.Close()
		// * Only a real cache — never a nil *DashboardCache wrapped in the interface.
		api.SetDataWindowCache(dashboardCache)
	}

	// * Start the dashboard warmer (PULSE-201): keeps open "Today" dashboards' cache
	// * entries warm from the read replica so a request landing the instant an entry
	// * expires finds a fresh one instead of running the 21-query fan-out itself. Needs
	// * Redis (the registry, the cache, and its own cross-pod lock) and is a pure
	// * optimisation; the dashboard-warmer-disabled kill switch (Unleash) pauses it.
	if rdb != nil && dashboardCache != nil {
		warmerLock, err := distributed.NewLock(distributed.LockConfig{
			Client:    rdb,
			KeyPrefix: "pulse:dashwarm:lock",
		})
		if err != nil {
			slog.Warn("dashboard warmer disabled: lock initialization failed", "error", err)
		} else {
			warmer := api.NewDashboardWarmer(db, dashboardCache, warmerLock)
			go warmer.Run(workerCtx, featureFlags)
			slog.Info("dashboard warmer started", "tick", "10s", "seen_window", "10m",
				"kill_switch", features.DashboardWarmerDisabled)
		}
	}

	boot.SetStage("background workers started; opening the ingest lanes")

	// * Initialize Event Buffer (async ingestion with batching for high throughput)
	eventBuffer := eventbuffer.New(db, alerter)

	// * Phase 4 step 3 (an internal note §4A.9): every event the
	// * buffer accepts is counted per (site, UTC day) and added to Postgres ingest_accepted_daily every
	// * 10 s, independently of where the event is written — the drift check's reference. Always on;
	// * nothing reads it but that check. Its Stop is deferred FIRST, so it runs LAST: after the
	// * buffer and the lane, with every accepted event counted.
	acceptedCounter := ingestch.NewAcceptedCounter(ingestch.NewPGAcceptedStore(db.GetDB), 0)
	acceptedCounter.Start()
	defer acceptedCounter.Stop()
	eventBuffer.SetAccepted(acceptedCounter)

	// * Phase 4 step 2 (an internal note §4A.8): INGEST_SHADOW=on
	// * also writes every committed flush to ClickHouse pulse.events_shadow as the ingest identity,
	// * spooled through Postgres ingest_spool (migration 232) while ClickHouse cannot take it.
	// * Postgres stays the system of record: the lane never blocks or fails the flush. Like the other
	// * writers it dials lazily and fails open at boot (the schema is applied again by the first insert).
	// * Its Stop is deferred BEFORE the event buffer's, so it runs AFTER it: the buffer's final flush is
	// * submitted to a lane that is still running, and the lane then writes or spools it.
	if !cfg.IngestShadow && !ingestCut && !cfg.IngestDriftSince.IsZero() {
		slog.Warn("INGEST_DRIFT_SINCE is set but neither INGEST_SHADOW nor INGEST_TARGET=clickhouse is on: no ingest drift check (it compares against the table the lane writes)")
	}
	// * Phase 4 step 4 (§4A.10): INGEST_ENGAGEMENT=on opens the same writer for the engagement lane
	// * below; one pool serves both lanes (each holds at most two inserts in flight). The cut (step 7)
	// * uses it for the events lane and the engagement key lookup too.
	// * 🔴 §4A.14: it connects as the INGEST identity (ingestWriterConfig, CLICKHOUSE_INGEST_*), never
	// * the writer identity, so ingestion and the maintenance writers each have their own memory budget.
	// * Every lane below, every freshness row and the key lookup take THIS writer and no other.
	var ingestWriter *ingestch.Writer
	if cfg.IngestShadow || cfg.IngestEngagement || ingestCut {
		w, err := ingestch.OpenWriter(ingestWriterConfig(cfg, ingestCut))
		if err != nil {
			slog.Error("failed to open the ingest ClickHouse writer", "error", err)
			os.Exit(1)
		}
		defer w.Close()
		ingestWriter = w
	}
	hostname, _ := os.Hostname()
	if cfg.IngestShadow {
		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := ingestWriter.ApplySchema(schemaCtx); err != nil {
			slog.Error("ingest shadow: schema not applied at boot; retried by the first insert", "error", err)
		}
		if err := ingestWriter.ApplyStateSchema(schemaCtx); err != nil {
			slog.Error("ingest shadow: ingest_state not created at boot; retried by the first freshness row", "error", err)
		}
		schemaCancel()
		// * Step 3: the lane also writes its freshness row (pulse.ingest_state, target events_shadow)
		// * and, through the writer, each batch's dirty markers (pulse.ds_dirty_shadow) before its rows.
		// * 🔴 No dashboard read ever waits on either: the shadow's rows describe pulse.events_shadow,
		// * which no reader serves, and without the cut cmd/server opens no ClickHouse reader at all.
		shadowLane := ingestch.NewLane(ingestch.TargetShadow, ingestWriter, ingestch.NewPGSpool(db.GetDB, hostname),
			ingestch.LaneConfig{State: ingestWriter, Pod: hostname})
		shadowLane.Start()
		defer shadowLane.Stop()
		eventBuffer.SetShadow(shadowLane)
		slog.Info("ingest shadow ON: committed flushes are also written to pulse.events_shadow", "user", cfg.ClickHouseIngestUsername)

		// * Step 3: the drift check (accepted vs the shadow's rows, per closed UTC day), hourly, from
		// * INGEST_DRIFT_SINCE on. It reads ClickHouse as the dashboard identity and writes only its
		// * own verdicts (Postgres ingest_drift_days), so a loss stays reported until the day is whole.
		switch {
		case cfg.IngestDriftSince.IsZero():
			slog.Info("ingest drift check OFF (INGEST_DRIFT_SINCE unset)")
		case chJobsClient == nil:
			slog.Warn("ingest drift check OFF: no dashboard ClickHouse client to read with (one is opened only with INGEST_TARGET=clickhouse)")
		default:
			drift := ingestch.NewDriftChecker(db.GetDB, chJobsClient, ingestch.DriftConfig{
				Target: ingestch.TargetShadow, Since: cfg.IngestDriftSince,
			})
			go drift.Run(workerCtx)
		}
	}

	// * Phase 4 step 7 — THE CUT. The events lane writes every flushed batch into pulse.events (the
	// * nanosecond version domain, never a dual write with pulse-cdc), its dirty markers into
	// * pulse.ds_dirty before the rows, and its freshness rows under target 'events', which readers and
	// * the per-day state builder now wait on. Its Stop is deferred BEFORE the buffer's, so it runs
	// * AFTER it: the buffer's final flush reaches a running lane, which writes or spools it.
	var keyCache *ingestch.EventKeyCache
	if ingestCut {
		metrics.WarmIngestCut()
		metrics.WarmIngestCH(ingestch.TargetEvents)
		metrics.WarmIngestState(ingestch.TargetEvents)
		stateCtx, stateCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := ingestWriter.ApplyStateSchema(stateCtx); err != nil {
			slog.Error("ingest cut: ingest_state not created at boot; retried by the first freshness row", "error", err)
		}
		stateCancel()
		eventsLane := ingestch.NewLane(ingestch.TargetEvents, ingestWriter, ingestch.NewPGSpool(db.GetDB, hostname),
			ingestch.LaneConfig{State: ingestWriter, Pod: hostname})
		eventsLane.Start()
		defer eventsLane.Stop()
		keyCache = ingestch.NewEventKeyCache(rdb)
		eventBuffer.SetClickHouseTarget(eventsLane, keyCache)

		// * The deletion worker finishes the whole-site deletions and site resets recorded since the
		// * cut, on the event store installed before any worker started (above, "THE CUT'S SINKS").
		// * 🔴 `go`: Start is the worker's loop and returns only when workerCtx ends. Called without it
		// * (11-10-2026, the cut's first production boot) main stopped here, before the engagement lane
		// * and the HTTP listener, and the liveness probe killed every pod.
		// * TestBootStartsEveryWorkerLoopInItsOwnGoroutine pins it.
		// * Its queue gauges exist only on a pod that runs it, so they are warmed here and not in init().
		metrics.WarmEventDeletions()
		go retention.NewEventDeletionWorker(db, alerter).Start(workerCtx)

		// * The drift check moves to the table the lane now writes.
		switch {
		case cfg.IngestDriftSince.IsZero():
			slog.Info("ingest drift check OFF (INGEST_DRIFT_SINCE unset)")
		default:
			drift := ingestch.NewDriftChecker(db.GetDB, chJobsClient, ingestch.DriftConfig{
				Target: ingestch.TargetEvents, Since: cfg.IngestDriftSince,
			})
			go drift.Run(workerCtx)
		}
		slog.Info("ingest cut ON: accepted events are written to pulse.events only; Postgres events receives nothing",
			"user", cfg.ClickHouseIngestUsername, "maintenance_user", cfg.ClickHouseWriterUsername)
	}

	// * The identity-anchor cache closes the read-after-write race between the buffer
	// * above (1s flush) and the anchor lookup, which reads `events`. nil rdb = inert,
	// * and the lookup falls back to the database exactly as before.
	anchorCache := identityanchor.New(rdb)
	// * Stores a retried tracker send once (tracker 1.10.0): an event's idempotency_key is claimed
	// * for an hour, and a repeat is answered without being stored. nil rdb = inert, and every send
	// * is stored as before (internal/sendonce).
	sendOnce := sendonce.New(rdb)
	eventBuffer.Start()
	defer eventBuffer.Stop()

	// * Engagement beacons are buffered and retried too (PULSE-351): a failover or switchover used
	// * to answer each one 500 and lose it. Deferred after the event buffer, so it stops (and makes
	// * its final flush) first, once the HTTP server has drained.
	// * Phase 4 step 7: after the cut the buffer does not UPDATE Postgres `events` (it holds no new
	// * event). ingestch.EngagementApplier resolves each beacon's event key (Redis, then pulse.events
	// * by id), applies an unresolved id to quarantined_events as before, and the lane below writes
	// * every resolved touch to pulse.event_engagement, the measures' only store from here on.
	var engagementApplier engagementbuffer.Applier = db
	if ingestCut {
		engagementApplier = &ingestch.EngagementApplier{Cache: keyCache, Lookup: ingestWriter, Quarantined: db}
	}
	engagementBuffer := engagementbuffer.New(engagementApplier, engagementbuffer.Config{})
	// * Phase 4 step 4 (an internal note §4A.4, §4A.10):
	// * INGEST_ENGAGEMENT=on also inserts every committed batch's touched rows into ClickHouse
	// * pulse.event_engagement (the dual write; the Postgres UPDATE stays first and unchanged). The
	// * lane's Stop is deferred BEFORE the buffer's, so it runs AFTER it and writes or spools the
	// * buffer's final flush.
	if cfg.IngestEngagement {
		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := ingestWriter.ApplyTargetSchema(schemaCtx, ingestch.TargetEngagement); err != nil {
			slog.Error("ingest engagement: schema not applied at boot; retried by the first insert", "error", err)
		}
		schemaCancel()
		// * State: the lane writes its own pulse.ingest_state row (target event_engagement), so
		// * pulse_ingest_watermark_seconds{target="event_engagement"} exists and PulseIngestWatermarkStale
		// * watches this lane too. Without it nothing paged on a stalled engagement lane (13-10-2026).
		engagementLane := ingestch.NewLane(ingestch.TargetEngagement, ingestWriter, ingestch.NewPGSpool(db.GetDB, hostname),
			ingestch.LaneConfig{State: ingestWriter, Pod: hostname})
		engagementLane.Start()
		defer engagementLane.Stop()
		if err := engagementBuffer.SetSink(engagementLane); err != nil {
			slog.Error("ingest engagement: dual write not wired", "error", err)
			os.Exit(1)
		}
		slog.Info("ingest engagement ON: committed engagement batches are also written to pulse.event_engagement", "user", cfg.ClickHouseIngestUsername)
	}
	engagementBuffer.Start()
	defer engagementBuffer.Stop()
	boot.SetStage("ingest lanes open; registering routes")

	// * Initialize Event Rate Limiter (per-site and per-session limits)
	var eventRateLimiter *ratelimit.EventRateLimiter
	if rdb != nil {
		eventRateLimiter = ratelimit.NewEventRateLimiter(rdb)
		// * Cloud scales the per-site cap with the team's plan (attachEntitledLimit, cloud.go); the Community Edition
		// * keeps the flat floor.
		siteLimit := attachEntitledLimit(eventRateLimiter, db)
		slog.Info("event rate limiter initialized", "site_limit", siteLimit, "session_limit", "60/min")
		defer eventRateLimiter.Close()
	}

	// * Initialize Real-time Tracker (Redis-based for fast visitor counts)
	var realtimeTracker *realtime.Tracker
	if rdb != nil {
		realtimeTracker = realtime.NewTracker(rdb)
		slog.Info("real-time tracker initialized", "backend", "redis", "window", "5m")
		defer realtimeTracker.Close()
	}
	// * Every live surface (orb, live pages, share links, public API, MCP, Analyst) reads "who is on the
	// * site right now" through this one reader: ClickHouse with the realtime view's visibility, the
	// * Redis list above only as its fallback (internal/api/live_presence.go, 14-11-2026).
	livePresence := api.NewLivePresence(db, realtimeTracker)

	// * Realtime change-signal hub. ONE Redis subscription per POD fans out to every live
	// * dashboard this pod holds, so Redis connections scale with replicas rather than with
	// * viewers. It exists because a beacon and a dashboard's WebSocket land on independently
	// * chosen replicas: without cross-pod fan-out the signal would reach the right browser
	// * roughly half the time, which is worse than not having it — intermittent, and looking
	// * like flaky infrastructure rather than a missing design.
	var realtimeHub *realtimehub.Hub
	if rdb != nil {
		realtimeHub = realtimehub.New(rdb, cfg.Env)
		hubCtx, hubCancel := context.WithCancel(context.Background())
		defer hubCancel()
		go realtimeHub.Run(hubCtx)
		slog.Info("realtime hub initialized", "pattern", realtimeHub.Pattern())
	}

	// * The public demo site's generator: Cloud only (cloud.go). Its writer and surfaces close at shutdown.
	defer cloud.startDemoSite(workerCtx, db, cfg, realtimeTracker, agg, chJobsClient, distLock)()
	api.SetRealtimeStreamOrigins(cfg.RealtimeStreamOrigins)

	// * Create Gin router
	router := gin.New()

	// * Configure trusted proxies so c.ClientIP() returns the real client IP
	// * from X-Forwarded-For when requests come through Bunny CDN. The event
	// * ingestion path uses StoreClientIPMiddleware (reads the ingress-sanitised
	// * X-Forwarded-For chain) and is unaffected by this. But the getClientIP()
	// * fallback and any other code calling c.ClientIP() needs trusted-proxy
	// * config to distinguish real clients from Bunny edges. Raw IP is never
	// * persisted — all storage paths go through privacy.HashIdentifier.
	// * See internal/api/trusted_proxies.go for a known gap in this list since
	// * the Kubernetes move.
	trustedProxies := api.BunnyTrustedProxies()
	if edition.IsCommunity() {
		// * The Community Edition has no Bunny edge and no origin lockdown: only the networks the operator names
		// * (TRUSTED_PROXIES, default loopback and the private ranges where the compose file's proxy runs) may forward
		// * a visitor's address, and StoreClientIPMiddleware reads nothing else (internal/api/client_ip_community.go).
		trustedProxies = cfg.TrustedProxies
	}
	if err := router.SetTrustedProxies(trustedProxies); err != nil {
		slog.Error("failed to set trusted proxies", "error", err)
		os.Exit(1)
	}
	slog.Info("trusted proxies configured", "count", len(trustedProxies))

	// * Global middleware (applied to all routes)
	// * Limit request body size to 1MB to prevent memory exhaustion attacks. Never loosened for one
	// * route: the analytics-import batches are sized to fit it (api.MaxRequestBody).
	router.Use(api.BodyLimitMiddleware())

	// * Apply CORS FIRST to handle preflight requests immediately. It asks the mcp-disabled kill
	// * switch for the MCP discovery documents.
	router.Use(api.CORSMiddleware(cfg, featureFlags))

	// * A panic is answered 500 and logged with its stack, never with the request (api.RecoveryMiddleware: gin's own
	// * prints the path and the headers).
	router.Use(api.RecoveryMiddleware())
	// * Tracing's server middleware (internal/tracing.ServerMiddleware, INFRA-96): a public
	// * request never joins its caller's trace — a caller who picks the trace id picks the
	// * sampling decision — and probes, the metrics scrape and the anonymous report routes
	// * (PULSE-133: a report's token is in its path) get no span.
	router.Use(tracing.ServerMiddleware("pulse-backend")...)
	router.Use(metrics.Middleware())
	// * Request ID middleware for tracing across services
	router.Use(api.RequestIDMiddleware())
	// * One ClickHouse read snapshot per request (PULSE-308): every arm waits for the CDC
	// * watermark to pass the SAME instant, so the wait is paid once, not once per arm.
	router.Use(api.ReadSnapshotMiddleware())
	// * Request logger (IP-free per no-IP-storage policy — see shared
	// * captcha/pkg/errors/middleware.go, synced 11-04-2026). The previously
	// * installed PrivacyLogger was a workaround for the upstream IP-logging
	// * bug that's now fixed at the source; removed to avoid duplicate log
	// * lines per request.
	router.Use(api.RequestLoggerMiddleware())
	// * Security Headers Middleware
	// * Build CSP with captcha service URL in connect-src
	captchaOrigin := ""
	if captchaURL, err := url.Parse(cfg.CaptchaServiceURL); err == nil {
		captchaOrigin = captchaURL.Scheme + "://" + captchaURL.Host
	}

	csp := "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data:;"
	if captchaOrigin != "" {
		csp += " connect-src 'self' " + captchaOrigin + ";"
	} else {
		csp += " connect-src 'self';"
	}

	router.Use(func(c *gin.Context) {
		c.Header("Content-Security-Policy", csp)
		c.Next()
	})

	router.Use(api.SecurityHeadersMiddleware())

	// * Capture client IP for rate limiting, then wipe it from the request
	// * StoreClientIPMiddleware must run before IPWiperMiddleware so that
	// * group-level rate limiters can read the real IP from context.
	router.Use(api.StoreClientIPMiddleware())
	router.Use(api.IPWiperMiddleware())

	// * Health check endpoints
	// * Basic health for load balancers (quick check, always returns 200 if service is up)
	router.GET("/health", api.HealthCheckHandler)
	// * Readiness check for orchestrators (checks database, cache, and realtime connectivity)
	router.GET("/health/ready", api.ReadyCheckHandler(db, dashboardCache, realtimeTracker))
	// * Prometheus metrics endpoint for observability
	// * The Community Edition answers it only to a caller on loopback or a private network (metricsGuard).
	router.GET("/metrics", cloud.metricsGuard(), gin.WrapH(promhttp.Handler()))
	// * A heartbeat's job calls here (the Uptime module, phase 3); the paid editions only.
	paid.mountHeartbeat(router, db, rdb, cfg)
	paid.mountUptimeWorkers(workerCtx, router, db, cfg)
	// * A published status page's public read (the Uptime module, phase 6); the paid editions only.
	paid.mountPublicStatusPages(router, db, rdb, cfg, featureFlags)

	// * Set session hash secret for privacy-safe visitor identification
	api.SetSessionSecret(cfg.LocalSecret)
	// * SEC-10: identity periods starting on/after each site's 1 October 2026 hash with
	// * the dedicated key instead.
	api.SetIdentitySecret(cfg.IdentityHashSecret)
	// * PUL-37: from each site's 27 October 2026, identities hash under random site-day keys
	// * shared through Redis and deleted when the site's day ends; the loop reconciles them
	// * with Redis and wipes them at shutdown. Stream tickets sign from HMAC_KEY.
	identityDayKeys := identitykey.New(rdb, []byte(cfg.HMACKey))
	api.SetIdentityDayKeys(identityDayKeys)
	go identityDayKeys.Run(workerCtx)
	api.SetRealtimeTicketSecret(cfg.HMACKey)

	// * Public events endpoint (no auth, high rate limit).
	// * Origin lockdown is NOT enforced here: the Ingress carries
	// * `ingress-origin-auth-enforce`, so a request that did not come through Bunny is
	// * Realtime change-signal stream. Its own group because the ordinary protected chain
	// * cannot apply: the credential is the ticket in the query string (a WebSocket
	// * handshake carries no Authorization header), there is no body so RequireJSONContentType
	// * would reject it, and CSRF is meaningless for a GET that mutates nothing. The ticket
	// * is single-use, expires in 60s and authorises exactly one site's signal — a stream
	// * that carries no data at all.
	streamGroup := router.Group("/api/v1")
	{
		streamGroup.GET("/sites/:id/realtime/stream", api.RealtimeStreamHandler(realtimeHub, rdb))
	}

	// * rejected at Traefik before it reaches this process. See StoreClientIPMiddleware.
	eventsGroup := router.Group("/api/v1")
	eventsGroup.Use(api.RateLimitMiddleware(rdb, cfg, "ingestion"))
	{
		// * The site lookup is cached in-process (30 s, stale-if-error 5 min) so a
		// * database pause does not lose events (PULSE-193, api.WithSiteDomainCache).
		// * One cache for both routes below, so a saved setting reaches ingest and the
		// * settings route within the same 30 seconds.
		ingestSites := api.WithSiteDomainCache(db, 30*time.Second, 5*time.Minute)
		// * Pages on localhost / 127.0.0.1 count only on a development server: in production they are a
		// * visitor's local copy of a website, never the site (api.WithLoopbackOrigins).
		// * The bot filter's request rules judge ingest (WithBotFilter).
		// * The site key a tag may carry (api.WithSiteKeys, site_key.go): asked only when the address alone would
		// * refuse a visit, looked up through a cache of its own with the domain cache's rules, and stopped at runtime
		// * by the kill switch site-key-disabled. The page host of a refused visit goes to the sightings recorder.
		ingestSiteKeys := api.WithSiteKeyCache(db, 30*time.Second, 5*time.Minute)
		eventsHandler := api.CreateEventHandler(ingestSites, eventBuffer, eventRateLimiter, pageviewLimiter, realtimeTracker, ingestDropRecorder, anchorCache, realtimeHub,
			api.WithLoopbackOrigins(cfg.Env == "development"), api.WithSendOnce(sendOnce), api.WithBotFilter(bots),
			api.WithSiteKeys(ingestSiteKeys, featureFlags, scriptSightings))
		engagementHandler := api.UpdateMetricsHandler(engagementBuffer)
		eventsGroup.POST("/events", eventsHandler)
		// * A site's tracking-script settings, asked only by a browser that sends Do Not
		// * Track or Global Privacy Control, before it sends anything else
		// * (api.ScriptSettingsHandler; api.PathScriptSettings).
		eventsGroup.GET("/script-settings/:domain", api.ScriptSettingsHandler(ingestSites))
		// * A site's maintenance notice, asked by notice.js on the site's pages (the Uptime module's phase 5): the paid
		// * editions only, through the same cached site lookup (api.UptimeNoticeHandler; api.PathUptimeNotice).
		paid.mountUptimeNotice(eventsGroup, ingestSites, db, featureFlags, cfg)
		// * Engagement beacon (duration, visible duration, scroll depth) on two paths.
		// * "/metrics" is the legacy path: a bare EasyPrivacy substring rule blocks it in
		// * every uBlock Origin / Brave browser, so the tracker now posts to "/engagement".
		// * The legacy path stays registered indefinitely — edge-cached scripts, tags pinned to
		// * an old script version (js.ciphera.net/v<version>/, offered until 07-11-2026) and
		// * WordPress proxy installs keep using it. Same handler, same behaviour; see
		// * api.PathIngestMetrics.
		eventsGroup.POST("/metrics", engagementHandler)
		eventsGroup.POST("/engagement", engagementHandler)

		// * The edge spool's replay: Cloud only (cloud.go).
		cloud.startSpoolReplay(workerCtx, cfg, eventsHandler, engagementHandler, distLock, featureFlags)
		// * The debug routes: Cloud only (cloud.go).
		cloud.registerDebugRoutes(eventsGroup, cfg)
	}

	// * Prove the CORS permissive set and the routes above agree. They live in two
	// * files, and a path in one but not the other fails only in the browser — the
	// * endpoint answers 200 to curl while every real beacon is dropped with no log
	// * on either side. Boot loudly instead.
	if err := api.AssertIngestRoutesRegistered(router.Routes()); err != nil {
		slog.Error("ingest route registration invariant violated", "error", err)
		os.Exit(1)
	}

	// * Stats/dashboard routes for the AUTHENTICATED dashboard API.
	// *
	// * 🔴 These are NOT registered on /api/v1/public any more. Until 16-08-2026 this
	// * same table was handed to RegisterDualRoutes, which installed every entry on the
	// * anonymous share group as well — the same handlers, the same ParseFilters, no
	// * caller distinction — so a share link exposed journeys, funnels, goal properties,
	// * cities and screen resolutions to anybody, filterable down to one visitor. The
	// * anonymous surface is now its own short, closed list (RegisterPublicShareRoutes);
	// * internal/api/public_surface.go carries the measured reproduction.
	statsRoutes := api.BuildStatsRoutes(
		// * Stats endpoints
		api.StatsRoute("/sites/:id/stats", api.GetStatsHandler(db)),
		api.StatsRoute("/sites/:id/realtime", api.GetRealtimeHandler(db, livePresence)),
		api.StatsRoute("/sites/:id/realtime/pages", api.GetRealtimePagesHandler(db, livePresence)),
		api.StatsRoute("/sites/:id/daily", api.GetDailyStatsHandler(db)),
		api.StatsRoute("/sites/:id/pages", api.GetTopPagesHandler(db)),
		// * The Pages surface (PULSE-18). Same population and the same visitors
		// * dedup as /pages above — proven row-for-row against it — but the rates
		// * are per PAGE rather than per visit. See internal/database/pages_table.go.
		api.StatsRoute("/sites/:id/pages/table", api.GetPagesTableHandler(db)),
		// * An opened page's Scroll depth tab: the page's scroll-depth distribution for every
		// * visit and per device, referrer or country, in one read (internal/api/pages_scroll.go).
		api.StatsRoute("/sites/:id/pages/scroll", api.GetPageScrollHandler(db)),
		api.StatsRoute("/sites/:id/referrers", api.GetTopReferrersHandler(db)),
		api.StatsRoute("/sites/:id/channels", api.GetChannelsHandler(db)),
		api.StatsRoute("/sites/:id/countries", api.GetCountriesHandler(db)),
		api.StatsRoute("/sites/:id/cities", api.GetCitiesHandler(db)),
		api.StatsRoute("/sites/:id/regions", api.GetRegionsHandler(db)),
		api.StatsRoute("/sites/:id/languages", api.GetLanguagesHandler(db)),
		api.StatsRoute("/sites/:id/timezones", api.GetTimezonesHandler(db)),
		api.StatsRoute("/sites/:id/browsers", api.GetBrowsersHandler(db)),
		api.StatsRoute("/sites/:id/os", api.GetOSHandler(db)),
		api.StatsRoute("/sites/:id/devices", api.GetDevicesHandler(db)),
		api.StatsRoute("/sites/:id/screen-resolutions", api.GetScreenResolutionsHandler(db)),
		api.StatsRoute("/sites/:id/entry-pages", api.GetEntryPagesHandler(db)),
		api.StatsRoute("/sites/:id/exit-pages", api.GetExitPagesHandler(db)),
		api.StatsRoute("/sites/:id/campaigns", api.GetCampaignsHandler(db)),
		api.StatsRoute("/sites/:id/goals/stats", api.GetGoalStatsHandler(db)),
		api.StatsRoute("/sites/:id/goals/:eventName/properties", api.GetEventPropertyKeysHandler(db)),
		api.StatsRoute("/sites/:id/goals/:eventName/properties/:propName", api.GetEventPropertyValuesHandler(db)),
		// * The static "stats" segment coexists with the :funnelID param sibling;
		// * gin matches static first (locked by TestFunnelBatchRouteWinsOverParam).
		api.StatsRoute("/sites/:id/funnels/stats", api.GetAllFunnelStatsHandler(db)),
		api.StatsRoute("/sites/:id/funnels/:funnelID/stats", api.GetFunnelStatsHandler(db)),
		api.StatsRoute("/sites/:id/funnels/:funnelID/trends", api.GetFunnelTrendsHandler(db)),
		api.StatsRoute("/sites/:id/funnels/:funnelID/breakdown", api.GetFunnelBreakdownHandler(db)),
		// * User journey flow visualization: the Sankey, bounded on the server (top 50 pages per
		// * column, index-encoded links; an internal note §12.9).
		// * It replaced /journeys/transitions, which returned every distinct (step, from, to) key in
		// * range and was deleted once the frontend read this route (§12.10).
		api.StatsRoute("/sites/:id/journeys/flow", api.GetJourneyFlowHandler(db)),
		api.StatsRoute("/sites/:id/journeys/entry-points", api.GetJourneyEntryPointsHandler(db)),
		// * Visitors — the per-visitor surface (an internal note).
		// *
		// * 🔴 REGISTERED ON `protected` AND NOWHERE ELSE. These four (and the strip below them,
		// * which counts the same per-visitor rows) are the only reads in
		// * the product whose thinnest row describes one person, so they never join the
		// * anonymous share group below, never appear in /api/public/v1, and never reach
		// * an export or /internal/admin. Each is additionally gated in-handler on the
		// * site's own visitor_views_enabled toggle (403 visitor_views_disabled).
		// *
		// * Cache windows are short: 15s for the roster (its active-now dots are live) and
		// * 30s for the trails, which are historical once written.
		api.StatsRoute("/sites/:id/visitors", api.GetVisitorsHandler(db, api.VisitorRealtimeOrNil(realtimeTracker))),
		// * The Visitors page's strip (beta, PUL-85): counts only, the range and the period before. A
		// * static segment beside :key (TestVisitorsSummaryRouteBesideTheKeyRoute).
		api.StatsRoute("/sites/:id/visitors/summary", api.GetVisitorsSummaryHandler(db)),
		api.StatsRoute("/sites/:id/visitors/:key", api.GetVisitorProfileHandler(db, api.VisitorRealtimeOrNil(realtimeTracker))),
		api.StatsRoute("/sites/:id/visitors/:key/visits", api.GetVisitorVisitsHandler(db)),
		api.StatsRoute("/sites/:id/visitors/:key/visits/:visitKey/events", api.GetVisitEventsHandler(db)),
		// * Full dashboard
		api.StatsRoute("/sites/:id/dashboard", api.GetDashboardHandler(db, dashboardCache)),
	)

	// * Anonymous share surface (optional password auth handled in handler).
	// *
	// * 🔴 NewPublicShareGroup returns a group that is ALREADY marked as the anonymous
	// * surface — there is no step here at which the marker could be left off. That
	// * marker is what makes ParseFilters refuse a `filters=` parameter, for the routes
	// * below and for any route anybody adds to this group afterwards. A per-route
	// * check would be a list somebody has to keep complete forever.
	api.SetJWTSecretForAccess(cfg)
	public := api.NewPublicShareGroup(router, rdb, cfg, "/api/v1/public")
	{
		public.POST("/sites/:id/auth", api.PublicSiteAuthHandler(db, cloud.shareChallenge(), rdb, cfg))
		// * The programmes' anonymous intake: Cloud only (cloud.go).
		cloud.registerProgrammeIntake(public, db, rdb, cfg)
		// * Growth reports' anonymous surface (PULSE-133): the paid editions only (paid.go).
		paid.registerPublicReports(public)
		// * The install page behind a private link was removed: its routes (GET /install/:token, its picture and its
		// * check) are gone and answer the router's 404. Links already sent may still be requested, which is why the
		// * request log keeps redacting /install/<token> paths (api.RedactTokenPaths).
		// * The demo site's public view (PUL-34 E12): the page asks the server which site is the demo instead of
		// * carrying its id. Registered here, not through RegisterPublicShareRoutes, because the gate every listed
		// * route sits behind reads a :id and this route has none; the handler makes the gate's checks itself.
		public.GET("/demo", api.ReadReplicaMiddleware(db), api.PublicDemoSiteHandler(db))
		// * The public share surface (PUL-34): every route declares its page; a customer's share link is served
		// * the five ShareRoutes it always was, the demo site (synthetic data) every route, so the demo is the
		// * real product's pages. The list: internal/api/public_share_routes.go.
		api.RegisterPublicShareRoutes(public, rdb, cfg, db, api.PublicShareRouteList(db, cfg, livePresence, dashboardCache, statsRoutes, botFilterRange))
	}

	// * Permission middleware helper — wraps RequirePermission for concise route registration
	requirePerm := func(perm permissions.Permission) gin.HandlerFunc {
		return api.RequirePermission(db, permResolver, perm)
	}

	// * Protected API routes (require auth, general rate limit)
	// * IMPORTANT: AuthMiddleware must run BEFORE RateLimitMiddleware so user context is available
	// *
	// * PULSE-89 (§7 Phase 2, §12's 27-09-2026 build spec): in header mode the
	// * general limiter above still runs BEFORE the team is resolved — a
	// * membership query must never precede the rate limiter, or an
	// * unauthenticated flood could force one per request. RateLimitMiddleware
	// * keys on "organizationID" when present, else "userID"; ResolveTeam has
	// * not run yet at that point in header mode, so THIS group's bucket is
	// * per PERSON rather than per team, unlike billing/audit/api-keys below
	// * (whose limiter runs after their gate).
	// * What's new's posts (internal/whatsnew ForEdition). Cloud: the docs site's changelog feed, read server to server
	// * through the SSRF-guarded client and cached per replica; no request reaches docs until somebody opens the
	// * dashboard. The Community Edition: the release notes shipped in its image, with no fetch.
	whatsNewFeed, err := whatsnew.ForEdition(cfg.WhatsNewFeedURL, safehttp.NewClient(15*time.Second))
	if err != nil {
		slog.Error("what's new: no source", "error", err)
		os.Exit(1)
	}

	v1 := router.Group("/api/v1")
	v1.Use(api.AuthMiddleware(cfg, sessionMarks))
	v1.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		protected := v1.Group("")
		protected.Use(api.RequireAuth())
		protected.Use(api.ResolveTeam(db))
		protected.Use(api.RequireTeam())
		protected.Use(api.CSRFMiddleware())
		protected.Use(api.RequireJSONContentType())
		// * The demo site is read-only for its own team (an internal note §5b
		// * E8): a synthetic site whose rows only its generator writes, on a .example domain that resolves nowhere.
		// * 🔴 AFTER the chain above and BEFORE the first route: gin gives a group's middleware only to the routes
		// * registered after the Use call, and MountDataImportSurface and RegisterStatsRoutes below register on this
		// * group too. demo_site_readonly_test.go pins the position and replays every write route through it.
		protected.Use(api.DemoSiteReadOnly(db))
		{
			// * Sites management
			protected.GET("/sites", api.ListSitesHandler(db))
			// * Org-wide onboarding facts for the Getting Started checklist —
			// * one EXISTS query instead of N per-site fetches from an
			// * every-page hook (WS2.4b).
			protected.GET("/onboarding/status", api.GetOnboardingStatusHandler(db))
			// * What's new (an internal note, "Phase 2"): the changelog's latest Pulse
			// * posts, each marked unread for the signed-in person, and "I have seen them". For every team since
			// * 9 November 2026 (the whats-new beta is retired); the data is the person's own (migration 265).
			protected.GET("/whats-new", api.NoCacheMiddleware(), api.GetWhatsNewHandler(db, whatsNewFeed))
			protected.POST("/whats-new/seen", api.MarkWhatsNewSeenHandler(db, whatsNewFeed))
			// * Fleet overview: one batched call replaces N per-site "expensive"
			// * stats calls, so "standard" tier; private, no-cache as every
			// * dashboard read. List-shaped (no :id) — deliberately not in
			// * the statsRoutes table, which is shaped for :id-scoped routes.
			protected.GET("/sites/overview",
				api.TieredRateLimitMiddleware(rdb, cfg, "standard"),
				api.CacheControlMiddleware(),
				api.GetSitesOverviewHandler(db))
			protected.POST("/sites", requirePerm(permissions.SitesCreate), api.CreateSiteHandler(db, sitePictureTrigger))
			// * The look at an address before a site is added (ruling R9: look and confirm, never block): what
			// * adding it would do for this team, and what Pulse found there. For whoever may add a site. The look is
			// * the public tool's, behind the same kill switch (site-lookup-disabled), with limits per person.
			protected.POST("/sites/lookup", requirePerm(permissions.SitesCreate),
				api.SiteLookupAppHandler(db, featureFlags, rdb, api.SiteLookerFunc(detect.LookupSite), nil, sitePictures))
			// * The picture a look's ticket names (site_picture.go): the first screen of the site, for the person
			// * whose look made it. Mounted only with a picture runner.
			if sitePictures != nil {
				protected.POST("/sites/lookup/picture", requirePerm(permissions.SitesCreate),
					api.SiteLookupAppPictureHandler(sitePictures))
			}
			protected.GET("/sites/deleted", api.ListSoftDeletedSitesHandler(db))
			protected.GET("/sites/:id", api.GetSiteHandler(db))
			// * Which team a site is in (PULSE-87) — for the cross-org "This site is
			// * in <Team>" [Switch to <Team>] state. Member-only, no permission beyond
			// * that: never tells a non-member anything the plain 403 above doesn't.
			protected.GET("/sites/:id/team", api.GetSiteTeamHandler(db))
			protected.GET("/sites/:id/install-status", api.GetSiteInstallStatusHandler(db))
			// * The site's connections (B8 of an internal note;
			// * ruling R216): the WordPress plugins connected to it, and ending one from Pulse. API only until the row in
			// * Site settings passes its look round. Behind integrations.manage, as connecting one is; each handler
			// * checks that the site is the team's. Not behind wordpress-connect-disabled: a connection can always be
			// * listed and ended from Pulse.
			protected.GET("/sites/:id/connections", requirePerm(permissions.IntegrationsManage), api.ListSiteConnectionsHandler(db))
			protected.DELETE("/sites/:id/connections/:connection_id", requirePerm(permissions.IntegrationsManage),
				api.DeleteSiteConnectionHandler(db))
			// * The view switcher's per-surface data window (PULSE-20): which days each page
			// * can answer for, and what "All time" resolves to. Member-only.
			protected.GET("/sites/:id/data-window", api.CacheControlMiddleware(), api.GetSiteDataWindowHandler(db))
			// * The customer's view of why events were refused — three causes in
			// * customer words, never the eight-reason internal taxonomy (ruling
			// * 14-09-2026, design §13 Q4). Its operator sibling
			// * /internal/admin/sites/:id/ingest-drops keeps the full taxonomy and
			// * stays where it is. Membership-visible like install-status above:
			// * both answer "is my data arriving", which is not a privileged
			// * question inside a workspace.
			protected.GET("/sites/:id/ingest-health", api.GetSiteIngestHealthHandler(db))
			protected.PUT("/sites/:id", requirePerm(permissions.SitesEdit), api.UpdateSiteHandler(db, permResolver))
			// * A site's address can be changed until its first visit (ruling R10). The first route says what
			// * a change would do and looks at the new address (the public tool's look, behind the same kill switch,
			// * with limits per person); the second makes the change, at most ten times a day for one site.
			protected.POST("/sites/:id/address/lookup", requirePerm(permissions.SitesEdit),
				api.SiteAddressLookupHandler(db, featureFlags, rdb, api.SiteLookerFunc(detect.LookupSite), nil))
			protected.PUT("/sites/:id/address", requirePerm(permissions.SitesEdit), api.ChangeSiteAddressHandler(db, rdb, sitePictureTrigger))
			// * The setup link a person asks for on a phone ("Email me the link"): the paid editions only (paid.go).
			paid.mountSetupLinkEmail(protected, db, rdb, cfg, requirePerm)
			protected.POST("/sites/:id/reset", requirePerm(permissions.SitesResetData), api.ResetSiteDataHandler(db))
			protected.POST("/sites/:id/verify", requirePerm(permissions.SitesEdit), api.VerifySiteHandler(db))
			// * Realtime stream ticket. A browser cannot set an Authorization header on a
			// * WebSocket handshake, so the dashboard spends its Bearer token HERE — on an
			// * ordinary authenticated POST — for a 60s single-use site-scoped ticket, and
			// * presents that on the stream URL. Member-only by verifySiteOwnership.
			protected.POST("/sites/:id/realtime/ticket", api.RealtimeTicketHandler(db, rdb))
			protected.PUT("/sites/:id/framework", requirePerm(permissions.SitesEdit), api.SetSiteFrameworkHandler(db))
			protected.DELETE("/sites/:id", requirePerm(permissions.SitesDelete), api.DeleteSiteHandler(db))
			protected.POST("/sites/:id/restore", requirePerm(permissions.SitesEdit), api.RestoreSiteHandler(db))
			protected.DELETE("/sites/:id/permanent", requirePerm(permissions.SitesDelete), api.PermanentDeleteSiteHandler(db))
			protected.GET("/detect-framework", api.DetectFrameworkHandler(db))

			// * Goals CRUD
			protected.GET("/sites/:id/goals", api.ListGoalsHandler(db))
			protected.POST("/sites/:id/goals", requirePerm(permissions.GoalsManage), api.CreateGoalHandler(db))
			protected.PUT("/sites/:id/goals/:goalId", requirePerm(permissions.GoalsManage), api.UpdateGoalHandler(db))
			protected.DELETE("/sites/:id/goals/:goalId", requirePerm(permissions.GoalsManage), api.DeleteGoalHandler(db))

			// * The bot filter's counts by rule (Cerberus v2), the Settings page's "Kept out of your stats":
			// * page views turned away at arrival and visits filtered once over, for the last 24 h, 7 d and 90 d.
			// * The held visits are read on the customer pool; without ClickHouse the route answers 503.
			protected.GET("/sites/:id/bot-filter", api.BotFilterSummaryHandler(db, db, botFilterHolds, time.Now))
			// * The Bots widget (Cerberus v2 ask 15, the beta bots-widget): what the bot filter kept out over the
			// * dashboard's range, by reason and day. The same handler is on the public share surface above.
			protected.GET("/sites/:id/bot-filter/range", botFilterRange)
			// * The previous bot filter's two reads, GET /sites/:id/quarantine/stats and
			// * GET /sites/:id/quarantine/events, went with its code on 26-11-2026 (Cerberus v2): the
			// * Settings page reads the bot filter's counts above.
			// * 🔴 SIX ROUTES RETIRED 04-09-2026, when the customer UI that called them was deleted
			// * (pulse#531). They were reachable, authenticated and unused, and four of them WROTE:
			// *
			// *   POST   /sites/:id/quarantine                       manual conviction on live traffic
			// *   DELETE /sites/:id/quarantine                       release by hand
			// *   GET    /sites/:id/sessions                         raw sessions AND their suspicion_score
			// *   GET    /sites/:id/quarantine/domains               the reputation table
			// *   POST   /sites/:id/quarantine/domains/:d/override   allow / block a referrer domain
			// *   DELETE /sites/:id/quarantine/domains/:d/override   reset that override
			// *
			// * `POST /sites/:id/quarantine` is the one that mattered: it let anyone holding
			// * `quarantine.manage` write a `manual` conviction — evidence class ClassOperator, which
			// * overrides every other class and is not engagement-rebuttable — onto live traffic.
			// * Cerberus decides this now.
			// *
			// * `GET /sites/:id/sessions` returned `suspicion_score`, the engine's own internal
			// * reasoning, straight to a customer.
			// *
			// * ZERO domain overrides were ever set by any customer, on any site, in the whole
			// * lifetime of that feature.

			// * Search Console and Bing Webmaster, their connections and their data: the paid editions only (paid.go).
			paid.mountSearch(protected, db, cfg, featureFlags, requirePerm)

			// * Analytics import (PULSE-107): the browser parses an exported file and sends per-day
			// * aggregate batches, and the pull sources connect here. Behind the data-import-disabled
			// * kill switch: engaged, every path is the router's 404 (the MountMCPSurface precedent).
			api.MountDataImportSurface(protected, cfg, featureFlags, db, rdb, permResolver, importRegistry)

			// * Barry, the AI analyst (PUL-78): the paid editions only (paid.go).
			paid.mountAnalyst(protected, cfg, featureFlags, db, rdb, permResolver, livePresence, botFilterHolds)

			// * The CDN (BunnyCDN) integration and its data: the paid editions only (paid.go).
			paid.mountCDN(protected, db, cfg, requirePerm)

			// * Funnels CRUD
			protected.GET("/sites/:id/funnels", api.ListFunnelsHandler(db))
			protected.POST("/sites/:id/funnels", requirePerm(permissions.FunnelsManage), api.CreateFunnelHandler(db))
			// * Static "preview" beside the :funnelID param sibling — same
			// * router shape TestFunnelBatchRouteWinsOverParam locks.
			protected.POST("/sites/:id/funnels/preview", requirePerm(permissions.FunnelsManage), api.PreviewFunnelHandler(db))
			protected.GET("/sites/:id/funnels/:funnelID", api.GetFunnelHandler(db))
			protected.PUT("/sites/:id/funnels/:funnelID", requirePerm(permissions.FunnelsManage), api.UpdateFunnelHandler(db))
			protected.DELETE("/sites/:id/funnels/:funnelID", requirePerm(permissions.FunnelsManage), api.DeleteFunnelHandler(db))

			// * Saved filters: the filters a team saves under a name on a site and puts back later. A beta: every
			// * route sits behind the saved-filters flag, mounted after the team is resolved (RequireFeature's contract).
			api.MountSavedFiltersSurface(protected, db, requirePerm)

			// * Dashboard layout: how the team arranged a site's dashboard, for every team since 30-11-2026.
			api.MountDashboardLayoutSurface(protected, db, requirePerm)

			// * The install check (16-11-2026; every team since 23-11-2026): "Check now" on Settings → General →
			// * Tracking script. Off entirely when no runner is configured.
			var installChecker api.InstallChecker
			if lighthouseRunner != nil {
				installChecker = lighthouseRunner
			}
			api.MountInstallCheck(protected, db, rdb, installChecker, requirePerm)

			// * Uptime monitoring, and whether a site's monitoring switches on by itself: the paid editions only (paid.go).
			paid.mountUptime(protected, db, cfg, featureFlags, requirePerm)

			// * The page picture (the scroll-depth card's capture), under both performance prefixes, in every edition; the
			// * page speed routes beside it are the paid editions' (paid.go).
			for _, prefix := range api.PerformanceRoutePrefixes {
				protected.GET(prefix+"/page-preview", api.GetPagePreviewHandler(db))
			}
			paid.mountPerformance(protected, db, featureFlags, lighthouseRunner, distLock, requirePerm)

			// * Export endpoints (CSV / JSON file downloads)
			protected.GET("/sites/:id/export/daily", requirePerm(permissions.AnalyticsExport), api.ExportDailyHandler(db))
			protected.GET("/sites/:id/export/pages", requirePerm(permissions.AnalyticsExport), api.ExportPagesHandler(db))
			// * Settings → Export's download (PULSE-132, design §9.2): every table, three
			// * formats, built whole in memory within one request budget. The "expensive" tier
			// * like every dashboard read — it runs up to eighteen of them — and ahead of the
			// * permission check, so a flood is refused before any role query runs.
			protected.GET("/sites/:id/export", api.TieredRateLimitMiddleware(rdb, cfg, "expensive"), requirePerm(permissions.AnalyticsExport), api.ExportSiteHandler(db))
			// * Growth reports and their schedules (Settings -> Export): the paid editions only (paid.go).
			paid.mountReports(protected, rdb, cfg, requirePerm)

			// * Register the dashboard routes on the AUTHENTICATED group only. The
			// * anonymous share surface is registered separately, above, from its own
			// * closed four-entry list.
			api.RegisterStatsRoutes(protected, rdb, cfg, db, statsRoutes)
		}
	}

	// * ── /api/admin IS GONE (P3, 27-08-2026) ──────────────────────────
	// * It lived in a PUBLIC repo's client bundle and published the internal
	// * admin contract, the full Cerberus detection taxonomy and the manual
	// * billing-override mechanics. The capability moved to Warden, which is
	// * private and Teleport-gated; the same handlers are mounted below under
	// * /internal/admin behind INTERNAL_SECRET.
	// *
	// * This was a DELETION, not a migration, because P2 mounted the second
	// * group exactly where P3 needed it — rather than teaching /api/admin a
	// * second credential, which would have meant making CSRF conditional on a
	// * header in a live, security-sensitive chain.
	// *
	// * 🔴 Git history keeps the taxonomy public permanently. This stops future
	// * disclosure, not past disclosure.

	// * Billing (Mollie, Odoo, invoices) and its routes: Cloud only (cloud.go). The Community Edition has no billing.
	cloud.startBilling(workerCtx, db, cfg, alerter, distLock, pageviewLimiter, paid.gscTriggerSync(), featureFlags)
	cloud.registerBillingRoutes(router, db, cfg, rdb, sessionMarks, requirePerm, alerter, pageviewLimiter, paid.gscTriggerSync(), featureFlags)

	// * PULSE-92 Phase 5 (§3): the session-authenticated team-write routes.
	// * These name the team in the PATH, not the header — a member acting on a
	// * team they are not currently switched into (e.g. accepting an invite,
	// * or a background tab) must still work — so this group mounts NEITHER
	// * ResolveTeam NOR RequireTeam; authorisation is the caller's role row in
	// * organization_members for the PATH team, read fresh inside each
	// * handler.
	// * The Community Edition's own accounts under /api/v1/auth (community.go, internal/ceauth); Cloud's people sign in
	// * at Ciphera ID, so cloud.go mounts nothing. Before the organizations group: its ownership transfer asks the
	// * account directory this builds.
	cloud.registerAccounts(router, db, cfg, rdb, sessionMarks, alerter, importNotifier)

	organizationsGroup := router.Group("/api/v1/organizations")
	organizationsGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	organizationsGroup.Use(api.RequireAuth())
	organizationsGroup.Use(api.CSRFMiddleware())
	organizationsGroup.Use(api.RequireJSONContentType())
	organizationsGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		organizationsGroup.POST("", api.CreateOrganizationHandler(db, cfg, cloud.membershipPusher(), betaOptIns, featureFlags, betaOptInBus))
		organizationsGroup.GET("", api.ListMyOrganizationsHandler(db))
		organizationsGroup.POST("/ensure-default", api.EnsureDefaultOrganizationHandler(db, cfg, cloud.membershipPusher()))
		organizationsGroup.GET("/:id", api.GetOrganizationHandler(db))
		organizationsGroup.PUT("/:id", api.RenameOrganizationHandler(db, cfg, cloud.membershipPusher()))
		organizationsGroup.PUT("/:id/beta-features", api.SetBetaFeaturesHandler(db, betaOptIns, featureFlags, betaOptInBus))
		organizationsGroup.DELETE("/:id", api.DeleteOrganizationHandler(db, cfg, alerter, cloud.messagingEraser()))
		organizationsGroup.POST("/:id/complete-onboarding", api.CompleteOnboardingHandler(db, cfg))
		// * R146: the setup's plan step is passed (the owner only; /me's teams[].setup_completed_at).
		organizationsGroup.POST("/:id/complete-setup", api.CompleteSetupHandler(db))
		// * R166 to R169: how the team heard about Pulse, recorded once (the owner only; /me's teams[].heard_from_asked).
		organizationsGroup.POST("/:id/heard-from", api.HeardFromHandler(db))
		organizationsGroup.GET("/:id/members", api.ListOrganizationMembersHandler(db))
		organizationsGroup.DELETE("/:id/members/:userId", api.RemoveOrganizationMemberHandler(db, cfg, cloud.membershipPusher()))
		// * R34: the owner changes a member's role (admin or member). No cloud.membershipPusher(): Iris mirrors
		// * member ids, never roles; see the handler's comment.
		organizationsGroup.PUT("/:id/members/:userId/role", api.ChangeOrganizationMemberRoleHandler(db))
		organizationsGroup.POST("/:id/leave", api.LeaveOrganizationHandler(db, cfg, cloud.membershipPusher()))
		organizationsGroup.POST("/:id/transfer-ownership", api.TransferOwnershipHandler(db, cfg, cloud.accountDirectory()))
		// PULSE-92 Phase 5 (§3, §5): invite links, ported from ciphera-id.
		organizationsGroup.GET("/:id/invite-links", api.ListInviteLinksHandler(db, cfg))
		organizationsGroup.POST("/:id/invite-links", api.CreateInviteLinkHandler(db, cfg))
		organizationsGroup.PATCH("/:id/invite-links/:linkId", api.UpdateInviteLinkHandler(db, cfg))
		organizationsGroup.DELETE("/:id/invite-links/:linkId", api.RevokeInviteLinkHandler(db, cfg))
	}

	// PULSE-92 Phase 5 (§3, §5): the two invite-link routes that do NOT name
	// their team in the path — a link's code is the identity a caller
	// presents, so neither belongs under organizationsGroup above.
	//
	// The public preview is unauthenticated by design (the join page renders
	// before sign-in) and carries its OWN rate limit on top of the route's
	// general 100/min — 20/min per SHA-256(client IP), a fixed 60s window —
	// because it is the one place an unauthenticated caller can probe invite
	// codes at all.
	router.GET("/api/v1/invite-links/:code",
		api.RateLimitMiddleware(rdb, cfg, "general"),
		api.InviteLinkPreviewRateLimitMiddleware(rdb),
		api.GetInviteLinkPreviewHandler(db, cfg))

	inviteLinksAcceptGroup := router.Group("/api/v1/invite-links")
	inviteLinksAcceptGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	inviteLinksAcceptGroup.Use(api.RequireAuth())
	inviteLinksAcceptGroup.Use(api.CSRFMiddleware())
	inviteLinksAcceptGroup.Use(api.RequireJSONContentType())
	inviteLinksAcceptGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		inviteLinksAcceptGroup.POST("/:code/accept", api.AcceptInviteLinkHandler(db, cfg, cloud.membershipPusher()))
	}

	// * Prices and catalogue, the contact form and the site scanner: Cloud only (cloud.go).
	cloud.registerMarketingRoutes(router, db, cfg, rdb, featureFlags)

	// * The look at a typed address on the Pulse sign-up page (02-12-2026,
	// * an internal note): public, one bounded read of a homepage
	// * through the guarded client, limited per visitor and per day, behind the kill switch site-lookup-disabled
	// * (fails closed). Asked from the identity service's origin (SITE_LOOKUP_ORIGINS, CORSMiddleware).
	// * With a picture runner it also mounts POST /api/tools/site-lookup/picture, the sign-up page's half of the picture.
	// * The Community Edition answers both only while the server has no account (siteLookupGuard, community.go).
	api.MountSiteLookup(router, featureFlags, rdb, api.SiteLookerFunc(detect.LookupSite), nil,
		cloud.siteLookupGuard(api.RateLimitMiddleware(rdb, cfg, "general")), api.SiteLookupOrigins(cfg.SiteLookupOrigins),
		sitePictures)

	// * Notification preferences, kept by Iris: Cloud only (cloud.go) until the Community Edition keeps its own
	// * (plan, Phase 3).
	cloud.registerNotificationPreferences(router, cfg, rdb, sessionMarks)

	// * Per-user UI state that must outlive a browser (migration 180): the
	// * product tour's "seen it" stamp and the recovery-prompt dismissal.
	// * Same middleware chain as the notifications group above — this is a
	// * user-scoped, session-authenticated surface with no org context.
	meGroup := router.Group("/api/v1/me")
	meGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	meGroup.Use(api.RequireAuth())
	meGroup.Use(api.CSRFMiddleware())
	meGroup.Use(api.RequireJSONContentType())
	meGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		// * PULSE-89 (§7 Phase 2 item 7): every LIVE team the caller belongs to
		// * and which one opens by default. No ResolveTeam/RequireTeam on this
		// * group — user-scoped, and X-Pulse-Team names a REQUEST's team, not
		// * which teams exist to switch between (see MeHandler's own comment).
		// * NoCache: this is identity-shaped state, never a dashboard metric a
		// * short browser cache is fine for.
		meGroup.GET("", api.NoCacheMiddleware(), api.MeHandler(db, featureFlags))
		meGroup.GET("/preferences", api.GetMyPreferencesHandler(db))
		meGroup.PUT("/preferences", api.UpdateMyPreferencesHandler(db))
	}

	// * End-to-end encrypted team names and member emails, keyed through Ciphera ID's re-auth: Cloud only (cloud.go).
	cloud.mountTeamNames(workerCtx, meGroup, organizationsGroup, rdb, db)

	// * PULSE-91 (design §7 Phase 4): "what does deleting my account take
	// * with it?" for the settings screen, read directly from Pulse now that
	// * the sole-owner rule lives here. Same middleware chain as meGroup —
	// * session-authenticated, user-scoped, NO org context — plus
	// * NoCacheMiddleware, because this is exactly the kind of answer a stale
	// * cached copy would get wrong right before somebody deletes their
	// * account on it.
	accountGroup := router.Group("/api/v1/account")
	accountGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	accountGroup.Use(api.RequireAuth())
	accountGroup.Use(api.CSRFMiddleware())
	accountGroup.Use(api.RequireJSONContentType())
	accountGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	accountGroup.Use(api.NoCacheMiddleware())
	{
		accountGroup.GET("/deletion-preview", api.DeletionPreviewHandler(db))
	}

	// * /api/v1/notification-settings is DELETED (Phase 2 spec §15 S7).
	// * The org-level category toggles it drove were pulse-local rows that
	// * stopped gating anything once fan-out moved to Iris; the §13b org
	// * settings page (S10) renders Iris-backed state instead. The
	// * organization_category_settings table drops with the rest in R2.

	// * Roles & permissions (protected, org context). The role list is open to every member of
	// * the team; the permission catalogue stays owner-only via requirePerm.
	rolesGroup := router.Group("/api/v1")
	rolesGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	rolesGroup.Use(api.RequireAuth())
	// * PULSE-89: this group has no RequireOrganization today — its handlers
	// * already require organizationID to be present (or answer accordingly),
	// * so ResolveTeam/RequireTeam go right after RequireAuth, same position.
	rolesGroup.Use(api.ResolveTeam(db))
	rolesGroup.Use(api.RequireTeam())
	rolesGroup.Use(api.CSRFMiddleware())
	rolesGroup.Use(api.RequireJSONContentType())
	rolesGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		// * my-permissions MUST be registered before /:roleId to avoid Gin matching
		// * the literal path segment "my-permissions" as a roleId parameter.
		rolesGroup.GET("/roles/my-permissions", api.MyPermissionsHandler(db, permResolver))
		// * Reads only — custom-role CRUD removed (pre-launch triage batch 4).
		// *
		// * GET /roles has NO permission gate: any member of the team reads its roles. The
		// * roles are the fixed built-ins (owner, admin, member), so their names and permission
		// * sets are product constants, not team secrets. Behind roles.manage, which only the
		// * owner holds, an admin could not open the Members or API keys pages at all: both load
		// * the roles together with their own data and fail whole when one read fails.
		// * routes_permission_guard_test.go pins both lines.
		rolesGroup.GET("/roles", api.ListRolesHandler(db))
		rolesGroup.GET("/roles/permissions", requirePerm(permissions.RolesManage), api.ListPermissionsHandler())
	}

	// * The team's audit log: Cloud and the paid editions (paid.go); the free Community Edition mounts nothing (free.go).
	paid.mountAudit(router, db, cfg, sessionMarks, rdb, requirePerm)

	// * Public read API — authenticated by an issued key, NOT a user session.
	// *
	// * Its own group on purpose. It shares the database layer with the dashboard
	// * and none of its HTTP layer: no AuthMiddleware (would populate the session
	// * context keys), no EnsureMembership (would turn a GET into an
	// * organization_members INSERT that outlives revoking the key), no
	// * CSRFMiddleware (a cookie defence, meaningless for a bearer credential), and
	// * no CORS (a key belongs on a server, never in a browser bundle).
	// *
	// * The chain and its ORDER live in api.PublicV1Middleware, not as Use()
	// * calls here. The order is load-bearing — middleware that aborts stops the
	// * chain, so anything mounted after the authenticator does not run on a
	// * rejected request — and a test asserts it against that single definition
	// * rather than against a transcription of it.
	// *
	// * That is not hypothetical. The CORS strip used to sit third, so a failed
	// * authentication returned before it ever ran: measured against production
	// * on 07-08-2026, an authenticated response carried zero Access-Control-*
	// * headers exactly as designed, while a 401 carried all five.
	publicAPI := router.Group("/api/public/v1")
	publicAPI.Use(api.PublicV1Middleware(db, rdb, db, db)...)
	{
		// * Describes the calling key. The only endpoint that can tell a
		// * legitimate owner why their credential was refused — every
		// * authentication failure is a byte-identical 401 by design.
		publicAPI.GET("/me", api.APIKeyMeHandler(db))

		// * Without this, a site id could only be obtained by copying it out of
		// * a dashboard URL, while every other endpoint here is /sites/{id}/….
		publicAPI.GET("/sites", api.APIKeyListSitesHandler(db))

		// * Whole-site aggregate. Relative periods resolve in the SITE's
		// * timezone and the resolved dates come back in meta.range — a client
		// * resolving "the last 7 days" locally would use its own timezone and
		// * silently disagree with the dashboard.
		publicAPI.GET("/sites/:id/stats", api.APIKeyStatsHandler(db))

		// * Live count plus its busiest pages. Accepts no filters, ever: a
		// * filtered five-minute window describes one person's current session.
		publicAPI.GET("/sites/:id/realtime", api.APIKeyRealtimeHandler(db, livePresence))

		// * The two CSV exports. They already carry the guardrails the rest of
		// * the read surface lacks — mandatory from/to, a hard 366-day cap, and
		// * stable columns.
		publicAPI.GET("/sites/:id/export/daily", api.APIKeyExportDailyHandler(db))
		publicAPI.GET("/sites/:id/export/pages", api.APIKeyExportPagesHandler(db))
		// * A ranked breakdown by one dimension (MCP design §5). No privacy floor, by
		// * ruling D3 (24-09-2026); /stats and the exports kept theirs until
		// * 21-10-2026 (D8). Priced at the breakdown weight in PublicV1QuotaCost.
		publicAPI.GET("/sites/:id/breakdown", api.APIKeyBreakdownHandler(db))
	}

	// * The Pulse Analytics MCP server (an internal note).
	// * Always mounted; the mcp-disabled kill switch in Unleash stops it at runtime: engaged,
	// * every path of the surface is the router's 404 (no rollout, no env edit). Its auth,
	// * quota and usage are the key surface's, reached through the transport-independent
	// * cores; see api.MountMCP for the chain and why RateLimitMiddleware and the session
	// * AuthMiddleware are not on it.
	api.MountMCPSurface(router, cfg, featureFlags, db, rdb, permResolver, api.MCPDeps{
		Store:    db,
		Keys:     db,
		Redis:    rdb,
		Quota:    db,
		Usage:    db,
		Realtime: livePresence,
		Docs:     api.NewDocsSearcher(),
		Version:  api.Version,
	}, api.NewCIMDFetcher())

	// * "Connect to Pulse" in the WordPress plugin (an internal note):
	// * /oauth/wordpress/* and the approval card's /api/v1/connect/wordpress/*. Always mounted, outside the MCP surface
	// * (mcp-disabled does not stop it); its own kill switch, wordpress-connect-disabled, stops it at runtime. The card's
	// * outcome reads the setup-flow beta for the person and the session's team.
	api.MountWordPressConnect(router, cfg, featureFlags, db, rdb, permResolver, sitePictureTrigger)

	// * API key management (session-authenticated, in the dashboard).
	// * Gated on IntegrationsManage: issuing a credential for an external system is
	// * the same class of action as connecting one.
	apiKeysGroup := router.Group("/api/v1/api-keys")
	apiKeysGroup.Use(api.AuthMiddleware(cfg, sessionMarks))
	apiKeysGroup.Use(api.RequireAuth())
	apiKeysGroup.Use(api.CSRFMiddleware())
	apiKeysGroup.Use(api.RequireJSONContentType())
	// * PULSE-89: immediately before the existing RequireOrganization, same
	// * shape as billingGroup above.
	apiKeysGroup.Use(api.ResolveTeam(db))
	apiKeysGroup.Use(api.RequireTeam())
	apiKeysGroup.Use(api.RateLimitMiddleware(rdb, cfg, "general"))
	{
		apiKeysGroup.GET("", requirePerm(permissions.IntegrationsManage), api.ListAPIKeysHandler(db))
		apiKeysGroup.POST("", requirePerm(permissions.IntegrationsManage), api.CreateAPIKeyHandler(db))
		apiKeysGroup.DELETE("/:id", requirePerm(permissions.IntegrationsManage), api.RevokeAPIKeyHandler(db))
	}

	// * The /internal surface (Ciphera ID, Dittofeed and Warden): Cloud only (cloud.go). The Community Edition has none.
	cloud.registerInternalRoutes(router, db, cfg, alerter, importNotifier, featureFlags, featuresView, weeklySummary, monthlySummary, yearlySummary)

	// * The OAuth callbacks (no JWT auth: the state parameter validates identity).
	integrationCallbacks := router.Group("/api/v1/integrations")
	{
		// * Search Console's: the paid editions only (paid.go).
		paid.mountSearchCallback(integrationCallbacks, db, cfg)
		// * GA4 import OAuth callback (PULSE-140, M5-b): public, the verified state is its only input.
		// * Behind the data-import-disabled kill switch and the ga4-import beta (for the state's
		// * organisation); either closed, the router's 404 (M5-i).
		if api.MountGA4Callback(integrationCallbacks, cfg, featureFlags, db, rdb, permResolver, importRegistry) {
			slog.Info("GA4 import routes registered: connect, callback, property and hostnames, open to the ga4-import beta")
		}
	}

	// * Start HTTP server with timeouts. Its handler is the router, or in the Community Edition the front door that
	// * also passes the dashboard's paths to the dashboard (community_frontdoor.go).
	addr := ":" + cfg.Port
	srv := &http.Server{
		Addr:         addr,
		Handler:      cloud.frontDoor(router, cfg),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: httpWriteTimeout(),
		IdleTimeout:  120 * time.Second,
	}

	// * Bound here, synchronously, so a port already in use fails boot at once and the watchdog is
	// * disarmed only once the server can actually accept a connection.
	boot.SetStage("binding the HTTP listener")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("failed to start server", "error", err)
		os.Exit(1)
	}
	boot.Done()
	go func() {
		slog.Info("pulse backend server starting", "addr", addr)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("failed to start server", "error", err)
			os.Exit(1)
		}
	}()

	// * Wait for SIGTERM or SIGINT (deploy / Ctrl-C)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)

	// * SIGHUP triggers zero-downtime credential rotation:
	// * Nomad sends SIGHUP when Vault re-renders the secrets file (lease expiry).
	// * We re-read the config and swap the DB connection pool atomically.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go handleCredentialRotation(sighup, db)
	// * Read-replica health (PULSE-196): re-measured every 5 s; a no-op while DATABASE_READ_URL is unset.
	go db.RunReplicaHealth(context.Background())

	// Fallback: poll secrets file for changes (detects rotation even without SIGHUP)
	go watchSecretsFile(secretsPath(), sighup)

	sig := <-quit
	slog.Info("received signal, shutting down gracefully", "signal", sig)

	// * 0. Give back the idle Postgres connections now, not at exit: during a rollout this pod drains
	// * while two new pods open their pools, and postgres-main's 97 slots are shared (drain.go).
	db.BeginDrain()

	// * 1. Stop accepting new requests, finish in-flight ones (10s deadline)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("http server forced to shutdown", "error", err)
	}

	// * 2. Stop background workers. The deferred stops then run, last-in first-out: the final
	// * event and engagement flushes, the database, and LAST the tracer (stopTracing, above).
	workerCancel()
	slog.Info("background workers stopped")

	slog.Info("server exited cleanly")
}

func secretsPath() string {
	if p := os.Getenv("SECRETS_FILE"); p != "" {
		return p
	}
	for _, p := range []string{"/secrets/db.env", "/vault-secrets/env"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func handleCredentialRotation(sighup <-chan os.Signal, db *database.Client) {
	for range sighup {
		slog.Info("SIGHUP received, rotating database credentials")
		cfg, err := config.Load()
		if err != nil {
			slog.Error("credential rotation: failed to reload config", "error", err)
			continue
		}
		if cfg.DatabaseURL == "" {
			slog.Error("credential rotation: DATABASE_URL is empty after reload")
			continue
		}
		if err := db.Reconnect(cfg.DatabaseURL); err != nil {
			slog.Error("credential rotation: reconnect failed", "error", err)
			continue
		}
		// * The replica uses the same rotated credentials, rendered into the same file; an absent
		// * DATABASE_READ_URL switches replica routing off (PULSE-196).
		db.SetReadReplica(cfg.DatabaseReadURL)
		slog.Info("credential rotation complete")
	}
}

func watchSecretsFile(path string, notify chan<- os.Signal) {
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	lastMod := info.ModTime()
	for {
		time.Sleep(30 * time.Second)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.ModTime().After(lastMod) {
			slog.Info("secrets file changed, triggering credential rotation", "file", path)
			lastMod = info.ModTime()
			notify <- syscall.SIGHUP
		}
	}
}

// jobFloor parses a sending job's NOT_BEFORE floor. Every sending job always runs live (its kill
// switches in Unleash stop it, features.MaySend), so the floor is always required: missing, or not
// RFC3339, and the job is not started, loudly, rather than run with no floor. What the floor guards
// against is the first pass announcing every historical candidate at once. Only the parsing is
// shared: each job keeps its own call site and its own switch.
func jobFloor(job, env, value string) (time.Time, bool) {
	if value == "" {
		slog.Error(job + " NOT started — " + env + " is required (a job that sends never starts without its floor)")
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		slog.Error(job+" NOT started — "+env+" is not RFC3339", "value", value, "error", err)
		return time.Time{}, false
	}
	return t, true
}
