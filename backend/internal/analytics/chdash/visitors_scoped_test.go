package chdash

import (
	"errors"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestVisitorScanBudgetCheck: the Visitors guard's decision, the dashboard's for a filtered long range: the row
// versions times the reads against the budget, a refusal wrapping ErrTooManyRows (the API's 422), and no limit when
// the budget is zero or less.
//
// MUTATIONS: drop the reads multiplier (the "three reads" row passes); compare with >= (the "at the budget" row is
// refused); refuse on a zero budget (the "off" row is refused).
func TestVisitorScanBudgetCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rows   int64
		reads  int
		budget int64
		refuse bool
	}{
		{"at the budget", 10_000_000, 1, 10_000_000, false},
		{"one over", 10_000_001, 1, 10_000_000, true},
		{"two reads at the budget", 5_000_000, 2, 10_000_000, false},
		{"three reads over it", 5_000_000, 3, 10_000_000, true},
		{"no reads counts as one", 10_000_001, 0, 10_000_000, true},
		{"off", 1 << 40, 4, 0, false},
		{"off, negative", 1 << 40, 4, -1, false},
	} {
		err := visitorScanBudgetCheck(tc.rows, tc.reads, tc.budget)
		if tc.refuse != (err != nil) || (err != nil && !errors.Is(err, ErrTooManyRows)) {
			t.Errorf("%s: err = %v, want refused %v (wrapping ErrTooManyRows)", tc.name, err, tc.refuse)
		}
	}
}

// TestVisitorScopeWhere: the filter compiles into the statements' scope: the dimension filter as a session scope with
// its values bound by name (never spliced), Match any as OR, an event condition as its own session subquery with its
// own parameters, and nothing at all for no filter.
func TestVisitorScopeWhere(t *testing.T) {
	be := database.DimensionFilter{Dimension: "country", Operator: "is", Values: []string{"BE"}}
	mobile := database.DimensionFilter{Dimension: "device", Operator: "is", Values: []string{"mobile"}}
	signup := database.EventCondition{Events: []string{"signup"}, Match: database.EventMatchIs}

	where, args, err := visitorScopeWhere(database.VisitorScopedQuery{SiteID: "s"})
	if err != nil || where != "" || len(args) != 0 {
		t.Fatalf("no filter: %q %v %v, want nothing", where, args, err)
	}

	where, args, err = visitorScopeWhere(database.VisitorScopedQuery{SiteID: "s", Filters: database.PageFilters{Dimensions: []database.DimensionFilter{be}}})
	if err != nil || !strings.Contains(where, "session_id IN (") || !strings.Contains(where, "{vf0:String}") || strings.Contains(where, "'BE'") || len(args) != 1 {
		t.Fatalf("one filter: %q (%d args, %v), want a session scope binding {vf0:String}", where, len(args), err)
	}

	where, _, err = visitorScopeWhere(database.VisitorScopedQuery{SiteID: "s", Filters: database.PageFilters{Dimensions: []database.DimensionFilter{be, mobile}, Any: true}})
	if err != nil || !strings.Contains(where, ") OR (") {
		t.Fatalf("match any: %q (%v), want the clauses joined with OR", where, err)
	}

	where, args, err = visitorScopeWhere(database.VisitorScopedQuery{SiteID: "s", Filters: database.PageFilters{Events: []database.EventCondition{signup}}})
	if err != nil || !strings.Contains(where, "{ec0_") || strings.Contains(where, "{vf") || len(args) == 0 {
		t.Fatalf("an event condition: %q (%d args, %v), want its own ec0_ parameters", where, len(args), err)
	}

	if _, _, err := visitorScopeWhere(database.VisitorScopedQuery{SiteID: "s", Filters: database.PageFilters{Dimensions: []database.DimensionFilter{{Dimension: "nope", Operator: "is", Values: []string{"x"}}}}}); err == nil {
		t.Fatal("an unknown dimension compiled, want an error")
	}
}

// TestVisitorScopedSortOK: only the allowlist's columns, ascending or descending, reach ORDER BY.
func TestVisitorScopedSortOK(t *testing.T) {
	for _, tc := range []struct {
		col, order string
		want       bool
	}{
		{"own_events", "DESC", true},
		{"last_seen", "ASC", true},
		{"own_events", "desc", false},
		{"own_events; DROP", "DESC", false},
		{"duration", "DESC", false},
	} {
		if got := visitorScopedSortOK(tc.col, tc.order); got != tc.want {
			t.Errorf("visitorScopedSortOK(%q, %q) = %v, want %v", tc.col, tc.order, got, tc.want)
		}
	}
}

// TestAddSeconds: two optional sums add, nil only when neither was measured.
func TestAddSeconds(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	if got := addSeconds(nil, nil); got != nil {
		t.Errorf("nil + nil = %v, want nil", *got)
	}
	if got := addSeconds(f(3), nil); got == nil || *got != 3 {
		t.Errorf("3 + nil = %v, want 3", got)
	}
	if got := addSeconds(nil, f(4)); got == nil || *got != 4 {
		t.Errorf("nil + 4 = %v, want 4", got)
	}
	if got := addSeconds(f(3), f(4)); got == nil || *got != 7 {
		t.Errorf("3 + 4 = %v, want 7", got)
	}
}
