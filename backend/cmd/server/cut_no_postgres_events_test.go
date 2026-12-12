//go:build !community

package main

import (
	"context"
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/analystwatchjob"
	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataquality"
	"github.com/ciphera/pulse-backend/internal/engagementbuffer"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/ingestch"
	"github.com/ciphera/pulse-backend/internal/installsilent"
	"github.com/ciphera/pulse-backend/internal/journeys"
	"github.com/ciphera/pulse-backend/internal/pagedecaywatch"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/partition"
	"github.com/ciphera/pulse-backend/internal/pathcardinality"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/rejectedevents"
	"github.com/ciphera/pulse-backend/internal/reprocess"
	"github.com/ciphera/pulse-backend/internal/retention"
	"github.com/ciphera/pulse-backend/internal/retentionnotice"
	"github.com/ciphera/pulse-backend/internal/sitereset"
	"github.com/ciphera/pulse-backend/internal/usagechecker"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// THE CONTRACT THAT MAKES DROPPING POSTGRES `events` SAFE (Phase 4 §4A.15)
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// TestCutTouchesNoPostgresEvents migrates a database of its own, DROPS `events` and its two partition
// functions in it — the statements the design gives for production — declares the ingest cut and
// installs every ClickHouse source and sink exactly as main does under INGEST_TARGET=clickhouse
// (installClickHouseArms, knownCHReadSurfaceList, the cut's sinks), and then runs one iteration of
// every background loop and handler production runs under the cut that has a path to the table. Every
// Postgres statement goes through a recording driver: a statement that names the table, or an error
// that says a relation or function is missing, fails the step that ran it — whatever the code did with
// the error afterwards (a worker that logs and carries on is caught the same as one that returns it).
//
// Which loops: every worker main starts, enumerated from main.go's AST, not from memory
// (TestTheCutProofCoversEveryWorkerMainStarts): each is either run here or listed in
// workersOutsideTheCutProof with the reason it has no path to the table. Which handlers: the
// dashboard's whole route table (TestTheCutProofCoversEveryDashboardRoute) and every handler path
// that writes stored events (a permanent delete, a reset, a page-rule rewrite).
//
// Env (cdc-test.yml chdash-equivalence): DATABASE_URL (a migrated database on the server it creates
// its own next to), TEST_CLICKHOUSE_ADDR, the dashboard login (CLICKHOUSE_USERNAME/PASSWORD), the
// writer, ingest and admin logins (CLICKHOUSE_TEST_PAGE_DAILY_WRITER_*, CLICKHOUSE_TEST_INGEST_WRITER_*,
// CLICKHOUSE_TEST_WRITER_*). Redis is an in-process miniredis.

// cutProof is the process a step runs in: the recorded client and the ClickHouse side.
type cutProof struct {
	db     *database.Client
	rec    *pgRecorder
	plain  *sql.DB // fixtures and assertions, never recorded
	ch     *chdash.Client
	admin  *sql.DB // ClickHouse fixtures and assertions
	rdb    *redis.Client
	cfg    *config.Config
	lane   *ingestch.Lane
	writer *ingestch.Writer // the ingest identity's writer (the lanes, the engagement key lookup)
	keys   *ingestch.EventKeyCache
	org    string
}

func cutProofEnv(t *testing.T) map[string]string {
	t.Helper()
	if testing.Short() {
		t.Skip("migrates a database of its own and needs ClickHouse; not in -short")
	}
	out := map[string]string{}
	for _, k := range []string{"DATABASE_URL", "TEST_CLICKHOUSE_ADDR", "CLICKHOUSE_USERNAME", "CLICKHOUSE_PASSWORD",
		"CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME", "CLICKHOUSE_TEST_PAGE_DAILY_WRITER_PASSWORD",
		"CLICKHOUSE_TEST_INGEST_WRITER_USERNAME", "CLICKHOUSE_TEST_INGEST_WRITER_PASSWORD",
		"CLICKHOUSE_TEST_WRITER_USERNAME", "CLICKHOUSE_TEST_WRITER_PASSWORD"} {
		v := os.Getenv(k)
		if v == "" {
			t.Skipf("%s not set; skipping the cut's Postgres-events proof", k)
		}
		out[k] = v
	}
	return out
}

// setUpTheCut is main under INGEST_TARGET=clickhouse, for the parts a worker or a handler can reach:
// the declaration, the engagement read mode, the read router with every known surface on, the
// ClickHouse arms, the event store, the conviction spans, the dashboard engine, and a
// running events lane (its freshness row is the watermark every exact wait reads). Cleanup puts every
// global back.
func setUpTheCut(t *testing.T, env map[string]string) *cutProof {
	t.Helper()
	dsn := freshDatabaseWithoutEvents(t, env["DATABASE_URL"])
	recDB, rec := openRecordedPostgres(t, dsn)
	db := database.NewClientFromDB(recDB)
	plain, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })

	addr := env["TEST_CLICKHOUSE_ADDR"]
	cfg := &config.Config{
		ClickHouseAddr: addr, ClickHouseDatabase: "pulse",
		ClickHouseUsername: env["CLICKHOUSE_USERNAME"], ClickHousePassword: env["CLICKHOUSE_PASSWORD"],
		ClickHouseWriterUsername: env["CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME"], ClickHouseWriterPassword: env["CLICKHOUSE_TEST_PAGE_DAILY_WRITER_PASSWORD"],
		ClickHouseIngestUsername: env["CLICKHOUSE_TEST_INGEST_WRITER_USERNAME"], ClickHouseIngestPassword: env["CLICKHOUSE_TEST_INGEST_WRITER_PASSWORD"],
		ClickHouseDialTimeout: 5 * time.Second, IngestTarget: config.IngestTargetClickHouse,
		DashboardEngine: "clickhouse", DashboardCHDaystate: "on", DashboardCHTimeout: 30 * time.Second,
		DashboardCHWatermarkBudget: 5 * time.Second, DashboardCHMaxRange: 745 * time.Hour,
		ClickHouseLiveConcurrency: 4, DashboardCHQueueWait: 2 * time.Second, CHReadsEnabled: true,
		QuarantineRetentionMonths: 3,
	}

	// * The declaration first, as main makes it.
	declareIngestCut()
	prevMode := chevents.Current()
	chevents.SetCurrent(chevents.Join)
	t.Cleanup(func() {
		chevents.SetCurrent(prevMode)
		database.SetPostgresEventsRetired(false)
		eventstore.Require(false)
	})

	ch := chdash.Open(chdash.Config{Addr: []string{addr}, Database: "pulse", Username: cfg.ClickHouseUsername, Password: cfg.ClickHousePassword,
		MaxOpenConns: 8, MaxIdleConns: 8, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second, MaxRows: 10_000_000,
		WatermarkTolerance: 5 * time.Second})
	ch.StartAvailabilityProbe(50*time.Millisecond, 2*time.Second)
	t.Cleanup(func() { _ = ch.Close() })
	for deadline := time.Now().Add(10 * time.Second); !ch.Available() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if !ch.Available() {
		t.Fatal("the dashboard ClickHouse client never became available")
	}
	admin := chdriver.OpenDB(&chdriver.Options{Addr: []string{addr},
		Auth: chdriver.Auth{Database: "pulse", Username: env["CLICKHOUSE_TEST_WRITER_USERNAME"], Password: env["CLICKHOUSE_TEST_WRITER_PASSWORD"]}})
	t.Cleanup(func() { _ = admin.Close() })

	// * The read router: every surface main knows, on (the cut's boot check requires exactly that).
	modes := map[string]config.CHReadMode{}
	for _, s := range knownCHReadSurfaceList() {
		modes[s] = config.CHReadOn
	}
	router := chread.NewClient(chread.Config{Client: ch, Surfaces: modes})
	database.SetCHReadModeResolver(router)
	api.SetCHReadRouterClient(router)
	installClickHouseArms(ch, ch, cfg)
	api.SetDashboardEngineConfig(api.DashboardEngineConfig{Mode: "clickhouse", ShadowSample: 0, CHTimeout: cfg.DashboardCHTimeout,
		WatermarkBudget: cfg.DashboardCHWatermarkBudget, Client: ch})
	api.SetDashboardCHGateConfig(cfg.DashboardCHMaxRange, cfg.ClickHouseLiveConcurrency, cfg.DashboardCHQueueWait)
	api.SetDaystateEngineConfig(api.DaystateEngineConfig{Mode: "on", OpenDayMode: "on", Client: ch})
	api.SetBillingUsageCHConfig(ch, cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget)
	t.Cleanup(func() {
		uninstallClickHouseArms()
		database.SetCHReadModeResolver(nil)
		api.SetCHReadRouterClient(nil)
		api.SetDashboardEngineConfig(api.DashboardEngineConfig{})
		api.SetDaystateEngineConfig(api.DaystateEngineConfig{})
		api.SetBillingUsageCHConfig(nil, 0, 0)
	})

	// * The cut's sinks, as main installs them (the writer identity), and the conviction spans.
	store, err := eventstore.Open(eventStoreConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventstore.SetTarget(nil); _ = store.Close() })
	eventstore.SetTarget(store)
	database.SetConvictionSpans(ch)
	t.Cleanup(func() { database.SetConvictionSpans(nil) })

	// * The ingest writer and a running events lane: the lane rewrites its freshness row every second,
	// * and that row is the watermark every reader under the cut waits on.
	w, err := ingestch.OpenWriter(ingestWriterConfig(cfg, true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	sctx, scancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer scancel()
	if err := w.ApplyStateSchema(sctx); err != nil {
		t.Fatal(err)
	}
	if err := w.ApplyTargetSchema(sctx, ingestch.TargetEngagement); err != nil {
		t.Fatal(err)
	}
	// * The Journeys store, as main opens it with the writer identity (the producer writes it, the
	// * Journeys tab reads it).
	js, err := chjourneys.Open(chjourneys.Config{Addr: []string{addr}, Database: "pulse", Username: cfg.ClickHouseWriterUsername,
		Password: cfg.ClickHouseWriterPassword, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := js.ApplySchema(sctx); err != nil {
		t.Fatalf("apply the Journeys schema: %v", err)
	}
	chjourneys.SetWriter(js)
	t.Cleanup(func() { chjourneys.SetWriter(nil); _ = js.Close() })
	// * The per-day state tables, which pulse-daystate creates in production (a site reset fences them).
	if err := daystate.ApplySchema(sctx, admin); err != nil {
		t.Fatalf("apply the per-day state schema: %v", err)
	}
	pod := "cutproof-" + uuid.NewString()[:8]
	lane := ingestch.NewLane(ingestch.TargetEvents, w, ingestch.NewPGSpool(db.GetDB, pod), ingestch.LaneConfig{State: w, Pod: pod})
	lane.Start()
	t.Cleanup(lane.Stop)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	p := &cutProof{db: db, rec: rec, plain: plain, ch: ch, admin: admin, rdb: rdb, cfg: cfg, lane: lane, writer: w,
		keys: ingestch.NewEventKeyCache(rdb)}
	p.org = uuid.NewString()
	p.fixture(t, `INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'Cut proof', $2, now(), now())`, p.org, p.org)
	// * Wait for the watermark: the lane's first freshness row.
	if err := ch.WaitForWatermarkExact(context.Background(), time.Now(), 15*time.Second); err != nil {
		t.Fatalf("the events lane's watermark never covered now: %v", err)
	}
	return p
}

// uninstallClickHouseArms is installClickHouseArms undone (TestUninstallUndoesEveryArm keeps the two
// lists equal).
func uninstallClickHouseArms() {
	database.SetFunnelCHArms(nil)
	database.SetFirstPageviewCHArm(nil)
	database.SetIdentityAnchorCHArm(nil)
	database.SetVisitorCHArms(nil)
	database.SetVisitorStateArms(nil)
	database.SetVisitorScopedArms(nil)
	database.SetJourneyCHArm(nil)
	database.SetJourneyFirstDayCHArm(nil)
	database.SetEventSitesCHArm(nil)
	database.SetPathCensusCHArm(nil)
	database.SetPageDailyCHArm(nil)
	database.SetFunnelDailyCHArm(nil)
	database.SetPageTrendsCHArm(nil)
	database.SetPageDecayCHArm(nil)
	database.SetTopPathsCHArm(nil)
	database.SetFunnelRollupCHArm(nil)
}

func (p *cutProof) fixture(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := p.plain.Exec(q, args...); err != nil {
		t.Fatalf("fixture %s: %v", oneLine(q), err)
	}
}

// site creates a site of the proof's organisation, which has no billing row: every site keeps the
// free tier's 6 months (plans.SiteRetentionMonths).
func (p *cutProof) site(t *testing.T, tag string) string {
	t.Helper()
	id := uuid.NewString()
	domain := tag + "-" + id[:8] + ".example"
	p.fixture(t, `INSERT INTO sites (id, user_id, domain, name, slug, organization_id) VALUES ($1, $2, $3, $4, $5, $6)`,
		id, uuid.NewString(), domain, tag, domain, p.org)
	return id
}

// chEvent writes one row to pulse.events the way the events lane does (a nanosecond version), with
// its engagement in the row.
func (p *cutProof) chEvent(t *testing.T, site, session string, ts time.Time, scroll *int, duration *float64) string {
	t.Helper()
	id := uuid.NewString()
	var sc, du any
	if scroll != nil {
		sc = int16(*scroll)
	}
	if duration != nil {
		du = *duration
	}
	if _, err := p.admin.Exec(`INSERT INTO pulse.events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os,
		timestamp, created_at, scroll_depth, duration, excluded, _version, _deleted)
		VALUES (?, ?, ?, ?, 'pageview', '/proof', 'desktop', 'Chrome', 'macOS', ?, ?, ?, ?, false, ?, 0)`,
		id, site, session, "v-"+session, ts.UTC(), ts.UTC(), sc, du, uint64(time.Now().UnixNano())); err != nil {
		t.Fatalf("insert pulse.events: %v", err)
	}
	return id
}

func (p *cutProof) chCount(t *testing.T, q string, args ...any) uint64 {
	t.Helper()
	var n uint64
	if err := p.admin.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", oneLine(q), err)
	}
	return n
}

func intp(v int) *int          { return &v }
func f64p(v float64) *float64  { return &v }
func snapCtx() context.Context { return analytics.WithReadSnapshot(context.Background(), time.Now()) }

// dbtestingFixtureCtx is a fixture call's context (a relaxed deadline, as dbtesting.FixtureCtx).
func dbtestingFixtureCtx() context.Context {
	return database.WithRelaxedDeadline(context.Background(), 30*time.Second)
}

// step runs one iteration and fails it on any touch of Postgres `events` it made. A step that runs no
// Postgres statement at all fails too (it would prove nothing), unless it is a read that must stay on
// ClickHouse (clickHouseOnly).
func (p *cutProof) step(t *testing.T, name string, run func(t *testing.T)) {
	t.Helper()
	p.stepWith(t, name, false, run)
}

func (p *cutProof) stepWith(t *testing.T, name string, clickHouseOnly bool, run func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		s0, e0 := p.rec.mark()
		start := time.Now()
		run(t)
		t.Logf("%s: %s", name, time.Since(start).Round(time.Millisecond))
		p.rec.assertNoTouch(t, name, s0, e0)
		s1, _ := p.rec.mark()
		if s1 == s0 && !clickHouseOnly {
			t.Errorf("%s ran no Postgres statement at all: the step does not exercise what it names", name)
		}
	})
}

