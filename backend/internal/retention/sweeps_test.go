package retention

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

)

// The retention sweeps' pure parts: the ruled periods, the cutoffs, the brake, the allowance and the exit
// codes. No database; the DB-backed half is sweeps_db_test.go.

// TestSweepPeriodsArePinned pins the two ruled periods (19-10-2026). They are published in the privacy
// policy's §12, so they are constants and change only together with that page: if this fails, the
// policy row moves first, then this test, then the constant.
func TestSweepPeriodsArePinned(t *testing.T) {
	if orgAuditRetentionMonths != 12 {
		t.Errorf("orgAuditRetentionMonths = %d, want 12 (the ruled team audit log period)", orgAuditRetentionMonths)
	}
	if deletedTeamGraceDays != 90 {
		t.Errorf("deletedTeamGraceDays = %d, want 90 (a deleted team's audit rows, ruled)", deletedTeamGraceDays)
	}
	if applicationRetentionMonths != 12 {
		t.Errorf("applicationRetentionMonths = %d, want 12 (programme applications, ruled)", applicationRetentionMonths)
	}
	if sitelessVerdictRetentionMonths != 12 {
		t.Errorf("sitelessVerdictRetentionMonths = %d, want 12 (bot-filter verdicts with no site, ruled)", sitelessVerdictRetentionMonths)
	}
	if teamNamesKeptRetentionMonths != 12 {
		t.Errorf("teamNamesKeptRetentionMonths = %d, want 12 (a former member's sealed team names, ruled R54, and emails, R75)", teamNamesKeptRetentionMonths)
	}
	// Not a ruled period, but the floor the tombstone guard keeps: the previous filter's cohort window.
	if standingTombstoneDays != 90 {
		t.Errorf("standingTombstoneDays = %d: the tombstone guard keeps revoked standing cohorts that long; "+
			"re-read the privacy policy's bot-filter row before accepting the change", standingTombstoneDays)
	}
}

// TestSweepLedgerAndApplicationCutoffsAreWrittenOut pins the new cutoffs at the DB tests' clock to the
// values those tests write out, so a fixture can never move with the code under test.
func TestSweepLedgerAndApplicationCutoffsAreWrittenOut(t *testing.T) {
	got := sweepCutoffsAt(sweepClock)
	for name, c := range map[string]struct{ got, want time.Time }{
		"Now":               {got.Now, sweepClock},
		"Application":       {got.Application, clockAuditAgeCutoff},
		"SitelessVerdict":   {got.SitelessVerdict, clockSitelessCut},
		"StandingTombstone": {got.StandingTombstone, clockTombstoneLine},
		// 12 calendar months, like the audit log's age rule: the same written-out instant.
		"SenderLeft": {got.SenderLeft, clockAuditAgeCutoff},
	} {
		if !c.got.Equal(c.want) || c.got.Location() != time.UTC {
			t.Errorf("%s at the test clock = %s, want %s in UTC", name, c.got, c.want)
		}
	}
}

// TestSweepCutoffsAreCalendarMonthsAndDaysInUTC pins how the periods become cutoffs: 12 CALENDAR months
// (AddDate), not 365 days, and both computed in UTC whatever zone the clock comes in.
func TestSweepCutoffsAreCalendarMonthsAndDaysInUTC(t *testing.T) {
	// The DB-backed tests' clock and its written-out cutoffs (sweeps_db_test.go): its 12 months back span
	// 29 February 2000, so 12 calendar months are 366 days there and a 365-day implementation would put
	// the cutoff a day late.
	now := sweepClock
	got := sweepCutoffsAt(now)
	want := SweepCutoffs{AuditAge: clockAuditAgeCutoff, DeletedTeam: clockDeletedTeamCutoff}
	if !got.AuditAge.Equal(want.AuditAge) || !got.DeletedTeam.Equal(want.DeletedTeam) {
		t.Fatalf("cutoffs at %s = %+v, want %+v", now, got, want)
	}
	if d := now.Sub(got.AuditAge); d != 366*24*time.Hour {
		t.Errorf("12 months before %s is %s back, want 366 days (the window holds 29 February)", now, d)
	}

	// The same instant given in Brussels time, on the night the clocks went forward (29-03-2026, 01:00
	// UTC): AddDate in local time would land the 90-day cutoff an hour off, because late December is
	// CET and late March CEST.
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}
	instant := time.Date(2026, time.March, 29, 1, 30, 0, 0, time.UTC)
	utc, local := sweepCutoffsAt(instant), sweepCutoffsAt(instant.In(brussels))
	if !utc.AuditAge.Equal(local.AuditAge) || !utc.DeletedTeam.Equal(local.DeletedTeam) {
		t.Errorf("cutoffs depend on the clock's zone: UTC %+v, Brussels %+v", utc, local)
	}
	if local.AuditAge.Location() != time.UTC || local.DeletedTeam.Location() != time.UTC {
		t.Errorf("cutoffs are not in UTC: %v, %v", local.AuditAge.Location(), local.DeletedTeam.Location())
	}
	if want := time.Date(2025, time.December, 29, 1, 30, 0, 0, time.UTC); !utc.DeletedTeam.Equal(want) {
		t.Errorf("90 days before %s = %s, want %s", instant, utc.DeletedTeam, want)
	}
}

