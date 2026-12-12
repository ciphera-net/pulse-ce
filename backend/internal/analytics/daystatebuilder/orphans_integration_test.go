package daystatebuilder_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// ══════════════════════════════════════════════════════════════════════════════════
// The orphan-site collector (orphans.go) on a real ClickHouse and a real Postgres.
//
// 🔴 Every test here runs in its OWN ClickHouse database (orphanTestCH), never `pulse`. The pass
// deletes the state of every site its Postgres does not know, and the shared `pulse` database
// holds ds_* rows for site ids that exist in no Postgres at all (retention_test.go and
// gc_integration_test.go insert them with uuid.New(); locally, other checkouts' tests write there
// too). Against `pulse` one pass would delete them all, mid-test.
// ══════════════════════════════════════════════════════════════════════════════════

// orphanTestCH opens a fresh ClickHouse database holding exactly daystate's schema and drops it
// when the test ends. Needs a ClickHouse user that may CREATE/DROP DATABASE (CI's `cdc`).
func orphanTestCH(t *testing.T) *sql.DB {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping daystatebuilder ClickHouse test")
	}
	user, pass := os.Getenv("CLICKHOUSE_USERNAME"), os.Getenv("CLICKHOUSE_PASSWORD")
	ctx := context.Background()
	admin := chdriver.OpenDB(&chdriver.Options{Addr: []string{addr}, Auth: chdriver.Auth{Database: "default", Username: user, Password: pass}})
	name := "daystate_orphans_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("orphanTestCH: create database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" SYNC")
		_ = admin.Close()
	})
	db := chdriver.OpenDB(&chdriver.Options{Addr: []string{addr}, Auth: chdriver.Auth{Database: name, Username: user, Password: pass}})
	t.Cleanup(func() { _ = db.Close() })
	if err := daystate.ApplySchema(ctx, db); err != nil {
		t.Fatalf("orphanTestCH: daystate schema: %v", err)
	}
	return db
}

// seedEveryTable inserts one row for siteID into every table in daystate.PhysicalTables() —
// only site_id is named, every other column takes its type's default, so the list of tables
// is the registry's and nothing here has to change when a table is added to it.
func seedEveryTable(t *testing.T, ch *sql.DB, siteIDs ...string) {
	t.Helper()
	for _, table := range daystate.PhysicalTables() {
		for _, id := range siteIDs {
			if _, err := ch.ExecContext(context.Background(),
				"INSERT INTO "+table+" (site_id) VALUES ({site_id:UUID})", chdriver.Named("site_id", id)); err != nil {
				t.Fatalf("seed %s: %v", table, err)
			}
		}
	}
}

// physicalRows counts siteID's rows in table INCLUDING rows a lightweight delete has only masked
// (apply_deleted_mask = 0): an erasure must reach the parts on disk, not just hide the rows.
func physicalRows(t *testing.T, ch *sql.DB, table, siteID string) uint64 {
	t.Helper()
	var n uint64
	if err := ch.QueryRowContext(context.Background(),
		"SELECT count() FROM "+table+" WHERE site_id = {site_id:UUID} SETTINGS apply_deleted_mask = 0",
		chdriver.Named("site_id", siteID)).Scan(&n); err != nil {
		t.Fatalf("physicalRows(%s): %v", table, err)
	}
	return n
}

// assertRows fails unless siteID holds exactly want physical rows in every registered table.
func assertRows(t *testing.T, ch *sql.DB, label, siteID string, want uint64) {
	t.Helper()
	for _, table := range daystate.PhysicalTables() {
		if n := physicalRows(t, ch, table, siteID); n != want {
			t.Errorf("%s site: %s holds %d rows on disk, want %d", label, table, n, want)
		}
	}
}

func softDeleteSite(t *testing.T, pg *sql.DB, siteID string) {
	t.Helper()
	if _, err := pg.Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, siteID); err != nil {
		t.Fatalf("soft-delete site: %v", err)
	}
}

func hardDeleteSite(t *testing.T, pg *sql.DB, siteID string) {
	t.Helper()
	if _, err := pg.Exec(`DELETE FROM sites WHERE id = $1`, siteID); err != nil {
		t.Fatalf("hard-delete site: %v", err)
	}
}