func TestCutTouchesNoPostgresEvents(t *testing.T) {
	env := cutProofEnv(t)
	gin.SetMode(gin.TestMode)
	p := setUpTheCut(t, env)
	now := time.Now().UTC().Truncate(time.Microsecond)
	ctx := context.Background()

	// * The guard on the guard: a statement on the dropped table, through the same client, is caught.
	t.Run("the recorder sees a touch", func(t *testing.T) {
		s0, e0 := p.rec.mark()
		_, _ = p.db.GetDB().Exec(`SELECT 1 FROM events LIMIT 1`)
		if got := p.rec.touches(s0, e0); len(got) != 2 {
			t.Fatalf("a read of the dropped table recorded %v; want its statement and its missing-relation error", got)
		}
	})

	site := p.site(t, "live")
	for i := 0; i < 6; i++ {
		p.chEvent(t, site, fmt.Sprintf("live-%d", i), now.Add(-time.Duration(30+i)*time.Minute), nil, nil)
	}

	// ── The ingest path: the event buffer hands a batch to the lane, the engagement buffer resolves
	// its beacon in ClickHouse (the key cache) and writes pulse.event_engagement. ──
	p.step(t, "ingest: event buffer and engagement buffer", func(t *testing.T) {
		eb := eventbuffer.New(p.db, alerts.New(nil, p.cfg))
		eb.SetAccepted(ingestch.NewAcceptedCounter(ingestch.NewPGAcceptedStore(p.db.GetDB), 0))
		eb.SetClickHouseTarget(p.lane, p.keys)
		eb.Start()
		ev := &database.Event{ID: database.NewEventID(), SiteID: site, SessionID: "ingest-1", EventName: "pageview", Path: "/in",
			DeviceType: "desktop", Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC()}
		if !eb.Enqueue(ev) {
			t.Fatal("the event buffer refused the event")
		}
		eb.Stop()
		eng := engagementbuffer.New(&ingestch.EngagementApplier{Cache: p.keys, Lookup: p.writer, Quarantined: p.db}, engagementbuffer.Config{})
		engLane := ingestch.NewLane(ingestch.TargetEngagement, p.writer, ingestch.NewPGSpool(p.db.GetDB, "cutproof-eng"), ingestch.LaneConfig{})
		engLane.Start()
		defer engLane.Stop()
		if err := eng.SetSink(engLane); err != nil {
			t.Fatal(err)
		}
		eng.Start()
		eng.Enqueue(database.EngagementUpdate{EventID: ev.ID, Duration: 12, ScrollDepth: intp(40)})
		if err := eng.FlushNow(ctx); err != nil {
			t.Fatalf("engagement flush: %v", err)
		}
		eng.Stop()
		deadline := time.Now().Add(20 * time.Second)
		for p.chCount(t, `SELECT count() FROM pulse.events FINAL WHERE site_id = toUUID(?) AND session_id = 'ingest-1' AND _deleted = 0`, site) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the ingested event never reached pulse.events")
			}
			time.Sleep(200 * time.Millisecond)
		}
	})

	// ── A permanent delete: the site row goes, event_deletions records its events, and the deletion
	// worker deletes them from ClickHouse. ──
	doomed := p.site(t, "doomed")
	p.chEvent(t, doomed, "d-1", now.Add(-time.Hour), nil, nil)
	p.step(t, "DELETE /sites/:id/permanent and the deletion worker", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("userID", uuid.NewString()); c.Set("organizationID", p.org) })
		r.DELETE("/sites/:id/permanent", api.PermanentDeleteSiteHandler(p.db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sites/"+doomed+"/permanent", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("DELETE /sites/:id/permanent: %d %s", w.Code, w.Body.String())
		}
		var pending int
		if err := p.plain.QueryRow(`SELECT count(*) FROM event_deletions WHERE site_id = $1 AND completed_at IS NULL`, doomed).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("event_deletions pending for the deleted site = %d, %v; want 1", pending, err)
		}
		if _, err := retention.NewEventDeletionWorker(p.db, alerts.New(nil, p.cfg)).RunOnce(ctx); err != nil {
			t.Fatalf("deletion worker: %v", err)
		}
		if n := p.chCount(t, `SELECT count() FROM pulse.events FINAL WHERE site_id = toUUID(?) AND _deleted = 0`, doomed); n != 0 {
			t.Fatalf("the deleted site still has %d rows in pulse.events", n)
		}
	})

	// ── The soft-delete purger: an expired soft-deleted site goes, row and events. ──
	expired := p.site(t, "expired")
	p.chEvent(t, expired, "x-1", now.Add(-9*24*time.Hour), nil, nil)
	p.fixture(t, `UPDATE sites SET deleted_at = now() - interval '8 days' WHERE id = $1`, expired)
	p.step(t, "the soft-delete purger", func(t *testing.T) {
		retention.NewSoftDeletePurger(p.db, time.Hour).RunOnce(ctx)
		var left int
		if err := p.plain.QueryRow(`SELECT count(*) FROM sites WHERE id = $1`, expired).Scan(&left); err != nil || left != 0 {
			t.Fatalf("the expired soft-deleted site is still there (%d, %v)", left, err)
		}
		var pending int
		_ = p.plain.QueryRow(`SELECT count(*) FROM event_deletions WHERE site_id = $1`, expired).Scan(&pending)
		if pending != 1 {
			t.Fatalf("event_deletions for the purged site = %d; want 1", pending)
		}
	})

	// ── Retention: a site keeping its plan's six months loses its older rows from ClickHouse. ──
	kept := p.site(t, "retained")
	p.chEvent(t, kept, "old-1", now.AddDate(0, -8, 0), nil, nil)
	p.chEvent(t, kept, "new-1", now.Add(-time.Hour), nil, nil)
	p.step(t, "the retention purger", func(t *testing.T) {
		retention.NewPurger(p.db, time.Hour, alerts.New(nil, p.cfg)).RunOnce(ctx)
		if n := p.chCount(t, `SELECT count() FROM pulse.events FINAL WHERE site_id = toUUID(?) AND session_id = 'old-1' AND _deleted = 0`, kept); n != 0 {
			t.Fatal("retention left a row older than the site's retention in pulse.events")
		}
	})

	p.step(t, "the partition manager", func(t *testing.T) {
		partition.NewManager(p.db, time.Hour, alerts.New(nil, p.cfg), p.cfg.QuarantineRetentionMonths).RunOnce(ctx)
	})

	p.step(t, "the column-fill canary", func(t *testing.T) {
		dataquality.NewChecker(p.db.GetDB, p.ch, nil, time.Hour).RunOnce(ctx)
	})

	// * The anchor is read on the ingest path for every request carrying one; under the cut it is
	// * ClickHouse's alone (no Postgres statement at all).
	p.stepWith(t, "the identity anchor", true, func(t *testing.T) {
		id := database.NewEventID()
		if _, err := p.db.GetIdentityAnchor(ctx, site, id); err != nil {
			t.Fatalf("GetIdentityAnchor: %v", err)
		}
	})

	reset := p.site(t, "reset")
	p.chEvent(t, reset, "r-1", now.Add(-time.Hour), nil, nil)
	p.step(t, "a site reset and a page-rule rewrite", func(t *testing.T) {
		if _, err := sitereset.ResetSiteData(ctx, p.db, reset, []database.ResetModule{database.ResetModuleAnalytics}); err != nil {
			t.Fatalf("site reset: %v", err)
		}
		if _, err := reprocess.Trigger(ctx, p.db, site, []pagerules.Rule{{Type: "exclude", Pattern: "/proof"}}, nil, false, 0, nil); err != nil {
			t.Fatalf("page-rule rewrite: %v", err)
		}
	})

	p.step(t, "the producers: page_daily, the funnels rollup, Journeys, the path census", func(t *testing.T) {
		aggregator.NewAggregator(p.db, time.Minute).RunOnce(ctx)
		aggregator.NewRollupWriter(p.db, 45*time.Second).RunOnce(ctx)
		journeys.NewFlowAggregator(p.db, time.Hour).RunOnce(ctx)
		pathcardinality.New(p.db, time.Hour).RunOnce(ctx)
	})

	// * The data-deletion notice (round 23, 28-11-2026) reads a candidate's first counted pageview through the data-window
	// * router, the read the plan-end emails make too (database.OldestCountedPageview): a site with an old first event
	// * and one counted pageview 178 days ago is due, so a read-only pass reaches it.
	notice := p.site(t, "retention-notice")
	p.fixture(t, `UPDATE sites SET first_event_at = $2 WHERE id = $1`, notice, now.AddDate(0, 0, -180))
	p.chEvent(t, notice, "notice-1", now.AddDate(0, 0, -178), nil, nil)

	p.step(t, "the watchers and notifiers: usage, install silence, page decay, Analyst's watcher, rejected events, drift, the data-deletion notice", func(t *testing.T) {
		usagechecker.NewUsageChecker(p.db, p.cfg, alerts.New(nil, p.cfg), nil, nil, time.Hour, p.ch).RunOnce(ctx)
		_ = installsilent.New(p.db, nil, installsilent.Config{Rhythm: p.ch}).RunOnce(ctx)
		_ = pagedecaywatch.New(p.db, nil, pagedecaywatch.Config{}).RunOnce(ctx)
		_ = analystwatchjob.New(p.db, api.AnalystWatchReader{Sites: p.db, Store: p.db}, nil, analystwatchjob.Config{}).RunOnce(ctx)
		_ = rejectedevents.New(p.db, nil, rejectedevents.Config{}).RunOnce(ctx)
		ingestch.NewDriftChecker(p.db.GetDB, p.ch, ingestch.DriftConfig{Target: ingestch.TargetEvents, Since: now.AddDate(0, 0, -3)}).RunOnce(ctx)
		_ = retentionnotice.New(p.db, nil, retentionnotice.Config{}).RunOnce(ctx, false)
	})

	// ── The dashboard: every route of main's table, over the shapes the router treats differently. ──
	p.step(t, "the dashboard routes", func(t *testing.T) {
		tracker := realtime.NewTracker(p.rdb)
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("userID", uuid.NewString()); c.Set("organizationID", p.org) })
		for _, rt := range proofStatsRoutes(p.db, tracker, cache.NewDashboardCache(p.rdb)) {
			r.GET(rt.Path, api.ReadReplicaMiddleware(p.db), api.DaystateViewMiddleware(p.db), rt.Handler)
		}
		today := now.Format("2006-01-02")
		shapes := []string{
			"",
			"?start_date=" + today + "&end_date=" + today,
			"?start_date=" + now.AddDate(0, 0, -29).Format("2006-01-02") + "&end_date=" + today,
			"?start_date=" + now.AddDate(0, 0, -29).Format("2006-01-02") + "&end_date=" + today + "&filters=" + url.QueryEscape("browser|is|Chrome"),
			// * Over DASHBOARD_CH_MAX_RANGE (745 h): per-day state, or a refusal — never the Postgres per-card path.
			"?start_date=" + now.AddDate(0, -4, 0).Format("2006-01-02") + "&end_date=" + today,
			"?start_date=" + now.AddDate(0, -4, 0).Format("2006-01-02") + "&end_date=" + today + "&filters=" + url.QueryEscape("browser|is|Chrome"),
			"?minutes=30",
		}
		p.fixture(t, `UPDATE sites SET visitor_views_enabled = true WHERE id = $1`, site)
		funnel, err := p.db.CreateFunnel(dbtestingFixtureCtx(), site, "Proof", "", []database.FunnelStep{
			{Order: 1, Name: "Any", Value: "/", Type: "contains"}, {Order: 2, Name: "In", Value: "/in", Type: "exact"}})
		if err != nil {
			t.Fatalf("create a funnel: %v", err)
		}
		statuses := map[int]int{}
		for _, rt := range append(proofStatsRoutes(p.db, tracker, nil), api.StatsRoute("/sites/:id/quarantine/stats", nil)) {
			path := strings.NewReplacer(":id", site, ":funnelID", funnel.ID, ":eventName", "signup", ":propName", "plan",
				":key", "v-live-0", ":visitKey", "visit-1").Replace(rt.Path)
			for _, sh := range shapes {
				w := httptest.NewRecorder()
				start := time.Now()
				q := sh
				if strings.HasSuffix(rt.Path, "/breakdown") {
					q += map[bool]string{true: "?", false: "&"}[q == ""] + "step=1"
				}
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+q, nil))
				statuses[w.Code]++
				if d := time.Since(start); d > time.Second || w.Code >= 400 {
					t.Logf("%s%s: %d in %s %s", rt.Path, sh, w.Code, d.Round(time.Millisecond), oneLine(w.Body.String()))
				}
			}
		}
		t.Logf("dashboard responses by status: %v", statuses)
	})
}

