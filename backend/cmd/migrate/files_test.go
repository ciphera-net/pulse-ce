package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// TestMigrationFilesPerEdition: Cloud runs the shared migrations only; the Community Edition runs them, then its own
// folder, recorded under "community/"; manual/ and rollback/ are never read by either.
func TestMigrationFilesPerEdition(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"002_b.sql", "001_a.sql", "community/002_d.sql", "community/001_c.sql",
		"manual/216_x.psql", "manual/217_y.sql", "rollback/001_a.sql", "notes.md"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := migrationFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.name)
	}
	want := []string{"001_a.sql", "002_b.sql"}
	if edition.IsCommunity() {
		want = append(want, "community/001_c.sql", "community/002_d.sql")
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("%s runs %v, want %v", edition.Name, names, want)
	}
}

// TestCommunityMigrationsExist: the repository's own community folder holds the accounts migration, so the
// community build creates the users table (the boot test proves it runs).
func TestCommunityMigrationsExist(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join("..", "..", "migrations", "community", "*.sql"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("migrations/community/ holds no migration (%v)", err)
	}
}
