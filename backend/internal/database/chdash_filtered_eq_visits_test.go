package database_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// ch_eq_visits split — the filtered entry/exit qualifying-session population moved from an
// inline `WITH` chain (eq_base/eq_marks/eq_visits) re-evaluated once per downstream reference,
// into its own setup-stage TEMPORARY TABLE (today_single_pass_ch_sql.go's buildCHEqVisitsSQL).
// ══════════════════════════════════════════════════════════════════════════
//
// Two tests: a pure SQL-shape unit test (no database, catches the regression immediately — the
// mutation check) and a real-ClickHouse-vs-Postgres equivalence test across the filter operators
// named in the perf finding: "is", "is_not", "contains", and a filter matching NO session at all.

// TestBuildCHEqVisitsSQLMaterializesOnceNotInline is the mutation check: revert the ch_eq_visits
// split and this fails immediately, no database needed.
//
// Asserts the exact shape the production query_log measurement found and the fix changes:
//   - the filtered SETUP sequence (BuildTodaySinglePassClickHouseSetupSQLFiltered) has SIX
//     statements, not five, and the sixth creates `ch_eq_visits`;
//   - the FINAL query (BuildTodaySinglePassClickHouseFinalQuery with a non-empty sessionScope)
//     no longer defines eq_base/eq_marks/eq_visits as inline CTEs of its own — the measured bug
//     (eq_visits referenced 5 times in one statement: its own definition plus four downstream
//     readers, so ClickHouse's non-materialized WITH re-ran the whole chain's full-range
//     window-function scan 4 times per request) — and instead reads the prebuilt table;
//   - the UNFILTERED path (empty filterWhere/sessionScope) is BYTE-FOR-BYTE UNCHANGED: this fix
//     touches only the filtered build.
func TestBuildCHEqVisitsSQLMaterializesOnceNotInline(t *testing.T) {
	const sessionScope = "(m.path = {sf0:String})"

	setupFiltered := database.BuildTodaySinglePassClickHouseSetupSQLFiltered("(m.path = {wf0:String})", sessionScope)
	if len(setupFiltered) != 7 {
		t.Fatalf("BuildTodaySinglePassClickHouseSetupSQLFiltered: got %d setup statements, want 7 (six unfiltered stages plus ch_eq_visits)", len(setupFiltered))
	}
	last := setupFiltered[6]
	if !strings.Contains(last, "CREATE TEMPORARY TABLE ch_eq_visits") {
		t.Errorf("sixth filtered setup statement does not create ch_eq_visits:\n%s", last)
	}
	if !strings.Contains(last, sessionScope) {
		t.Errorf("sixth filtered setup statement does not splice the caller's sessionScope text:\n%s", last)
	}
	// Every occurrence of the chain inside this ONE statement is fine — it is built once, here,
	// as a real temporary table; what matters is that it never recurs in the FINAL query below.
	if n := strings.Count(last, "eq_visits"); n == 0 {
		t.Errorf("sixth filtered setup statement never builds eq_visits at all")
	}

	// 🔴 REGRESSION CAUGHT DURING LOCAL TESTING (not merely a mutation this test is designed to
	// catch, but the actual failure this exact assertion was added FOR): sessionScope == "" is a
	// real caller shape — TestCHDashboardRowGuardSkipsOversizedRange calls GetDashboardCHFiltered
	// directly with sessionScope "" (bypassing chfilter.Compile's own empty-filter "1" default)
	// and used to blow up with a ClickHouse NUMBER_OF_ARGUMENTS_DOESNT_MATCH error on
	// `max(toUInt8())` once the first version of this split built ch_eq_visits unconditionally.
	// The setup sequence must stay at exactly 5 statements here, matching
	// buildTodaySinglePassCHFinalQuery's own identical "" check (entrySource stays ch_visits, so
	// there is nothing for ch_eq_visits to serve).
	setupEmptyScope := database.BuildTodaySinglePassClickHouseSetupSQLFiltered("(m.path = {wf0:String})", "")
	if len(setupEmptyScope) != 6 {
		t.Fatalf("BuildTodaySinglePassClickHouseSetupSQLFiltered with sessionScope \"\": got %d statements, want 6 (no ch_eq_visits stage)", len(setupEmptyScope))
	}
	for i, stmt := range setupEmptyScope {
		if strings.Contains(stmt, "ch_eq_visits") {
			t.Errorf("setup statement %d builds ch_eq_visits despite an empty sessionScope: %s", i, stmt)
		}
	}

	// The unfiltered setup sequence must be UNTOUCHED by this change — same five statements, in
	// the same order, that BuildTodaySinglePassClickHouseSetupSQL("") has always produced.
	setupUnfiltered := database.BuildTodaySinglePassClickHouseSetupSQL("")
	if len(setupUnfiltered) != 6 {
		t.Fatalf("BuildTodaySinglePassClickHouseSetupSQL(\"\"): got %d statements, want 6 (ch_src, ch_marks, ch_marks_narrow, ch_visits, ch_nu, ch_dim_out)", len(setupUnfiltered))
	}
	for i, stmt := range setupUnfiltered {
		if strings.Contains(stmt, "eq_base") || strings.Contains(stmt, "eq_visits") {
			t.Errorf("unfiltered setup statement %d references eq_base/eq_visits, which it must never build: %s", i, stmt)
		}
	}

	finalFiltered := database.BuildTodaySinglePassClickHouseFinalQuery(sessionScope)
	// THE REGRESSION THIS GUARDS: before the fix, this statement's own text defined `eq_base AS
	// (`/`eq_marks AS (` inline — ClickHouse's WITH is not materialized (today_single_pass_ch_sql.go's
	// own "FOUR STATEMENTS, NOT ONE" doc comment), so every downstream reference re-ran the whole
	// chain's full-range window-function scan. Measured directly from production system.query_log
	// (largest site): the final query's own text contained `eq_visits` FIVE times (its own
	// definition plus four downstream readers — entry_cheap, entry_out, exit_cheap, exit_out),
	// query_id 92b4686e-fed1-4387-8ab1-977154bb7e30, 2026-10-07 23:41:29, 7,525,589 read_rows /
	// 2.78 s for that one statement alone.
	if strings.Contains(finalFiltered, "eq_base AS (") {
		t.Error("final query still defines eq_base inline — ch_eq_visits split regressed, the full-range scan will re-run once per entry/exit reference again")
	}
	if strings.Contains(finalFiltered, "eq_marks AS (") {
		t.Error("final query still defines eq_marks inline — ch_eq_visits split regressed")
	}
	if strings.Contains(finalFiltered, "eq_visits AS (") {
		t.Error("final query still defines eq_visits inline — ch_eq_visits split regressed")
	}
	if got := strings.Count(finalFiltered, "ch_eq_visits"); got != 4 {
		t.Errorf("final query references ch_eq_visits %d times, want exactly 4 (entry_cheap, entry_out, exit_cheap, exit_out) — entry/exit no longer reading the prebuilt table, or reading it an unexpected number of times", got)
	}

	// The unfiltered final query (sessionScope == "") must be BYTE-FOR-BYTE UNCHANGED — it never
	// touched eq_* before this fix (the inline block was already gated on sessionScopeSQL != "")
	// and must not touch ch_eq_visits either, since GetDashboardCH's own setup sequence never
	// creates that table.
	finalUnfiltered := database.BuildTodaySinglePassClickHouseFinalQuery("")
	if finalUnfiltered != database.TodaySinglePassClickHouseSQL {
		t.Error("BuildTodaySinglePassClickHouseFinalQuery(\"\") no longer matches the package-level TodaySinglePassClickHouseSQL var frozen at init — the unfiltered final query changed")
	}
	if strings.Contains(finalUnfiltered, "ch_eq_visits") {
		t.Error("unfiltered final query references ch_eq_visits, which its own setup sequence never creates")
	}
}