func orphanFailures() float64 {
	var sum float64
	for _, s := range []string{"clickhouse", "postgres", "guard"} {
		sum += testutil.ToFloat64(daystatebuilder.OrphanGCFailures.WithLabelValues(s))
	}
	return sum
}

// TestOrphanPassRemovesOnlyHardDeletedSites: after one pass, a site deleted from Postgres has no
// row left on disk in any state table, either tier, ds_dirty included; a live site and a
// soft-deleted one (restorable, so its dashboard must survive) keep every row. A second pass finds
// nothing. The scratch database's tables are first checked against the registry, so this test
// covers exactly the tables the server created.
//
// Mutation checks: an `AND deleted_at IS NULL` in existingSiteIDs deletes the soft-deleted site; a
// lightweight `DELETE FROM` in place of the ALTER … DELETE leaves the rows on disk (masked);
// iterating dataLogicalTables instead of daystate.PhysicalTables() leaves ds_meta and ds_dirty.
func TestOrphanPassRemovesOnlyHardDeletedSites(t *testing.T) {
	pg := pgTestDB(t)
	ch := orphanTestCH(t)
	ctx := context.Background()

	var created []string
	rows, err := ch.QueryContext(ctx, `SELECT name FROM system.tables WHERE database = currentDatabase() ORDER BY name`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		created = append(created, n)
	}
	_ = rows.Close()
	registered := daystate.PhysicalTables()
	sort.Strings(registered)
	if strings.Join(created, ",") != strings.Join(registered, ",") {
		t.Fatalf("ApplySchema created %v, the registry lists %v", created, registered)
	}

	live := insertTestSite(t, pg)
	soft := insertTestSite(t, pg)
	gone := insertTestSite(t, pg)
	seedEveryTable(t, ch, live, soft, gone)
	softDeleteSite(t, pg, soft)
	hardDeleteSite(t, pg, gone)

	sitesBefore := testutil.ToFloat64(daystatebuilder.OrphanSitesDeleted)
	rowsBefore := testutil.ToFloat64(daystatebuilder.RetentionDeletedRows.WithLabelValues("orphan"))
	failuresBefore := orphanFailures()

	res, err := daystatebuilder.DeleteOrphanSites(ctx, ch, pg)
	if err != nil {
		t.Fatalf("DeleteOrphanSites: %v", err)
	}
	tables := uint64(len(daystate.PhysicalTables()))
	if res.Sites != 3 || res.Orphans != 1 || res.Deleted != 1 || res.Rows != tables {
		t.Fatalf("pass = %+v, want 3 sites, 1 orphan, 1 deleted, %d rows (one per table)", res, tables)
	}
	assertRows(t, ch, "hard-deleted", gone, 0)
	assertRows(t, ch, "live", live, 1)
	assertRows(t, ch, "soft-deleted", soft, 1)

	if d := testutil.ToFloat64(daystatebuilder.OrphanSitesDeleted) - sitesBefore; d != 1 {
		t.Errorf("pulse_daystate_orphan_sites_deleted_total moved by %v, want 1", d)
	}
	if d := testutil.ToFloat64(daystatebuilder.RetentionDeletedRows.WithLabelValues("orphan")) - rowsBefore; d != float64(tables) {
		t.Errorf(`pulse_daystate_retention_deleted_rows_total{kind="orphan"} moved by %v, want %d`, d, tables)
	}
	if d := orphanFailures() - failuresBefore; d != 0 {
		t.Errorf("orphan failures moved by %v on a clean pass", d)
	}

	again, err := daystatebuilder.DeleteOrphanSites(ctx, ch, pg)
	if err != nil || again.Orphans != 0 || again.Rows != 0 {
		t.Fatalf("second pass = %+v, %v; want no orphans, nothing deleted", again, err)
	}
}

