package database_test

// Migration 234 drops two of the three retired dashboard rollups, dimension_daily and
// dashboard_hourly (dashboard_daily, the third, went later: migration 242). Each table is the REFERENCING
// side of a foreign key to sites, so each DROP needs an ACCESS EXCLUSIVE lock on sites — the shape
// that held sites for 103 s on 06-10-2026. The file's lock_timeout is what keeps a busy sites
// table from queueing every request behind the migration; this proves it, that the rollback file
// recreates the definitions production had, and that 234 itself does not drop dashboard_daily.

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

var migration234Tables = []string{"dimension_daily", "dashboard_hourly"}

// migration234SQL reads the real file with its `SET LOCAL lock_timeout = '5s'` forced down to 1s,
// as migration229SQL does, so the contention case fails fast.
func migration234SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/234_drop_dimension_daily_and_dashboard_hourly.sql")
	if err != nil {
		t.Fatalf("read migration 234: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 234: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "DROP TABLE") {
		t.Fatalf("migration 234: the lock_timeout must be set before the first DROP")
	}
	if strings.Contains(s, "DROP TABLE IF EXISTS dashboard_daily") {
		t.Fatalf("migration 234 drops dashboard_daily, which the traffic watcher still read when it shipped (migration 242 drops it)")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

func TestMigration234GivesUpOnABusySitesTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	exists := func(table string) bool {
		t.Helper()
		var reg *string
		if err := c.DB().QueryRow(`SELECT to_regclass($1)::text`, table).Scan(&reg); err != nil {
			t.Fatalf("to_regclass(%s): %v", table, err)
		}
		return reg != nil
	}
	present := func() []string {
		t.Helper()
		var out []string
		for _, table := range migration234Tables {
			if exists(table) {
				out = append(out, table)
			}
		}
		return out
	}
	// CI's database has run every migration, so the tables are already gone: recreate them with
	// the rollback file (in a transaction of its own: its SET LOCAL needs one), and drop them again
	// whatever happens below — the reset classification test reads the schema and expects them
	// absent.
	t.Cleanup(func() {
		for _, table := range migration234Tables {
			_, _ = c.DB().Exec(`DROP TABLE IF EXISTS ` + table)
		}
	})
	rollback, err := os.ReadFile("../../migrations/rollback/234_rollback_drop_dimension_daily_and_dashboard_hourly.sql")
	if err != nil {
		t.Fatalf("read rollback 234: %v", err)
	}
	rtx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtx.ExecContext(ctx, string(rollback)); err != nil {
		_ = rtx.Rollback()
		t.Fatalf("rollback 234: %v", err)
	}
	if err := rtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := present(); len(got) != len(migration234Tables) {
		t.Fatalf("after the rollback: %v exist, want all of %v", got, migration234Tables)
	}

	// The rollback recreates production's definitions (read on the standby 11-10-2026), listed in
	// BYTE order. The database collates en_US.utf8, which would interleave the lowercase column rows
	// with the uppercase constraint and index rows; the UNION's column happens to resolve to "C"
	// (column_name is a domain over `name`, whose collation is C, and a non-default collation wins
	// the derivation over the default), and the explicit COLLATE "C" pins that instead of relying on it.
	defs := func(table string) []string {
		t.Helper()
		var out []string
		rows, err := c.DB().Query(`
			SELECT def FROM (
				SELECT column_name || ' ' || data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '')
				  FROM information_schema.columns WHERE table_name = $1
				UNION ALL SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = $1::regclass
				UNION ALL SELECT indexdef FROM pg_indexes WHERE tablename = $1 AND indexname NOT LIKE '%_pkey'
			) d(def)
			ORDER BY def COLLATE "C"`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	want := map[string][]string{
		"dimension_daily": {
			"CREATE INDEX idx_dimension_daily_site_dim_date ON public.dimension_daily USING btree (site_id, dimension, date)",
			"CREATE INDEX idx_dimension_daily_site_dim_value_date ON public.dimension_daily USING btree (site_id, dimension, value, date) WHERE (dimension = ANY (ARRAY['page'::text, 'entry_page'::text, 'exit_page'::text]))",
			"FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
			"PRIMARY KEY (site_id, date, dimension, parent, value)",
			"bounce_visits bigint NO 0", "computed_at timestamp with time zone NO now()", "date date NO ",
			"dimension text NO ", "duration_measured_visits bigint NO 0", "duration_sum double precision NO 0",
			"page_time_count bigint YES ", "page_time_sum double precision YES ", "pageviews bigint NO 0",
			"parent text NO ''::text", "scroll_depth_count bigint YES ", "scroll_depth_sum double precision YES ",
			"site_id uuid NO ", "value text NO ", "visitors_day bigint NO 0", "visitors_hll USER-DEFINED YES ",
			"visits bigint NO 0",
		},
		"dashboard_hourly": {
			"FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
			"PRIMARY KEY (site_id, date, hour)",
			"bounce_visits bigint NO 0", "computed_at timestamp with time zone NO now()", "date date NO ",
			"duration_measured_visits bigint NO 0", "duration_sum double precision NO 0", "hour smallint NO ",
			"pageviews bigint NO 0", "scroll_count bigint YES ", "scroll_sum double precision YES ", "site_id uuid NO ",
			"visible_count bigint YES ", "visible_sum double precision YES ", "visitors bigint NO 0", "visits bigint NO 0",
		},
	}
	for _, table := range migration234Tables {
		if got := defs(table); !reflect.DeepEqual(got, want[table]) {
			t.Errorf("rollback %s definition:\n got  %q\n want %q", table, got, want[table])
		}
	}
	if _, err := c.DB().Exec(`INSERT INTO dimension_daily (site_id, date, dimension, value) VALUES ($1, '2026-10-01', 'page', '/')`, site.ID); err != nil {
		t.Fatalf("seed dimension_daily: %v", err)
	}

	// A reader holds sites (ACCESS SHARE, what any open transaction that read a site holds): the
	// migration waits its lock_timeout for the ACCESS EXCLUSIVE lock and gives up, dropping nothing.
	reader, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }() // before the cleanup's DROPs, which would wait on it
	if _, err := reader.ExecContext(ctx, `SELECT count(*) FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	sqlText := migration234SQL(t)
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 234 behind a reader of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if got := present(); len(got) != len(migration234Tables) {
		t.Fatalf("after the timed-out migration: %v exist, want all of %v (nothing dropped)", got, migration234Tables)
	}
	_ = reader.Rollback()

	// Uncontended, it drops the two tables.
	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 234: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := present(); len(got) != 0 {
		t.Errorf("after migration 234: %v still exist", got)
	}
}
