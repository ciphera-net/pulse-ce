package database_test

import (
	"context"
	"database/sql"
	"reflect"
	"sort"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The event condition on a real ClickHouse (design: an internal note
// 15-11-2026-event-and-outbound-link-filter-design.md, sections 2 and 6.1, tests of section 10).
//
// The fixture is rows only ClickHouse holds, inserted directly; the oracle is the fixture itself (which
// visitor-days did what), written down in Go, never a second statement that could share the clause's mistake.
// A host statement stands in for every reader the clause will be spliced into: the visitors (session_ids)
// with a pageview in range, read through the population every analytics read reads.
// ══════════════════════════════════════════════════════════════════════════════════════════════

const ecRowCols = `id, site_id, session_id, event_name, path, device_type, timestamp, excluded, properties, _version, _deleted`

type ecRow struct {
	session, event, props string
	at                    time.Time
	excluded              bool
}

func ecInsert(t *testing.T, ch *sql.DB, siteID string, rows []ecRow) {
	t.Helper()
	for _, r := range rows {
		var props any
		if r.props != "" {
			props = r.props
		}
		path := "/"
		if r.event == "pageview" {
			path = "/" + r.session
		}
		if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events (`+ecRowCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), siteID, r.session, r.event, path, "desktop", r.at, r.excluded, props, uint64(1), uint8(0)); err != nil {
			t.Fatalf("insert %+v: %v", r, err)
		}
	}
}

// ecVisitors runs the host statement with the conditions spliced in and returns the visitor-days it keeps,
// sorted. pageviewsOnly narrows the host to pageview rows (the headline's population); false reads every row
// (the Events list's).
func ecVisitors(t *testing.T, ch *sql.DB, siteID string, start, end time.Time, pageviewsOnly bool, conds []database.EventCondition) []string {
	t.Helper()
	params := map[string]any{"site_id": siteID, "start_date": start.UTC(), "end_date": end.UTC()}
	clause := database.EventConditionsCH(conds, siteID, start, end, params)
	pv := ""
	if pageviewsOnly {
		pv = " AND event_name = 'pageview'"
	}
	q := `SELECT DISTINCT session_id FROM pulse.events FINAL
WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
	AND timestamp >= {start_date:DateTime64(6)} AND timestamp <= {end_date:DateTime64(6)}` + pv + clause + `
ORDER BY session_id`
	return ecQuery(t, ch, q, params)
}

func ecQuery(t *testing.T, ch *sql.DB, q string, params map[string]any) []string {
	t.Helper()
	args := make([]any, 0, len(params))
	for k, v := range params {
		args = append(args, chdriver.Named(k, v))
	}
	rows, err := ch.QueryContext(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("query: %v\n%s", err, q)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func ecSet(xs ...string) []string {
	out := append([]string{}, xs...)
	sort.Strings(out)
	return out
}

func ecUnion(a, b []string) []string {
	seen := map[string]bool{}
	for _, x := range append(append([]string{}, a...), b...) {
		seen[x] = true
	}
	out := make([]string, 0, len(seen))
	for x := range seen {
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}

func ecIntersect(a, b []string) []string {
	in := map[string]bool{}
	for _, x := range b {
		in[x] = true
	}
	out := []string{}
	for _, x := range a {
		if in[x] {
			out = append(out, x)
		}
	}
	return out
}

func TestEventConditionKeepsWholeVisitorDaysOnClickHouse(t *testing.T) {
	ch := chRawConn(t)
	ctx := context.Background()
	siteID, otherSite := uuid.New().String(), uuid.New().String()
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	start, end := day, day.Add(24*time.Hour-time.Microsecond)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }

	// What each visitor-day did (the oracle reads this table):
	//   A  pageview, signup plan=pro
	//   B  pageview, signup plan=team, outbound link to github
	//   C  pageview only (and, on ANOTHER site, a signup under the same session id)
	//   D  pageview, a signup row that is excluded
	//   E  pageview, signup: a held session (left out of every read)
	//   F  pageview, a signup row since deleted (a tombstone version)
	//   G  pageview, page_scroll
	//   H  pageview in range, its signup an hour before the range
	//   I  a signup and no pageview at all
	//   J  pageview, signup without a plan
	//   L  pageview, signup first stored as plan=team, then updated to plan=pro (a newer version)
	ecInsert(t, ch, siteID, []ecRow{
		{session: "A", event: "pageview", at: at(10, 0)}, {session: "A", event: "signup", props: `{"plan":"pro"}`, at: at(10, 5)},
		{session: "B", event: "pageview", at: at(11, 0)}, {session: "B", event: "signup", props: `{"plan":"team"}`, at: at(11, 5)},
		{session: "B", event: "outbound_link", props: `{"url":"https://github.com/ciphera"}`, at: at(11, 6)},
		{session: "C", event: "pageview", at: at(12, 0)},
		{session: "D", event: "pageview", at: at(13, 0)}, {session: "D", event: "signup", props: `{"plan":"pro"}`, at: at(13, 5), excluded: true},
		{session: "E", event: "pageview", at: at(14, 0)}, {session: "E", event: "signup", props: `{"plan":"pro"}`, at: at(14, 5)},
		{session: "F", event: "pageview", at: at(15, 0)},
		{session: "G", event: "pageview", at: at(16, 0)}, {session: "G", event: "page_scroll", props: `{"depth":50}`, at: at(16, 1)},
		{session: "H", event: "signup", props: `{"plan":"pro"}`, at: day.Add(-time.Hour)}, {session: "H", event: "pageview", at: at(17, 0)},
		{session: "I", event: "signup", props: `{"plan":"pro"}`, at: at(18, 0)},
		{session: "J", event: "pageview", at: at(19, 0)}, {session: "J", event: "signup", props: `{"tier":"pro"}`, at: at(19, 5)},
		{session: "L", event: "pageview", at: at(20, 0)},
	})
	ecInsert(t, ch, otherSite, []ecRow{{session: "C", event: "signup", props: `{"plan":"pro"}`, at: at(12, 5)}})

	// F's signup, then its tombstone; L's signup, then its update. Same id, a newer _version.
	fID, lID := uuid.New().String(), uuid.New().String()
	for _, v := range []struct {
		id, session, props string
		at                 time.Time
		version            uint64
		deleted            uint8
	}{
		{fID, "F", `{"plan":"pro"}`, at(15, 5), 1, 0}, {fID, "F", `{"plan":"pro"}`, at(15, 5), 2, 1},
		{lID, "L", `{"plan":"team"}`, at(20, 5), 1, 0}, {lID, "L", `{"plan":"pro"}`, at(20, 5), 2, 0},
	} {
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (`+ecRowCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			v.id, siteID, v.session, "signup", "/", "desktop", v.at, false, v.props, v.version, v.deleted); err != nil {
			t.Fatalf("insert version: %v", err)
		}
	}
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds
		(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, 1, 0)`,
		siteID, "E", uuid.New().String(), at(14, 0), at(14, 5), at(14, 5)); err != nil {
		t.Fatalf("hold: %v", err)
	}
	if !database.HoldsVisibility() {
		t.Fatal("held sessions are visible in this process: the fixture's E assumes the default")
	}

	is := func(events ...string) database.EventCondition {
		return database.EventCondition{Match: database.EventMatchIs, Events: events}
	}
	not := func(c database.EventCondition) database.EventCondition { c.Negate = true; return c }
	prop := func(match, event, key string, values ...string) database.EventCondition {
		return database.EventCondition{Match: match, Event: event, Key: key, Values: values}
	}
	visitors := func(conds ...database.EventCondition) []string {
		return ecVisitors(t, ch, siteID, start, end, true, conds)
	}

	all := visitors()
	if want := ecSet("A", "B", "C", "D", "F", "G", "H", "J", "L"); !reflect.DeepEqual(all, want) {
		t.Fatalf("the unfiltered visitors = %v, want %v (the fixture did not load as written)", all, want)
	}

	cases := []struct {
		name  string
		conds []database.EventCondition
		want  []string
	}{
		// D's signup is excluded, E is held, F's was deleted, H's was before the range, and C's was on
		// another site: none of them signed up here.
		{"Event is signup", []database.EventCondition{is("signup")}, ecSet("A", "B", "J", "L")},
		{"Event is not signup", []database.EventCondition{not(is("signup"))}, ecSet("C", "D", "F", "G", "H")},
		{"Event is outbound_link, page_scroll", []database.EventCondition{is("outbound_link", "page_scroll")}, ecSet("B", "G")},
		// L's newer version says pro; J has no plan at all.
		{"signup: plan is pro", []database.EventCondition{prop("is", "signup", "plan", "pro")}, ecSet("A", "L")},
		{"signup: plan is not pro", []database.EventCondition{not(prop("is", "signup", "plan", "pro"))}, ecSet("B", "C", "D", "F", "G", "H", "J")},
		{"signup: plan is pro, team", []database.EventCondition{prop("is", "signup", "plan", "pro", "team")}, ecSet("A", "B", "L")},
		{"Outbound link contains GITHUB.com (any case)", []database.EventCondition{prop("contains", "outbound_link", "url", "GITHUB.com")}, ecSet("B")},
		// A pageview never matches a bare condition, and '_' is a literal: "pag_" is not in "page_scroll".
		{"Event contains page", []database.EventCondition{{Match: "contains", Events: []string{"page"}}}, ecSet("G")},
		{"Event contains pag_", []database.EventCondition{{Match: "contains", Events: []string{"pag_"}}}, ecSet()},
		{"Event contains e_s", []database.EventCondition{{Match: "contains", Events: []string{"e_s"}}}, ecSet("G")},
		// Two conditions: both must hold.
		{"signup and outbound_link", []database.EventCondition{is("signup"), is("outbound_link")}, ecSet("B")},
		{"signup and not outbound_link", []database.EventCondition{is("signup"), not(is("outbound_link"))}, ecSet("A", "J", "L")},
	}
	got := map[string][]string{}
	for _, tc := range cases {
		got[tc.name] = visitors(tc.conds...)
		if !reflect.DeepEqual(got[tc.name], tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got[tc.name], tc.want)
		}
	}

	// The split: "is" and "is not" divide the visitors exactly, for the bare form and the property form.
	for _, pair := range [][2]string{{"Event is signup", "Event is not signup"}, {"signup: plan is pro", "signup: plan is not pro"}} {
		a, b := got[pair[0]], got[pair[1]]
		if u := ecUnion(a, b); !reflect.DeepEqual(u, all) {
			t.Errorf("%s + %s = %v, want every visitor %v", pair[0], pair[1], u, all)
		}
		if x := ecIntersect(a, b); len(x) != 0 {
			t.Errorf("%s and %s share %v", pair[0], pair[1], x)
		}
	}

	// A visitor with the event and no pageview in range is in the Events list's population and not the
	// headline's: the two counts are pinned apart on purpose.
	if events := ecVisitors(t, ch, siteID, start, end, false, []database.EventCondition{is("signup")}); !reflect.DeepEqual(events, ecSet("A", "B", "I", "J", "L")) {
		t.Errorf("Event is signup over every row = %v, want A B I J L", events)
	}

	// The estimate's session set can only be larger: no FINAL and no guards, so it keeps D, E and F too.
	for _, tc := range cases {
		if c := tc.conds[0]; c.Negate || len(tc.conds) > 1 {
			continue
		}
		params := map[string]any{"site_id": siteID, "start_date": start.UTC(), "end_date": end.UTC()}
		est := ecQuery(t, ch, `SELECT DISTINCT session_id FROM pulse.events
WHERE site_id = {site_id:UUID} AND timestamp >= {start_date:DateTime64(6)} AND timestamp <= {end_date:DateTime64(6)}
	AND event_name = 'pageview'`+database.EventConditionsCHEstimate(tc.conds, siteID, start, end, params)+` ORDER BY session_id`, params)
		if missing := ecMinus(got[tc.name], est); len(missing) > 0 {
			t.Errorf("%s: the estimate lost %v (estimate %v, exact %v)", tc.name, missing, est, got[tc.name])
		}
	}
}

func ecMinus(a, b []string) []string {
	in := map[string]bool{}
	for _, x := range b {
		in[x] = true
	}
	out := []string{}
	for _, x := range a {
		if !in[x] {
			out = append(out, x)
		}
	}
	return out
}