// TestOrphanPassRefusesWhenPostgresKnowsNoneOfTheSites: a Postgres read that knows none of the
// sites the state tables hold — here a Postgres whose `sites` table is EMPTY (an outage that
// returned nothing, a DATABASE_URL naming the wrong database), while ClickHouse holds a live site
// and a deleted one — deletes nothing, counts a guard failure and returns an error. Against the
// real Postgres the same state then loses only the deleted site. One unknown site on its own is
// still deleted: the guard needs two or more.
//
// Mutation checks: removing the guard (or making it `len(chSites) >= 3`) deletes the live site in
// the first half; making it `>= 1` refuses the lone deleted site in the last half.
func TestOrphanPassRefusesWhenPostgresKnowsNoneOfTheSites(t *testing.T) {
	pg := pgTestDB(t)
	ch := orphanTestCH(t)
	ctx := context.Background()

	live := insertTestSite(t, pg)
	gone := insertTestSite(t, pg)
	seedEveryTable(t, ch, live, gone)
	hardDeleteSite(t, pg, gone)

	empty := emptySitesPG(t)
	guardBefore := testutil.ToFloat64(daystatebuilder.OrphanGCFailures.WithLabelValues("guard"))
	res, err := daystatebuilder.DeleteOrphanSites(ctx, ch, empty)
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("pass against a Postgres with no sites = %+v, %v; want a refusal", res, err)
	}
	if d := testutil.ToFloat64(daystatebuilder.OrphanGCFailures.WithLabelValues("guard")) - guardBefore; d != 1 {
		t.Errorf(`orphan failures{stage="guard"} moved by %v, want 1`, d)
	}
	assertRows(t, ch, "live (refused pass)", live, 1)
	assertRows(t, ch, "deleted (refused pass)", gone, 1)

	if _, err := daystatebuilder.DeleteOrphanSites(ctx, ch, pg); err != nil {
		t.Fatalf("pass against the real Postgres: %v", err)
	}
	assertRows(t, ch, "live", live, 1)
	assertRows(t, ch, "deleted", gone, 0)

	// The threshold: a lone unknown site is a deleted site, not a wrong database.
	lone := orphanTestCH(t)
	alone := uuid.New().String()
	seedEveryTable(t, lone, alone)
	res, err = daystatebuilder.DeleteOrphanSites(ctx, lone, pg)
	if err != nil || res.Deleted != 1 {
		t.Fatalf("one unknown site alone: %+v, %v; want it deleted", res, err)
	}
	assertRows(t, lone, "lone deleted", alone, 0)
}

