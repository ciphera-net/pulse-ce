package daystatebuilder

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// TestOrphanSitesGuard pins the refusal rule (orphans.go, orphanSites): two or more ClickHouse
// sites none of which Postgres knows is a wrong read, never a state of the estate; one unknown
// site alone, or any unknown sites next to a known one, are deleted sites.
//
// Mutation checks: removing the guard fails the first two rows; `>= 1` fails the lone-site row.
func TestOrphanSitesGuard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ch      []string
		known   []string
		want    []string
		refused bool
	}{
		{"Postgres knows none of two", []string{"a", "b"}, nil, nil, true},
		{"Postgres knows none of many", []string{"a", "b", "c", "d"}, []string{"x"}, nil, true},
		{"a lone unknown site is deleted", []string{"a"}, nil, []string{"a"}, false},
		{"unknown sites beside a known one", []string{"a", "b", "c"}, []string{"b"}, []string{"a", "c"}, false},
		{"every site known", []string{"a", "b"}, []string{"a", "b"}, nil, false},
		{"nothing in ClickHouse", nil, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known := map[string]bool{}
			for _, k := range tc.known {
				known[k] = true
			}
			got, err := orphanSites(tc.ch, known)
			if tc.refused {
				if err == nil {
					t.Fatalf("orphanSites = %v, nil; want a refusal", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("orphanSites refused: %v", err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("orphanSites = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestParseOrphanGCFlag: unset means ON (the collector is the only path that erases a deleted
// site's state), `off` is the kill switch, anything else is a startup error.
// Mutation check: making "" return false.
func TestParseOrphanGCFlag(t *testing.T) {
	for raw, want := range map[string]bool{"": true, "on": true, "off": false} {
		got, err := parseOrphanGCFlag(raw)
		if err != nil || got != want {
			t.Errorf("parseOrphanGCFlag(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"true", "ON", "1", "no"} {
		if _, err := parseOrphanGCFlag(raw); err == nil {
			t.Errorf("parseOrphanGCFlag(%q) accepted", raw)
		}
	}
}

// TestDataLogicalTablesFollowTheRegistry: the collector and retention's own list of data tables is
// daystate's registry minus ds_meta, exactly. A table added to one and not the other would be built
// and read but never garbage-collected (or the reverse).
// Mutation check: dropping "ds_goal" from dataLogicalTables.
func TestDataLogicalTablesFollowTheRegistry(t *testing.T) {
	var want []string
	for _, n := range daystate.LogicalTables() {
		if n != "ds_meta" {
			want = append(want, n)
		}
	}
	got := append([]string(nil), dataLogicalTables...)
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("dataLogicalTables = %v, daystate's registry minus ds_meta = %v", got, want)
	}
}

// TestOrphanDeleteSQLIsASynchronousMutationWithTheFullTimeLimit pins the erasure statement's
// shape: a mutation (`ALTER TABLE … DELETE`, never a lightweight `DELETE FROM`, which only masks
// rows), on the primary-key form of the predicate, waited for (`mutations_sync = 1`) and given the
// pulse_daystate profile's whole max_execution_time ceiling (180 s) instead of its 60 s default.
// The integration tests run this statement for real; this one fails when the clause is dropped.
//
// Mutation checks: removing `max_execution_time = %d` from orphanDeleteSQL, or setting
// orphanDeleteMaxExecutionSeconds to 60; removing `mutations_sync = 1`.
func TestOrphanDeleteSQLIsASynchronousMutationWithTheFullTimeLimit(t *testing.T) {
	got := orphanDeleteSQL("ds_total_settling")
	want := regexp.MustCompile(`^ALTER TABLE ds_total_settling DELETE WHERE site_id IN \{sites:Array\(UUID\)\} SETTINGS (.+)$`)
	m := want.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("orphanDeleteSQL = %q, want an ALTER TABLE … DELETE on site_id IN {sites:Array(UUID)} with SETTINGS", got)
	}
	settings := map[string]string{}
	for _, kv := range strings.Split(m[1], ",") {
		parts := strings.SplitN(kv, "=", 2)
		if len(parts) != 2 {
			t.Fatalf("SETTINGS clause %q has a malformed entry %q", m[1], kv)
		}
		settings[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
	}
	if settings["mutations_sync"] != "1" {
		t.Errorf("SETTINGS %q: mutations_sync = %q, want 1 (the statement must return only once the rows are gone)", m[1], settings["mutations_sync"])
	}
	if settings["max_execution_time"] != "180" {
		t.Errorf("SETTINGS %q: max_execution_time = %q, want 180 (the pulse_daystate profile's ceiling)", m[1], settings["max_execution_time"])
	}
}
