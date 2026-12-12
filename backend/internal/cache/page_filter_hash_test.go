package cache

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The event filter's cache key (design: an internal note,
// section 6.4). The hash is the Redis key, the singleflight key and the shared build's key, so two halves are
// pinned: today's filters keep their keys byte for byte, and two event conditions that differ in any one field
// never share one.

// Golden values computed outside this code (printf '<canonical>' | shasum -a 256, first 16 hex digits), so a
// change to the canonical text cannot pass by changing the expectation with it.
var todaysFilterHashes = []struct {
	name    string
	filters []database.DimensionFilter
	want    string
}{
	{"one value", []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"NO"}}}, "54b08b64adf7310b"},
	{"values sorted", []database.DimensionFilter{{Dimension: "browser", Operator: "is", Values: []string{"Firefox", "Chrome"}}}, "3f26cbe2ddcb5d4e"},
	{"filters sorted", []database.DimensionFilter{
		{Dimension: "page", Operator: "contains", Values: []string{"/blog"}},
		{Dimension: "country", Operator: "is_not", Values: []string{"BE"}},
	}, "d51368da9799de17"},
	{"the old event_name filter", []database.DimensionFilter{{Dimension: "event_name", Operator: "is", Values: []string{"signup"}}}, "9acabf89767ead93"},
}

func TestTodaysFiltersKeepTheirKeys(t *testing.T) {
	for _, tc := range todaysFilterHashes {
		if got := FilterHash(tc.filters); got != tc.want {
			t.Errorf("%s: FilterHash = %s, want %s", tc.name, got, tc.want)
		}
		if got := PageFilterHash(database.PageFilters{Dimensions: tc.filters}); got != tc.want {
			t.Errorf("%s: PageFilterHash with no event condition = %s, want FilterHash's %s", tc.name, got, tc.want)
		}
	}
	if got := PageFilterHash(database.PageFilters{}); got != "" {
		t.Errorf("no filter at all = %q, want \"\" (the unfiltered key)", got)
	}
}

func baseCondition() database.EventCondition {
	return database.EventCondition{Match: database.EventMatchIs, Event: "signup", Key: "plan", Values: []string{"pro", "team"}}
}

// Every field of a condition moves the key on its own.
func TestEveryFieldOfAnEventConditionMovesTheKey(t *testing.T) {
	dims := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"NO"}}}
	base := PageFilterHash(database.PageFilters{Dimensions: dims, Events: []database.EventCondition{baseCondition()}})
	if base == FilterHash(dims) {
		t.Fatalf("a condition did not move the key: %s", base)
	}
	changes := map[string]func(*database.EventCondition){
		"negate":       func(c *database.EventCondition) { c.Negate = true },
		"match":        func(c *database.EventCondition) { c.Match = database.EventMatchContains },
		"event":        func(c *database.EventCondition) { c.Event = "purchase" },
		"key":          func(c *database.EventCondition) { c.Key = "tier" },
		"a value":      func(c *database.EventCondition) { c.Values = []string{"pro", "teams"} },
		"one value":    func(c *database.EventCondition) { c.Values = []string{"pro"} },
		"bare form":    func(c *database.EventCondition) { c.Event, c.Key, c.Values, c.Events = "", "", nil, []string{"signup"} },
		"key to value": func(c *database.EventCondition) { c.Key, c.Values = "pro", []string{"plan", "team"} },
	}
	seen := map[string]string{base: "base"}
	for name, change := range changes {
		c := baseCondition()
		change(&c)
		got := PageFilterHash(database.PageFilters{Dimensions: dims, Events: []database.EventCondition{c}})
		if prev, dup := seen[got]; dup {
			t.Errorf("changing %s gives the key of %s (%s)", name, prev, got)
		}
		seen[got] = name
	}
}

// Two lists cannot run together: the separator a value or an event name could hold is no separator here.
func TestEventConditionListsCannotRunTogether(t *testing.T) {
	pairs := []struct {
		name string
		a, b database.EventCondition
	}{
		{"one value holding ';' and two values",
			database.EventCondition{Match: "is", Event: "signup", Key: "plan", Values: []string{"a;b"}},
			database.EventCondition{Match: "is", Event: "signup", Key: "plan", Values: []string{"a", "b"}}},
		{"two values each, split at another ';'",
			database.EventCondition{Match: "is", Event: "signup", Key: "plan", Values: []string{"a;b", "c"}},
			database.EventCondition{Match: "is", Event: "signup", Key: "plan", Values: []string{"a", "b;c"}}},
		{"event names joined and apart",
			database.EventCondition{Match: "is", Events: []string{"ab"}},
			database.EventCondition{Match: "is", Events: []string{"a", "b"}}},
		{"a key's tail and a value's head",
			database.EventCondition{Match: "is", Event: "signup", Key: "plan1", Values: []string{"x"}},
			database.EventCondition{Match: "is", Event: "signup", Key: "plan", Values: []string{"1x"}}},
	}
	for _, p := range pairs {
		ha := PageFilterHash(database.PageFilters{Events: []database.EventCondition{p.a}})
		hb := PageFilterHash(database.PageFilters{Events: []database.EventCondition{p.b}})
		if ha == hb {
			t.Errorf("%s: both hash to %s", p.name, ha)
		}
	}
}

// Order does not move the key: any of the values matches, and every condition must hold.
func TestEventConditionOrderDoesNotMoveTheKey(t *testing.T) {
	a := database.EventCondition{Match: "is", Events: []string{"signup", "purchase"}}
	b := database.EventCondition{Negate: true, Match: "contains", Event: "outbound_link", Key: "url", Values: []string{"github.com", "gitlab.com"}}
	one := PageFilterHash(database.PageFilters{Events: []database.EventCondition{a, b}})

	a2 := a
	a2.Events = []string{"purchase", "signup"}
	b2 := b
	b2.Values = []string{"gitlab.com", "github.com"}
	two := PageFilterHash(database.PageFilters{Events: []database.EventCondition{b2, a2}})
	if one != two {
		t.Errorf("the same conditions in another order hash apart: %s and %s", one, two)
	}
	if b2.Values[0] != "gitlab.com" || a2.Events[0] != "purchase" {
		t.Errorf("hashing sorted the caller's slices in place")
	}
}
