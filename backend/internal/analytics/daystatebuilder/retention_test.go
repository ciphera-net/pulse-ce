package daystatebuilder_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// Env: TEST_CLICKHOUSE_ADDR — same convention internal/analytics/daystate's own test
// helper uses (daystate_test_helper_test.go), against the SAME `pulse` database: this
// package's retention functions operate on exactly the tables that package's
// ApplySchema creates, and both lanes' suites are safe to share it (every fixture row
// here uses a fresh uuid.New() site id, so nothing here can collide with that
// package's own fixtures).

func chTestDB(t *testing.T) *sql.DB {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping daystatebuilder ClickHouse test")
	}
	db := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{addr},
		Auth: chdriver.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD")},
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("chTestDB: ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, dsEventsSchemaSQLForRetention); err != nil {
		t.Fatalf("chTestDB: events schema: %v", err)
	}
	if err := daystate.ApplySchema(ctx, db); err != nil {
		t.Fatalf("chTestDB: daystate schema: %v", err)
	}
	return db
}

// dsEventsSchemaSQLForRetention is the minimal pulse.events shape PurgeSiteRetention's
// mirror-purge half needs — reproduced (not imported) for the same reason
// daystate_test_helper_test.go's own dsEventsSchemaSQL gives: pulling in internal/cdc
// just for its embedded schema string is the only reason to add that import edge.
const dsEventsSchemaSQLForRetention = `
CREATE TABLE IF NOT EXISTS events
(
    id         UUID,
    site_id    UUID,
    session_id String,
    event_name String,
    path       String,
    timestamp  DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(timestamp)
ORDER BY (site_id, timestamp, id)`

func insertEvent(t *testing.T, db *sql.DB, siteID string, ts time.Time) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO events (id, site_id, session_id, event_name, path, timestamp) VALUES ({id:UUID}, {site_id:UUID}, 's', 'pageview', '/', {ts:DateTime64(6)})`,
		chdriver.Named("id", uuid.New().String()), chdriver.Named("site_id", siteID), chdriver.Named("ts", ts))
	if err != nil {
		t.Fatalf("insertEvent: %v", err)
	}
}

// insertMetaRow inserts a ds_meta (or _settling) row directly — bypassing
// daystate.Builder.BuildChunk entirely, because these tests need to construct SPECIFIC,
// otherwise-impossible-to-reach states (two generations of the same day coexisting,
// a settling-tier day pinned to a chosen hour) that a real build never produces on
// its own.
func insertMetaRow(t *testing.T, db *sql.DB, tier daystate.Tier, siteID, day string, generation uint64, builtAt time.Time) {
	t.Helper()
	table := daystate.TableName("ds_meta", tier)
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO `+table+` (site_id, day, generation, built_lsn, built_commit_time, tz, def_hash, crossing_prev, crossing_next, row_count, built_at)
		VALUES ({site_id:UUID}, {day:Date}, {generation:UInt64}, 1, {built_at:DateTime64(6)}, 'UTC', 'testhash', 0, 0, 0, {built_at:DateTime64(6)})`,
		chdriver.Named("site_id", siteID), chdriver.Named("day", day),
		chdriver.Named("generation", generation), chdriver.Named("built_at", builtAt))
	if err != nil {
		t.Fatalf("insertMetaRow(%s): %v", table, err)
	}
}

func insertTotalRow(t *testing.T, db *sql.DB, tier daystate.Tier, siteID, day string, generation uint64, builtAt time.Time) {
	t.Helper()
	table := daystate.TableName("ds_total", tier)
	extra, extraVal := "", ""
	if tier == daystate.Settling {
		extra, extraVal = ", built_at_part", ", {built_at:DateTime64(6)}"
	}
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO `+table+` (site_id, day, generation, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, scroll_depth_sum, scroll_depth_measured_visits, visible_duration_sum, visible_duration_measured_visits, scroll_25, scroll_50, scroll_75, scroll_100, scroll_sessions, visitors`+extra+`)
		VALUES ({site_id:UUID}, {day:Date}, {generation:UInt64}, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, initializeAggregation('uniqExactState', 'x')`+extraVal+`)`,
		chdriver.Named("site_id", siteID), chdriver.Named("day", day),
		chdriver.Named("generation", generation), chdriver.Named("built_at", builtAt))
	if err != nil {
		t.Fatalf("insertTotalRow(%s): %v", table, err)
	}
}

func eventCount(t *testing.T, db *sql.DB, siteID string) uint64 {
	t.Helper()
	var n uint64
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM events WHERE site_id = {site_id:UUID}`, chdriver.Named("site_id", siteID)).Scan(&n); err != nil {
		t.Fatalf("eventCount: %v", err)
	}
	return n
}

