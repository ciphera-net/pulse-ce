package database

import (
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
)

// The Visitors page's server half without a database: which request is scoped, how many reads the guard is told of,
// how a day's steps fold into visits, the span the day read covers, and the statements' shapes. The statements'
// answers are proven against ClickHouse in chread_visitors_scoped_test.go.

// TestVisitorListParamsScoped: a filter, an event condition, a quick tab or a sort by own events make a request
// scoped; anything else keeps the per-day-state roster.
//
// MUTATION: drop any one clause of Scoped and its row fails.
func TestVisitorListParamsScoped(t *testing.T) {
	country := []DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
	signup := []EventCondition{{Events: []string{"signup"}, Match: EventMatchIs}}
	for _, tc := range []struct {
		name string
		p    VisitorListParams
		want bool
	}{
		{"nothing", VisitorListParams{Sort: "last_seen"}, false},
		{"a sort the roster answers", VisitorListParams{Sort: "pageviews"}, false},
		{"a dimension filter", VisitorListParams{Sort: "last_seen", Filters: PageFilters{Dimensions: country}}, true},
		{"an event condition", VisitorListParams{Sort: "last_seen", Filters: PageFilters{Events: signup}}, true},
		{"a quick tab", VisitorListParams{Sort: "last_seen", Only: VisitorOnlyWentOn}, true},
		{"a sort by own events", VisitorListParams{Sort: "own_events"}, true},
	} {
		if got := tc.p.Scoped(); got != tc.want {
			t.Errorf("%s: Scoped() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestVisitorScopedQueryReads: the guard is told one read for the statement, one for the dimension scope's subquery
// and one per event condition, as the dashboard counts them.
func TestVisitorScopedQueryReads(t *testing.T) {
	country := []DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
	two := []EventCondition{{Events: []string{"signup"}, Match: EventMatchIs}, {Events: []string{"purchase"}, Match: EventMatchIs}}
	for _, tc := range []struct {
		q    VisitorScopedQuery
		want int
	}{
		{VisitorScopedQuery{}, 1},
		{VisitorScopedQuery{Only: VisitorOnlyConverted}, 1},
		{VisitorScopedQuery{Filters: PageFilters{Dimensions: country}}, 2},
		{VisitorScopedQuery{Filters: PageFilters{Events: two}}, 3},
		{VisitorScopedQuery{Filters: PageFilters{Dimensions: country, Events: two}}, 4},
	} {
		if got := tc.q.Reads(); got != tc.want {
			t.Errorf("Reads() of %+v = %d, want %d", tc.q.Filters, got, tc.want)
		}
	}
}

// TestGroupVisitorDays: rows in each key's trail order fold into visits in the order the rows first name them, each
// visit's steps in order and in the trail's shape, and the identity's own-event count kept whole.
func TestGroupVisitorDays(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 11, 20, 9, m, 0, 0, time.UTC) }
	step := func(name, path string, m int) VisitEventCHRow {
		return VisitEventCHRow{Timestamp: at(m), EventName: name, Path: path}
	}
	rows := []VisitorDayRow{
		{Key: "a", SessionID: "s1", VisitNo: 1, Step: step("pageview", "/", 0), OwnEvents: 2},
		{Key: "a", SessionID: "s1", VisitNo: 1, Step: step("signup", "/", 1), OwnEvents: 2},
		{Key: "b", SessionID: "s9", VisitNo: 1, Step: step("pageview", "/pricing", 2), OwnEvents: 0},
		{Key: "a", SessionID: "s1", VisitNo: 2, Step: step("pageview", "/blog", 40), OwnEvents: 2},
		{Key: "a", SessionID: "s1", VisitNo: 2, Step: step("purchase", "/blog", 41), OwnEvents: 2},
	}
	got := groupVisitorDays(rows)
	a, b := got["a"], got["b"]
	if a.OwnEvents != 2 || len(a.Visits) != 2 || len(a.Visits[0].Steps) != 2 || len(a.Visits[1].Steps) != 2 {
		t.Fatalf("a = %+v, want 2 own events over two visits of two steps", a)
	}
	if s := a.Visits[0].Steps; s[0].Type != "pageview" || *s[0].Path != "/" || s[1].Type != "custom" || s[1].EventName != "signup" {
		t.Errorf("a's first visit = %+v, want the pageview then signup", s)
	}
	if s := a.Visits[1].Steps; *s[0].Path != "/blog" || s[1].EventName != "purchase" {
		t.Errorf("a's second visit = %+v, want /blog then purchase", s)
	}
	if b.OwnEvents != 0 || len(b.Visits) != 1 || len(b.Visits[0].Steps) != 1 {
		t.Errorf("b = %+v, want one visit of one step", b)
	}
	if _, ok := got["c"]; ok || len(got) != 2 {
		t.Errorf("keys = %d, want a and b only", len(got))
	}
}

// TestVisitorDaySpan: the earliest first_seen to the latest last_seen of the rows, none for no rows.
func TestVisitorDaySpan(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 11, 20, h, 0, 0, 0, time.UTC) }
	start, end, ok := VisitorDaySpan([]VisitorListRow{
		{FirstSeen: at(9), LastSeen: at(10)},
		{FirstSeen: at(7), LastSeen: at(8)},
		{FirstSeen: at(11), LastSeen: at(13)},
	})
	if !ok || !start.Equal(at(7)) || !end.Equal(at(13)) {
		t.Fatalf("span = %s..%s (%v), want 07:00..13:00", start, end, ok)
	}
	if _, _, ok := VisitorDaySpan(nil); ok {
		t.Fatal("span of no rows is ok, want none")
	}
}

