package database

import (
	"slices"
	"testing"
)

// TestPageDailyCHOrphansGuard pins the orphan sweep's decision (PUL-17 Phase 2): the sites
// Postgres does not know are orphans; but when Postgres knows NONE of two or more ClickHouse sites
// the pass refuses — that is a database mismatch (a staging Postgres against production's
// ClickHouse), not a wave of deletions, and acting on it would erase every site.
//
// MUTATION CHECK: delete the guard → "none known of three" returns all three as orphans.
func TestPageDailyCHOrphansGuard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ch      []string
		known   []string
		want    []string
		refuses bool
	}{
		{"one of three deleted", []string{"a", "b", "c"}, []string{"a", "b"}, []string{"c"}, false},
		{"nothing deleted", []string{"a", "b"}, []string{"a", "b"}, nil, false},
		{"the only site deleted", []string{"a"}, nil, []string{"a"}, false},
		{"none known of three", []string{"a", "b", "c"}, nil, nil, true},
		{"none known of two", []string{"a", "b"}, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known := map[string]bool{}
			for _, k := range tc.known {
				known[k] = true
			}
			got, err := pageDailyCHOrphans(tc.ch, known)
			if tc.refuses {
				if err == nil {
					t.Fatalf("got orphans %v, want a refusal", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("orphans = %v, want %v", got, tc.want)
			}
		})
	}
}
