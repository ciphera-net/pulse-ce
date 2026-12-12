//go:build !community

package retention

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Programme applications against a real Postgres (sweeps_applications.go): the plan-runs test is a join
// over three tables, the clock reads a deleted team's audit row, and the rules are timestamp comparisons
// against the run's clock. Same clock as sweeps_db_test.go (15-01-2001 12:00 UTC); every application is
// decided before it, so the clocks see these rows and nothing CI's other suites left (they are decided in
// the clock's future).

// appClock is what an application's grant_ended_at must read after the run: nil (no clock), the run's own
// clock, or an exact instant.
type appClock struct {
	none, runClock bool
	at             time.Time
}

var (
	noClock      = appClock{none: true}
	runClockSeen = appClock{runClock: true}
)

func clockAt(t time.Time) appClock { return appClock{at: t} }

type appRow struct {
	name      string
	id        string
	survives  bool
	wantClock appClock
	// written is the clock the row was written with (nil: none), for the dry run's "nothing changed".
	written *time.Time
}

// appFixture is the applications, teams, billing rows and audit rows a test wrote; all removed at the end.
type appFixture struct {
	c    *database.Client
	apps []appRow
	orgs []string // every team id the fixture used, live or deleted
}

func newAppFixture(t *testing.T, c *database.Client) *appFixture {
	f := &appFixture{c: c}
	t.Cleanup(func() {
		for _, a := range f.apps {
			_, _ = c.DB().Exec(`DELETE FROM opensource_applications WHERE id = $1`, a.id)
		}
		for _, org := range f.orgs {
			_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org)
			_, _ = c.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
		}
	})
	return f
}

// team adds a team: a live one has an organizations row and, when plan is set, a billing row with that
// plan and status; a deleted one has neither.
func (f *appFixture) team(t *testing.T, live bool, plan, status string) string {
	t.Helper()
	id := uuid.NewString()
	if live {
		id = dbtesting.SeedOrg(t, f.c)
		if plan != "" {
			if _, err := f.c.DB().Exec(`INSERT INTO organization_billing (organization_id, plan_id, subscription_status) VALUES ($1, $2, $3)`,
				id, plan, status); err != nil {
				t.Fatalf("insert billing: %v", err)
			}
		}
	}
	f.orgs = append(f.orgs, id)
	return id
}

// marker writes a team's org_deleted audit row at an explicit time, with an id of production's shape.
func (f *appFixture) marker(t *testing.T, org string, at time.Time) {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.DB().Exec(`
		INSERT INTO org_audit_log (id, org_id, action, resource_type, occurred_at)
		VALUES ($1, $2, 'org_deleted', 'organization', $3)`, hex.EncodeToString(b), org, at); err != nil {
		t.Fatalf("insert org_deleted marker: %v", err)
	}
}

// appSpec is one application. claimed and org are optional; grantEnded presets the clock.
type appSpec struct {
	kind, status                   string
	created                        time.Time
	decided, claimed, claimExpires *time.Time
	org                            string
	grantEnded                     *time.Time
}

func (f *appFixture) app(t *testing.T, name string, a appSpec, survives bool, want appClock) string {
	t.Helper()
	if a.kind == "" {
		a.kind = "opensource"
	}
	var decidedBy, org any
	if a.status != "pending" {
		decidedBy = uuid.NewString()
	}
	if a.org != "" {
		org = a.org
	}
	id := uuid.NewString()
	if _, err := f.c.DB().Exec(`
		INSERT INTO opensource_applications (id, kind, project_name, project_url, contact_email, description, status,
		                                     decided_by, decided_at, created_at, claimed_at, claim_expires_at, organization_id, grant_ended_at)
		VALUES ($1, $2, 'retention sweep test', 'https://example.com', 'applicant@example.com', 'retention sweep test', $3,
		        $4, $5, $6, $7, $8, $9, $10)`,
		id, a.kind, a.status, decidedBy, a.decided, a.created, a.claimed, a.claimExpires, org, a.grantEnded); err != nil {
		t.Fatalf("insert application %q: %v", name, err)
	}
	f.apps = append(f.apps, appRow{name: name, id: id, survives: survives, wantClock: want, written: a.grantEnded})
	return id
}

