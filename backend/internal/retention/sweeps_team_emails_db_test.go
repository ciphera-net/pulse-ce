//go:build !community

package retention

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The team-emails rules (team_sealed_emails, migration 264: the sealed tables' shared rules in
// sweeps_team_names.go) against a real Postgres, at the 2001 clock. The fixture is the team-names fixture with,
// beside every sealed name, the email row the same sender sealed for the same recipient: the same departures,
// the same tombstones, so the same rows are due under the same rules, and the key rows both tables hang off are
// counted once. The sweep reads no role: that only owners and admins hold an email row is the write route's and
// the role trigger's (internal/api, internal/database).

// seedTeamEmailTwins copies every sealed name of the fixture's team into team_sealed_emails, sender_left_at
// included.
func seedTeamEmailTwins(t *testing.T, f *teamNamesFixture) {
	t.Helper()
	res, err := f.c.DB().Exec(`
		INSERT INTO team_sealed_emails (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed, sender_left_at)
		SELECT organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, name_tag, sealed, sender_left_at
		  FROM team_sealed_names WHERE organization_id = $1`, f.org)
	if err != nil {
		t.Fatalf("seed the email twins: %v", err)
	}
	if n, _ := res.RowsAffected(); n != int64(len(f.rows)) {
		t.Fatalf("seeded %d email twins for %d sealed names", n, len(f.rows))
	}
}

func assertEmailTwinsPreview(t *testing.T, states []SweepTableState) {
	t.Helper()
	sealed, ok := StateFor(states, sweepTableSealedEmails)
	if !ok {
		t.Fatalf("the run measured no %s", sweepTableSealedEmails)
	}
	if sealed.DueFor(ruleErased) != fixtureSealedErasedDue || sealed.DueFor(ruleSenderLeft) != fixtureSealedLeftDue {
		t.Errorf("team_sealed_emails preview: erased %d, sender_left %d; want %d and %d",
			sealed.DueFor(ruleErased), sealed.DueFor(ruleSenderLeft), fixtureSealedErasedDue, fixtureSealedLeftDue)
	}
	if sealed.Oldest == nil || !sealed.Oldest.Equal(fixtureLeftPastCutoff) {
		t.Errorf("team_sealed_emails oldest departure = %v, want %s", sealed.Oldest, fixtureLeftPastCutoff)
	}
}

// assertEmailTwinsLeft checks every email twin: present unless applied says the -apply run took its name.
func assertEmailTwinsLeft(t *testing.T, f *teamNamesFixture, applied bool) {
	t.Helper()
	for r, gone := range f.rows {
		var n int
		if err := f.c.DB().QueryRow(`SELECT count(*) FROM team_sealed_emails WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`,
			f.org, r[0], r[1]).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if want := presentUnless(applied && gone); n != want {
			t.Errorf("email row %s -> %s: %d left, want %d", r[0][:8], r[1][:8], n, want)
		}
	}
}

// TestTeamEmailsSweepsDeleteExactlyWhatIsPastItsPeriod: a dry run measures and deletes nothing; -apply takes
// exactly the email rows 12 months past their sender's departure and the rows of people erased by the run's
// clock, as it takes the names, counts a row due under both rules once, runs before the key rows (whose
// cascade would otherwise take the erased people's rows uncounted) and leaves nothing overdue.
func TestTeamEmailsSweepsDeleteExactlyWhatIsPastItsPeriod(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableSealedNames, sweepTableSealedEmails, sweepTableIdentityKeys)
	f := newTeamNamesFixture(t, c)
	f.seed(t)
	seedTeamEmailTwins(t, f)

	s := onlyTables(sweepTableSealedNames, sweepTableSealedEmails, sweepTableIdentityKeys)
	rep, err := s.run(ctx, c.DB(), SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	f.assertPreview(t, rep.Before)
	assertEmailTwinsPreview(t, rep.Before)
	assertEmailTwinsLeft(t, f, false)

	rep, err = s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, c := range []struct {
		table, rule string
		want        int64
	}{
		{sweepTableSealedEmails, ruleErased, fixtureSealedErasedDue},
		{sweepTableSealedEmails, ruleSenderLeft, fixtureSealedLeftDue},
		{sweepTableSealedNames, ruleErased, fixtureSealedErasedDue},
		{sweepTableSealedNames, ruleSenderLeft, fixtureSealedLeftDue},
		{sweepTableIdentityKeys, ruleErased, fixtureKeysErasedDue},
	} {
		if got := rep.DeletedFor(c.table, c.rule).Rows; got != c.want {
			t.Errorf("%s %s deleted %d, want %d", c.table, c.rule, got, c.want)
		}
	}
	for _, st := range rep.After {
		if st.Overdue() != 0 {
			t.Errorf("verify: %s still has %d overdue", st.Table, st.Overdue())
		}
	}
	f.assertLeft(t, true)
	assertEmailTwinsLeft(t, f, true)
}

// TestTeamEmailsSweepKeepsTheRowsOfASenderWhoRejoinsMeanwhile: an email row due when the batch selected it, whose
// sender rejoins while the batch waits for its lock (the membership trigger clears sender_left_at), must not be
// deleted: the DELETE re-checks its condition on the row it finally locks.
func TestTeamEmailsSweepKeepsTheRowsOfASenderWhoRejoinsMeanwhile(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableSealedEmails, sweepTableIdentityKeys)
	f := newTeamNamesFixture(t, c)
	reader := f.person(t, true, nil, false)
	sender := f.person(t, false, nil, false)
	left := fixtureLeftPastCutoff
	f.row(t, sender, reader, &left, false)
	seedTeamEmailTwins(t, f)

	holder, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE team_sealed_emails SET sender_left_at = NULL
		WHERE organization_id = $1 AND sender_id = $2`, f.org, sender); err != nil {
		t.Fatalf("rejoin: %v", err)
	}

	rep, err := runAgainstAHeldRow(t, c.DB(), holder, onlyTables(sweepTableSealedEmails))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if st, _ := StateFor(rep.Before, sweepTableSealedEmails); st.DueFor(ruleSenderLeft) != 1 {
		t.Errorf("preview: %d due, want 1 (the row was due before the rejoin committed)", st.DueFor(ruleSenderLeft))
	}
	if got := rep.DeletedFor(sweepTableSealedEmails, ruleSenderLeft).Rows; got != 0 {
		t.Errorf("deleted %d rows, want 0", got)
	}
	assertEmailTwinsLeft(t, f, false)
}
