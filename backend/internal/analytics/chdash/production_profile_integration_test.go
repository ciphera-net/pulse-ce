package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-236 (fixer "ops") — integration tests against a container shaped exactly like production's
// pulse_dashboard profile (readonly=2, the six constraints in the task's CONTEXT). Guarded by
// TEST_CLICKHOUSE_ADDR, the same convention internal/database/chdash_test_helper_test.go already
// uses, so these are skipped (not failed) when no ClickHouse is available.
//
// The writer connection (chProfileSetupConn) provisions the SETTINGS PROFILE/USER/GRANTs and the
// minimal schema idempotently, so these tests are self-contained against a fresh container — the
// one real manual setup step this task also ran by hand against chfix-ops to MEASURE the exception
// codes (error_classification_test.go's own doc comment on ClassifyError) is reproduced here as
// code, not left as a one-off shell transcript.
// ══════════════════════════════════════════════════════════════════════════════════════════════

const (
	chProdTestDatabase = "pulse"
	chProdTestUsername = "pulse_dashboard"
	chProdTestPassword = "chfix-ops-test-password"
	chProdTestProfile  = "pulse_dashboard_profile"
)

func chProdTestAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping production-profile integration test")
	}
	return addr
}

// chProfileSetupConn opens a writer connection (the image's bootstrap `default` user — no
// password, matching how chfix-ops was started) and idempotently creates the exact production
// shape: the SETTINGS PROFILE carrying all six measured constraints (config.go's own constants:
// max_execution_time<=60, max_memory_usage<=1.5e9, max_threads<=4, max_memory_usage_for_user
// READONLY, readonly itself CONST), the pulse_dashboard user on that profile, and its two grants
// (SELECT on pulse.*, CREATE TEMPORARY TABLE on *.*) — the CONTEXT's own description of
// production's user, reproduced as SQL rather than asserted from memory.
func chProfileSetupConn(t *testing.T) *sql.DB {
	t.Helper()
	addr := chProdTestAddr(t)
	writerUser := os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME")
	if writerUser == "" {
		writerUser = "default"
	}
	db := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{addr},
		Auth: chdriver.Auth{Database: "default", Username: writerUser, Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
	})
	if err := db.Ping(); err != nil {
		t.Skipf("chProfileSetupConn: ping %s as %q: %v (TEST_CLICKHOUSE_ADDR set but unreachable)", addr, writerUser, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	exec := func(stmt string) {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("chProfileSetupConn: %s: %v", stmt, err)
		}
	}

	exec(fmt.Sprintf(`CREATE DATABASE IF NOT EXISTS %s`, chProdTestDatabase))

	// The two tables GetDashboardCH actually touches (internal/cdc/schema.sql, byte for byte —
	// `properties`/every other column this test never reads is omitted; ScanTodaySinglePassRows
	// never selects from pulse.events directly, only through the temp tables the setup statements
	// build, so a minimal events table is enough to prove the ENGINE runs within the production
	// constraints, which is what this file tests — not data correctness, which chdash_test_helper_test.go's
	// equivalence suite already owns).
	exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.events
	(
		id UUID, site_id UUID, session_id String, event_name String, path String,
		referrer Nullable(String), country Nullable(String), city Nullable(String), region Nullable(String),
		device_type String, screen_resolution Nullable(String), browser Nullable(String), os Nullable(String),
		timestamp DateTime64(6, 'UTC'), created_at Nullable(DateTime64(6, 'UTC')),
		utm_source Nullable(String), utm_medium Nullable(String), utm_campaign Nullable(String),
		utm_term Nullable(String), utm_content Nullable(String), properties Nullable(String),
		duration Nullable(Float64), language Nullable(String), timezone Nullable(String),
		scroll_depth Nullable(Int16), visible_duration Nullable(Float64),
		raw_referrer Nullable(String), raw_path Nullable(String), excluded Nullable(Bool),
		revenue Nullable(Decimal(12, 4)), is_datacenter Nullable(Bool),
		cerberus_verdict_id Nullable(UUID), human_signals Nullable(Int16),
		visitor_id Nullable(String), engaged_duration Nullable(Float64),
		_version UInt64, _deleted UInt8
	)
	ENGINE = ReplacingMergeTree(_version, _deleted)
	PARTITION BY toYYYYMM(timestamp)
	ORDER BY (site_id, timestamp, id)`, chProdTestDatabase))

	// A fresh future watermark so WaitForWatermark never stalls — same reasoning as
	// chLoadSiteFixture's own comment in internal/database/chdash_test_helper_test.go. The fixture is
	// loaded the pre-cut way, so the client reads this stamp (chProdTestClient's PreCutWatermark).
	if err := precut.StampAhead(ctx, db, 0); err != nil {
		t.Fatalf("chProfileSetupConn: %v", err)
	}

	// The profile: all six measured production constraints (config.go's own constants).
	exec(fmt.Sprintf(`CREATE SETTINGS PROFILE IF NOT EXISTS %s SETTINGS
		max_memory_usage = 1000000000 MIN 0 MAX %d WRITABLE,
		max_execution_time = 30 MIN 0 MAX %d WRITABLE,
		max_bytes_before_external_group_by = 500000000 WRITABLE,
		max_bytes_before_external_sort = 500000000 WRITABLE,
		max_concurrent_queries_for_user = 16 WRITABLE,
		max_threads = 2 MIN 1 MAX %d WRITABLE,
		max_memory_usage_for_user = 1800000000 READONLY,
		readonly = 2 CONST`,
		chProdTestProfile, clickHouseMaxQueryMemoryBytesConstraintForTest,
		int(clickHouseMaxExecutionTimeConstraintForTest.Seconds()), clickHouseMaxQueryThreadsConstraintForTest))

	// DROP + CREATE, not CREATE IF NOT EXISTS: this is a test-only user on a test-only
	// container, and a previous run (or a manual setup step, as the doc comment above notes)
	// could have created it with a different password — IF NOT EXISTS would silently keep that
	// stale password rather than the one this test is about to authenticate with.
	exec(fmt.Sprintf(`DROP USER IF EXISTS %s`, chProdTestUsername))
	exec(fmt.Sprintf(`CREATE USER %s IDENTIFIED WITH plaintext_password BY '%s' SETTINGS PROFILE '%s'`,
		chProdTestUsername, chProdTestPassword, chProdTestProfile))
	exec(fmt.Sprintf(`GRANT SELECT ON %s.* TO %s`, chProdTestDatabase, chProdTestUsername))
	exec(fmt.Sprintf(`GRANT CREATE TEMPORARY TABLE ON *.* TO %s`, chProdTestUsername))

	return db
}

// chProdTestClient opens the PRODUCTION chdash.Client (not a raw driver connection) as the
// pulse_dashboard-shaped user, with the given thread/memory caps — the exact same constructor
// cmd/server uses, so a pass here is a pass of the real client code path, not a stand-in.
func chProdTestClient(t *testing.T, addr string, maxThreads int, maxMemoryBytes int64) *Client {
	t.Helper()
	c, err := NewClient(context.Background(), Config{
		Addr: []string{addr}, Database: chProdTestDatabase,
		Username: chProdTestUsername, Password: chProdTestPassword,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		MaxQueryThreads: maxThreads, MaxQueryMemoryBytes: maxMemoryBytes,
		PreCutWatermark: precut.Watermark,
	})
	if err != nil {
		t.Fatalf("chProdTestClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// A minimal, valid TodaySinglePassInput — UTC, a one-day range, "day" interval. The exact values
// do not matter for these tests (they test whether the ENGINE runs within the production
// constraints, not what it returns), only that they are well-formed enough for
// TodaySinglePassClickHouseParams/ScanTodaySinglePassRows to accept.
func chProdTestInput() database.TodaySinglePassInput {
	now := time.Now().UTC()
	start := now.Truncate(24 * time.Hour)
	return database.TodaySinglePassInput{
		SiteID:    "00000000-0000-0000-0000-000000000000",
		StartDate: start, EndDate: start.Add(24 * time.Hour), Timezone: "UTC", Loc: time.UTC,
		SeriesEnd: now, Interval: "day", Limit: 10, CountryLimit: 250, GoalsLimit: 100,
	}
}

// TestGetDashboardCH_SucceedsAtProductionConstraintCeiling is the task's own instruction, run for
// real: "Verify ... that a full GetDashboardCH run succeeds with your settings" — at BOTH the
// ordinary default shape AND the maximum config.Load() allows (threads=4, memory=1.5e9,
// DASHBOARD_CH_TIMEOUT=60s). The 60s case is the one that matters: without appendMaxExecutionTime
// (withQuerySettings' own doc comment), clickhouse-go v2's own queryOptions() clobbers whatever
// max_execution_time this client sends with `int(remaining+5)` — at a 60s ctx deadline that is
// 64/65, which the profile's own `max_execution_time<=60` constraint then REJECTS on the very
// first setup statement. This test is the regression guard for exactly that landmine.
func TestGetDashboardCH_SucceedsAtProductionConstraintCeiling(t *testing.T) {
	addr := chProdTestAddr(t)
	chProfileSetupConn(t) // idempotent; also proves the writer connection itself is reachable

	for _, tc := range []struct {
		name       string
		threads    int
		memBytes   int64
		ctxTimeout time.Duration
	}{
		{"default shape (threads=2, memory=1GiB, timeout=5s)", 2, 1 << 30, 5 * time.Second},
		{"maximum config.Load() allows (threads=4, memory=1.5e9, timeout=60s)", 4, 1_500_000_000, 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := chProdTestClient(t, addr, tc.threads, tc.memBytes)
			ctx, cancel := context.WithTimeout(context.Background(), tc.ctxTimeout)
			defer cancel()

			// Twice: the second build creates every temporary table from the column list the first
			// learned and fills it with INSERT … SELECT (setup_stage.go), which must also run under
			// readonly = 2 and the profile's caps.
			hit0 := testutil.ToFloat64(metrics.CHSetupSchemaTotal.WithLabelValues("hit"))
			for run := 1; run <= 2; run++ {
				dash, err := cc.GetDashboardCH(ctx, chProdTestInput(), time.Now(), time.Second)
				if err != nil {
					t.Fatalf("GetDashboardCH run %d failed under the production profile: %v", run, err)
				}
				if dash == nil {
					t.Fatalf("GetDashboardCH run %d returned a nil dashboard with no error", run)
				}
			}
			if hits := testutil.ToFloat64(metrics.CHSetupSchemaTotal.WithLabelValues("hit")) - hit0; hits != float64(len(database.TodaySinglePassClickHouseSetupSQL())) {
				t.Errorf("second build created %v stages from the cache, want every stage", hits)
			}
			if !cc.Available() {
				t.Error("a successful GetDashboardCH call must leave Available() == true")
			}
		})
	}
}

// TestProductionConstraints_RealRejection proves the server-side half of the task's own
// instruction literally — "that 1.6e9 / 61 s produce SETTING_CONSTRAINT_VIOLATION" — by sending
// those two values DIRECTLY (bypassing this client's own clamp entirely, via a raw driver call),
// confirming the profile's constraints are exactly what config.go's FATAL checks and chdash's own
// ceiling assume, and that ClassifyError correctly labels the result "config".
func TestProductionConstraints_RealRejection(t *testing.T) {
	addr := chProdTestAddr(t)
	chProfileSetupConn(t)

	raw := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{addr},
		Auth: chdriver.Auth{Database: chProdTestDatabase, Username: chProdTestUsername, Password: chProdTestPassword},
	})
	t.Cleanup(func() { _ = raw.Close() })

	for _, tc := range []struct {
		name     string
		settings chdriver.Settings
	}{
		{"max_memory_usage = 1.6e9 (> 1.5e9 constraint)", chdriver.Settings{"max_memory_usage": 1_600_000_000}},
		{"max_execution_time = 61 (> 60 constraint)", chdriver.Settings{"max_execution_time": 61}},
		{"max_threads = 5 (> 4 constraint)", chdriver.Settings{"max_threads": 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := chdriver.Context(context.Background(), chdriver.WithSettings(tc.settings))
			_, err := raw.ExecContext(ctx, "SELECT 1")
			if err == nil {
				t.Fatal("expected SETTING_CONSTRAINT_VIOLATION, got no error")
			}
			if got := ClassifyError(err); got != ErrorClassConfig {
				t.Errorf("ClassifyError(%v) = %q, want %q", err, got, ErrorClassConfig)
			}
			var chEx *chdriver.Exception
			if !errors.As(err, &chEx) || chEx.Code != chCodeSettingConstraintViolation {
				t.Errorf("expected *clickhouse.Exception{Code: %d (SETTING_CONSTRAINT_VIOLATION)}, got %v", chCodeSettingConstraintViolation, err)
			}
		})
	}
}

// Local copies of config.go's own production-constraint constants — this package cannot import
// internal/config (config -> internal/database -> internal/analytics/chdash would cycle), so the
// two are kept in sync by comment cross-reference rather than a shared import; both are asserted
// against the REAL server behaviour by TestProductionConstraints_RealRejection and
// maxQueryExecutionTimeCeilingSeconds' own doc comment above.
const (
	clickHouseMaxQueryMemoryBytesConstraintForTest = 1_500_000_000
	clickHouseMaxExecutionTimeConstraintForTest    = 60 * time.Second
	clickHouseMaxQueryThreadsConstraintForTest     = 4
)