// TestSweepBrake pins both thresholds at their edges, and that the allowance only ever lets through the
// exact total it names.
func TestSweepBrake(t *testing.T) {
	table := func(name string, rows int64, due ...int64) SweepTableState {
		st := SweepTableState{Table: name, Rows: rows}
		for i, d := range due {
			st.Due = append(st.Due, SweepRuleRows{Rule: fmt.Sprintf("rule%d", i), Rows: d})
		}
		return st
	}
	allow := func(n int64) *int64 { return &n }

	cases := []struct {
		name       string
		states     []SweepTableState
		allow      *int64
		refused    bool
		overridden bool
		reason     string // a substring the refusal must carry
	}{
		{name: "nothing due", states: []SweepTableState{table("t", 544, 0, 0)}},
		{name: "the first production run (120 of 544)", states: []SweepTableState{table("org_audit_log", 544, 120, 0)}},
		{name: "exactly 2,000 rows in total", states: []SweepTableState{table("t", 1_000_000, 1500, 500)}},
		{name: "2,001 rows in total", states: []SweepTableState{table("t", 1_000_000, 1500, 501)},
			refused: true, reason: "2001 rows in total, more than 2000"},
		{name: "2,001 rows across two tables", states: []SweepTableState{table("a", 1_000_000, 1000), table("b", 1_000_000, 1001)},
			refused: true, reason: "2001 rows in total"},
		{name: "exactly half of a 200-row table", states: []SweepTableState{table("t", 200, 60, 40)}},
		{name: "more than half of a 200-row table", states: []SweepTableState{table("t", 200, 60, 41)},
			refused: true, reason: "101 of the 200 rows of t, more than half of the table"},
		{name: "all of a 199-row table", states: []SweepTableState{table("t", 199, 199)}},
		{name: "the exact allowance", states: []SweepTableState{table("t", 1_000_000, 2412)}, allow: allow(2412),
			overridden: true},
		{name: "an allowance one row off", states: []SweepTableState{table("t", 1_000_000, 2412)}, allow: allow(2411),
			refused: true, reason: "RETENTION_SWEEP_ALLOW=2411 does not match the 2412 rows"},
		{name: "an allowance on a run the brake does not stop", states: []SweepTableState{table("t", 544, 120)}, allow: allow(5000)},
		{name: "no allowance names the one that would do", states: []SweepTableState{table("t", 1_000_000, 2412)},
			refused: true, reason: "run once with RETENTION_SWEEP_ALLOW=2412"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := evaluateBrake(c.states, c.allow)
			if d.Refused() != c.refused {
				t.Fatalf("refused = %v, want %v (reasons %q, total %d)", d.Refused(), c.refused, d.Reasons, d.Total)
			}
			if d.Overridden != c.overridden {
				t.Errorf("overridden = %v, want %v", d.Overridden, c.overridden)
			}
			if c.reason != "" {
				if msg := d.refusal(c.allow); !strings.Contains(msg, c.reason) {
					t.Errorf("refusal %q does not say %q", msg, c.reason)
				}
			}
		})
	}
}

// TestSweepAllowanceParsing: blank is no allowance; anything else is a whole number of rows or an error,
// never quietly "no allowance".
func TestSweepAllowanceParsing(t *testing.T) {
	for _, v := range []string{"", "   "} {
		got, err := ParseSweepAllowance(v)
		if err != nil || got != nil {
			t.Errorf("ParseSweepAllowance(%q) = %v, %v; want nil, nil", v, got, err)
		}
	}
	for v, want := range map[string]int64{"2412": 2412, " 7 ": 7, "0": 0} {
		got, err := ParseSweepAllowance(v)
		if err != nil || got == nil || *got != want {
			t.Errorf("ParseSweepAllowance(%q) = %v, %v; want %d", v, got, err, want)
		}
	}
	for _, v := range []string{"-1", "12a", "1e3", "2,000", "2000.0", "all"} {
		if got, err := ParseSweepAllowance(v); err == nil {
			t.Errorf("ParseSweepAllowance(%q) = %d, want an error", v, *got)
		}
	}
}