// proofStatsRoutes is main's statsRoutes table, route for route (TestTheCutProofCoversEveryDashboardRoute).
func proofStatsRoutes(db *database.Client, tracker *realtime.Tracker, dash *cache.DashboardCache) []api.StatsRouteEntry {
	return api.BuildStatsRoutes(
		api.StatsRoute("/sites/:id/stats", api.GetStatsHandler(db)),
		api.StatsRoute("/sites/:id/realtime", api.GetRealtimeHandler(db, api.NewLivePresence(db, tracker))),
		api.StatsRoute("/sites/:id/realtime/pages", api.GetRealtimePagesHandler(db, api.NewLivePresence(db, tracker))),
		api.StatsRoute("/sites/:id/daily", api.GetDailyStatsHandler(db)),
		api.StatsRoute("/sites/:id/pages", api.GetTopPagesHandler(db)),
		api.StatsRoute("/sites/:id/pages/table", api.GetPagesTableHandler(db)),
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
		api.StatsRoute("/sites/:id/funnels/stats", api.GetAllFunnelStatsHandler(db)),
		api.StatsRoute("/sites/:id/funnels/:funnelID/stats", api.GetFunnelStatsHandler(db)),
		api.StatsRoute("/sites/:id/funnels/:funnelID/trends", api.GetFunnelTrendsHandler(db)),
		api.StatsRoute("/sites/:id/funnels/:funnelID/breakdown", api.GetFunnelBreakdownHandler(db)),
		api.StatsRoute("/sites/:id/journeys/flow", api.GetJourneyFlowHandler(db)),
		api.StatsRoute("/sites/:id/journeys/entry-points", api.GetJourneyEntryPointsHandler(db)),
		api.StatsRoute("/sites/:id/visitors", api.GetVisitorsHandler(db, api.VisitorRealtimeOrNil(tracker))),
		api.StatsRoute("/sites/:id/visitors/summary", api.GetVisitorsSummaryHandler(db)),
		api.StatsRoute("/sites/:id/visitors/:key", api.GetVisitorProfileHandler(db, api.VisitorRealtimeOrNil(tracker))),
		api.StatsRoute("/sites/:id/visitors/:key/visits", api.GetVisitorVisitsHandler(db)),
		api.StatsRoute("/sites/:id/visitors/:key/visits/:visitKey/events", api.GetVisitEventsHandler(db)),
		api.StatsRoute("/sites/:id/dashboard", api.GetDashboardHandler(db, dash)),
	)
}

