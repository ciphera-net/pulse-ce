//go:build !community

package retention

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The team-names rules (sweeps_team_names.go) against a real Postgres, at the same 2001 clock as the other
// sweeps' tests: the departures and tombstones below are dated around it, so no row another suite left in
// CI's shared database can be due. The 12-month cutoff at the clock is clockAuditAgeCutoff (15-01-2000
// 12:00 UTC), written out in sweeps_db_test.go; every expectation below is written out per case.

var (
	fixtureErasedAt         = time.Date(2000, time.June, 1, 0, 0, 0, 0, time.UTC) // before the clock: this run's
	fixtureErasedLater      = sweepClock.Add(24 * time.Hour)                      // after the clock: not this run's
	fixtureLeftPastCutoff   = clockAuditAgeCutoff.Add(-time.Second)
	fixtureLeftInsidePeriod = clockAuditAgeCutoff.Add(time.Second)
)

const (
	fixtureSealedErasedDue = 3 // an erased sender, an erased recipient, and a row both erased and past its departure
	fixtureSealedLeftDue   = 1
	fixtureKeysErasedDue   = 3
)

// teamNamesFixture is one team and its people. keys and rows record each value with whether an -apply run
// at the test clock must delete it.
type teamNamesFixture struct {
	c    *database.Client
	org  string
	keys map[string]bool    // person -> key row gone after -apply
	rows map[[2]string]bool // (sender, recipient) -> row gone after -apply
}

func newTeamNamesFixture(t *testing.T, c *database.Client) *teamNamesFixture {
	t.Helper()
	f := &teamNamesFixture{c: c, org: dbtesting.SeedOrg(t, c), keys: map[string]bool{}, rows: map[[2]string]bool{}}
	t.Cleanup(func() {
		for id := range f.keys {
			_, _ = c.DB().Exec(`DELETE FROM team_identity_keys WHERE user_id = $1`, id)
			_, _ = c.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, id)
		}
	})
	return f
}

// person writes a key row (random point-shaped bytes: the sweep reads none of them), a membership when
// member, a tombstone when erasedAt is set, and records whether the key must go.
func (f *teamNamesFixture) person(t *testing.T, member bool, erasedAt *time.Time, keyGone bool) string {
	t.Helper()
	id := uuid.NewString()
	pub := make([]byte, 65)
	if _, err := rand.Read(pub); err != nil {
		t.Fatal(err)
	}
	pub[0] = 0x04
	env := make([]byte, 219)
	env[0] = 0x01
	if _, err := f.c.DB().Exec(`INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key)
		VALUES ($1, $2, sha256($2), $3)`, id, pub, env); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	f.keys[id] = keyGone
	if member {
		dbtesting.SeedOrgMemberAs(t, f.c, f.org, id, "member")
	}
	if erasedAt != nil {
		if _, err := f.c.DB().Exec(`INSERT INTO deleted_users (user_id, deleted_at) VALUES ($1, $2)`, id, *erasedAt); err != nil {
			t.Fatalf("seed tombstone: %v", err)
		}
	}
	return id
}

// row writes a sealed row from sender to recipient (a member), kept since leftAt when it is not nil.
func (f *teamNamesFixture) row(t *testing.T, sender, recipient string, leftAt *time.Time, gone bool) {
	t.Helper()
	sealed := make([]byte, 594)
	sealed[0] = 0x01
	if _, err := f.c.DB().Exec(`
		INSERT INTO team_sealed_names (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, name_tag, sealed, sender_left_at)
		SELECT $1, $2, $3, s.key_id, r.key_id, $4, $5, $6
		  FROM team_identity_keys s, team_identity_keys r WHERE s.user_id = $2 AND r.user_id = $3`,
		f.org, sender, recipient, make([]byte, 16), sealed, leftAt); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	f.rows[[2]string{sender, recipient}] = gone
}

// seed writes one row per case the two rules must tell apart.
func (f *teamNamesFixture) seed(t *testing.T) {
	t.Helper()
	at := func(d time.Time) *time.Time { return &d }
	reader := f.person(t, true, nil, false)
	// A sender who left a second past 12 months ago: sender_left takes the row; the key stays (not erased).
	f.row(t, f.person(t, false, nil, false), reader, at(fixtureLeftPastCutoff), true)
	// One who left a second inside the 12 months: kept.
	f.row(t, f.person(t, false, nil, false), reader, at(fixtureLeftInsidePeriod), false)
	// A current member's row: no clock at all.
	f.row(t, f.person(t, true, nil, false), reader, nil, false)
	// An erased sender and an erased recipient: erased takes the rows and the keys.
	f.row(t, f.person(t, true, &fixtureErasedAt, true), reader, nil, true)
	f.row(t, reader, f.person(t, true, &fixtureErasedAt, true), nil, true)
	// Erased after the run's clock: not this run's (the shape of every tombstone CI's other suites write).
	f.row(t, f.person(t, true, &fixtureErasedLater, false), reader, nil, false)
	// Erased AND past the departure: one row, counted once, by the rule that runs first (erased).
	f.row(t, f.person(t, false, &fixtureErasedAt, true), reader, at(fixtureLeftPastCutoff), true)
}