// TestSweepExitCodes: 0 done, 2 refused, 1 everything else, wrapped errors included.
func TestSweepExitCodes(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, 0},
		{fmt.Errorf("%w: the run would delete 2412 rows", ErrSweepRefused), 2},
		{fmt.Errorf("%w: 3 rows of org_audit_log", ErrSweepOverdue), 1},
		{errors.New("connection refused"), 1},
		{context.DeadlineExceeded, 1},
	}
	for _, c := range cases {
		if got := SweepExitCode(c.err); got != c.want {
			t.Errorf("SweepExitCode(%v) = %d, want %d", c.err, got, c.want)
		}
	}
}

// TestSweepsLockKeyIsUnused: advisory locks share one keyspace per database, so the sweeps' key must be
// none of the single-bigint keys already taken. The two-int locks (4207, 4208 and the other classes)
// live in a separate keyspace and cannot collide with it.
func TestSweepsLockKeyIsUnused(t *testing.T) {
	// daystatebuilder.builderLockKey is unexported; its value is quoted in sweepsLockKey's comment.
	if sweepsLockKey == 9660260 {
		t.Errorf("sweepsLockKey %d is the day-state builder's key", sweepsLockKey)
	}
}

// TestSweepRefusesABatchLimitBelowOne: a limit of 0 would delete nothing and never come back short, so a
// run configured with one stops before it opens a connection.
func TestSweepRefusesABatchLimitBelowOne(t *testing.T) {
	s := newSweeper()
	s.table(sweepTableOrgAuditLog).steps[1].limit = 0
	rep, err := s.run(context.Background(), nil, SweepOptions{Apply: true})
	if err == nil || !strings.Contains(err.Error(), "batch limit 0") {
		t.Fatalf("run with a zero batch limit: err = %v, want the limit refused", err)
	}
	if rep.Before != nil {
		t.Errorf("the run measured something before refusing its configuration")
	}
}

// TestSweepsRunTheDeletedTeamRuleFirst: deleted_team before age, or the age rule could take a
// long-deleted team's marker on its own and strand the rows written after it (the DB-backed test proves
// the consequence; this pins the order where it is configured).
func TestSweepsRunTheDeletedTeamRuleFirst(t *testing.T) {
	s := newSweeper()
	audit := s.table(sweepTableOrgAuditLog)
	if audit == nil {
		t.Fatalf("tables = %+v, want org_audit_log among them", s.tables)
	}
	var rules []string
	for _, st := range audit.steps {
		rules = append(rules, st.rule)
	}
	if got := strings.Join(rules, ","); got != ruleDeletedTeam+","+ruleAge {
		t.Errorf("org_audit_log rules run as %s, want %s,%s", got, ruleDeletedTeam, ruleAge)
	}
}

// TestSweepsTableOrder pins the order newSweeper explains: the applications' clocks before the audit
// log's deleted_team rule (they read the org_deleted row it deletes), and the scope rows before the
// verdicts (a verdict goes only once none of its scope rows is left). The DB-backed tests prove the
// consequences; this pins the configuration, and every rule of every table.
func TestSweepsTableOrder(t *testing.T) {
	var got []string
	for _, tb := range newSweeper().tables {
		var rules []string
		for _, st := range tb.steps {
			rules = append(rules, st.rule)
		}
		entry := tb.name + ":" + strings.Join(rules, ",")
		if tb.clock != nil {
			entry += " clocks:" + strings.Join(tb.clockChanges, ",")
		}
		got = append(got, entry)
	}
	want := []string{
		"opensource_applications:grant_ended,decided,undecided clocks:start,clear",
		"org_audit_log:deleted_team,age",
		"cerberus_decisions:site_period",
		"cerberus_verdict_scope:site_period",
		"cerberus_verdicts:site_period,siteless",
		"team_sealed_names:erased,sender_left",
		"team_sealed_emails:erased,sender_left",
		"team_identity_keys:erased",
	}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("tables run as\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
