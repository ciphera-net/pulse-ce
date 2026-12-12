package chdash

import (
	"strings"
	"testing"
)

// The page's filters in the two event-property statements (15-11-2026).
//
// Both statements took no filter until then: under a filter the dashboard listed an event with
// its filtered count, and its properties added up to the whole site's. These tests pin WHERE the
// row predicate goes, which the cross-engine suites cannot see from an answer alone:
//   - keys: inside the inner subquery, before the ARRAY JOIN. After it, the predicate would be
//     applied to rows the join had already multiplied, and a column the subquery does not select
//     would not resolve at all.
//   - values: in the statement's own WHERE, before GROUP BY.
//
// And that no filter leaves no trace: the unfiltered text carries no filter parameter.
func TestEventPropertyStatementsTakeTheFilterAsARowPredicate(t *testing.T) {
	const fragment = " AND device_type = {epf0:String}"

	keys := eventPropertyKeysCHQuery(fragment)
	at, join := strings.Index(keys, fragment), strings.Index(keys, "ARRAY JOIN")
	if at < 0 {
		t.Fatalf("the keys statement does not carry the filter:\n%s", keys)
	}
	if join < 0 || at > join {
		t.Errorf("the keys statement applies the filter after its ARRAY JOIN (filter at %d, join at %d)", at, join)
	}
	if closing := strings.Index(keys[at:], ")"); closing < 0 || at+closing > join {
		t.Errorf("the filter is not inside the keys statement's inner subquery")
	}
	if strings.Count(keys, fragment) != 1 {
		t.Errorf("the keys statement carries the filter %d times, want once", strings.Count(keys, fragment))
	}

	values := eventPropertyValuesCHQuery(fragment)
	at, group := strings.Index(values, fragment), strings.Index(values, "GROUP BY value")
	where := strings.Index(values, "WHERE site_id")
	if at < 0 {
		t.Fatalf("the values statement does not carry the filter:\n%s", values)
	}
	if where < 0 || group < 0 || at < where || at > group {
		t.Errorf("the values statement's filter is not in its WHERE (where %d, filter %d, group by %d)", where, at, group)
	}
	if strings.Count(values, fragment) != 1 {
		t.Errorf("the values statement carries the filter %d times, want once", strings.Count(values, fragment))
	}

	for name, q := range map[string]string{"keys": eventPropertyKeysCHQuery(""), "values": eventPropertyValuesCHQuery("")} {
		if strings.Contains(q, "epf") || strings.Contains(q, "device_type") {
			t.Errorf("the unfiltered %s statement carries a filter:\n%s", name, q)
		}
	}
}

// The fragment both statements are handed is bindFilterPlaceholders' rewrite of the compiled
// filter: every "?" becomes a named String parameter under this surface's prefix, in order, and no
// filter is "" with no arguments (so the statements above get their unfiltered text).
func TestEventPropertyFilterIsBoundUnderItsOwnPrefix(t *testing.T) {
	sql, named := bindFilterPlaceholders(" AND device_type = ? AND (path ILIKE ?)", []any{"mobile", "%pric%"}, "epf")
	if want := " AND device_type = {epf0:String} AND (path ILIKE {epf1:String})"; sql != want {
		t.Errorf("fragment = %q, want %q", sql, want)
	}
	if len(named) != 2 {
		t.Errorf("%d named arguments, want 2", len(named))
	}
	if sql, named := bindFilterPlaceholders("", nil, "epf"); sql != "" || named != nil {
		t.Errorf("no filter = (%q, %v), want (\"\", nil)", sql, named)
	}
}
