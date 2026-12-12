package daystatebench

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// rawEventsDDL is internal/cdc/schema.sql's `events` CREATE TABLE, inlined verbatim (column
// list, types, engine, partition and order) because that file's embedded SQL string
// (cdc.schemaSQL) is package-private and this is a separate, lane-isolated tool, not a consumer
// of internal/cdc. Checked byte-for-byte against internal/cdc/schema.sql at authoring time
// (04-10-2026) -- if that file's `events` table ever changes, this copy drifts silently, which
// is exactly why this package never reads or writes any OTHER table in a real "pulse" database:
// see BuildRawDayFixture's own doc comment on the database it uses and drops.
// rawHoldsDDL is internal/cdc/schema.sql's conviction_holds, inlined for the same reason.
const rawHoldsDDL = `CREATE TABLE IF NOT EXISTS pulse.conviction_holds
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

const rawEventsDDL = `CREATE TABLE IF NOT EXISTS pulse.events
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

// RawDayConfig is the single-day raw-row fixture's shape -- deliberately the SAME dimension
// cardinalities and visit/pageview-count model as FixtureParams, so the raw single-day build
// time this measures is comparable to the state fixture's own per-day totals, not a differently
// shaped dataset.
type RawDayConfig struct {
	SiteID                  string
	Day                     time.Time // UTC midnight of the one day this builds
	VisitsPerDay            int
	PageviewExtraThresholds [5]int
	Dims                    []dimSpec
}

// DefaultRawDayConfig mirrors DefaultFixtureParams' busiest-site numbers for the single day d.
func DefaultRawDayConfig(siteID string, day time.Time) RawDayConfig {
	p := DefaultFixtureParams(siteID, day, 1)
	return RawDayConfig{
		SiteID:                  siteID,
		Day:                     day,
		VisitsPerDay:            p.VisitsPerDay,
		PageviewExtraThresholds: p.PageviewExtraThresholds,
		Dims:                    p.Dims,
	}
}

// BuildRawDayFixture creates database "pulse" (CREATE DATABASE IF NOT EXISTS -- this name is
// HARD-CODED, not configurable: database.TodaySinglePassClickHouseSetupSQL/
// TodaySinglePassClickHouseSQL literally reference "pulse.events", confirmed by grep against
// today_single_pass_ch_sql.go at authoring time), applies rawEventsDDL, and inserts one day of
// ~440k pageview rows at the configured shape. Callers that want to run the REAL production
// derivation against it (RunRawDayBuild) must do so before calling DropPulseDatabase, which
// removes the "pulse" database entirely so the next lane to touch this ClickHouse instance (the
// cdc/state lanes, which apply the real schema.sql themselves) starts from a clean slate -- see
// the package doc for why this lane uses "pulse" only transiently.
func BuildRawDayFixture(ctx context.Context, conn *sql.Conn, cfg RawDayConfig) error {
	if _, err := conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS pulse"); err != nil {
		return fmt.Errorf("daystatebench: create pulse database: %w", err)
	}
	if _, err := conn.ExecContext(ctx, rawEventsDDL); err != nil {
		return fmt.Errorf("daystatebench: create pulse.events: %w", err)
	}
	// Every build statement anti-joins the held sessions (database.HeldSessionsExcludedCH), so the
	// table must exist; the fixture holds none, which is the shape this benchmark measures.
	if _, err := conn.ExecContext(ctx, rawHoldsDDL); err != nil {
		return fmt.Errorf("daystatebench: create pulse.conviction_holds: %w", err)
	}

	dayStr := cfg.Day.Format("2006-01-02")

	if _, err := conn.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS tmp_rawvisits"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, buildRawVisitsTempTableSQL(dayStr, cfg)); err != nil {
		return fmt.Errorf("daystatebench: build tmp_rawvisits: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "DROP TEMPORARY TABLE IF EXISTS tmp_rawvisits") }()

	insertSQL := buildRawEventsInsertSQL(cfg.SiteID)
	if _, err := conn.ExecContext(ctx, insertSQL); err != nil {
		return fmt.Errorf("daystatebench: insert pulse.events: %w", err)
	}
	return nil
}

// DropPulseDatabase removes the transient "pulse" database this fixture created -- see
// BuildRawDayFixture's doc comment.
func DropPulseDatabase(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "DROP DATABASE IF EXISTS pulse")
	return err
}