// TestCHEqVisitsDecidesQualifyingSessionsBeforeTheWindow pins buildCHEqVisitsSQL's memory fix:
// the qualifying sessions are chosen by a plain filter on the scope (the row guard's own device),
// and eq_base's window runs over their rows only. The previous form decided qualification with a
// window over EVERY pageview in range, which sorted the whole range however narrow the filter —
// 1.16 GiB for a 132-session page filter on production, against a 1.5 GB per-query cap — and so
// escaped the row guard. That the answer is unchanged is the equivalence test below's job.
//
// MUTATION CHECK: restoring `max(toUInt8(scope)) OVER (PARTITION BY session_id) AS
// session_qualifies` in place of the IN filter fails both assertions.
func TestCHEqVisitsDecidesQualifyingSessionsBeforeTheWindow(t *testing.T) {
	const sessionScope = "(path = {sf0:String})"
	setup := database.BuildTodaySinglePassClickHouseSetupSQLFiltered("(path = {wf0:String})", sessionScope)
	eq := setup[len(setup)-1]
	if !strings.Contains(eq, "AND session_id IN (SELECT session_id FROM pulse.events FINAL WHERE") ||
		!strings.Contains(eq, "AND ("+sessionScope+"))") {
		t.Errorf("ch_eq_visits does not choose its sessions with a filter on the scope before the window:\n%s", eq)
	}
	if strings.Contains(eq, "session_qualifies") || strings.Contains(eq, "OVER (PARTITION BY session_id)") {
		t.Errorf("ch_eq_visits decides qualification with a window over the whole range again:\n%s", eq)
	}
}