// ─── The proof's coverage, enumerated from main.go ─────────────────────────────────────────────

// workersCoveredByTheCutProof are the workers main starts that TestCutTouchesNoPostgresEvents runs, by
// the expression main starts them with, and the step that runs them.
var workersCoveredByTheCutProof = map[string]string{
	"agg.Start":                                "the producers (Aggregator.RunOnce)",
	"rollupWriter.Start":                       "the producers (RollupWriter.RunOnce)",
	"pathCardinalityJob.Start":                 "the producers (pathcardinality.Job.RunOnce)",
	"usageChecker.Start":                       "the watchers (UsageChecker.RunOnce)",
	"installsilent.Start":                      "the watchers (installsilent.Job.RunOnce)",
	"pagedecaywatch.Start":                     "the watchers (pagedecaywatch.Job.RunOnce)",
	"analystwatchjob.Start":                    "the watchers (analystwatchjob.Job.RunOnce)",
	"rejectedevents.Start":                     "the watchers (rejectedevents.Job.RunOnce)",
	"retentionnotice.Start":                    "the watchers (retentionnotice.Job.RunOnce, read-only)",
	"columnFillCanary.Start":                   "the column-fill canary (Checker.RunOnce)",
	"retentionPurger.Start":                    "the retention purger (Purger.RunOnce)",
	"softDeletePurger.Start":                   "the soft-delete purger (SoftDeletePurger.RunOnce)",
	"partitionManager.Start":                   "the partition manager (Manager.RunOnce)",
	"retention.NewEventDeletionWorker().Start": "the permanent delete (EventDeletionWorker.RunOnce)",
	"drift.Run":                                "the watchers (DriftChecker.RunOnce)",
	"eventsLane.Start":                         "the whole proof (the events lane runs throughout; its watermark gates every exact read)",
	"eventBuffer.Start":                        "ingest (EventBuffer with the ClickHouse target)",
	"engagementLane.Start":                     "ingest (the engagement lane)",
	"engagementBuffer.Start":                   "ingest (EngagementBuffer with ingestch.EngagementApplier)",
	"acceptedCounter.Start":                    "ingest (the accepted counter beside the event buffer)",
}

