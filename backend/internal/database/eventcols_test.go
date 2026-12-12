package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEventColumns_NoDuplicates and the golden test below run WITHOUT a database, in the `unit`
// CI step. That is deliberate: the DB-backed tests in this repo are selected by a hand-maintained
// -run regex, and a test missing from it skips in `unit` and is filtered out of `integration` —
// green, never executed. The cheapest guards must not depend on that regex.

func TestEventColumns_NoDuplicates(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range EventColumns {
		if seen[c.Name] {
			t.Errorf("duplicate registry entry for %q", c.Name)
		}
		seen[c.Name] = true
	}
}

// TestEventColumns_BindOnlyNilForMetricsOwned pins which columns are legitimately unwritable from
// an Event, and — the half that matters — which owners are allowed to be.
//
// A nil Bind silently drops a column from every INSERT built from the registry. That is the exact
// failure this registry exists to make impossible, so "unbound" has to be a stated property of a
// specific column rather than something a new entry can drift into.
//
// Two owners qualify, for different reasons:
//
//   - OwnerMetrics: visible_duration and scroll_depth have no field on Event because only the
//     metrics endpoint writes them. At ingest they cannot be anything but NULL.
//   - OwnerPipeline: cerberus_verdict_id must NOT be writable from an Event. A verdict is reached
//     after the event exists, by an adjudicator, with grounds and an expiry and a row to point at.
//     A column ingest could fill would let a conviction be asserted at arrival with none of that —
//     which is the pre-storage irreversibility that 82% of v1's quarantine consists of. Here the
//     nil Bind is the mechanism, not an omission.
func TestEventColumns_BindOnlyNilForMetricsOwned(t *testing.T) {
	allowed := map[string]bool{
		"visible_duration":    true,
		"scroll_depth":        true,
		"engaged_duration":    true, // migration 177 — metrics-owned like its two siblings
		"cerberus_verdict_id": true,
	}
	for _, c := range EventColumns {
		if c.Bind == nil && !allowed[c.Name] {
			t.Errorf("column %q has no Bind, so it is silently absent from every INSERT built from the registry", c.Name)
		}
		if c.Bind != nil && allowed[c.Name] {
			t.Errorf("column %q gained a Bind; update this test and confirm the ingest path really can write it", c.Name)
		}
		// * The owner half. An unbound OwnerIngest column is the original bug wearing the
		// * registry's clothes: it looks registered and is written by nothing.
		if c.Bind == nil && c.Owner == OwnerIngest {
			t.Errorf("column %q is ingest-owned but unbound — that is the write-only column this registry was built to make unrepresentable", c.Name)
		}
		if c.Owner == OwnerPipeline && c.Bind != nil {
			t.Errorf("column %q is pipeline-owned but bindable from an Event; ingest must not be able to set it", c.Name)
		}
	}
}

// TestEventInsertSQL_PlaceholdersMatchArgs is the property the registry exists to guarantee.
func TestEventInsertSQL_PlaceholdersMatchArgs(t *testing.T) {
	cases := []struct {
		name   string
		extra  []string
		owners []ColumnOwner
	}{
		{"ingest", nil, []ColumnOwner{OwnerIngest}},
		{"quarantine", []string{"detection_reason", "detection_method", "confidence_score", "detection_metadata", "raw_ua", "quarantined_at"}, []ColumnOwner{OwnerIngest, OwnerMetrics}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql := EventInsertSQL("t", tc.extra, tc.owners...)
			e := &Event{}
			FillEvent(e, 1)
			args := EventBindArgs(e, make([]any, len(tc.extra)), tc.owners...)

			names := strings.Count(sql[strings.Index(sql, "(")+1:strings.Index(sql, ") VALUES")], ",") + 1
			placeholders := strings.Count(sql[strings.Index(sql, ") VALUES"):], "$")

			if names != placeholders || names != len(args) {
				t.Fatalf("desynchronised: %d column names, %d placeholders, %d bound args", names, placeholders, len(args))
			}
		})
	}
}

// TestInsertSQL_Golden puts the generated SQL in the diff, where a reviewer sees it.
//
// A column added to or removed from the registry changes a checked-in file, so the change is
// visible in review rather than only at runtime. Update with -update after confirming the change
// is intended.
func TestInsertSQL_Golden(t *testing.T) {
	got := "-- events (ingest)\n" +
		EventInsertSQL("events", nil, OwnerIngest) + "\n\n" +
		"-- quarantined_events (ingest + metrics + detection metadata)\n" +
		EventInsertSQL("quarantined_events",
			[]string{"detection_reason", "detection_method", "confidence_score", "detection_metadata", "raw_ua", "quarantined_at"},
			OwnerIngest, OwnerMetrics) + "\n\n" +
		"-- shared names (INSERT…SELECT between the two tables)\n" +
		strings.Join(EventSharedNames(), ", ") + "\n"

	golden := filepath.Join("testdata", "eventcols.golden.sql")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Log("golden file updated")
		return
	}

	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden: %v (regenerate with UPDATE_GOLDEN=1 go test ./internal/database/ -run TestInsertSQL_Golden)", err)
	}
	if string(want) != got {
		t.Errorf("generated SQL changed. If intended, regenerate with:\n"+
			"  UPDATE_GOLDEN=1 go test ./internal/database/ -run TestInsertSQL_Golden\n\n--- want ---\n%s\n--- got ---\n%s", want, got)
	}
}
