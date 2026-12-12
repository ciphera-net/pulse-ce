package retention

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The retention sweeps against a real Postgres: the cutoffs are compared by Postgres against
// TIMESTAMPTZ columns, the deleted-team rule is a join against organizations, and the loops end on a
// real row count. None of that is reproducible against a mock.
//
// 🔑 THE TEST CLOCK IS IN 2001, ON PURPOSE. The sweep is table-wide by design, and CI's database is
// shared with every suite that ran before this one, whose org_audit_log rows carry real timestamps. At
// a clock in 2001 every one of those rows lies in the run's future, so nothing but this file's fixtures
// can be due, the counts can be asserted exactly, and no other test's rows are touched.
// requireNothingDueAtTheTestClock checks that assumption before every test instead of trusting it. The
// clock's 12 months back also span 29 February 2000, so the straddle fixtures tell 12 calendar months
// from 365 days.
var sweepClock = time.Date(2001, time.January, 15, 12, 0, 0, 0, time.UTC)

// The test clock's two cutoffs, WRITTEN OUT rather than taken from sweepCutoffsAt: a fixture placed with
// the function under test moves with it, so a wrong cutoff would carry its own straddle rows along and
// pass (two mutation runs did, 19-10-2026). 12 calendar months before the clock is 15-01-2000 12:00 UTC,
// 366 days back because 29-02-2000 is inside; 90 days before it is 17-10-2000 12:00 UTC.
var (
	clockAuditAgeCutoff    = time.Date(2000, time.January, 15, 12, 0, 0, 0, time.UTC)
	clockDeletedTeamCutoff = time.Date(2000, time.October, 17, 12, 0, 0, 0, time.UTC)
)

// onlyTables is the production configuration keeping only the named tables, in production order, with
// no pause. Each DB test sweeps only the tables it seeds: the sweep is table-wide, CI's database is
// shared, and a test's exact counts are about its own fixture.
func onlyTables(names ...string) *sweeper {
	s := newSweeper()
	s.pause = 0
	keep := map[string]bool{}
	for _, n := range names {
		keep[n] = true
	}
	var tables []sweepTable
	for _, t := range s.tables {
		if keep[t.name] {
			tables = append(tables, t)
		}
	}
	s.tables = tables
	return s
}

// setBatch sets one rule's batch limit on a sweeper; it fails the test when the sweeper has no such rule.
func setBatch(t *testing.T, s *sweeper, table, rule string, limit int) {
	t.Helper()
	if st := s.table(table); st != nil {
		for i := range st.steps {
			if st.steps[i].rule == rule {
				st.steps[i].limit = limit
				return
			}
		}
	}
	t.Fatalf("the sweeper has no rule %s on %s", rule, table)
}

// testSweeper is the org_audit_log table alone, with no pause and the given batch sizes, small enough
// that every loop runs several batches and ends on a short one.
func testSweeper(teamBatch, rowBatch int) *sweeper {
	s := onlyTables(sweepTableOrgAuditLog)
	for i := range s.tables[0].steps {
		switch s.tables[0].steps[i].rule {
		case ruleDeletedTeam:
			s.tables[0].steps[i].limit = teamBatch
		case ruleAge:
			s.tables[0].steps[i].limit = rowBatch
		}
	}
	return s
}

// countBatches wraps every step's batch so the test can see how many statements each rule of a table ran.
func countBatches(s *sweeper) map[string]int {
	calls := map[string]int{}
	for ti := range s.tables {
		for i := range s.tables[ti].steps {
			st := &s.tables[ti].steps[i]
			inner, key := st.batch, s.tables[ti].name+"/"+st.rule
			if s.tables[ti].name == sweepTableOrgAuditLog {
				key = st.rule // the audit log's tests predate the other tables and name rules alone
			}
			st.batch = func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
				calls[key]++
				return inner(ctx, tx, cut, limit)
			}
		}
	}
	return calls
}

// requireNothingDueAtTheTestClock fails the test, before it seeds anything, when the shared database
// already holds an org_audit_log row that is due at the test clock: every count below would then be off
// by rows this test did not write. It is a dry run, so it deletes nothing.
func requireNothingDueAtTheTestClock(t *testing.T, db *sql.DB) {
	t.Helper()
	requireNothingDueAtTheTestClockIn(t, db, sweepTableOrgAuditLog)
}