// assertApps checks every application: survivors present with the clock they must carry, the rest gone.
// runClock is the clock of the run that settled them.
func (f *appFixture) assertApps(t *testing.T, runClock time.Time) {
	t.Helper()
	for _, a := range f.apps {
		var ended sql.NullTime
		err := f.c.DB().QueryRow(`SELECT grant_ended_at FROM opensource_applications WHERE id = $1`, a.id).Scan(&ended)
		switch {
		case err == sql.ErrNoRows:
			if a.survives {
				t.Errorf("DELETED, but inside its period or guarded: %s", a.name)
			}
			continue
		case err != nil:
			t.Fatalf("look up %s: %v", a.name, err)
		}
		if !a.survives {
			t.Errorf("SURVIVED, but past its period: %s", a.name)
			continue
		}
		switch w := a.wantClock; {
		case w.none:
			if ended.Valid {
				t.Errorf("%s: clock %s, want none", a.name, ended.Time.UTC())
			}
		case w.runClock:
			if !ended.Valid || !ended.Time.Equal(runClock) {
				t.Errorf("%s: clock %v, want the run's clock %s", a.name, ended, runClock)
			}
		default:
			if !ended.Valid || !ended.Time.Equal(w.at) {
				t.Errorf("%s: clock %v, want %s", a.name, ended, w.at)
			}
		}
	}
}

// The applications fixture's expected counts at the test clock.
const (
	fixtureAppsGrantEndedDue = 2 // A6, A20
	fixtureAppsDecidedDue    = 3 // A12, A15, A16
	fixtureAppsUndecidedDue  = 1 // A18
	fixtureAppsHeld          = 1 // A14
	fixtureAppsClockStarts   = 6 // A2, A3, A4, A5, A9, A11
	fixtureAppsClockClears   = 1 // A8
)