// workersOutsideTheCutProof are the workers main starts that the proof does not run, each with why it
// has no path to Postgres `events`: none of these packages holds a statement on the table
// (database's TestNoUnlistedPostgresEventsReader lists every one in the module), and each reaches the
// database only through the tables named.
var workersOutsideTheCutProof = map[string]string{
	"geoip.StartPlaceIndexBuild":                  "an in-memory GeoIP index; no database",
	"reloadBotNetwork":                            "the bot filter's network list: stats and reads the mounted artefact file; no database",
	"tokens.Watch":                                "the uptime workers' tokens (the Uptime module, phase 4): reads the mounted tokens file every 30 seconds; no database",
	"settler.Run":                                 "the bot filter's end-of-visit loop: ClickHouse pulse.events through chevents (Join), pulse.event_engagement and pulse.conviction_holds as the writer, and Postgres sites (is_demo, filter_bots, deleted_at) and botfilter_releases only; no statement on Postgres events",
	"identityDayKeys.Run":                         "the site-day identity keys (internal/identitykey, PUL-37): memory and Redis only; no database",
	"chEngineClient.StartAvailabilityProbe":       "ClickHouse SELECT 1; no Postgres",
	"chJobsClient.StartAvailabilityProbe":         "ClickHouse SELECT 1 on the jobs pool (PUL-96); no Postgres",
	"chCerberusClient.StartAvailabilityProbe":     "ClickHouse SELECT 1 on the Cerberus pool (PUL-96); no Postgres",
	"betaOptIns.Run":                              "organizations.beta_features_enabled (BetaFeatureTeamIDs: the teams that switched beta features on)",
	"flowAgg.Start":                               "Journeys producer: its day read is ComputeJourneyDay (routed, CH_READ_JOURNEYS, refused on Postgres after the cut) and its site discovery is routed (CH_READ_JOURNEYS); it needs the Journeys ClickHouse writer, which the proof does not open",
	"uptimeChecker.Start":                         "uptime_monitors, uptime_checks",
	"psiChecker.Start":                            "performance_* tables and the Lighthouse runner",
	"captureSweep.Start":                          "site_captures and the Lighthouse runner",
	"incidentPictures.Run":                        "uptime_check_seen and uptime_checks (an incident's picture, the Uptime module) and the Lighthouse runner",
	"p.uptimeAlerts.Run":                          "a check's Slack, Discord and webhook alerts (the Uptime module, phase 7): uptime_alert_deliveries and uptime_alert_targets, uptime_monitors and sites (UptimeNoticeSiteOf), organization_members and organization_roles (EmailAudience), and Iris's produce; no statement on Postgres events",
	"sitePictures.Run":                            "the picture of a looked-up address (internal/sitepicture): Redis and the picture runner only; no database",
	"betaOptInBus.Listen":                         "the beta switches' bus (features.OptInBus): a Redis pub/sub message makes OptIns re-read organizations.beta_features_enabled; no statement on Postgres events",
	"demosite.Start":                              "the demo site's generator (PUL-34): sites, demo_site_state and its own surfaces in Postgres, and ClickHouse through ingestch.Writer.InsertRows, page_daily, Journeys and the rollup marks; no statement on Postgres events (its journeys day read is ComputeJourneyDay, routed and refused on Postgres after the cut)",
	"installHealthChecker.Start":                  "sites.last_event_at (ListStalledSites)",
	"inactivedeletion.Start":                      "organizations, organization_members, organization_billing and sites.last_event_at (ListInactivityRows); writes only inactive_workspace_episodes and inactive_workspace_members; deletes through DeleteTeamCascade",
	"retention.NewRetentionMirror().Start":        "sites.data_retention_months and organization_billing.plan_id (SyncSiteRetentionMirror)",
	"gscSyncer.Start":                             "gsc_* tables and Google",
	"bunnySyncer.Start":                           "bunny_* tables and Bunny",
	"bingSyncer.Start":                            "bing_* tables and Bing",
	"jobs.StartIrisOutboxDrainer":                 "iris_outbox and Iris",
	"jobs.StartIrisMembershipReconcile":           "organization_members and Iris",
	"jobs.StartLifecycleFeed":                     "organizations, organization_members, organization_billing, sites, site_ingest_drops, lifecycle_feed_state and Dittofeed",
	"jobs.StartDittofeedPath":                     "dittofeed_outbox, dittofeed_messages, iris_outbox, Dittofeed and Iris",
	"dataimport.NewWorker().WithNotifier().Start": "data_imports and imported_* tables",
	"chimport.NewReconciler().Start":              "imported_* tables and pulse_imported.*",
	"jobs.StartReportSchedules":                   "report_schedules; each report's numbers are the consumers' routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"spool.StartReplay":                           "the edge spool's replay (PUL-87): a bunny.net storage zone over HTTP, and the live ingest handler instances fed in-process, which store through the event and engagement buffers exactly as a live request does; no statement of its own on any database",
	"jobs.StartWeeklySummary":                     "sites and weekly_summaries; each site's week is the growth reports' routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartMonthlySummary":                    "sites and monthly_summaries; each site's month is the growth reports' routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartYearlySummary":                     "sites and yearly_summaries; each site's year is the growth reports' routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartDailySummary":                      "sites, daily_summaries and organization_members; each site's day is the weekly summary's routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartSiteMoments":                       "sites and site_moments; each site's days, range and sources are the dashboard's routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartMonitoringDefault":                 "sites (first_event_at), uptime_monitors and performance_config (ListMonitoringDefaultCandidates, SwitchOnSiteUptime, SwitchOnSitePerformanceByDefault), and each homepage over HTTP; no statement on Postgres events",
	"jobs.StartInstallLooks":                      "sites, site_ingest_drops and site_install_looks (ListInstallLookCandidates, StoreInstallLook, PurgeInstallLooks), each homepage over HTTP and the runner's /verify; no statement on Postgres events",
	"jobs.StartPerformanceReports":                "sites, performance_config and performance_checks (ListPerformanceReportRuns), and Iris through CreateAndFanoutEvent; no statement on Postgres events",
	"jobs.StartWorkspaceTraffic":                  "sites and workspace_traffic; each site's last 30 days is the growth reports' routed reads (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartGoalFirstConversion":               "goals and sites; each watched goal's window is the growth reports' routed goals read (CH_READ_REPORTS), refused on Postgres after the cut",
	"jobs.StartTeamNamesGauges":                   "team_identity_keys, team_sealed_names and team_sealed_emails: five counts",
	"apiKeyUsagePurger.Start":                     "api_key_usage",
	"retention.NewMCPPurger().Start":              "the mcp_* tables",
	"retention.NewSiteConnectionsPurger().Start":  "site_connections (deletes rows revoked more than 30 days ago)",
	"retention.NewBarryPurger().Start":            "barry_turns only (DELETE by created_at)",
	"api.StartCEPingPurge":                        "ce_pings only (DELETE by day after 400 days): the Community Edition check-ins Cloud receives",
	"uptimeChecksPurger.Start":                    "uptime_checks",
	"ingestDropRecorder.Start":                    "ingest_drops",
	"ingestDropsPurger.Start":                     "ingest_drops",
	"scriptSightings.Start":                       "site_script_sightings only: an upsert and a trim per flush, a delete by last_seen_at each hour (internal/sitesightings)",
	"warmer.Run":                                  "the dashboard warmer runs the dashboard handler's own reads (covered by the dashboard routes step) from a background context",
	"shadowLane.Start":                            "not started under the cut: INGEST_SHADOW is refused with INGEST_TARGET=clickhouse",
	"realtimeHub.Run":                             "Redis pub/sub only",
	"billingLifecycle.Start":                      "billing_* tables and Mollie; the plan-ended email's data sentence (round 23) reads sites and the first counted pageview through the data-window router (database.OldestCountedPageview), the read the watchers step runs for the data-deletion notice",
	"billingOdooSync.Start":                       "billing_* tables and Odoo",
	"mollieBalanceSync.Start":                     "billing_* tables and Mollie",
	"handleCredentialRotation":                    "reopens the Postgres pool; runs no query of its own",
	"db.RunReplicaHealth":                         "SELECT 1 on the read replica",
	"watchSecretsFile":                            "a file watch; no database",
	"func literal":                                "main's signal handler",
}

