package database_test

import (
	"context"
	"sort"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestEventColumns_CoverSchema fails when a migration adds a column to `events` and nobody adds
// it to the registry.
//
// This is the guard that would have caught `revenue`: the column was added, the struct field was
// added, and it was never written, because the INSERT that matters is hand-maintained and nothing
// compared it to the table. 708 custom events later there are still zero non-NULL revenues.
//
// It compares by NAME against information_schema, so it cannot be satisfied by a comment.
func TestEventColumns_CoverSchema(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	rows, err := c.DB().QueryContext(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'events'`)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	defer rows.Close()

	inRegistry := map[string]bool{}
	for _, col := range database.EventColumns {
		inRegistry[col.Name] = true
	}

	var missing []string
	var count int
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		count++
		if !inRegistry[name] {
			missing = append(missing, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatal("information_schema returned no columns for events — the query or the schema is wrong, and a silent zero here would make this test vacuous")
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("%d column(s) on `events` are absent from the registry in eventcols.go: %v\n"+
			"An unregistered column is never written by any INSERT built from the registry, and nothing else will tell you.",
			len(missing), missing)
	}

	// * The converse: a registry entry naming a column that no longer exists would generate an
	// * INSERT that fails at runtime rather than at build time.
	onTable := map[string]bool{}
	rows2, err := c.DB().QueryContext(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'events'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows2.Close()
	for rows2.Next() {
		var name string
		if err := rows2.Scan(&name); err != nil {
			t.Fatal(err)
		}
		onTable[name] = true
	}
	var stale []string
	for _, col := range database.EventColumns {
		if !onTable[col.Name] {
			stale = append(stale, col.Name)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Fatalf("registry names %d column(s) that do not exist on `events`: %v", len(stale), stale)
	}
}