func (f *teamNamesFixture) assertPreview(t *testing.T, states []SweepTableState) {
	t.Helper()
	sealed, _ := StateFor(states, sweepTableSealedNames)
	if sealed.DueFor(ruleErased) != fixtureSealedErasedDue || sealed.DueFor(ruleSenderLeft) != fixtureSealedLeftDue {
		t.Errorf("team_sealed_names preview: erased %d, sender_left %d; want %d and %d",
			sealed.DueFor(ruleErased), sealed.DueFor(ruleSenderLeft), fixtureSealedErasedDue, fixtureSealedLeftDue)
	}
	if sealed.Oldest == nil || !sealed.Oldest.Equal(fixtureLeftPastCutoff) {
		t.Errorf("team_sealed_names oldest departure = %v, want %s", sealed.Oldest, fixtureLeftPastCutoff)
	}
	keys, _ := StateFor(states, sweepTableIdentityKeys)
	if keys.DueFor(ruleErased) != fixtureKeysErasedDue {
		t.Errorf("team_identity_keys preview: erased %d, want %d", keys.DueFor(ruleErased), fixtureKeysErasedDue)
	}
}

// assertLeft checks every fixture row and key: present unless applied says the -apply run took it.
func (f *teamNamesFixture) assertLeft(t *testing.T, applied bool) {
	t.Helper()
	for r, gone := range f.rows {
		var n int
		if err := f.c.DB().QueryRow(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`,
			f.org, r[0], r[1]).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if want := presentUnless(applied && gone); n != want {
			t.Errorf("row %s -> %s: %d left, want %d", r[0][:8], r[1][:8], n, want)
		}
	}
	for id, gone := range f.keys {
		var n int
		if err := f.c.DB().QueryRow(`SELECT count(*) FROM team_identity_keys WHERE user_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if want := presentUnless(applied && gone); n != want {
			t.Errorf("key of %s: %d left, want %d", id[:8], n, want)
		}
	}
}

func presentUnless(gone bool) int {
	if gone {
		return 0
	}
	return 1
}

// TestTeamNamesSweepsDeleteExactlyWhatIsPastItsPeriod: a dry run measures and deletes nothing; -apply takes
// exactly the rows 12 months past their sender's departure and both tables' rows of people erased by the
// run's clock, counts a row due under both rules once, and leaves nothing overdue.
func TestTeamNamesSweepsDeleteExactlyWhatIsPastItsPeriod(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableSealedNames, sweepTableIdentityKeys)
	f := newTeamNamesFixture(t, c)
	f.seed(t)

	s := onlyTables(sweepTableSealedNames, sweepTableIdentityKeys)
	rep, err := s.run(ctx, c.DB(), SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	f.assertPreview(t, rep.Before)
	f.assertLeft(t, false)

	rep, err = s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, c := range []struct {
		table, rule string
		want        int64
	}{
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
}

// TestTeamNamesSweepKeepsTheRowsOfASenderWhoRejoinsMeanwhile: a row due when the batch selected it, whose
// sender rejoins while the batch waits for its lock (the membership trigger clears sender_left_at), must
// not be deleted: the DELETE re-checks its condition on the row it finally locks.
func TestTeamNamesSweepKeepsTheRowsOfASenderWhoRejoinsMeanwhile(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableSealedNames, sweepTableIdentityKeys)
	f := newTeamNamesFixture(t, c)
	reader := f.person(t, true, nil, false)
	sender := f.person(t, false, nil, false)
	left := fixtureLeftPastCutoff
	f.row(t, sender, reader, &left, false)

	holder, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE team_sealed_names SET sender_left_at = NULL
		WHERE organization_id = $1 AND sender_id = $2`, f.org, sender); err != nil {
		t.Fatalf("rejoin: %v", err)
	}

	rep, err := runAgainstAHeldRow(t, c.DB(), holder, onlyTables(sweepTableSealedNames))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if st, _ := StateFor(rep.Before, sweepTableSealedNames); st.DueFor(ruleSenderLeft) != 1 {
		t.Errorf("preview: %d due, want 1 (the row was due before the rejoin committed)", st.DueFor(ruleSenderLeft))
	}
	if got := rep.DeletedFor(sweepTableSealedNames, ruleSenderLeft).Rows; got != 0 {
		t.Errorf("deleted %d rows, want 0", got)
	}
	f.assertLeft(t, false)
}
