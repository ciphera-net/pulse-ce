package database_test

// Migration 281 drops the previous bot filter's six signal columns from Postgres `events` where the table still
// exists (staging, CI; production has none since 12-10-2026). This proves the file sets its lock_timeout before the
// ALTER, that the rollback restores the six with their original types, and that the migration removes them again
// and is a no-op the second time (IF EXISTS on the table and every column).

import (
	"context"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

var migration281Columns = map[string]string{
	"detection_score": "smallint",
	"ua_class":        "text",
	"asn_class":       "text",
	"referrer_source": "text",
	"signal_rev":      "smallint",
	"ja4_class":       "text",
}

func TestMigration281DropsTheSixAndTheRollbackRestoresThem(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(b)
	}
	migration := read("../../migrations/281_events_drop_previous_filter_signals.sql")
	rollback := read("../../migrations/rollback/281_rollback_events_drop_previous_filter_signals.sql")
	for name, s := range map[string]string{"migration": migration, "rollback": rollback} {
		const want = "SET LOCAL lock_timeout = '5s';"
		if strings.Count(s, want) != 1 || strings.Index(s, want) > strings.Index(s, "ALTER TABLE") {
			t.Fatalf("%s 281: %q must appear once, before the ALTER", name, want)
		}
	}
	// One transaction per file, as cmd/migrate runs them.
	apply := func(name, sql string) {
		t.Helper()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, sql); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s: %v", name, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("%s: commit: %v", name, err)
		}
	}
	present := func() map[string]string {
		t.Helper()
		rows, err := c.DB().QueryContext(ctx, `
			SELECT column_name, data_type FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'events' AND column_name = ANY($1)`,
			"{detection_score,ua_class,asn_class,referrer_source,signal_rev,ja4_class}")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]string{}
		for rows.Next() {
			var n, typ string
			if err := rows.Scan(&n, &typ); err != nil {
				t.Fatal(err)
			}
			got[n] = typ
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	var events *string
	if err := c.DB().QueryRowContext(ctx, `SELECT to_regclass('public.events')::text`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events == nil {
		t.Skip("this database has no Postgres events table (as production): migration 281 is a no-op here")
	}

	// CI's database has run every migration, so the six are already gone; the test leaves them gone.
	t.Cleanup(func() { apply("migration 281 (cleanup)", migration) })
	if got := present(); len(got) != 0 {
		t.Fatalf("after every migration, events still has %v", migration281Names(got))
	}
	apply("rollback 281", rollback)
	if got := present(); !reflect.DeepEqual(got, migration281Columns) {
		t.Fatalf("after the rollback, events has %v, want the six with their original types %v", got, migration281Columns)
	}
	apply("migration 281", migration)
	if got := present(); len(got) != 0 {
		t.Fatalf("after migration 281, events still has %v", migration281Names(got))
	}
	apply("migration 281, a second time", migration)
}

func migration281Names(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