// TestCHDashboardFilteredEntryExitEqVisitsEquivalence is the behavioural half: entry/exit (and
// every other card) under a filtered build must still agree with the real per-card Postgres
// oracle once the qualifying-session population moved into its own setup-stage temporary table.
// Four filter shapes, the ones the perf finding named: a single-value "is", "is_not", "contains",
// and a filter matching NO session at all (ch_eq_visits ends up with zero rows — the row-level
// `ev` scan also drops every row, so ch_marks/ch_visits/ch_nu are empty too; every card, entry/
// exit included, must come back empty/zero on both engines, never erroring).
func TestCHDashboardFilteredEntryExitEqVisitsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	// rrSetup only creates Postgres partitions for the CURRENT month (relative to time.Now() at
	// test run time) and the two before it, so this fixture lives on the 2nd of THIS run's
	// current month — always inside that partition regardless of which day of the month the
	// suite happens to run on — unlike chdash_hardcases_test.go's own fixed historical dates,
	// which predate every run this suite will ever execute on and so need no such anchor.
	thisMonth := rrDayStart(0)
	day := bruDate(thisMonth.Year(), thisMonth.Month(), 2)
	end := day.AddDate(0, 0, 1).Add(-time.Microsecond)

	seed := func(session, visitor, path string, minute int) {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: session, visitorID: visitor, path: path, browser: "Chrome", country: "BE",
			ts: day.Add(time.Duration(minute) * time.Minute), engagedDuration: rrF64(10),
		})
	}
	// s1: /a -> /b (entry /a, exit /b) — qualifies for "is /b" and "contains /a".
	seed("eqv-s1", "eqv-v1", "/a", 1)
	seed("eqv-s1", "eqv-v1", "/b", 2)
	// s2: /b -> /c (entry /b, exit /c) — qualifies for "is /b".
	seed("eqv-s2", "eqv-v2", "/b", 10)
	seed("eqv-s2", "eqv-v2", "/c", 11)
	// s3: /c only (entry == exit == /c) — qualifies for neither "is /b" nor "contains /a".
	seed("eqv-s3", "eqv-v3", "/c", 20)
	// s4: /a, /a, /d (entry /a, exit /d) — two pageviews on the SAME path before the exit page,
	// exercising ch_eq_visits' own argMin/argMax tie-break across more than one qualifying row.
	seed("eqv-s4", "eqv-v4", "/a", 30)
	seed("eqv-s4", "eqv-v4", "/a", 31)
	seed("eqv-s4", "eqv-v4", "/d", 32)

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	cases := []struct {
		name    string
		filters []database.DimensionFilter
	}{
		{"page is /b", []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/b"}}}},
		{"page is_not /b", []database.DimensionFilter{{Dimension: "page", Operator: "is_not", Values: []string{"/b"}}}},
		{"page contains /a", []database.DimensionFilter{{Dimension: "page", Operator: "contains", Values: []string{"/a"}}}},
		{"page is /does-not-exist (matches nothing)", []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/does-not-exist"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dash := chBuildExplicitFiltered(t, cc, siteID, day, end, "hour", 10, false, tc.filters)
			p224vCompareEverythingFiltered(t, ctx, c, siteID, day, end, tc.filters, 10, 250, 100, dash)
		})
	}
}
