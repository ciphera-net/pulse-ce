//go:build !community

package retention

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The two deletes whose row a writer can change while the batch waits for its lock: a verdict revoked a
// moment ago (its latest instant moves to now), and a never-claimed application whose claim link an
// operator re-sends (a new claim_expires_at). Postgres re-checks a DELETE's own WHERE clause on the row
// version it finally locks (EvalPlanQual), not the selection that picked the row, so both statements
// state the row's conditions in the DELETE itself. Each test holds the row with an uncommitted UPDATE,
// waits until the sweep's backend is waiting on that lock, commits, and checks the row survived.

// waitForSweepToBlock returns once a backend named retention-sweeps (the run sets application_name) is
// waiting on a lock in this database. It fails the test if the run finished first: then the race the
// test needs never happened, and a pass would prove nothing.
func waitForSweepToBlock(t *testing.T, admin *sql.DB, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second) // inside the batch's 5 s lock_timeout
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("the sweep finished before it waited on the held row: the race never happened")
		default:
		}
		var waiting bool
		if err := admin.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			 WHERE application_name = 'retention-sweeps' AND wait_event_type = 'Lock' AND datname = current_database())`).
			Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the sweep did not wait on the held row within 4 s")
}

// runAgainstAHeldRow runs s with -apply while holder holds a row, commits holder once the run waits on
// it, and returns the run's report and error.
func runAgainstAHeldRow(t *testing.T, admin *sql.DB, holder *sql.Tx, s *sweeper) (SweepReport, error) {
	t.Helper()
	done := make(chan struct{})
	var rep SweepReport
	var runErr error
	go func() {
		defer close(done)
		rep, runErr = s.run(context.Background(), admin, SweepOptions{Apply: true, Now: sweepClock})
	}()
	waitForSweepToBlock(t, admin, done)
	if err := holder.Commit(); err != nil {
		t.Fatalf("commit the concurrent change: %v", err)
	}
	<-done
	return rep, runErr
}

// TestLedgerVerdictDeleteRechecksARowRevokedMeanwhile: a verdict due when the batch selected it, revoked
// (by the run's clock, an hour ago) while the batch waits for its lock, must not be deleted: its latest
// instant is now inside its site's period.
func TestLedgerVerdictDeleteRechecksARowRevokedMeanwhile(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableVerdicts)
	f := newLedgerFixture(t, c)
	day, six := 24*time.Hour, clockSixMonthSite
	v := f.verdict(t, "lapsed 10 days past the cutoff, revoked while the sweep waits for it", verdictSpec{
		kind: "session", site: f.site(t, 6, false), state: "expired",
		promoted: six.Add(-30 * day), expires: six.Add(-10 * day), evidenceTo: six.Add(-31 * day)}, true)

	holder, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE cerberus_verdicts
		SET state = 'revoked', revoked_at = $2, revoked_reason = 'retention_sweep_test' WHERE id = $1`, v, sweepClock.Add(-time.Hour)); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	rep, err := runAgainstAHeldRow(t, c.DB(), holder, onlyTables(sweepTableVerdicts))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if st, _ := StateFor(rep.Before, sweepTableVerdicts); st.DueFor(ruleSitePeriod) != 1 {
		t.Errorf("preview: %d due, want 1 (the verdict was due before its revocation committed)", st.DueFor(ruleSitePeriod))
	}
	if got := rep.DeletedFor(sweepTableVerdicts, ruleSitePeriod).Rows; got != 0 {
		t.Errorf("deleted %d verdicts, want 0", got)
	}
	f.assertSurvivors(t)
}

// TestApplicationDeleteRechecksALinkResentMeanwhile: a never-claimed application due when the batch
// selected it, whose claim link an operator re-sends while the batch waits for its lock, must not be
// deleted: its link works again for 30 days.
func TestApplicationDeleteRechecksALinkResentMeanwhile(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableApplications)
	f := newAppFixture(t, c)
	decided := clockAuditAgeCutoff.Add(-time.Hour)
	expired := decided.Add(30 * 24 * time.Hour)
	id := f.app(t, "approved, never claimed, decided past 12 months, its link re-sent while the sweep waits for it",
		appSpec{status: "approved", created: decided.Add(-time.Hour), decided: &decided, claimExpires: &expired}, true, noClock)

	holder, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE opensource_applications SET claim_expires_at = $2 WHERE id = $1`,
		id, sweepClock.Add(30*24*time.Hour)); err != nil {
		t.Fatalf("re-send the link: %v", err)
	}

	rep, err := runAgainstAHeldRow(t, c.DB(), holder, onlyTables(sweepTableApplications))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if st, _ := StateFor(rep.Before, sweepTableApplications); st.DueFor(ruleDecided) != 1 {
		t.Errorf("preview: %d due, want 1 (the application was due before the re-send committed)", st.DueFor(ruleDecided))
	}
	if got := rep.DeletedFor(sweepTableApplications, ruleDecided).Rows; got != 0 {
		t.Errorf("deleted %d applications, want 0", got)
	}
	f.assertApps(t, sweepClock)
}