// seedAppFixture writes every shape the applications' clocks and rules have to tell apart. C is the
// 12-month cutoff, 15-01-2000 12:00 UTC.
func seedAppFixture(t *testing.T, c *database.Client) *appFixture {
	t.Helper()
	f := newAppFixture(t, c)
	cut, h, day := clockAuditAgeCutoff, time.Hour, 24*time.Hour
	at := func(tm time.Time) *time.Time { return &tm }
	long := time.Date(1999, time.March, 1, 0, 0, 0, 0, time.UTC) // decided long before the cutoff

	running := f.team(t, true, "opensource", "active")
	paid := f.team(t, true, "team", "active")
	canceled := f.team(t, true, "opensource", "canceled")
	startups := f.team(t, true, "startups", "active")
	restored := f.team(t, true, "opensource", "past_due") // past_due is still entitled
	gone := f.team(t, false, "", "")
	f.marker(t, gone, time.Date(2000, time.June, 1, 0, 0, 0, 0, time.UTC))
	goneNoMarker := f.team(t, false, "", "")
	goneTwice := f.team(t, false, "", "")
	f.marker(t, goneTwice, time.Date(1999, time.December, 1, 0, 0, 0, 0, time.UTC)) // before its claim: an aborted deletion
	f.marker(t, goneTwice, time.Date(2000, time.March, 1, 0, 0, 0, 0, time.UTC))

	claimed := func(org string, decided, claimedAt time.Time) appSpec {
		return appSpec{status: "approved", created: decided.Add(-h), decided: &decided, claimed: &claimedAt,
			claimExpires: at(decided.Add(30 * day)), org: org}
	}

	f.app(t, "A1 claimed, plan still runs, decided long ago (an unrenewed grant still runs)",
		claimed(running, long, long.Add(h)), true, noClock)
	f.app(t, "A2 claimed, the team moved to a paid plan: clock starts now",
		claimed(paid, long, long.Add(h)), true, runClockSeen)
	f.app(t, "A3 claimed, team deleted after the claim: clock from its org_deleted row",
		claimed(gone, time.Date(2000, time.May, 1, 0, 0, 0, 0, time.UTC), time.Date(2000, time.May, 1, 1, 0, 0, 0, time.UTC)),
		true, clockAt(time.Date(2000, time.June, 1, 0, 0, 0, 0, time.UTC)))
	f.app(t, "A4 claimed, team deleted with no org_deleted row: clock starts now",
		claimed(goneNoMarker, long, long.Add(h)), true, runClockSeen)
	f.app(t, "A5 claimed, team deleted twice: the first org_deleted row at or after the claim, not the one before it",
		claimed(goneTwice, time.Date(2000, time.February, 1, 0, 0, 0, 0, time.UTC), time.Date(2000, time.February, 1, 1, 0, 0, 0, time.UTC)),
		true, clockAt(time.Date(2000, time.March, 1, 0, 0, 0, 0, time.UTC)))
	a6 := claimed(paid, long, long.Add(h))
	a6.grantEnded = at(cut.Add(-h))
	f.app(t, "A6 claimed, its grant ended an hour past 12 months, plan not running", a6, false, noClock)
	a7 := claimed(paid, long, long.Add(h))
	a7.grantEnded = at(cut.Add(h))
	f.app(t, "A7 claimed, its grant ended an hour inside 12 months", a7, true, clockAt(cut.Add(h)))
	a8 := claimed(restored, long, long.Add(h))
	a8.grantEnded = at(cut.Add(-h))
	f.app(t, "A8 stamped past 12 months, but its plan runs again: clock cleared, kept", a8, true, noClock)
	f.app(t, "A9 claimed, plan canceled (not entitled): clock starts now",
		claimed(canceled, long, long.Add(h)), true, runClockSeen)
	a10 := claimed(startups, long, long.Add(h))
	a10.kind = "startups"
	f.app(t, "A10 a startups application on the startups plan: runs", a10, true, noClock)
	f.app(t, "A11 an open-source application whose team holds the startups plan: not its plan, clock starts",
		claimed(startups, long, long.Add(h)), true, runClockSeen)
	f.app(t, "A12 approved, never claimed, decided an hour past 12 months, link long expired",
		appSpec{status: "approved", created: cut.Add(-2 * h), decided: at(cut.Add(-h)), claimExpires: at(cut.Add(30 * day))}, false, noClock)
	f.app(t, "A13 approved, never claimed, decided an hour inside 12 months",
		appSpec{status: "approved", created: cut, decided: at(cut.Add(h)), claimExpires: at(cut.Add(30 * day))}, true, noClock)
	f.app(t, "A14 approved, never claimed, decided past 12 months, but a re-sent link still works",
		appSpec{status: "approved", created: cut.Add(-2 * h), decided: at(cut.Add(-h)), claimExpires: at(sweepClock.Add(10 * day))}, true, noClock)
	f.app(t, "A15 approved, never claimed, decided past 12 months, no link",
		appSpec{status: "approved", created: cut.Add(-2 * h), decided: at(cut.Add(-h))}, false, noClock)
	f.app(t, "A16 denied an hour past 12 months",
		appSpec{status: "denied", created: cut.Add(-2 * h), decided: at(cut.Add(-h))}, false, noClock)
	f.app(t, "A17 denied an hour inside 12 months",
		appSpec{status: "denied", created: cut, decided: at(cut.Add(h))}, true, noClock)
	f.app(t, "A18 never decided, written an hour past 12 months",
		appSpec{status: "pending", created: cut.Add(-h)}, false, noClock)
	f.app(t, "A19 never decided, written an hour inside 12 months",
		appSpec{status: "pending", created: cut.Add(h)}, true, noClock)
	a20 := claimed(gone, long, long.Add(h))
	a20.grantEnded = at(cut.Add(-h))
	f.app(t, "A20 a deleted team's claimed application, its stamp past 12 months", a20, false, noClock)
	future := time.Date(2026, time.September, 2, 7, 54, 0, 0, time.UTC)
	f.app(t, "A21 claimed in the run clock's future, its team gone (another suite's row, as CI leaves them): untouched",
		claimed(goneNoMarker, future, future.Add(h)), true, noClock)
	return f
}