func totalRowCount(t *testing.T, db *sql.DB, tier daystate.Tier, siteID string) uint64 {
	t.Helper()
	table := daystate.TableName("ds_total", tier)
	var n uint64
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM `+table+` WHERE site_id = {site_id:UUID}`, chdriver.Named("site_id", siteID)).Scan(&n); err != nil {
		t.Fatalf("totalRowCount(%s): %v", table, err)
	}
	return n
}

func TestPurgeSiteRetention(t *testing.T) {
	db := chTestDB(t)
	siteID := uuid.New().String()
	now := time.Now().UTC()

	oldDay := now.AddDate(0, 0, -20)
	newDay := now.AddDate(0, 0, -1)
	cutoff := now.AddDate(0, 0, -10) // keep the last 10 days

	insertEvent(t, db, siteID, oldDay)
	insertEvent(t, db, siteID, newDay)
	insertMetaRow(t, db, daystate.Settled, siteID, oldDay.Format("2006-01-02"), 1, oldDay)
	insertMetaRow(t, db, daystate.Settled, siteID, newDay.Format("2006-01-02"), 2, newDay)
	insertTotalRow(t, db, daystate.Settled, siteID, oldDay.Format("2006-01-02"), 1, oldDay)
	insertTotalRow(t, db, daystate.Settled, siteID, newDay.Format("2006-01-02"), 2, newDay)

	if n := eventCount(t, db, siteID); n != 2 {
		t.Fatalf("precondition: events = %d, want 2", n)
	}

	deletedState, err := daystatebuilder.PurgeSiteRetention(context.Background(), db, siteID, cutoff)
	if err != nil {
		t.Fatalf("PurgeSiteRetention: %v", err)
	}
	if deletedState != 2 {
		t.Errorf("deletedState = %d, want 2 (one ds_meta + one ds_total row for the old day)", deletedState)
	}

	// 🔴 Events are NOT this pass's to delete (Phase 4 §4A.11: one deletion path for events,
	// internal/retention). Restoring the old pulse.events DELETE here fails this line.
	if n := eventCount(t, db, siteID); n != 2 {
		t.Errorf("events after the state purge = %d, want 2: the day-state retention pass deleted events, a second deletion path beside internal/retention", n)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 1 {
		t.Errorf("ds_total rows after purge = %d, want 1", n)
	}
}

// TestPurgeSiteRetentionKeepsEverythingAtTheCutoffBoundary pins the EXACT boundary
// convention (the cutoff day's own midnight is KEPT, anything strictly before it is
// deleted) — a mutation that flipped either comparison to <= would delete one extra
// day of every site's mirror AND state on every retention run. The mirror purge
// compares `timestamp` against the cutoff day's own MIDNIGHT (PurgeSiteRetention
// truncates it before binding {cutoff:DateTime64(6)}), so the event here is inserted at
// exactly that midnight instant — not merely "the same calendar day" — to actually
// land on the compared value rather than somewhere later in that day that both a
// correct `<` and a buggy `<=` would equally keep.
func TestPurgeSiteRetentionKeepsEverythingAtTheCutoffBoundary(t *testing.T) {
	db := chTestDB(t)
	siteID := uuid.New().String()
	now := time.Now().UTC()
	cutoffDay := now.AddDate(0, 0, -10)
	cutoffMidnight := time.Date(cutoffDay.Year(), cutoffDay.Month(), cutoffDay.Day(), 0, 0, 0, 0, time.UTC)

	insertEvent(t, db, siteID, cutoffMidnight) // exactly on the compared boundary value
	insertMetaRow(t, db, daystate.Settled, siteID, cutoffDay.Format("2006-01-02"), 1, now)
	insertTotalRow(t, db, daystate.Settled, siteID, cutoffDay.Format("2006-01-02"), 1, now)

	if _, err := daystatebuilder.PurgeSiteRetention(context.Background(), db, siteID, cutoffDay); err != nil {
		t.Fatalf("PurgeSiteRetention: %v", err)
	}
	if n := eventCount(t, db, siteID); n != 1 {
		t.Fatalf("the state purge deleted an event; events are internal/retention's alone (n=%d)", n)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 1 {
		t.Fatalf("ds_total row for the cutoff day itself was deleted; want it kept (n=%d)", n)
	}
}

func TestGCSupersededGenerations(t *testing.T) {
	db := chTestDB(t)
	siteID := uuid.New().String()
	day := time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02")

	// Two generations of the same (site, day): gen1 is superseded, gen2 is current.
	insertTotalRow(t, db, daystate.Settled, siteID, day, 1, time.Now())
	insertTotalRow(t, db, daystate.Settled, siteID, day, 2, time.Now())
	insertMetaRow(t, db, daystate.Settled, siteID, day, 2, time.Now()) // only gen2 is the live pointer

	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 2 {
		t.Fatalf("precondition: ds_total rows = %d, want 2 (both generations present)", n)
	}

	// grace=0: gen2's own ds_meta row above was inserted with built_at=now, which the real
	// GCSupersededGenerations's production grace window would treat as too recent to touch —
	// this test is about the (site_id, day, generation) matching, not the grace window (that
	// has its own tests below).
	if _, err := daystatebuilder.GCSupersededGenerationsWithGrace(context.Background(), db, 0); err != nil {
		t.Fatalf("GCSupersededGenerations: %v", err)
	}

	var gotGen uint64
	if err := db.QueryRowContext(context.Background(),
		`SELECT generation FROM ds_total WHERE site_id = {site_id:UUID}`, chdriver.Named("site_id", siteID)).Scan(&gotGen); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if gotGen != 2 {
		t.Fatalf("surviving generation = %d, want 2 (gen1 should have been GC'd)", gotGen)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 1 {
		t.Fatalf("ds_total rows after GC = %d, want 1", n)
	}
}

// TestGCSupersededGenerationsLeavesOtherSitesAlone is a mutation guard for the WHERE
// clause's scope: GCSupersededGenerations runs over the WHOLE table (by design — it is
// the "daily lightweight DELETE", not a per-site call), so a bug that over-matched
// (e.g. comparing only `generation`, dropping the (site_id, day) part of the tuple)
// would delete a DIFFERENT site's current generation whenever generation numbers happen
// to collide in ordering. This proves a second site's single, current generation
// survives a GC pass that is simultaneously cleaning up the first site's superseded one.
func TestGCSupersededGenerationsLeavesOtherSitesAlone(t *testing.T) {
	db := chTestDB(t)
	siteA, siteB := uuid.New().String(), uuid.New().String()
	day := time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02")

	insertTotalRow(t, db, daystate.Settled, siteA, day, 1, time.Now())
	insertTotalRow(t, db, daystate.Settled, siteA, day, 2, time.Now())
	insertMetaRow(t, db, daystate.Settled, siteA, day, 2, time.Now())

	insertTotalRow(t, db, daystate.Settled, siteB, day, 1, time.Now())
	insertMetaRow(t, db, daystate.Settled, siteB, day, 1, time.Now())

	if _, err := daystatebuilder.GCSupersededGenerationsWithGrace(context.Background(), db, 0); err != nil {
		t.Fatalf("GCSupersededGenerations: %v", err)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteB); n != 1 {
		t.Fatalf("siteB's own current (and only) generation was removed; ds_total rows = %d, want 1", n)
	}
}

// TestGCSupersededGenerationsGraceWindowProtectsAPinnedRead is the review-finding regression
// test: a request pins (day, generation) once, before its first merge query (chdash.
// GetDashboardDaystate's own doc comment), and every merge statement trusts that pin for the
// rest of the request. Before this fix, GCSupersededGenerations could delete the EXACT
// generation a concurrent request had already pinned the moment a rebuild made it superseded —
// turning that request's remaining merge queries' INNER JOIN into a silent, legitimate-looking
// all-zero result (merge.go's pinnedGenerations). Simulates the race directly: gen1 is pinned
// (as a request already in flight would have it), gen2 supersedes it and its own ds_meta row is
// freshly built (built_at=now, standing in for "a rebuild just landed"). The PRODUCTION call
// (GCSupersededGenerations, the real grace window) must leave gen1's row alone — the in-flight
// request's pin is still servable. Only once gen2 is old enough (simulated here with grace=0,
// standing in for "time has passed") does gen1 finally get swept.
//
// MUTATION CHECK: reverting to the old ungated DELETE (NOT IN ds_meta FINAL, no age condition)
// deletes gen1 on the FIRST call, failing the "still there" assertion.
func TestGCSupersededGenerationsGraceWindowProtectsAPinnedRead(t *testing.T) {
	db := chTestDB(t)
	siteID := uuid.New().String()
	day := time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02")

	// gen1: built a while ago, and (the point of this test) a request has ALREADY pinned it.
	insertTotalRow(t, db, daystate.Settled, siteID, day, 1, time.Now().Add(-time.Hour))
	insertMetaRow(t, db, daystate.Settled, siteID, day, 1, time.Now().Add(-time.Hour))

	// gen2: a rebuild just landed, superseding gen1 — its ds_meta row's built_at is "now".
	insertTotalRow(t, db, daystate.Settled, siteID, day, 2, time.Now())
	insertMetaRow(t, db, daystate.Settled, siteID, day, 2, time.Now())

	if _, err := daystatebuilder.GCSupersededGenerations(context.Background(), db); err != nil {
		t.Fatalf("GCSupersededGenerations (production grace): %v", err)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 2 {
		t.Fatalf("ds_total rows after GC with a FRESH current generation = %d, want 2 (gen1 must survive — a request may still be pinning it)", n)
	}
	var stillThere uint64
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM ds_total WHERE site_id = {site_id:UUID} AND generation = 1`,
		chdriver.Named("site_id", siteID)).Scan(&stillThere); err != nil {
		t.Fatalf("read back gen1: %v", err)
	}
	if stillThere != 1 {
		t.Fatalf("gen1's own row specifically = %d, want 1 (still readable by a request pinned to it)", stillThere)
	}

	// Time passes (simulated: grace=0, standing in for "gen2 is now old enough") — gen1 is
	// finally eligible and gets swept, proving the window delays cleanup rather than disabling
	// it.
	if _, err := daystatebuilder.GCSupersededGenerationsWithGrace(context.Background(), db, 0); err != nil {
		t.Fatalf("GCSupersededGenerationsWithGrace(0): %v", err)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 1 {
		t.Fatalf("ds_total rows after the grace window elapsed = %d, want 1 (gen1 finally swept)", n)
	}
}

