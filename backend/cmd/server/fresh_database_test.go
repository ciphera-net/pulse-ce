package main

import (
	"database/sql"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// freshDatabaseWithoutEvents creates a database next to DATABASE_URL's, migrates it with cmd/migrate
// (every migration, as production's), then drops `events` and its partition functions with the
// statements the design gives for production (Phase 4 §4A.15, "Dropping Postgres `events`") — first
// asserting, as the design's precondition query does, that nothing depends on the table.
func freshDatabaseWithoutEvents(t *testing.T, base string) string {
	t.Helper()
	return freshDatabase(t, base, true)
}

// freshDatabase is a migrated database of the test's own, next to base's, dropped at cleanup; with
// dropEvents, without `events` (freshDatabaseWithoutEvents).
func freshDatabase(t *testing.T, base string, dropEvents bool) string {
	t.Helper()
	admin, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "cutproof_" + strings.ReplaceAll(uuid.NewString()[:13], "-", "")
	if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatalf("create the proof's database: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`) })
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	migrate := exec.Command("go", "run", "./cmd/migrate")
	migrate.Dir = root
	migrate.Env = append(os.Environ(), "DATABASE_URL="+dsn, "MIGRATE_DATABASE_URL="+dsn)
	if out, err := migrate.CombinedOutput(); err != nil {
		t.Fatalf("migrate the proof's database: %v\n%s", err, out)
	}
	if !dropEvents {
		return dsn
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var deps int
	if err := db.QueryRow(`SELECT count(*) FROM pg_depend WHERE refobjid = 'events'::regclass AND deptype NOT IN ('i', 'a')`).Scan(&deps); err != nil {
		t.Fatal(err)
	}
	if deps != 0 {
		t.Fatalf("%d objects depend on `events` (normal dependencies): the production drop would fail", deps)
	}
	for _, q := range []string{
		`SET lock_timeout = '5s'`,
		`DROP TABLE events`,
		`DROP FUNCTION IF EXISTS create_monthly_partition(integer)`,
		`DROP FUNCTION IF EXISTS create_monthly_partition()`,
		`DROP FUNCTION IF EXISTS drop_expired_partitions(integer)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return dsn
}