// TestVisitorScopedStatementShapes: each tab narrows the aggregate with its own predicate and nothing else, the page
// orders by the allowlisted column with the roster's tie-breaks, and an empty dimension scope adds nothing.
func TestVisitorScopedStatementShapes(t *testing.T) {
	m := chevents.Current()
	for only, want := range map[VisitorOnly]string{
		VisitorOnlyConverted: "WHERE named_events > 0",
		VisitorOnlyWentOn:    "WHERE pageviews > 1",
		VisitorOnlyOnePage:   "WHERE pageviews <= 1",
	} {
		page := VisitorScopedPageCHSQL(m, "", only, "own_events", "DESC")
		total := VisitorScopedTotalCHSQL(m, "", only)
		if !strings.Contains(page, want) || !strings.Contains(total, want) {
			t.Errorf("only=%s: the page or total lacks %q", only, want)
		}
	}
	every := VisitorScopedPageCHSQL(m, "", "", "last_seen", "ASC")
	for _, w := range []string{"WHERE named_events", "WHERE pageviews >", "WHERE pageviews <="} {
		if strings.Contains(every, w) {
			t.Errorf("no tab: the page narrows by %q", w)
		}
	}
	if !strings.Contains(every, "ORDER BY last_seen ASC, vkey ASC, vmonth ASC") || !strings.Contains(every, "LIMIT {limit_n:UInt64} OFFSET {offset_n:UInt64}") {
		t.Errorf("the page's order or limit is not the roster's: %s", every)
	}
	if got := VisitorFilterSessionScopeCH("1"); got != "" {
		t.Errorf(`VisitorFilterSessionScopeCH("1") = %q, want ""`, got)
	}
	if got := VisitorFilterSessionScopeCH("(country = {vf0:String})"); !strings.Contains(got, "session_id IN (") || !strings.Contains(got, "(country = {vf0:String})") {
		t.Errorf("VisitorFilterSessionScopeCH = %q, want a session scope over the predicate", got)
	}
	// The strip never narrows by a tab.
	if s := VisitorScopedSummaryCHSQL(m, ""); strings.Contains(s, "WHERE named_events") || strings.Contains(s, "WHERE pageviews") {
		t.Errorf("the summary narrows by a tab: %s", s)
	}
}