func assertAppPreview(t *testing.T, states []SweepTableState) {
	t.Helper()
	st, ok := StateFor(states, sweepTableApplications)
	if !ok {
		t.Fatal("the measurement has no opensource_applications")
	}
	if st.DueFor(ruleGrantEnded) != fixtureAppsGrantEndedDue || st.DueFor(ruleDecided) != fixtureAppsDecidedDue ||
		st.DueFor(ruleUndecided) != fixtureAppsUndecidedDue || st.Held != fixtureAppsHeld {
		t.Errorf("preview: grant_ended %d, decided %d, undecided %d due, %d held; want %d, %d, %d, %d",
			st.DueFor(ruleGrantEnded), st.DueFor(ruleDecided), st.DueFor(ruleUndecided), st.Held,
			fixtureAppsGrantEndedDue, fixtureAppsDecidedDue, fixtureAppsUndecidedDue, fixtureAppsHeld)
	}
	if st.ClockFor(clockStart) != fixtureAppsClockStarts || st.ClockFor(clockClear) != fixtureAppsClockClears {
		t.Errorf("preview: %d clocks to start, %d to clear; want %d and %d",
			st.ClockFor(clockStart), st.ClockFor(clockClear), fixtureAppsClockStarts, fixtureAppsClockClears)
	}
}

// TestApplicationSweepsKeepAGrantRunningAndCountFromItsEnd is the applications' contract: the clocks start
// exactly when a claimed application's plan stops running (a deleted team's own deletion instant when it
// is still recorded), clear when it runs again, and every rule deletes exactly what is 12 months past its
// clock; a claim link that still works keeps its row; a second run changes nothing.
func TestApplicationSweepsKeepAGrantRunningAndCountFromItsEnd(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableApplications)
	f := seedAppFixture(t, c)

	s := onlyTables(sweepTableApplications)
	for _, r := range []string{ruleGrantEnded, ruleDecided, ruleUndecided} {
		setBatch(t, s, sweepTableApplications, r, 1)
	}
	rep, err := s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	assertAppPreview(t, rep.Before)
	if rep.ClockedFor(sweepTableApplications, clockStart) != fixtureAppsClockStarts ||
		rep.ClockedFor(sweepTableApplications, clockClear) != fixtureAppsClockClears {
		t.Errorf("clocks: %d started, %d cleared; want %d and %d", rep.ClockedFor(sweepTableApplications, clockStart),
			rep.ClockedFor(sweepTableApplications, clockClear), fixtureAppsClockStarts, fixtureAppsClockClears)
	}
	for rule, n := range map[string]int64{ruleGrantEnded: fixtureAppsGrantEndedDue, ruleDecided: fixtureAppsDecidedDue, ruleUndecided: fixtureAppsUndecidedDue} {
		if got := rep.DeletedFor(sweepTableApplications, rule).Rows; got != n {
			t.Errorf("%s deleted %d, want %d", rule, got, n)
		}
	}
	after, _ := StateFor(rep.After, sweepTableApplications)
	if after.Overdue() != 0 || after.Unsettled() != 0 || after.Held != fixtureAppsHeld {
		t.Errorf("verify: %d overdue, %d unsettled clocks, %d held; want 0, 0, %d", after.Overdue(), after.Unsettled(), after.Held, fixtureAppsHeld)
	}
	f.assertApps(t, sweepClock)

	// Idempotent: nothing to stamp, clear or delete the second time, and the stamps do not move.
	rep, err = s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock.Add(30 * time.Minute)})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for _, ch := range rep.Clocked {
		if ch.Rows != 0 {
			t.Errorf("second run: clock %s touched %d rows, want 0", ch.Change, ch.Rows)
		}
	}
	for _, d := range rep.Deleted {
		if d.Rows != 0 {
			t.Errorf("second run: %s deleted %d rows, want 0", d.Rule, d.Rows)
		}
	}
	f.assertApps(t, sweepClock)
}

// TestApplicationSweepsDryRunChangesNothing: without -apply no clock is written and nothing deleted, and
// the preview says what the -apply run would do.
func TestApplicationSweepsDryRunChangesNothing(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableApplications)
	f := seedAppFixture(t, c)

	rep, err := onlyTables(sweepTableApplications).run(context.Background(), c.DB(), SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	assertAppPreview(t, rep.Before)
	for _, ch := range rep.Clocked {
		if ch.Rows != 0 {
			t.Errorf("dry run: clock %s touched %d rows", ch.Change, ch.Rows)
		}
	}
	// Every application still there, with exactly the clock it was written with.
	for _, a := range f.apps {
		var ended sql.NullTime
		err := c.DB().QueryRow(`SELECT grant_ended_at FROM opensource_applications WHERE id = $1`, a.id).Scan(&ended)
		switch {
		case err != nil:
			t.Errorf("dry run: %s: %v", a.name, err)
		case a.written == nil && ended.Valid:
			t.Errorf("dry run stamped %s with %s", a.name, ended.Time.UTC())
		case a.written != nil && (!ended.Valid || !ended.Time.Equal(*a.written)):
			t.Errorf("dry run changed %s's clock from %s to %v", a.name, *a.written, ended)
		}
	}
}