// TestTheCutProofCoversEveryWorkerMainStarts enumerates every worker main starts — a `go` statement,
// or a Start*/Run call on anything — and requires each to be run by TestCutTouchesNoPostgresEvents or
// listed, with its reason, as unable to reach Postgres `events`. A worker added to main fails here
// until somebody has decided which.
func TestTheCutProofCoversEveryWorkerMainStarts(t *testing.T) {
	fset := token.NewFileSet()
	seen := map[string]bool{}
	// * main.go, cloud.go and paid.go: what only Cloud starts is wired in cloud.go (Community Edition plan, Phase 1),
	// * what only the paid editions start in paid.go (§15).
	for _, name := range []string{"main.go", "cloud.go", "paid.go"} {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.GoStmt:
				seen[exprString(x.Call.Fun)] = true
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && workerStart.MatchString(sel.Sel.Name) {
					seen[exprString(x.Fun)] = true
				}
			}
			return true
		})
	}
	if len(seen) < 40 {
		t.Fatalf("found %d worker starts in main.go: the walk is not looking where it thinks it is", len(seen))
	}
	var names []string
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		_, covered := workersCoveredByTheCutProof[k]
		_, outside := workersOutsideTheCutProof[k]
		if !covered && !outside {
			t.Errorf("main starts %s, which the cut's Postgres-events proof neither runs nor lists: run it in TestCutTouchesNoPostgresEvents or add it to workersOutsideTheCutProof with why it cannot reach the table", k)
		}
	}
	for _, m := range []map[string]string{workersCoveredByTheCutProof, workersOutsideTheCutProof} {
		for k := range m {
			if !seen[k] {
				t.Errorf("%s is listed but main no longer starts it: remove its line", k)
			}
		}
	}
}

