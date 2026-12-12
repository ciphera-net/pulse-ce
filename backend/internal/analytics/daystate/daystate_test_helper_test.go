package daystate_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-260 — daystate equivalence test harness.
// ══════════════════════════════════════════════════════════════════════════
//
// Unlike chdash_test_helper_test.go's own fixture loader (database_test package), this harness
// seeds pulse.events DIRECTLY — no Postgres, no CDC. daystate's build reads only ClickHouse, and
// chdash.Client.GetDashboardCH (this suite's ORACLE for "what the raw path says") does too, so
// comparing the two needs nothing outside ClickHouse. The oracle this suite proves against is
// exactly the one the design names (an internal note
// §6.1-§6.2): a single day's merged state equals the raw ClickHouse build for that day, and an
// N-day merge equals the raw multi-day build (or, where a session crosses a day boundary, the
// MERGE OF PER-DAY RAW BUILDS — see TestQ2MidnightSplit below and 04-10-2026-clickhouse-
// everywhere-plan.md §4.3).
//
// Env: TEST_CLICKHOUSE_ADDR (host:port, native protocol) — unset skips every test in this file,
// the same convention every other ClickHouse-backed suite in this codebase uses.

func dsAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping daystate test")
	}
	return addr
}

// dsDB opens a bare clickhouse-go stdlib connection scoped to the `pulse` database — used for
// both fixture loading and as the pool daystate.NewBuilder wraps (a production `pulse_daystate`
// user would be narrower; this test uses whatever default user TEST_CLICKHOUSE_ADDR's server
// grants, matching how chRawConn's own doc comment frames its writer-vs-reader split).
func dsDB(t *testing.T) *sql.DB {
	t.Helper()
	db := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{dsAddr(t)},
		Auth: chdriver.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD")},
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("dsDB: ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// dsApplySchema ensures both the CDC mirror's schema (pulse.events, and the pre-cut watermark's
// table, internal/cdc/precut — this suite seeds events directly, the pre-cut way, and stamps that
// watermark) and daystate's own schema exist. Idempotent, like every ApplySchema function promises.
func dsApplySchema(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	// pulse.events: same DDL internal/cdc/schema.sql defines, reproduced via a
	// direct exec here rather than importing internal/cdc — this test package already imports
	// chdash (which depends on database, not cdc), and pulling in cdc just for its embedded
	// schema string would be the only reason to add that edge. The table shape is pinned by
	// TestSchemaMatchesColumnRegistry in internal/cdc's own suite; copying it here is the same
	// kind of small, intentional duplication build_sql.go's own doc comments already explain.
	if _, err := db.ExecContext(ctx, dsEventsSchemaSQL); err != nil {
		t.Fatalf("dsApplySchema: events: %v", err)
	}
	if err := precut.ApplySchema(ctx, db); err != nil {
		t.Fatalf("dsApplySchema: %v", err)
	}
	if _, err := db.ExecContext(ctx, dsConvictionHoldsSchemaSQL); err != nil {
		t.Fatalf("dsApplySchema: conviction_holds: %v", err)
	}
	if err := daystate.ApplySchema(ctx, db); err != nil {
		t.Fatalf("dsApplySchema: daystate: %v", err)
	}
}

// dsConvictionHoldsSchemaSQL is internal/cdc/schema.sql's conviction_holds, reproduced like
// dsEventsSchemaSQL: every build and read statement anti-joins it (database.HeldSessionsExcludedCH).
const dsConvictionHoldsSchemaSQL = `
CREATE TABLE IF NOT EXISTS conviction_holds
(
    site_id     UUID,
    session_id  String,
    verdict_id  UUID,
    first_at    DateTime64(6, 'UTC'),
    last_at     DateTime64(6, 'UTC'),
    held_since  DateTime64(6, 'UTC'),
    _version    UInt64,
    _deleted    UInt8
)
ENGINE = ReplacingMergeTree(_version, _deleted)
ORDER BY (site_id, session_id)`

const dsEventsSchemaSQL = `
CREATE TABLE IF NOT EXISTS events
(
    id                   UUID,
    site_id              UUID,
    session_id           String,
    event_name           String,
    path                 String,
    referrer             Nullable(String),
    country              Nullable(String),
    city                 Nullable(String),
    region               Nullable(String),
    device_type          String,
    screen_resolution    Nullable(String),
    browser              Nullable(String),
    os                   Nullable(String),
    timestamp            DateTime64(6, 'UTC'),
    created_at           Nullable(DateTime64(6, 'UTC')),
    utm_source           Nullable(String),
    utm_medium           Nullable(String),
    utm_campaign         Nullable(String),
    utm_term             Nullable(String),
    utm_content          Nullable(String),
    properties           Nullable(String),
    duration             Nullable(Float64),
    language             Nullable(String),
    timezone             Nullable(String),
    scroll_depth         Nullable(Int16),
    visible_duration     Nullable(Float64),
    raw_referrer         Nullable(String),
    raw_path             Nullable(String),
    excluded             Nullable(Bool),
    revenue              Nullable(Decimal(12, 4)),
    is_datacenter        Nullable(Bool),
    cerberus_verdict_id  Nullable(UUID),
    human_signals        Nullable(Int16),
    visitor_id           Nullable(String),
    engaged_duration     Nullable(Float64),
    _version             UInt64,
    _deleted             UInt8
)
ENGINE = ReplacingMergeTree(_version, _deleted)
PARTITION BY toYYYYMM(timestamp)
ORDER BY (site_id, timestamp, id)`

// rawEvent is the small subset of columns this suite's fixtures ever vary — everything else
// inserts NULL (nullable columns) or a fixed default, exactly as a brand-new tracker row with no
// Cerberus signal and no page-rule rewrite would arrive over the real CDC stream.
type rawEvent struct {
	sessionID, visitorID                                             string
	eventName, path                                                  string
	referrer, country, city, region, browser, os, language, timezone string
	utmSource, utmMedium, utmCampaign, utmTerm, utmContent           string
	ts                                                               time.Time
	duration, visibleDuration, engagedDuration                       *float64
	scrollDepth                                                      *int16
	excluded                                                         bool
	cerberusConvicted                                                bool
	deleted                                                          bool
}

func ptr[T any](v T) *T { return &v }

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// dsSeed inserts events directly into pulse.events, _version/_deleted set from each row's own
// `deleted` flag — this suite needs no tombstone-then-reinsert dance (chLoadSiteFixture's own
// concern, reloading a fixture that already exists): every test here seeds a fresh site_id once.
func dsSeed(t *testing.T, db *sql.DB, siteID string, events []rawEvent) {
	t.Helper()
	ctx := context.Background()
	const cols = `id, site_id, session_id, visitor_id, event_name, path, referrer,
		country, city, region, device_type, browser, os, language, timezone,
		utm_source, utm_medium, utm_campaign, utm_term, utm_content,
		timestamp, duration, visible_duration, engaged_duration, scroll_depth,
		excluded, cerberus_verdict_id, _version, _deleted`
	insertSQL := fmt.Sprintf(`INSERT INTO events (%s) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, cols)
	ver := uint64(time.Now().UnixNano())
	for i, e := range events {
		var cerberusID any
		if e.cerberusConvicted {
			cerberusID = uuid.New().String()
		}
		var deleted uint8
		if e.deleted {
			deleted = 1
		}
		eventName := e.eventName
		if eventName == "" {
			eventName = "pageview"
		}
		if _, err := db.ExecContext(ctx, insertSQL,
			uuid.New().String(), siteID, e.sessionID, nz(e.visitorID), eventName, e.path, nz(e.referrer),
			nz(e.country), nz(e.city), nz(e.region), "desktop", nz(e.browser), nz(e.os), nz(e.language), nz(e.timezone),
			nz(e.utmSource), nz(e.utmMedium), nz(e.utmCampaign), nz(e.utmTerm), nz(e.utmContent),
			e.ts, e.duration, e.visibleDuration, e.engagedDuration, e.scrollDepth,
			e.excluded, cerberusID, ver+uint64(i), deleted,
		); err != nil {
			t.Fatalf("dsSeed: insert row %d: %v", i, err)
		}
		// A convicted row's session is held (invariant H): since Phase 4 §4A.15 the hold is the only
		// conviction record a ClickHouse read filters on.
		if e.cerberusConvicted {
			if _, err := db.ExecContext(ctx, `INSERT INTO conviction_holds
				(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
				siteID, e.sessionID, cerberusID, e.ts, e.ts, e.ts, ver+uint64(i)); err != nil {
				t.Fatalf("dsSeed: hold for row %d: %v", i, err)
			}
		}
	}
}

// dsSetWatermark writes a watermark comfortably ahead of "now" — the same test-only convenience
// chLoadSiteFixture's own doc comment explains (this suite builds and reads within milliseconds
// of seeding, and a watermark exactly at seed time would already be stale by the time
// WaitForWatermark or daystate's own crossing-counts query runs).
func dsSetWatermark(t *testing.T, db *sql.DB, lsn uint64) {
	t.Helper()
	if err := precut.StampAhead(context.Background(), db, lsn); err != nil {
		t.Fatalf("dsSetWatermark: %v", err)
	}
}

// dsChClient opens the production chdash.Client — this suite's ORACLE for "what the raw
// ClickHouse engine says", exactly as chdash_test_helper_test.go's own chClient does — reading the
// pre-cut watermark this suite stamps (dsSetWatermark).
func dsChClient(t *testing.T, addr string) *chdash.Client {
	t.Helper()
	c, err := chdash.NewClient(context.Background(), chdash.Config{
		Addr: []string{addr}, Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		PreCutWatermark: precut.Watermark,
	})
	if err != nil {
		t.Fatalf("dsChClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dsRawDashboard runs the EXISTING raw ClickHouse engine over [start, end) (a whole-day or
// multi-day unfiltered range) — the oracle every comparison in this suite is checked against for
// the shape the design calls "the raw ClickHouse build".
func dsRawDashboard(t *testing.T, c *chdash.Client, siteID string, start, end time.Time, loc *time.Location) *database.TodayDashboard {
	t.Helper()
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end.Add(-time.Microsecond),
		Timezone: loc.String(), Loc: loc, SeriesEnd: end.Add(-time.Microsecond),
		Interval: "day", Limit: 100, CountryLimit: 250, GoalsLimit: 100,
	}
	dash, err := c.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("dsRawDashboard(%s..%s): %v", start, end, err)
	}
	return dash
}