// emptySitesPG returns a Postgres handle whose `sites` resolves to an empty table: a scratch schema
// first on the search_path, dropped when the test ends.
func emptySitesPG(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	admin := pgTestDB(t)
	schema := "daystate_orphans_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	if _, err := admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s; CREATE TABLE %s.sites (id uuid PRIMARY KEY)`, schema, schema)); err != nil {
		t.Fatalf("emptySitesPG: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := sql.Open("postgres", dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatalf("emptySitesPG: open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sites`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("emptySitesPG: sites = %d, %v; want an empty table", n, err)
	}
	return db
}

// TestOrphanPassFailuresAreCountedAndRetried: ClickHouse unreachable, Postgres unreachable, and
// every deletion refused by ClickHouse (a read-only session: the listing works, each ALTER fails)
// are each counted under their stage, returned as an error and delete nothing; the next pass with
// both databases healthy removes the deleted site. Nothing is remembered between passes, so there
// is nothing a failure could leave "done".
//
// Mutation checks: dropping the OrphanGCFailures increment on a failed deletion (or `continue`
// without recording the error) passes the read-only half silently; returning nil from the
// listing failure hides the unreachable-ClickHouse half.
func TestOrphanPassFailuresAreCountedAndRetried(t *testing.T) {
	pg := pgTestDB(t)
	ch := orphanTestCH(t)
	ctx := context.Background()
	live := insertTestSite(t, pg)
	gone := insertTestSite(t, pg)
	seedEveryTable(t, ch, live, gone)
	hardDeleteSite(t, pg, gone)

	stage := func(s string) float64 {
		return testutil.ToFloat64(daystatebuilder.OrphanGCFailures.WithLabelValues(s))
	}

	down := chdriver.OpenDB(&chdriver.Options{Addr: []string{"127.0.0.1:1"}, DialTimeout: time.Second})
	t.Cleanup(func() { _ = down.Close() })
	before := stage("clickhouse")
	if _, err := daystatebuilder.DeleteOrphanSites(ctx, down, pg); err == nil {
		t.Fatal("pass with ClickHouse unreachable returned no error")
	}
	if d := stage("clickhouse") - before; d != 1 {
		t.Errorf(`failures{stage="clickhouse"} moved by %v with ClickHouse unreachable, want 1`, d)
	}

	pgDown, err := sql.Open("postgres", "postgres://pulse:x@127.0.0.1:1/pulse?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("open unreachable postgres: %v", err)
	}
	t.Cleanup(func() { _ = pgDown.Close() })
	before = stage("postgres")
	if _, err := daystatebuilder.DeleteOrphanSites(ctx, ch, pgDown); err == nil {
		t.Fatal("pass with Postgres unreachable returned no error")
	}
	if d := stage("postgres") - before; d != 1 {
		t.Errorf(`failures{stage="postgres"} moved by %v with Postgres unreachable, want 1`, d)
	}
	assertRows(t, ch, "deleted (after the unreachable passes)", gone, 1)

	readOnly := chdriver.OpenDB(&chdriver.Options{
		Addr:     []string{os.Getenv("TEST_CLICKHOUSE_ADDR")},
		Auth:     chdriver.Auth{Database: currentDatabase(t, ch), Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD")},
		Settings: chdriver.Settings{"readonly": 2},
	})
	t.Cleanup(func() { _ = readOnly.Close() })
	before = stage("clickhouse")
	res, err := daystatebuilder.DeleteOrphanSites(ctx, readOnly, pg)
	if err == nil || res.Orphans != 1 || res.Deleted != 0 {
		t.Fatalf("pass whose deletions all fail = %+v, %v; want an error, 1 orphan, 0 deleted", res, err)
	}
	if d := stage("clickhouse") - before; d != float64(len(daystate.PhysicalTables())) {
		t.Errorf(`failures{stage="clickhouse"} moved by %v with every deletion refused, want %d (one per table)`, d, len(daystate.PhysicalTables()))
	}
	assertRows(t, ch, "deleted (after the refused deletions)", gone, 1)

	res, err = daystatebuilder.DeleteOrphanSites(ctx, ch, pg)
	if err != nil || res.Deleted != 1 {
		t.Fatalf("healthy pass after the failures = %+v, %v; want the deleted site removed", res, err)
	}
	assertRows(t, ch, "deleted (healthy pass)", gone, 0)
	assertRows(t, ch, "live", live, 1)
}

func currentDatabase(t *testing.T, ch *sql.DB) string {
	t.Helper()
	var name string
	if err := ch.QueryRowContext(context.Background(), `SELECT currentDatabase()`).Scan(&name); err != nil {
		t.Fatalf("currentDatabase: %v", err)
	}
	return name
}

// TestGCPassRunsTheOrphanPassOnlyWhenEnabled: the collector pass removes a deleted site's state
// when Config.OrphanGCEnabled is set (Load's default) and leaves it alone when it is not (the
// zero value every hand-built Config in these tests has, so no other GCPass test can delete the
// shared database's rows).
//
// Mutation checks: ignoring the flag in GCPass (always or never running DeleteOrphanSites).
func TestGCPassRunsTheOrphanPassOnlyWhenEnabled(t *testing.T) {
	pg := pgTestDB(t)
	ch := orphanTestCH(t)
	ctx := context.Background()
	live := insertTestSite(t, pg)
	gone := insertTestSite(t, pg)
	seedEveryTable(t, ch, live, gone)
	hardDeleteSite(t, pg, gone)

	loop := &daystatebuilder.Loop{
		// RehomeAge so long that the seeded 1970 build times are never due for a rebuild (that
		// would need pulse.events, which this scratch database does not have).
		Cfg:     &daystatebuilder.Config{RehomeAge: 1_000_000 * time.Hour, GCInterval: time.Minute},
		CH:      ch,
		PG:      pg,
		Builder: daystate.NewBuilder(ch),
		Ready:   daystatebuilder.NewReadinessState(),
	}
	loop.GCPass(ctx, nil)
	assertRows(t, ch, "deleted (orphan pass off)", gone, 1)

	loop.Cfg.OrphanGCEnabled = true
	loop.GCPass(ctx, nil)
	assertRows(t, ch, "deleted (orphan pass on)", gone, 0)
	assertRows(t, ch, "live", live, 1)
}