// TestApplicationClockReadsTheDeletionBeforeTheAuditLogLosesIt: a team deleted more than 90 days ago with
// a claimed application whose clock has not started (the sweep did not run for three months). The same
// run deletes the team's org_deleted row under the audit log's deleted_team rule; the applications' clocks
// run first, so the clock still gets the deletion's own instant.
func TestApplicationClockReadsTheDeletionBeforeTheAuditLogLosesIt(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableApplications, sweepTableOrgAuditLog)
	f := newAppFixture(t, c)
	team := f.team(t, false, "", "")
	deleted := clockDeletedTeamCutoff.Add(-24 * time.Hour) // 91 days before the clock
	f.marker(t, team, deleted)
	decided := deleted.Add(-10 * 24 * time.Hour)
	claimedAt := decided.Add(time.Hour)
	f.app(t, "claimed, team deleted 91 days ago, no clock yet", appSpec{status: "approved", created: decided.Add(-time.Hour),
		decided: &decided, claimed: &claimedAt, org: team}, true, clockAt(deleted))

	rep, err := onlyTables(sweepTableApplications, sweepTableOrgAuditLog).run(context.Background(), c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if d := rep.DeletedFor(sweepTableOrgAuditLog, ruleDeletedTeam); d.Teams != 1 {
		t.Errorf("deleted_team took %d teams, want 1 (this team's marker)", d.Teams)
	}
	f.assertApps(t, sweepClock)
}

// TestApplicationPlanRunsMatchesTheEntitlement pins applicationPlanRunsSQL's statuses to
// billing.ResolveEntitlement: a grant runs for exactly the statuses it resolves to the plan's own limit
// with no provider subscription (the BasisGrant branch), over every status the schema allows.
func TestApplicationPlanRunsMatchesTheEntitlement(t *testing.T) {
	m := regexp.MustCompile(`subscription_status IN \(([^)]*)\)`).FindStringSubmatch(applicationPlanRunsSQL)
	if m == nil {
		t.Fatalf("applicationPlanRunsSQL names no status list:\n%s", applicationPlanRunsSQL)
	}
	var inSQL []string
	for _, s := range strings.Split(m[1], ",") {
		inSQL = append(inSQL, strings.Trim(strings.TrimSpace(s), "'"))
	}
	var entitled []string
	// migration 108's CHECK: the whole state set.
	for _, status := range []string{"", "active", "trialing", "past_due", "canceled"} {
		e := billing.ResolveEntitlement(billing.EntitlementInput{HasBillingRow: true, SubscriptionStatus: status, PlanPageviewLimit: 100000})
		if e.Basis == billing.BasisGrant {
			entitled = append(entitled, status)
		}
	}
	sort.Strings(inSQL)
	sort.Strings(entitled)
	if strings.Join(inSQL, ",") != strings.Join(entitled, ",") {
		t.Errorf("applicationPlanRunsSQL runs a plan for %v, billing.ResolveEntitlement entitles a grant for %v", inSQL, entitled)
	}
}

// TestApplicationSweepsFailWhenAClockIsLeftUnsettled: the verify proves the clocks too. With the clock
// step left out, the claimed applications whose plan stopped still wait for one after the run, and the
// run must fail and say so rather than keep them with no clock, which would keep them forever.
func TestApplicationSweepsFailWhenAClockIsLeftUnsettled(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClockIn(t, c.DB(), sweepTableApplications)
	seedAppFixture(t, c)

	s := onlyTables(sweepTableApplications)
	s.tables[0].clock = nil
	_, err := s.run(context.Background(), c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if !errors.Is(err, ErrSweepOverdue) || SweepExitCode(err) != 1 {
		t.Fatalf("err = %v, want ErrSweepOverdue (exit 1)", err)
	}
	if want := "7 unsettled clocks of opensource_applications"; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not say %q (6 to start, 1 to clear)", err, want)
	}
}
