package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 — ClickHouse dashboard engine test harness.
// ══════════════════════════════════════════════════════════════════════════
//
// chSetup/chLoadSiteFixture are the ClickHouse twin of rrSetup/rrSeedEvent (rollup_reader_
// equivalence_test.go): seed the SAME Postgres fixture every PULSE-224 test already seeds (via
// rrSeedEvent), then COPY it into ClickHouse's pulse.events with _version=1, _deleted=0 — the
// real CDC stream builds the real loader; this is the test-only stand-in the task calls for.
//
// Env: TEST_CLICKHOUSE_ADDR (host:port, native protocol). Unset skips every chdash test, the same
// convention dbtesting.OpenDB uses for TEST_DATABASE_URL.

func chAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse dashboard engine test")
	}
	return addr
}

// chRawConn opens a bare clickhouse-go connection for test setup (loading fixtures, resetting the
// watermark) — separate from chdash.Client, which is the PRODUCTION client under test and owns no
// fixture-loading responsibility of its own.
func chRawConn(t *testing.T) *sql.DB {
	t.Helper()
	return chRawConnIn(t, "default")
}

// chRawConnIn is chRawConn with its default database named — "pulse" for a test that builds
// per-day state, whose tables (daystate.ApplySchema) are created and read unqualified, as in
// production, where the engine's own database is pulse.
func chRawConnIn(t *testing.T, database string) *sql.DB {
	t.Helper()
	// CLICKHOUSE_TEST_WRITER_USERNAME/PASSWORD are separate from CLICKHOUSE_USERNAME/PASSWORD
	// below (chClient) on purpose: this connection loads fixtures (INSERT into pulse.events), a
	// write chClient's own, production-shaped restricted user (PULSE-236 perf stream's own
	// finding: readonly=2 + a narrow grant, no INSERT) cannot do and was never meant to — only
	// chClient stands in for the production engine under test.
	db := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{chAddr(t)},
		Auth: chdriver.Auth{Database: database, Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("chRawConn: ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// chClient opens the production chdash.Client against the same test ClickHouse.
func chClient(t *testing.T) *chdash.Client {
	t.Helper()
	return chClientIn(t, "default")
}

// chClientIn is chClient with its database named: "pulse" for a per-day-state read, so the
// production-shaped pulse_dashboard user reads the day-state tables through its own grant
// (cdc-test.yml: GRANT SELECT ON pulse.*), exactly as the engine does in production.
func chClientIn(t *testing.T, database string) *chdash.Client {
	t.Helper()
	c, err := chdash.NewClient(context.Background(), chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr(t)},
		Database:        database,
		Username:        os.Getenv("CLICKHOUSE_USERNAME"),
		Password:        os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns:    4,
		MaxIdleConns:    4,
		ConnMaxLifetime: time.Minute,
		DialTimeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("chClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// chEventRow is every column chLoadSiteFixture copies, in the exact order both the Postgres
// SELECT and the ClickHouse INSERT use.
//
// properties (PULSE-236 Track C, plan §3 Track C) was added to this list 04-10-2026: every
// pre-existing test using this fixture left it uncopied (defaulting to NULL on the ClickHouse
// side, same as a brand-new site the real CDC consumer has never written a properties value
// for), which was harmless for every surface before Track C because none of them read this
// column — GetEventPropertyKeysCH/GetEventPropertyValuesCH are the first ClickHouse arms that
// do, so this fixture needed to start carrying it to prove anything about them. Additive only:
// every other column, and every pre-existing test's own assertions, are unaffected.
const chEventCols = `id, site_id, session_id, visitor_id, event_name, path, referrer,
	country, city, region, device_type, screen_resolution, browser, os, language, timezone,
	utm_source, utm_medium, utm_campaign, utm_term, utm_content,
	timestamp, duration, visible_duration, engaged_duration, scroll_depth,
	excluded, cerberus_verdict_id, properties, raw_path`

// chLoadSiteFixture copies every row of siteID's events from Postgres into ClickHouse's
// pulse.events, _version=1 _deleted=0 (a fresh, never-updated, never-deleted row — exactly what
// the real CDC stream's INSERT path produces for a brand new Postgres row). It clears any rows
// already loaded for this site first, so a test can call it more than once (e.g. after seeding
// more Postgres rows) and always reflect the full current fixture.
func chLoadSiteFixture(t *testing.T, pg *database.Client, ch *sql.DB, siteID string) int {
	t.Helper()
	ctx := context.Background()

	// Versions are wall-clock nanoseconds, not a fixed constant: ReplacingMergeTree keeps the row
	// with the HIGHEST _version per (site_id, timestamp, id) and a repeat call (e.g. after seeding
	// more Postgres rows mid-test) must tombstone-then-refresh rows a PREVIOUS call already wrote
	// at some version — a fixed "tombstone=2, fresh=3" scheme would stop working the second time
	// this function runs against the same site. time.Now().UnixNano() is monotonic call-to-call.
	tombstoneVer := time.Now().UnixNano()
	freshVer := tombstoneVer + 1

	// ClickHouse has no DELETE-by-predicate that is immediately visible without a mutation; for a
	// test fixture it is simplest and fully correct to mark every existing row for this site as a
	// higher-version tombstone, then insert the current Postgres state fresh. FINAL + `_deleted=0`
	// (today_single_pass_ch_sql.go's own ch_marks filter) then sees exactly the fresh set.
	if _, err := ch.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO pulse.events (%s, _version, _deleted)
		SELECT %s, {ver:UInt64}, 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID} AND _deleted = 0
	`, chEventCols, chEventCols), chdriver.Named("site_id", siteID), chdriver.Named("ver", uint64(tombstoneVer))); err != nil {
		t.Fatalf("chLoadSiteFixture: tombstone existing rows: %v", err)
	}

	rows, err := pg.DB().QueryContext(ctx, `SELECT `+chEventCols+` FROM events WHERE site_id = $1 ORDER BY timestamp, id`, siteID)
	if err != nil {
		t.Fatalf("chLoadSiteFixture: read postgres: %v", err)
	}
	defer rows.Close()

	// 🔴 No *sql.Stmt / Prepare here, deliberately — clickhouse-go's native-protocol INSERT opens
	// a batch sequence on PREPARE and the stdlib `database/sql.Stmt` wrapper does not reliably
	// close it between repeated `ExecContext` calls: a later, unrelated statement on the same
	// connection (the watermark INSERT below) failed with "Unexpected packet Query received from
	// client" every time, reproducible even after explicitly closing the Stmt. A plain
	// (unprepared) `ch.ExecContext` per row is a one-shot, self-contained native query with no
	// lingering batch state — confirmed at a throwaway prompt before this fix, two consecutive
	// plain ExecContext calls on the same *sql.DB succeeded where the Prepare path did not. (The
	// real bulk loader, the one under test for the 10M-fixture scale run, uses clickhouse-go's
	// NATIVE `PrepareBatch`/Append/Send API instead, which is a different, actually-batched path
	// — see cmd/ch-scale-load's loader.)
	insertSQL := fmt.Sprintf(`INSERT INTO pulse.events (%s, _version, _deleted) VALUES (%s, ?, ?)`,
		chEventCols, placeholders(len(chEventColsList)))

	n := 0
	for rows.Next() {
		var (
			id, sid, sessionID, eventName, deviceType  string
			visitorID, path, referrer                  sql.NullString
			country, city, region, screenRes           sql.NullString
			browser, os, language, timezone            sql.NullString
			utmSource, utmMedium, utmCampaign          sql.NullString
			utmTerm, utmContent                        sql.NullString
			ts                                         time.Time
			duration, visibleDuration, engagedDuration sql.NullFloat64
			scrollDepth                                sql.NullInt64
			excluded                                   sql.NullBool
			cerberusVerdictID                          sql.NullString
			properties                                 sql.NullString
			rawPath                                    sql.NullString
		)
		if err := rows.Scan(&id, &sid, &sessionID, &visitorID, &eventName, &path, &referrer,
			&country, &city, &region, &deviceType, &screenRes, &browser, &os, &language, &timezone,
			&utmSource, &utmMedium, &utmCampaign, &utmTerm, &utmContent,
			&ts, &duration, &visibleDuration, &engagedDuration, &scrollDepth,
			&excluded, &cerberusVerdictID, &properties, &rawPath); err != nil {
			t.Fatalf("chLoadSiteFixture: scan: %v", err)
		}
		// excluded scans as sql.NullBool and binds through nullBool() — pulse.events.excluded is
		// Nullable(Bool) in the REAL CDC schema (internal/cdc/schema.sql), and a NULL Postgres
		// value (events.excluded has no NOT NULL constraint, migrations/085_add_page_rules.sql)
		// must reach ClickHouse as a literal NULL, exactly as internal/cdc/decode.go's case 'n'
		// passes one through — never silently coerced to false, which would mask the PULSE-236
		// NULL-excluded divergence this fixture exists to reproduce (chdash_hardcases_test.go's
		// TestCHDashboardNullExcludedRowDroppedLikePostgres).
		if _, err := ch.ExecContext(ctx, insertSQL,
			id, sid, sessionID, nullStr(visitorID), eventName, nullStr(path), nullStr(referrer),
			nullStr(country), nullStr(city), nullStr(region), deviceType, nullStr(screenRes),
			nullStr(browser), nullStr(os), nullStr(language), nullStr(timezone),
			nullStr(utmSource), nullStr(utmMedium), nullStr(utmCampaign), nullStr(utmTerm), nullStr(utmContent),
			chMicros(ts), nullF64(duration), nullF64(visibleDuration), nullF64(engagedDuration), nullI64(scrollDepth),
			nullBool(excluded), nullStr(cerberusVerdictID), nullStr(properties), nullStr(rawPath), uint64(freshVer), uint8(0),
		); err != nil {
			t.Fatalf("chLoadSiteFixture: insert row %d: %v", n, err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("chLoadSiteFixture: rows: %v", err)
	}
	chLoadSiteHolds(t, pg, ch, siteID, uint64(tombstoneVer), uint64(freshVer))

	// A fresh watermark, now, so GetDashboardCH's wait never stalls on test fixtures.
	// now64(6) + 1h, not a bare now64(6): the test calls GetDashboardCH with its OWN
	// time.Now()-at-call-time snapshotAt a few milliseconds (sometimes longer under `go test -v`
	// log buffering) after this watermark is written, and WaitForWatermark only waits
	// watermarkBudget (1s in chBuild) before giving up — a watermark EXACTLY "now" at write time
	// is already stale by the time the comparison runs. The real CDC consumer's watermark is
	// never set this far ahead of itself; this is a test-only convenience so a fixture load never
	// races the 1s wait budget.
	// The fixture is loaded the pre-cut way (WAL-LSN versions and markers), so its watermark is the
	// pre-cut one (internal/cdc/precut), which chClient's PreCutWatermark reads.
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("chLoadSiteFixture: watermark: %v", err)
	}
	return n
}

// chLoadSiteHolds keeps invariant H on both engines for the fixture site (design
// 09-10-2026-phase3-conviction-holds-design.md §3, §6.1): fixtures mark rows with a plain UPDATE, not
// through the Cerberus writers, so the site's holds are first derived from its marks in Postgres —
// the backfill's own statement (SyncSessionHolds), over every marked session and every existing hold
// — and then copied to pulse.conviction_holds the way chLoadSiteFixture copies events: every live
// ClickHouse hold of the site tombstoned at tombstoneVer, the current Postgres set written at
// freshVer. A session with a marked row and an unmarked one is then held on both engines, so every
// equivalence test that loads through here compares the held-set semantics like with like.
func chLoadSiteHolds(t *testing.T, pg *database.Client, ch *sql.DB, siteID string, tombstoneVer, freshVer uint64) {
	t.Helper()
	chLoadSiteHoldsFrom(t, pg, ch, siteID, tombstoneVer, freshVer, `
		SELECT DISTINCT session_id FROM events WHERE site_id = $1 AND cerberus_verdict_id IS NOT NULL
		UNION
		SELECT session_id FROM cerberus_session_holds WHERE site_id = $1`)
}

func chLoadSiteHoldsFrom(t *testing.T, pg *database.Client, ch *sql.DB, siteID string, tombstoneVer, freshVer uint64, sessionsSQL string) {
	t.Helper()
	ctx := context.Background()
	rows, err := pg.DB().QueryContext(ctx, sessionsSQL, siteID)
	if err != nil {
		t.Fatalf("chLoadSiteHolds: list marked sessions: %v", err)
	}
	var sessions []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			t.Fatalf("chLoadSiteHolds: scan: %v", err)
		}
		sessions = append(sessions, sid)
	}
	rows.Close()
	if len(sessions) > 0 {
		syncPreviousHolds(t, pg, siteID, sessions)
	}
	if _, err := ch.ExecContext(ctx, `
		INSERT INTO pulse.conviction_holds (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)
		SELECT site_id, session_id, verdict_id, first_at, last_at, held_since, {ver:UInt64}, 1
		  FROM pulse.conviction_holds FINAL WHERE site_id = {site_id:UUID} AND _deleted = 0`,
		chdriver.Named("site_id", siteID), chdriver.Named("ver", tombstoneVer)); err != nil {
		t.Fatalf("chLoadSiteHolds: tombstone existing holds: %v", err)
	}
	hrows, err := pg.DB().QueryContext(ctx, `
		SELECT session_id, verdict_id::text, first_at, last_at, held_since
		  FROM cerberus_session_holds WHERE site_id = $1`, siteID)
	if err != nil {
		t.Fatalf("chLoadSiteHolds: read postgres holds: %v", err)
	}
	defer hrows.Close()
	for hrows.Next() {
		var sid, vid string
		var first, last, since time.Time
		if err := hrows.Scan(&sid, &vid, &first, &last, &since); err != nil {
			t.Fatalf("chLoadSiteHolds: scan hold: %v", err)
		}
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds
			(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
			siteID, sid, vid, chMicros(first), chMicros(last), chMicros(since), freshVer); err != nil {
			t.Fatalf("chLoadSiteHolds: insert hold: %v", err)
		}
	}
	if err := hrows.Err(); err != nil {
		t.Fatalf("chLoadSiteHolds: holds: %v", err)
	}
}

var chEventColsList = []string{
	"id", "site_id", "session_id", "visitor_id", "event_name", "path", "referrer",
	"country", "city", "region", "device_type", "screen_resolution", "browser", "os", "language", "timezone",
	"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content",
	"timestamp", "duration", "visible_duration", "engaged_duration", "scroll_depth",
	"excluded", "cerberus_verdict_id", "properties", "raw_path",
}

func placeholders(n int) string {
	s := ""
	for i := 0; i < n; i++ {
		if i > 0 {
			s += ", "
		}
		s += "?"
	}
	return s
}

func nullStr(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}
func nullF64(v sql.NullFloat64) any {
	if !v.Valid {
		return nil
	}
	return v.Float64
}
func nullI64(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return int16(v.Int64)
}
func nullBool(v sql.NullBool) any {
	if !v.Valid {
		return nil
	}
	return v.Bool
}

// chBuild runs the ClickHouse dashboard engine for siteID/interval/limit, with the SAME
// window-resolution GetDashboardHandler's buildDashboard would use (mirrors tspInput, this file's
// Postgres twin) — reused directly so a ClickHouse test and its Postgres equivalence sibling
// always compare the identical window.
func chBuild(t *testing.T, cc *chdash.Client, siteID, interval string, limit int, hideUnknown bool) *database.TodayDashboard {
	t.Helper()
	in := tspInput(siteID, interval, limit, hideUnknown)
	dash, err := cc.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetDashboardCH: %v", err)
	}
	return dash
}

// chMicros renders ts as a DateTime64(6) literal in UTC. A time.Time bound to a positional `?`
// reaches ClickHouse without its sub-second part (measured: Postgres 10:00:00.123456 was stored as
// 10:00:00.000000), while the real CDC stream keeps microseconds (every production row checked
// 05-10-2026 had them) — so a fixture with sub-second timestamps compared a truncated mirror.
func chMicros(ts time.Time) string { return ts.UTC().Format("2006-01-02 15:04:05.000000") }