// requireNothingDueAtTheTestClockIn is the same check for any tables: nothing due, held or waiting for a
// clock at the test clock before the test seeds anything.
func requireNothingDueAtTheTestClockIn(t *testing.T, db *sql.DB, tables ...string) {
	t.Helper()
	rep, err := onlyTables(tables...).run(context.Background(), db, SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("baseline dry run at %s: %v", sweepClock, err)
	}
	if rep.LockHeld {
		t.Fatalf("baseline dry run: another retention sweep holds lock %d", sweepsLockKey)
	}
	if len(rep.Before) != len(tables) {
		t.Fatalf("baseline dry run measured %d tables, want %d (%v)", len(rep.Before), len(tables), tables)
	}
	for _, st := range rep.Before {
		if n := st.Overdue() + st.Held + st.Unsettled(); n != 0 {
			t.Fatalf("the shared test database already holds %d %s rows due, held or waiting for a clock at the test clock "+
				"(%s; %+v). A crashed earlier run of this package? Delete them by hand.", n, st.Table, sweepClock, st)
		}
	}
}

// auditRow is one fixture row, identified so a failure names it.
type auditRow struct {
	name     string
	id       string
	survives bool
}

// auditFixture is the rows a test wrote and the teams they belong to; it removes them when the test ends.
type auditFixture struct {
	c    *database.Client
	rows []auditRow
	orgs []string
}

func newAuditFixture(t *testing.T, c *database.Client) *auditFixture {
	f := &auditFixture{c: c}
	t.Cleanup(func() {
		for _, org := range f.orgs {
			_, _ = c.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
		}
	})
	return f
}

// team adds a team: a live one has an organizations row, a deleted one has none.
func (f *auditFixture) team(t *testing.T, live bool) string {
	t.Helper()
	id := uuid.NewString()
	if live {
		id = dbtesting.SeedOrg(t, f.c)
	}
	f.orgs = append(f.orgs, id)
	return id
}

// row writes one audit row at an explicit time (production writes default occurred_at to now(), which
// cannot express an aged row), with an id of production's shape: 12 hex characters.
func (f *auditFixture) row(t *testing.T, org, name, action string, at time.Time, survives bool) {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random id: %v", err)
	}
	id := hex.EncodeToString(b)
	if _, err := f.c.DB().Exec(`
		INSERT INTO org_audit_log (id, org_id, action, resource_type, occurred_at)
		VALUES ($1, $2, $3, 'retention_sweep_test', $4)`, id, org, action, at); err != nil {
		t.Fatalf("insert %q: %v", name, err)
	}
	f.rows = append(f.rows, auditRow{name: name, id: id, survives: survives})
}