func TestGCSettlingPartitions(t *testing.T) {
	db := chTestDB(t)
	siteID := uuid.New().String()
	// Fixed hours that no other test writes (GCSettlingPartitions reads no clock). Wall-clock
	// hours made this test depend on the time of day: the package's tests share one ClickHouse
	// database, and when another test's CURRENT row fell in the same clock hour as deadHour,
	// that partition was legitimately live and kept — "surviving generation = 1" on CI at
	// 00:17 UTC 10-10-2026, and "nothing dropped" when run alone locally at 00:21.
	day := "2003-03-03"
	liveHour := time.Date(2003, 3, 3, 6, 0, 0, 0, time.UTC)
	deadHour := liveHour.Add(-3 * time.Hour)
	// The package's tests share one database: leave no 2003 partition behind, or a later test
	// reading "the newest part of the table" finds this one (CI 2600).
	t.Cleanup(func() {
		for _, table := range []string{"ds_meta_settling", "ds_total_settling"} {
			for _, h := range []time.Time{liveHour, deadHour} {
				_, _ = db.ExecContext(context.Background(),
					fmt.Sprintf("ALTER TABLE %s DROP PARTITION '%s'", table, h.Format("2006-01-02 15:04:05")))
			}
		}
	})

	// A superseded generation built 3 hours ago (dead partition)...
	insertMetaRow(t, db, daystate.Settling, siteID, day, 1, deadHour)
	insertTotalRow(t, db, daystate.Settling, siteID, day, 1, deadHour)
	// ...superseded by a rebuild this hour (live partition, the one ds_meta_settling's
	// FINAL pointer actually names).
	insertMetaRow(t, db, daystate.Settling, siteID, day, 2, liveHour)
	insertTotalRow(t, db, daystate.Settling, siteID, day, 2, liveHour)

	if n := totalRowCount(t, db, daystate.Settling, siteID); n != 2 {
		t.Fatalf("precondition: ds_total_settling rows = %d, want 2", n)
	}

	dropped, err := daystatebuilder.GCSettlingPartitions(context.Background(), db)
	if err != nil {
		t.Fatalf("GCSettlingPartitions: %v", err)
	}
	if dropped == 0 {
		t.Fatal("expected at least one partition dropped (the dead hour's, across ds_meta_settling and ds_total_settling)")
	}

	var gotGen uint64
	if err := db.QueryRowContext(context.Background(),
		`SELECT generation FROM ds_total_settling WHERE site_id = {site_id:UUID}`, chdriver.Named("site_id", siteID)).Scan(&gotGen); err != nil {
		t.Fatalf("read back ds_total_settling: %v", err)
	}
	if gotGen != 2 {
		t.Fatalf("surviving ds_total_settling generation = %d, want 2 (the live hour's)", gotGen)
	}

	var metaCount uint64
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM ds_meta_settling WHERE site_id = {site_id:UUID}`, chdriver.Named("site_id", siteID)).Scan(&metaCount); err != nil {
		t.Fatalf("read back ds_meta_settling: %v", err)
	}
	if metaCount != 1 {
		t.Fatalf("ds_meta_settling rows for this site after GC = %d, want 1 (the dead hour's physical row dropped with its partition)", metaCount)
	}
}

// TestPartitionIDForMatchesSystemParts is the format-pinning test lock.go/retention.go's
// own doc comments both point at: proves partitionIDFor's string rendering is BYTE
// IDENTICAL to what ClickHouse's own system.parts.partition column reports for this
// schema's PARTITION BY toStartOfHour(<col>) tables, on the server this build actually
// targets. If a future ClickHouse version changes this rendering, THIS test fails first
// — never GCSettlingPartitions silently dropping nothing (or the wrong thing).
func TestPartitionIDForMatchesSystemParts(t *testing.T) {
	db := chTestDB(t)
	siteID := uuid.New().String()
	builtAt := time.Now().UTC().Truncate(time.Hour).Add(17 * time.Minute) // not itself on the hour

	insertTotalRow(t, db, daystate.Settling, siteID, time.Now().UTC().Format("2006-01-02"), 1, builtAt)

	// The part holding THIS test's row (its _part), not "the newest part of the table": the
	// package's tests share one database, and another test's part can be the newest (CI 2600).
	var partition string
	if err := db.QueryRowContext(context.Background(), `
		SELECT partition FROM system.parts
		WHERE database = currentDatabase() AND table = 'ds_total_settling' AND active
		  AND name IN (SELECT _part FROM ds_total_settling WHERE site_id = {site_id:UUID})`,
		chdriver.Named("site_id", siteID)).Scan(&partition); err != nil {
		t.Fatalf("read system.parts: %v", err)
	}

	want := builtAt.Truncate(time.Hour).Format("2006-01-02 15:04:05")
	if partition != want {
		t.Fatalf("system.parts.partition = %q, want %q (partitionIDFor's own format) — ClickHouse's rendering changed; update partitionIDFor", partition, want)
	}
}
