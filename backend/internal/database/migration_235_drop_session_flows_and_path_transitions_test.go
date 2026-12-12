package database_test

// Migration 235 drops the retired Postgres Journeys tables, session_flows and path_transitions
// (journey_day_state, the producer's completion record, stays). Each table is the REFERENCING side
// of a foreign key to sites, so each DROP needs an ACCESS EXCLUSIVE lock on sites — the shape that
// held sites for 103 s on 06-10-2026. The file's lock_timeout is what keeps a busy sites table from
// queueing every request behind the migration; this proves it, that the rollback file recreates
// the definitions production had, and that journey_day_state is left alone.

import (
	"context"
	"errors"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

var migration235Tables = []string{"session_flows", "path_transitions"}

// migration235SQL reads the real file with each `SET LOCAL lock_timeout = '5s'` forced down to 1s,
// as migration234SQL does, so the contention case fails fast. There is one before EACH drop.
func migration235SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/235_drop_session_flows_and_path_transitions.sql")
	if err != nil {
		t.Fatalf("read migration 235: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != len(migration235Tables) {
		t.Fatalf("migration 235: expected one %q per dropped table (%d), found %d", want, len(migration235Tables), n)
	}
	for _, table := range migration235Tables {
		drop := "DROP TABLE IF EXISTS " + table + ";"
		i := strings.Index(s, drop)
		if i < 0 {
			t.Fatalf("migration 235: no %q", drop)
		}
		if strings.LastIndex(s[:i], want) < 0 || strings.LastIndex(s[:i], want) < strings.LastIndex(s[:i], "DROP TABLE") {
			t.Fatalf("migration 235: %q is not preceded by its own lock_timeout", drop)
		}
	}
	if strings.Contains(s, "DROP TABLE IF EXISTS journey_day_state") {
		t.Fatalf("migration 235 drops journey_day_state, the producer's completion record")
	}
	return strings.ReplaceAll(s, want, "SET LOCAL lock_timeout = '1s';")
}

func TestMigration235GivesUpOnABusySitesTable(t *testing.T) {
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
		for _, table := range migration235Tables {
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
		for _, table := range migration235Tables {
			_, _ = c.DB().Exec(`DROP TABLE IF EXISTS ` + table)
		}
	})
	rollback, err := os.ReadFile("../../migrations/rollback/235_rollback_drop_session_flows_and_path_transitions.sql")
	if err != nil {
		t.Fatalf("read rollback 235: %v", err)
	}
	rtx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtx.ExecContext(ctx, string(rollback)); err != nil {
		_ = rtx.Rollback()
		t.Fatalf("rollback 235: %v", err)
	}
	if err := rtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := present(); len(got) != len(migration235Tables) {
		t.Fatalf("after the rollback: %v exist, want all of %v", got, migration235Tables)
	}

	// The rollback recreates production's definitions (read on the standby 11-10-2026, in this
	// exact form).
	defs := func(table string) []string {
		t.Helper()
		var out []string
		rows, err := c.DB().Query(`
			SELECT column_name || ' ' || data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '')
			  FROM information_schema.columns WHERE table_name = $1 AND table_schema = 'public'
			UNION ALL SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = $1::regclass
			UNION ALL SELECT indexdef FROM pg_indexes WHERE tablename = $1 AND indexname NOT LIKE '%_pkey'`, table)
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
		sort.Strings(out)
		return out
	}
	want := map[string][]string{
		"session_flows": {
			"CREATE INDEX idx_session_flows_entry ON public.session_flows USING btree (site_id, flow_date, entry_path)",
			"CREATE INDEX idx_session_flows_site_date ON public.session_flows USING btree (site_id, flow_date)",
			"CREATE UNIQUE INDEX session_flows_site_id_flow_date_session_id_key ON public.session_flows USING btree (site_id, flow_date, session_id)",
			"FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
			"PRIMARY KEY (id)",
			"UNIQUE (site_id, flow_date, session_id)",
			"country text YES ", "created_at timestamp with time zone YES now()", "device_type text YES ",
			"duration_seconds double precision YES ", "entry_path text NO ", "exit_path text NO ", "flow_date date NO ",
			"id uuid NO gen_random_uuid()", "page_sequence jsonb NO ", "pageviews integer NO ", "referrer text YES ",
			"session_id text NO ", "site_id uuid NO ",
		},
		"path_transitions": {
			"CREATE INDEX idx_path_transitions_lookup ON public.path_transitions USING btree (site_id, transition_date, step_index)",
			"CREATE INDEX idx_path_transitions_site_date ON public.path_transitions USING btree (site_id, transition_date)",
			"CREATE UNIQUE INDEX path_transitions_site_id_transition_date_from_path_to_path__key ON public.path_transitions USING btree (site_id, transition_date, from_path, to_path, step_index)",
			"FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
			"PRIMARY KEY (id)",
			"UNIQUE (site_id, transition_date, from_path, to_path, step_index)",
			"created_at timestamp with time zone YES now()", "from_path text NO ", "id uuid NO gen_random_uuid()",
			"session_count integer NO 0", "site_id uuid NO ", "step_index integer NO ", "to_path text NO ",
			"transition_date date NO ",
		},
	}
	for _, table := range migration235Tables {
		w := append([]string(nil), want[table]...)
		sort.Strings(w)
		if got := defs(table); !reflect.DeepEqual(got, w) {
			t.Errorf("rollback %s definition:\n got  %q\n want %q", table, got, w)
		}
	}
	if _, err := c.DB().Exec(`INSERT INTO session_flows (site_id, flow_date, session_id, page_sequence, entry_path, exit_path, pageviews)
		VALUES ($1, '2026-10-01', 's', '["/"]', '/', '/', 1)`, site.ID); err != nil {
		t.Fatalf("seed session_flows: %v", err)
	}
	if _, err := c.DB().Exec(`INSERT INTO journey_day_state (site_id, day, completed_at, sessions) VALUES ($1, '2026-10-01', now(), 1)`, site.ID); err != nil {
		t.Fatalf("seed journey_day_state: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = $1`, site.ID) })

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
	sqlText := migration235SQL(t)
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 235 behind a reader of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if got := present(); len(got) != len(migration235Tables) {
		t.Fatalf("after the timed-out migration: %v exist, want all of %v (nothing dropped)", got, migration235Tables)
	}
	_ = reader.Rollback()

	// Uncontended, it drops the two tables and leaves journey_day_state and its rows.
	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 235: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := present(); len(got) != 0 {
		t.Errorf("after migration 235: %v still exist", got)
	}
	var kept int
	if err := c.DB().QueryRow(`SELECT count(*) FROM journey_day_state WHERE site_id = $1`, site.ID).Scan(&kept); err != nil || kept != 1 {
		t.Errorf("after migration 235: journey_day_state holds %d rows for the site (%v), want its 1 kept", kept, err)
	}
}