// assertSurvivors checks every fixture row by id: a row inside its period must still be there, a row
// past it must be gone, and no other row of the fixture's teams may exist.
func (f *auditFixture) assertSurvivors(t *testing.T) {
	t.Helper()
	rows, err := f.c.DB().Query(`SELECT id FROM org_audit_log WHERE org_id = ANY($1::uuid[])`, pq.Array(f.orgs))
	if err != nil {
		t.Fatalf("read the fixture's rows: %v", err)
	}
	defer rows.Close()
	alive := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		alive[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	want := 0
	for _, r := range f.rows {
		switch {
		case r.survives && !alive[r.id]:
			t.Errorf("DELETED, but inside its period: %s (id %s)", r.name, r.id)
		case !r.survives && alive[r.id]:
			t.Errorf("SURVIVED, but past its period: %s (id %s)", r.name, r.id)
		}
		if r.survives {
			want++
		}
	}
	if len(alive) != want {
		t.Errorf("%d rows of the fixture's teams remain, want %d", len(alive), want)
	}
}

// assertAllPresent checks that a run deleted none of the fixture's rows.
func (f *auditFixture) assertAllPresent(t *testing.T) {
	t.Helper()
	untouched := &auditFixture{c: f.c, orgs: f.orgs}
	for _, r := range f.rows {
		untouched.rows = append(untouched.rows, auditRow{name: r.name, id: r.id, survives: true})
	}
	untouched.assertSurvivors(t)
}

// The straddle fixture's expected counts at the test clock.
const (
	fixtureDeletedTeams    = 4
	fixtureDeletedTeamRows = 10
	fixtureAgeRows         = 5
)

// seedSweepFixture writes the straddle fixture: every cutoff with a row an hour on each side, and every
// shape of team the rules have to tell apart. A = the 12-month cutoff, B = the 90-day cutoff.
func seedSweepFixture(t *testing.T, c *database.Client) *auditFixture {
	t.Helper()
	f := newAuditFixture(t, c)
	now, a, b := sweepClock, clockAuditAgeCutoff, clockDeletedTeamCutoff
	const day = 24 * time.Hour

	// A LIVE team carrying an org_deleted row far past 90 days (a team restored from a backup): the
	// organizations guard keeps all of it.
	live := f.team(t, true)
	f.row(t, live, "live team: an org_deleted row a day past 90 days", "org_deleted", b.Add(-day), true)
	f.row(t, live, "live team: a row a day old", "site_created", now.Add(-day), true)

	// A live team's history around the 12-month cutoff.
	aged := f.team(t, true)
	f.row(t, aged, "live team: 200 days past 12 months", "site_created", a.Add(-200*day), false)
	f.row(t, aged, "live team: 30 days past 12 months", "site_created", a.Add(-30*day), false)
	f.row(t, aged, "live team: a day past 12 months", "site_created", a.Add(-day), false)
	f.row(t, aged, "live team: an hour past 12 months", "site_created", a.Add(-time.Hour), false)
	f.row(t, aged, "live team: an hour inside 12 months", "site_created", a.Add(time.Hour), true)
	f.row(t, aged, "live team: an hour old", "site_created", now.Add(-time.Hour), true)

	// A team deleted 91 days ago, with a row from before the deletion and a straggler written after it:
	// all three go together.
	gone91 := f.team(t, false)
	f.row(t, gone91, "deleted 91 days ago: a row from before the deletion", "site_created", now.Add(-120*day), false)
	f.row(t, gone91, "deleted 91 days ago: its org_deleted row", "org_deleted", now.Add(-91*day), false)
	f.row(t, gone91, "deleted 91 days ago: a row written after the deletion", "admin_plan_granted", now.Add(-10*day), false)

	// A team deleted 89 days ago: not yet, even its older row.
	gone89 := f.team(t, false)
	f.row(t, gone89, "deleted 89 days ago: a row from before the deletion", "site_created", now.Add(-100*day), true)
	f.row(t, gone89, "deleted 89 days ago: its org_deleted row", "org_deleted", now.Add(-89*day), true)

	// The 90-day cutoff an hour each side.
	pastB := f.team(t, false)
	f.row(t, pastB, "deleted an hour past 90 days: its org_deleted row", "org_deleted", b.Add(-time.Hour), false)
	f.row(t, pastB, "deleted an hour past 90 days: an earlier row", "site_created", b.Add(-2*time.Hour), false)
	insideB := f.team(t, false)
	f.row(t, insideB, "deleted an hour inside 90 days: its org_deleted row", "org_deleted", b.Add(time.Hour), true)
	f.row(t, insideB, "deleted an hour inside 90 days: an earlier row, itself past the cutoff", "site_created", b.Add(-2*time.Hour), true)

	// Two org_deleted rows: the EARLIEST is the deletion.
	twice := f.team(t, false)
	f.row(t, twice, "two org_deleted rows: the first, 100 days ago", "org_deleted", now.Add(-100*day), false)
	f.row(t, twice, "two org_deleted rows: the second, 30 days ago", "org_deleted", now.Add(-30*day), false)
	f.row(t, twice, "two org_deleted rows: a row 5 days ago", "site_created", now.Add(-5*day), false)

	// A deleted team with no org_deleted row: the 12-month rule only.
	unmarked := f.team(t, false)
	f.row(t, unmarked, "deleted, no org_deleted row: an hour past 12 months", "site_created", a.Add(-time.Hour), false)
	f.row(t, unmarked, "deleted, no org_deleted row: an hour inside 12 months", "site_created", a.Add(time.Hour), true)
	f.row(t, unmarked, "deleted, no org_deleted row: a day old", "site_created", now.Add(-day), true)

	// A team deleted more than 12 months ago with a straggler written since: the deleted-team rule runs
	// first and takes both. Run the other way round, the age rule would take the marker alone and the
	// straggler would outlive it.
	ancient := f.team(t, false)
	f.row(t, ancient, "deleted over 12 months ago: its org_deleted row", "org_deleted", a.Add(-10*day), false)
	f.row(t, ancient, "deleted over 12 months ago: a row written 5 days ago", "admin_plan_granted", now.Add(-5*day), false)
	return f
}

// assertFixturePreview checks a measurement made before any delete against the fixture.
func assertFixturePreview(t *testing.T, st SweepTableState) {
	t.Helper()
	if st.Table != sweepTableOrgAuditLog {
		t.Fatalf("measured %q, want %s", st.Table, sweepTableOrgAuditLog)
	}
	if st.Teams != fixtureDeletedTeams || st.DueFor(ruleDeletedTeam) != fixtureDeletedTeamRows || st.DueFor(ruleAge) != fixtureAgeRows {
		t.Errorf("preview: %d deleted teams, %d of their rows and %d aged rows due; want %d, %d and %d",
			st.Teams, st.DueFor(ruleDeletedTeam), st.DueFor(ruleAge), fixtureDeletedTeams, fixtureDeletedTeamRows, fixtureAgeRows)
	}
	if want := clockAuditAgeCutoff.AddDate(0, 0, -200); st.Oldest == nil || !st.Oldest.Equal(want) {
		t.Errorf("oldest row = %v, want %s (the fixture's oldest)", st.Oldest, want)
	}
}

// TestRetentionSweepsDeleteExactlyWhatIsPastItsPeriod is the contract: with -apply, every row past its
// period goes and every row inside it stays, identified row by row on both sides of every cutoff; the
// loops run in small batches and end on a short one; the verify finds nothing left; a second run deletes
// nothing.
func TestRetentionSweepsDeleteExactlyWhatIsPastItsPeriod(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClock(t, c.DB())
	f := seedSweepFixture(t, c)

	s := testSweeper(1, 2)
	batches := countBatches(s)
	rep, err := s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	assertFixturePreview(t, rep.Before[0])

	if d := rep.DeletedFor(sweepTableOrgAuditLog, ruleDeletedTeam); d.Rows != fixtureDeletedTeamRows || d.Teams != fixtureDeletedTeams {
		t.Errorf("deleted_team deleted %d rows of %d teams, want %d of %d", d.Rows, d.Teams, fixtureDeletedTeamRows, fixtureDeletedTeams)
	}
	if d := rep.DeletedFor(sweepTableOrgAuditLog, ruleAge); d.Rows != fixtureAgeRows {
		t.Errorf("age deleted %d rows, want %d", d.Rows, fixtureAgeRows)
	}
	// One team per batch: four full batches, then an empty one. Two rows per batch: 2, 2, then a short 1.
	if batches[ruleDeletedTeam] != fixtureDeletedTeams+1 || batches[ruleAge] != 3 {
		t.Errorf("batches: deleted_team %d, age %d; want %d and 3", batches[ruleDeletedTeam], batches[ruleAge], fixtureDeletedTeams+1)
	}

	if rep.After == nil {
		t.Fatal("an -apply run reported no verify pass")
	}
	after := rep.After[0]
	if after.Overdue() != 0 {
		t.Errorf("verify: %d rows still past their period", after.Overdue())
	}
	if want := rep.Before[0].Rows - fixtureDeletedTeamRows - fixtureAgeRows; after.Rows != want {
		t.Errorf("verify: %d rows in the table, want %d", after.Rows, want)
	}
	// The oldest row left is the fixture's youngest past-12-months survivor: an hour inside the cutoff.
	if want := clockAuditAgeCutoff.Add(time.Hour); after.Oldest == nil || !after.Oldest.Equal(want) {
		t.Errorf("verify: oldest row %v, want %s", after.Oldest, want)
	}
	f.assertSurvivors(t)

	// Idempotent: every statement deletes by "past its period now", so a second run finds nothing.
	rep, err = s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for _, d := range rep.Deleted {
		if d.Rows != 0 {
			t.Errorf("second run: %s %s deleted %d rows, want 0", d.Table, d.Rule, d.Rows)
		}
	}
	if rep.Before[0].Overdue() != 0 || rep.After[0].Overdue() != 0 {
		t.Errorf("second run: %d rows due before, %d after; want 0 and 0", rep.Before[0].Overdue(), rep.After[0].Overdue())
	}
	f.assertSurvivors(t)
}

// TestRetentionSweepsDryRunDeletesNothing: without -apply the run measures what the rules would take and
// changes nothing.
func TestRetentionSweepsDryRunDeletesNothing(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClock(t, c.DB())
	f := seedSweepFixture(t, c)

	rep, err := testSweeper(1, 2).run(context.Background(), c.DB(), SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	assertFixturePreview(t, rep.Before[0])
	if rep.After != nil {
		t.Error("a dry run reported a verify pass")
	}
	for _, d := range rep.Deleted {
		if d.Rows != 0 || d.Teams != 0 {
			t.Errorf("dry run: %s %s deleted %d rows of %d teams", d.Table, d.Rule, d.Rows, d.Teams)
		}
	}
	f.assertAllPresent(t)
}

// TestRetentionSweepsBrakeRefusesAMassDeleteUntilTheExactAllowance: a run past the brake deletes nothing
// (dry run and -apply alike), an allowance one row off is refused too, and only the exact total the
// report names lets it through.
func TestRetentionSweepsBrakeRefusesAMassDeleteUntilTheExactAllowance(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClock(t, c.DB())

	// A deleted team with no org_deleted row and brakeMaxRows+1 rows past 12 months.
	org := uuid.NewString()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	prefix := make([]byte, 3)
	if _, err := rand.Read(prefix); err != nil {
		t.Fatal(err)
	}
	n := brakeMaxRows + 1
	if _, err := c.DB().Exec(`
		INSERT INTO org_audit_log (id, org_id, action, resource_type, occurred_at)
		SELECT $1 || lpad(to_hex(g), 6, '0'), $2, 'site_created', 'retention_sweep_test', $3::timestamptz - make_interval(secs => g)
		  FROM generate_series(1, $4::int) g`,
		hex.EncodeToString(prefix), org, clockAuditAgeCutoff.Add(-24*time.Hour), n); err != nil {
		t.Fatalf("seed %d aged rows: %v", n, err)
	}
	count := func() int64 {
		t.Helper()
		var got int64
		if err := c.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = $1`, org).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	s := testSweeper(sweepTeamBatch, sweepRowBatch)

	for _, apply := range []bool{false, true} {
		rep, err := s.run(ctx, c.DB(), SweepOptions{Apply: apply, Now: sweepClock})
		if !errors.Is(err, ErrSweepRefused) || SweepExitCode(err) != 2 {
			t.Fatalf("apply=%v, no allowance: err = %v, want refused (exit 2)", apply, err)
		}
		if !strings.Contains(rep.Refused, "2001 rows in total, more than 2000") || !strings.Contains(rep.Refused, "RETENTION_SWEEP_ALLOW=2001") {
			t.Errorf("apply=%v: refusal %q does not name the total and the allowance", apply, rep.Refused)
		}
		if rep.After != nil || rep.DeletedFor(sweepTableOrgAuditLog, ruleAge).Rows != 0 || count() != n {
			t.Fatalf("apply=%v: a refused run deleted rows (%d left of %d)", apply, count(), n)
		}
	}

	wrong := n - 1
	rep, err := s.run(ctx, c.DB(), SweepOptions{Apply: true, Allow: &wrong, Now: sweepClock})
	if !errors.Is(err, ErrSweepRefused) || !strings.Contains(rep.Refused, "RETENTION_SWEEP_ALLOW=2000 does not match the 2001 rows") {
		t.Fatalf("allowance one row off: err = %v, refusal %q; want refused naming the mismatch", err, rep.Refused)
	}
	if count() != n {
		t.Fatalf("allowance one row off: %d rows left of %d", count(), n)
	}

	exact := n
	rep, err = s.run(ctx, c.DB(), SweepOptions{Apply: true, Allow: &exact, Now: sweepClock})
	if err != nil {
		t.Fatalf("exact allowance: %v", err)
	}
	if !rep.Overridden || rep.DeletedFor(sweepTableOrgAuditLog, ruleAge).Rows != n || count() != 0 || rep.After[0].Overdue() != 0 {
		t.Errorf("exact allowance: overridden %v, deleted %d, %d left, %d overdue; want true, %d, 0, 0",
			rep.Overridden, rep.DeletedFor(sweepTableOrgAuditLog, ruleAge).Rows, count(), rep.After[0].Overdue(), n)
	}
}

// TestRetentionSweepsSkipWhileAnotherRunHoldsTheLock: a second run while one holds the lock measures and
// deletes nothing and exits 0; once the lock is free, a run goes ahead.
func TestRetentionSweepsSkipWhileAnotherRunHoldsTheLock(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClock(t, c.DB())
	f := seedSweepFixture(t, c)

	holder, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	var got bool
	if err := holder.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, sweepsLockKey).Scan(&got); err != nil || !got {
		t.Fatalf("take the sweeps' lock: %v, %v", got, err)
	}

	rep, err := testSweeper(1, 2).run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil || SweepExitCode(err) != 0 || !rep.LockHeld {
		t.Fatalf("run while locked: err %v, LockHeld %v; want nil and true", err, rep.LockHeld)
	}
	if rep.Before != nil || rep.After != nil {
		t.Error("a run that did not get the lock measured the table")
	}
	f.assertAllPresent(t)

	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, sweepsLockKey); err != nil {
		t.Fatal(err)
	}
	rep, err = testSweeper(1, 2).run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil || rep.LockHeld {
		t.Fatalf("run after the lock was released: err %v, LockHeld %v", err, rep.LockHeld)
	}
	f.assertSurvivors(t)
}

// TestRetentionSweepsFailWhenRowsArePastTheirPeriodAfterTheDeletes: the verify pass is what proves an
// -apply run worked. Here the age rule is left out, so its rows are still past their period after the
// deletes, and the run must fail (exit 1) and say how many.
func TestRetentionSweepsFailWhenRowsArePastTheirPeriodAfterTheDeletes(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClock(t, c.DB())
	seedSweepFixture(t, c)

	s := testSweeper(1, 2)
	var kept []sweepStep
	for _, st := range s.tables[0].steps {
		if st.rule != ruleAge {
			kept = append(kept, st)
		}
	}
	s.tables[0].steps = kept

	rep, err := s.run(context.Background(), c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if !errors.Is(err, ErrSweepOverdue) || SweepExitCode(err) != 1 {
		t.Fatalf("err = %v, want ErrSweepOverdue (exit 1)", err)
	}
	if rep.After == nil || rep.After[0].DueFor(ruleAge) != fixtureAgeRows || rep.After[0].Overdue() != fixtureAgeRows {
		t.Errorf("verify: %+v, want the %d aged rows still due", rep.After, fixtureAgeRows)
	}
	if !strings.Contains(err.Error(), "5 rows of org_audit_log") {
		t.Errorf("error %q does not say how many rows are left", err)
	}
	if d := rep.DeletedFor(sweepTableOrgAuditLog, ruleDeletedTeam); d.Rows != fixtureDeletedTeamRows {
		t.Errorf("deleted_team deleted %d rows, want %d", d.Rows, fixtureDeletedTeamRows)
	}
}

// openSweepRole creates a throwaway login role holding EXACTLY sweepGrantsSQL, nothing else, and opens a
// pool connected as it. Dropped when the test ends.
func openSweepRole(t *testing.T, admin *sql.DB) (*sql.DB, string) {
	t.Helper()
	name, secret := make([]byte, 4), make([]byte, 16)
	if _, err := rand.Read(name); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	role, password := "retsweep_"+hex.EncodeToString(name), hex.EncodeToString(secret)
	if _, err := admin.Exec(`CREATE ROLE ` + role + ` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT PASSWORD '` + password + `'`); err != nil {
		t.Fatalf("create the throwaway role: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP OWNED BY ` + role) // its grants, in this database
		_, _ = admin.Exec(`DROP ROLE IF EXISTS ` + role)
	})

	grants := strings.ReplaceAll(sweepGrantsSQL, " TO pulse_retention;", " TO "+role+";")
	if strings.Contains(grants, "pulse_retention") || strings.Count(grants, role) != strings.Count(sweepGrantsSQL, "GRANT ") {
		t.Fatalf("not every line of sweepGrantsSQL ends in \" TO pulse_retention;\":\n%s", sweepGrantsSQL)
	}
	if _, err := admin.Exec(grants); err != nil {
		t.Fatalf("apply sweepGrantsSQL to the throwaway role: %v", err)
	}

	u, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		t.Fatal("TEST_DATABASE_URL must be a postgres:// URL, to connect as the throwaway role with the same host and options")
	}
	u.User = url.UserPassword(role, password)
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open as the throwaway role: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() }) // runs before the DROP ROLE above
	if err := db.Ping(); err != nil {
		t.Fatalf("connect as the throwaway role: %v", err)
	}
	return db, role
}
