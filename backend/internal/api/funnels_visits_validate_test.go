package api

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// A funnel's visits (migration 291) are checked before they are stored: fields a visit carries on every event, the
// filters' four operators, one value or more (trimmed, empty ones dropped), and the caps. A page or an event is a
// step's business, and a field the filters cannot compile (the entry page) is refused rather than stored and never
// applied.
func TestValidateFunnelVisits(t *testing.T) {
	cond := func(dim, op string, values ...string) database.FunnelVisitCondition {
		return database.FunnelVisitCondition{Dimension: dim, Operator: op, Values: values}
	}

	t.Run("Google Ads visits are kept, trimmed", func(t *testing.T) {
		got, msg := validateFunnelVisits([]database.FunnelVisitCondition{
			cond(" utm_source ", "is", " google "),
			cond("utm_medium", " is ", "cpc", "  "),
		})
		if msg != "" {
			t.Fatalf("refused: %s", msg)
		}
		want := []database.FunnelVisitCondition{cond("utm_source", "is", "google"), cond("utm_medium", "is", "cpc")}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("none is every visit", func(t *testing.T) {
		got, msg := validateFunnelVisits(nil)
		if msg != "" || len(got) != 0 {
			t.Fatalf("got %+v %q, want nothing and no message", got, msg)
		}
	})

	refused := []struct {
		name  string
		v     []database.FunnelVisitCondition
		match string
	}{
		{"a page is a step", []database.FunnelVisitCondition{cond("page", "is", "/pricing")}, `cannot be picked by "page"`},
		{"an event is a step", []database.FunnelVisitCondition{cond("event_name", "is", "signup")}, `cannot be picked by "event_name"`},
		{"the entry page has no filter", []database.FunnelVisitCondition{cond("entry_path", "is", "/")}, `cannot be picked by "entry_path"`},
		{"an unknown operator", []database.FunnelVisitCondition{cond("country", "matches", "BE")}, "operator must be one of"},
		{"no value", []database.FunnelVisitCondition{cond("utm_source", "is", " ", "")}, "needs a value"},
		{"too long a value", []database.FunnelVisitCondition{cond("referrer", "contains", strings.Repeat("x", maxFunnelVisitValueLen+1))}, "at most 500 characters"},
		{"too many values", []database.FunnelVisitCondition{cond("country", "is", strings.Split(strings.Repeat("BE,", maxFunnelVisitValues+1), ",")[:maxFunnelVisitValues+1]...)}, "at most 20 values"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			if _, msg := validateFunnelVisits(tc.v); !strings.Contains(msg, tc.match) {
				t.Fatalf("message %q, want one containing %q", msg, tc.match)
			}
		})
	}

	t.Run("at most ten conditions", func(t *testing.T) {
		many := make([]database.FunnelVisitCondition, database.MaxFunnelVisitConditions+1)
		for i := range many {
			many[i] = cond("country", "is", "BE")
		}
		if _, msg := validateFunnelVisits(many); !strings.Contains(msg, "at most 10 conditions") {
			t.Fatalf("message %q", msg)
		}
		if _, msg := validateFunnelVisits(many[:database.MaxFunnelVisitConditions]); msg != "" {
			t.Fatalf("ten conditions refused: %s", msg)
		}
	})
}
