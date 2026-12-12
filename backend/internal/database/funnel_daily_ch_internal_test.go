package database

import (
	"reflect"
	"testing"
)

// TestFunnelDailyCHOrphansGuard pins the funnel_daily orphan sweep's decision (PUL-17 Phase 2): the
// funnels Postgres does not know are orphans; but when Postgres knows NONE of two or more distinct
// ClickHouse funnels the pass refuses — a database mismatch, not a wave of deletions. One funnel
// holding rows on two sites' keys counts once.
//
// MUTATION CHECK: delete the guard → "none known of three" returns all three as orphans.
func TestFunnelDailyCHOrphansGuard(t *testing.T) {
	ref := func(site, funnel string) FunnelDailyCHRef { return FunnelDailyCHRef{SiteID: site, FunnelID: funnel} }
	for _, tc := range []struct {
		name    string
		refs    []FunnelDailyCHRef
		known   []string
		want    []FunnelDailyCHRef
		refuses bool
	}{
		{"one of three deleted", []FunnelDailyCHRef{ref("s", "a"), ref("s", "b"), ref("t", "c")}, []string{"a", "b"}, []FunnelDailyCHRef{ref("t", "c")}, false},
		{"nothing deleted", []FunnelDailyCHRef{ref("s", "a"), ref("s", "b")}, []string{"a", "b"}, nil, false},
		{"the only funnel deleted", []FunnelDailyCHRef{ref("s", "a")}, nil, []FunnelDailyCHRef{ref("s", "a")}, false},
		{"one funnel under two keys, deleted", []FunnelDailyCHRef{ref("s", "a"), ref("t", "a")}, nil, []FunnelDailyCHRef{ref("s", "a"), ref("t", "a")}, false},
		{"none known of three", []FunnelDailyCHRef{ref("s", "a"), ref("s", "b"), ref("t", "c")}, nil, nil, true},
		{"none known of two", []FunnelDailyCHRef{ref("s", "a"), ref("t", "b")}, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known := map[string]bool{}
			for _, k := range tc.known {
				known[k] = true
			}
			got, err := funnelDailyCHOrphans(tc.refs, known)
			if tc.refuses {
				if err == nil {
					t.Fatalf("got orphans %v, want a refusal", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("orphans = %v, want %v", got, tc.want)
			}
		})
	}
}