// TestTheCutProofCoversEveryDashboardRoute: the proof's route table is main's, path for path.
func TestTheCutProofCoversEveryDashboardRoute(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var mainPaths []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || exprString(call.Fun) != "api.BuildStatsRoutes" {
			return true
		}
		for _, a := range call.Args {
			if rc, ok := a.(*ast.CallExpr); ok && exprString(rc.Fun) == "api.StatsRoute" {
				if lit, ok := rc.Args[0].(*ast.BasicLit); ok {
					mainPaths = append(mainPaths, strings.Trim(lit.Value, `"`))
				}
			}
		}
		return false
	})
	var proof []string
	for _, r := range proofStatsRoutes(nil, nil, nil) {
		proof = append(proof, r.Path)
	}
	if len(mainPaths) < 30 || strings.Join(mainPaths, "\n") != strings.Join(proof, "\n") {
		t.Fatalf("main's dashboard routes and the proof's differ:\nmain:  %v\nproof: %v", mainPaths, proof)
	}
}

// TestUninstallUndoesEveryArm: uninstallClickHouseArms clears every arm installClickHouseArms sets, so
// the proof leaves no ClickHouse arm installed for the next test in this process.
func TestUninstallUndoesEveryArm(t *testing.T) {
	setters := func(file, fn string) []string {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if name := exprString(call.Fun); strings.HasPrefix(name, "database.Set") {
						out = append(out, name)
					}
				}
				return true
			})
		}
		sort.Strings(out)
		return out
	}
	install, uninstall := setters("ch_arms.go", "installClickHouseArms"), setters("cut_no_postgres_events_test.go", "uninstallClickHouseArms")
	if len(install) < 15 || strings.Join(install, ",") != strings.Join(uninstall, ",") {
		t.Fatalf("installClickHouseArms sets %v; uninstallClickHouseArms clears %v", install, uninstall)
	}
}
