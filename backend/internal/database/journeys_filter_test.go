package database

import (
	"strings"
	"testing"
)

func TestValidJourneyDimension(t *testing.T) {
	for _, dim := range JourneyFilterDimensions {
		if !ValidJourneyDimension(dim) {
			t.Errorf("expected %q to be a valid journey dimension", dim)
		}
	}
	// * Dimensions valid for stats but absent from session_flows must be rejected.
	for _, dim := range []string{"browser", "os", "city", "utm_source", "channel", "page", "nonsense"} {
		if ValidJourneyDimension(dim) {
			t.Errorf("expected %q to be rejected as a journey dimension", dim)
		}
	}
}

// * The journeys queries build their WHERE fragment from BuildFilterClause the
// * same way funnel stats do — assert the three supported dimensions map to the
// * right session_flows columns and parameter offsets.
func TestBuildFilterClause_JourneyDimensions(t *testing.T) {
	filters := []DimensionFilter{
		{Dimension: "country", Operator: "is", Values: []string{"US"}},
		{Dimension: "device", Operator: "is_not", Values: []string{"bot"}},
		{Dimension: "referrer", Operator: "contains", Values: []string{"google"}},
	}
	// * Journeys queries anchor at $1..$3 (site/start/end), so filters start at $4.
	clause, args := BuildFilterClause(filters, 4)

	if !strings.Contains(clause, "country = $4") {
		t.Errorf("country clause missing or wrong offset: %q", clause)
	}
	// * device maps to the real column name device_type.
	if !strings.Contains(clause, "device_type IS NULL OR device_type != $5") {
		t.Errorf("device clause should map to device_type and be NULL-safe: %q", clause)
	}
	if !strings.Contains(clause, "referrer ILIKE $6") {
		t.Errorf("referrer contains clause missing or wrong offset: %q", clause)
	}
	if !strings.HasPrefix(clause, " AND ") {
		t.Errorf("clause must be appendable to an existing WHERE: %q", clause)
	}

	wantArgs := []interface{}{"US", "bot", "%google%"}
	if len(args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(wantArgs), len(args), args)
	}
	for i, w := range wantArgs {
		if args[i] != w {
			t.Errorf("arg %d: expected %v, got %v", i, w, args[i])
		}
	}
}

func TestBuildFilterClause_EmptyJourneyFilters(t *testing.T) {
	clause, args := BuildFilterClause(nil, 4)
	if clause != "" || args != nil {
		t.Errorf("expected empty clause and nil args, got %q / %v", clause, args)
	}
}