// buildRawVisitsTempTableSQL is buildVisitsTempTableSQL's raw-row twin: same overall shape
// (pageview_count, bounce signal via engaged_duration-on-last-row, dimension buckets), plus a
// per-visit start timestamp and session/visitor identifiers, STRING-valued directly (the target
// table has no bucket-index columns to resolve later).
func buildRawVisitsTempTableSQL(dayStr string, cfg RawDayConfig) string {
	cols := []string{
		"number AS rownum",
		fmt.Sprintf("concat('S', toString(number)) AS session_id"),
		fmt.Sprintf("concat('S', toString(number)) AS visitor_id"), // ~1:1 session:visitor, §1.4.2
		fmt.Sprintf("toDateTime64('%s 00:00:00', 6, 'UTC') + toIntervalSecond(toUInt32(rand() %% 86400)) AS visit_start_ts", dayStr),
		pageviewCountExpr(cfg.PageviewExtraThresholds),
	}
	for _, dim := range cfg.Dims {
		col := rawDimValueExpr(dim)
		cols = append(cols, fmt.Sprintf("%s AS %s_val", col, dim.name))
	}
	return fmt.Sprintf("CREATE TEMPORARY TABLE tmp_rawvisits ENGINE = Memory AS\nSELECT\n\t%s\nFROM numbers(%d)",
		joinCols(cols), cfg.VisitsPerDay)
}

func rawDimValueExpr(d dimSpec) string {
	val := fmt.Sprintf("concat('V', toString(%s))", bucketExpr(d.cardinality))
	if d.directFraction > 0 {
		val = fmt.Sprintf("if(rand() %% 100 < %d, '%s', %s)", d.directFraction, d.fallbackLabel, val)
	}
	return val
}

// buildRawEventsInsertSQL expands tmp_rawvisits to pageview grain (ARRAY JOIN, as the state
// fixture's tmp_pageviews does) and inserts directly into pulse.events with every column the
// real derivation (today_single_pass_ch_sql.go) reads filled in. utm_* columns are left NULL --
// campaign cardinality does not affect this measurement (it only times the per-day BUILD stages,
// which this file's caller reports separately from the ds_campaign merge-cost numbers that DO
// depend on it, measured instead from the state fixture).
func buildRawEventsInsertSQL(siteID string) string {
	ts := "visit_start_ts + toIntervalSecond(toUInt32((pv_idx - 1) * (10 + rand() % 600)))"
	return fmt.Sprintf(`INSERT INTO pulse.events
(id, site_id, session_id, event_name, path, referrer, country, city, region, device_type,
 screen_resolution, browser, os, timestamp, created_at, utm_source, utm_medium, utm_campaign,
 utm_term, utm_content, duration, language, timezone, scroll_depth, visible_duration,
 engaged_duration, excluded, visitor_id, _version, _deleted)
SELECT
	generateUUIDv4() AS id,
	toUUID('%[1]s') AS site_id,
	session_id,
	'pageview' AS event_name,
	concat('PG', toString(toUInt32(pow(rand() / 4294967296.0, 2.5) * 50000))) AS path,
	referrer_val AS referrer,
	country_val AS country,
	city_val AS city,
	region_val AS region,
	device_val AS device_type,
	screen_resolution_val AS screen_resolution,
	browser_val AS browser,
	os_val AS os,
	%[2]s AS timestamp,
	%[2]s - toIntervalMillisecond(toUInt32(50 + rand() %% 900)) AS created_at,
	NULL AS utm_source, NULL AS utm_medium, NULL AS utm_campaign, NULL AS utm_term, NULL AS utm_content,
	if(pv_idx = pageview_count, (rand() %% 18000) / 10.0, NULL) AS duration,
	language_val AS language,
	timezone_val AS timezone,
	if(pv_idx = pageview_count, toInt16(rand() %% 1000), NULL) AS scroll_depth,
	if(pv_idx = pageview_count, (rand() %% 18000) / 10.0, NULL) AS visible_duration,
	if(pv_idx = pageview_count AND rand() %% 100 < 60, (rand() %% 18000) / 10.0, NULL) AS engaged_duration,
	false AS excluded,
	visitor_id,
	toUInt64(rownum * 16 + pv_idx) AS _version,
	0 AS _deleted
FROM tmp_rawvisits
ARRAY JOIN range(1, pageview_count + 1) AS pv_idx`, siteID, ts)
}
