package retention

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The bot filter's ledgers against a real Postgres (sweeps_ledgers.go): per-site cutoffs computed in
// SQL from each site's own period, guards that are joins and anti-joins over four tables, a cascade that
// must never fire. Same clock as sweeps_db_test.go (15-01-2001 12:00 UTC), for the same reason: CI's
// database is shared, and at a clock in 2001 nothing but these fixtures can be due.

// The ledger cutoffs at the test clock, WRITTEN OUT and computed independently of the code under test
// (months × 730 hours for a site's period; 12 calendar months and 90 days for the rest):
var (
	clockSixMonthSite  = time.Date(2000, time.July, 17, 0, 0, 0, 0, time.UTC)     // 4,380 h back
	clockOneMonthSite  = time.Date(2000, time.December, 16, 2, 0, 0, 0, time.UTC) // 730 h back
	clockTwoYearSite   = time.Date(1999, time.January, 16, 12, 0, 0, 0, time.UTC) // 17,520 h back
	clockSitelessCut   = clockAuditAgeCutoff                                      // 12 calendar months: 15-01-2000 12:00
	clockTombstoneLine = clockDeletedTeamCutoff                                   // 90 days: 17-10-2000 12:00
)

const ledgerTestHour = time.Hour

// ledgerRow is one fixture row, identified so a failure names it.
type ledgerRow struct {
	table, name string
	key         []any // decisions and verdicts: id; scope: verdict_id, site_id, session_id
	survives    bool
}

// ledgerFixture is the rows a test wrote; sites are removed by their own cleanup (the cascade takes their
// ledger rows and holds), this removes the site-less verdicts and the hold-change records the holds wrote.
type ledgerFixture struct {
	c        *database.Client
	sites    []string
	siteless []string
	rows     []ledgerRow
}

func newLedgerFixture(t *testing.T, c *database.Client) *ledgerFixture {
	f := &ledgerFixture{c: c}
	// Registered before any site exists, so it runs after every site's own cleanup (t.Cleanup is LIFO):
	// by then the cascade has deleted the holds, and their trigger has written the records removed here.
	t.Cleanup(func() {
		for _, id := range f.siteless {
			_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE id = $1`, id)
		}
		if len(f.sites) > 0 {
			_, _ = c.DB().Exec(`DELETE FROM cerberus_session_hold_changes WHERE site_id = ANY($1::uuid[])`, pq.Array(f.sites))
		}
	})
	return f
}

// site adds a site with the given period (0 = keep forever), soft-deleted or not.
func (f *ledgerFixture) site(t *testing.T, months int, softDeleted bool) string {
	t.Helper()
	id := dbtesting.SeedSite(t, f.c, dbtesting.SeedOrg(t, f.c)).ID
	var deletedAt any
	if softDeleted {
		deletedAt = sweepClock.Add(-24 * time.Hour)
	}
	if _, err := f.c.DB().Exec(`UPDATE sites SET data_retention_months = $2, deleted_at = $3 WHERE id = $1`, id, months, deletedAt); err != nil {
		t.Fatalf("set the site's period: %v", err)
	}
	f.sites = append(f.sites, id)
	return id
}

func (f *ledgerFixture) decision(t *testing.T, name, site, session string, at time.Time, survives bool) {
	t.Helper()
	id := uuid.NewString()
	if _, err := f.c.DB().Exec(`
		INSERT INTO cerberus_decisions (id, site_id, session_id, action, rule_id, method, decided_at)
		VALUES ($1, $2, $3, 'quarantine', 'retention_sweep_test', 'instant', $4)`, id, site, session, at); err != nil {
		t.Fatalf("insert decision %q: %v", name, err)
	}
	f.rows = append(f.rows, ledgerRow{table: sweepTableDecisions, name: name, key: []any{id}, survives: survives})
}

// verdictSpec is one verdict's clock. site "" is a verdict with no site. evidence_from and enforce_from
// are an hour before evidenceTo, which the table's CHECKs require.
type verdictSpec struct {
	kind, site, state             string
	promoted, expires, evidenceTo time.Time
	revoked                       *time.Time
}

func (f *ledgerFixture) verdict(t *testing.T, name string, v verdictSpec, survives bool) string {
	t.Helper()
	id := uuid.NewString()
	var site any
	if v.site != "" {
		site = v.site
	} else {
		f.siteless = append(f.siteless, id)
	}
	var revoked any
	var reason any
	if v.revoked != nil {
		revoked, reason = *v.revoked, "retention_sweep_test"
	}
	from := v.evidenceTo.Add(-time.Hour)
	if _, err := f.c.DB().Exec(`
		INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength,
		                               evidence_from, evidence_to, enforce_from, promoted_at, expires_at, revoked_at, revoked_reason)
		VALUES ($1, $2, $3, $4, $5, 'strong', $6, $7, $6, $8, $9, $10, $11)`,
		id, v.kind, "retention-sweep-test-"+id, site, v.state, from, v.evidenceTo, v.promoted, v.expires, revoked, reason); err != nil {
		t.Fatalf("insert verdict %q: %v", name, err)
	}
	f.rows = append(f.rows, ledgerRow{table: sweepTableVerdicts, name: name, key: []any{id}, survives: survives})
	return id
}

func (f *ledgerFixture) scope(t *testing.T, name, verdict, site, session string, added time.Time, survives bool) {
	t.Helper()
	if _, err := f.c.DB().Exec(`
		INSERT INTO cerberus_verdict_scope (verdict_id, site_id, session_id, added_at) VALUES ($1, $2, $3, $4)`,
		verdict, site, session, added); err != nil {
		t.Fatalf("insert scope row %q: %v", name, err)
	}
	f.rows = append(f.rows, ledgerRow{table: sweepTableScope, name: name, key: []any{verdict, site, session}, survives: survives})
}

// hold marks a session as held by the bot filter, naming a verdict (no FK: any id).
func (f *ledgerFixture) hold(t *testing.T, site, session, verdict string) {
	t.Helper()
	at := sweepClock.Add(-24 * time.Hour)
	if _, err := f.c.DB().Exec(`
		INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, $2, $3, $4, $4)`,
		site, session, verdict, at); err != nil {
		t.Fatalf("insert hold: %v", err)
	}
}

func (f *ledgerFixture) exists(t *testing.T, r ledgerRow) bool {
	t.Helper()
	var q string
	switch r.table {
	case sweepTableDecisions:
		q = `SELECT EXISTS (SELECT 1 FROM cerberus_decisions WHERE id = $1)`
	case sweepTableVerdicts:
		q = `SELECT EXISTS (SELECT 1 FROM cerberus_verdicts WHERE id = $1)`
	case sweepTableScope:
		q = `SELECT EXISTS (SELECT 1 FROM cerberus_verdict_scope WHERE verdict_id = $1 AND site_id = $2 AND session_id = $3)`
	}
	var ok bool
	if err := f.c.DB().QueryRow(q, r.key...).Scan(&ok); err != nil {
		t.Fatalf("look up %s %q: %v", r.table, r.name, err)
	}
	return ok
}

// assertSurvivors checks every fixture row: inside its period or guarded, still there; past it, gone.
func (f *ledgerFixture) assertSurvivors(t *testing.T) {
	t.Helper()
	for _, r := range f.rows {
		switch alive := f.exists(t, r); {
		case r.survives && !alive:
			t.Errorf("DELETED, but inside its period or guarded: %s %s", r.table, r.name)
		case !r.survives && alive:
			t.Errorf("SURVIVED, but past its period and unguarded: %s %s", r.table, r.name)
		}
	}
}

// assertAllPresent checks that a run deleted none of the fixture's rows.
func (f *ledgerFixture) assertAllPresent(t *testing.T) {
	t.Helper()
	for _, r := range f.rows {
		if !f.exists(t, r) {
			t.Errorf("DELETED by a run that must delete nothing: %s %s", r.table, r.name)
		}
	}
}

// The ledger fixture's expected counts at the test clock.
const (
	fixtureDecisionsDue        = 3 // D1, D6, D8
	fixtureDecisionsHeld       = 1 // D3
	fixtureScopeDue            = 2 // SC1, SC5
	fixtureScopeHeld           = 2 // SC3 (live verdict), SC6 (held session)
	fixtureVerdictsSiteDue     = 4 // V1, V4, V7, V9
	fixtureVerdictsSitelessDue = 2 // V12, V15
	fixtureVerdictsHeld        = 4 // V5 (a hold names it), V6 (a scope row stays), V8 (tombstone), V14 (a scope row stays)
)

var ledgerTables = []string{sweepTableDecisions, sweepTableScope, sweepTableVerdicts}

// seedLedgerFixture writes every shape the ledger rules have to tell apart, each cutoff with a row an
// hour on each side. Names: D decisions, V verdicts, SC scope rows.
func seedLedgerFixture(t *testing.T, c *database.Client) *ledgerFixture {
	t.Helper()
	f := newLedgerFixture(t, c)
	h, day := ledgerTestHour, 24*time.Hour
	six, one, two := clockSixMonthSite, clockOneMonthSite, clockTwoYearSite
	at := func(tm time.Time) *time.Time { return &tm }

	s6 := f.site(t, 6, false)
	s1 := f.site(t, 1, false)
	s24 := f.site(t, 24, false)
	forever := f.site(t, 0, false)
	softDel := f.site(t, 6, true)
	ancient := time.Date(1990, time.June, 1, 0, 0, 0, 0, time.UTC)

	// --- verdicts (written first: scope rows and holds name them) ---
	expired := func(site string, last time.Time) verdictSpec {
		return verdictSpec{kind: "session", site: site, state: "expired", promoted: last.Add(-20 * day), expires: last, evidenceTo: last.Add(-21 * day)}
	}
	v1 := f.verdict(t, "V1 site verdict lapsed 10 days past the 6-month cutoff", expired(s6, six.Add(-10*day)), false)
	_ = v1
	v2 := f.verdict(t, "V2 site verdict lapsing an hour inside the cutoff (promoted long before it)", expired(s6, six.Add(h)), true)
	v3 := f.verdict(t, "V3 a standing seal first promoted long ago, renewed an hour ago, live", verdictSpec{
		kind: "standing_cohort", site: s6, state: "enforcing",
		promoted: six.Add(-100 * day), expires: sweepClock.Add(24 * h), evidenceTo: sweepClock.Add(-h)}, true)
	f.verdict(t, "V4 still marked enforcing, but lapsed 5 days past the cutoff (relabel pending)", verdictSpec{
		kind: "session", site: s6, state: "enforcing",
		promoted: six.Add(-25 * day), expires: six.Add(-5 * day), evidenceTo: six.Add(-26 * day)}, false)
	v5 := f.verdict(t, "V5 lapsed 2 days past the cutoff, but a hold names it", expired(s6, six.Add(-2*day)), true)
	v6 := f.verdict(t, "V6 lapsed 3 days past the cutoff, but one of its scope rows is inside its period", expired(s6, six.Add(-3*day)), true)
	v7 := f.verdict(t, "V7 lapsed 4 days past the cutoff, its only scope row due too: both go in one run", expired(s6, six.Add(-4*day)), false)
	f.verdict(t, "V8 a standing cohort revoked an hour inside the 90-day tombstone, on a 1-month site", verdictSpec{
		kind: "standing_cohort", site: s1, state: "revoked",
		promoted: clockTombstoneLine.Add(-200 * day), expires: clockTombstoneLine.Add(-5 * day), evidenceTo: clockTombstoneLine.Add(-6 * day),
		revoked: at(clockTombstoneLine.Add(h))}, true)
	f.verdict(t, "V9 a standing cohort revoked an hour past the tombstone, on a 1-month site", verdictSpec{
		kind: "standing_cohort", site: s1, state: "revoked",
		promoted: clockTombstoneLine.Add(-200 * day), expires: clockTombstoneLine.Add(-5 * day), evidenceTo: clockTombstoneLine.Add(-6 * day),
		revoked: at(clockTombstoneLine.Add(-h))}, false)
	v10 := f.verdict(t, "V10 lapsed in 1990 on a keep-forever site", expired(forever, ancient), true)
	f.verdict(t, "V11 lapsed in 1990 on a soft-deleted site (its hard delete takes it)", expired(softDel, ancient), true)
	f.verdict(t, "V12 a site-less verdict lapsed an hour past 12 months", verdictSpec{
		kind: "referrer_domain", state: "expired",
		promoted: clockSitelessCut.Add(-14 * day), expires: clockSitelessCut.Add(-h), evidenceTo: clockSitelessCut.Add(-129 * day)}, false)
	f.verdict(t, "V13 a site-less verdict lapsed an hour inside 12 months", verdictSpec{
		kind: "referrer_domain", state: "expired",
		promoted: clockSitelessCut.Add(-14 * day), expires: clockSitelessCut.Add(h), evidenceTo: clockSitelessCut.Add(-129 * day)}, true)
	v14 := f.verdict(t, "V14 a site-less pooled verdict lapsed 10 days past 12 months, with a scope row inside a 2-year site's period", verdictSpec{
		kind: "device_cohort", state: "expired",
		promoted: clockSitelessCut.Add(-40 * day), expires: clockSitelessCut.Add(-10 * day), evidenceTo: clockSitelessCut.Add(-41 * day)}, true)
	v15 := f.verdict(t, "V15 a site-less pooled verdict lapsed 10 days past 12 months, its only scope row due: both go", verdictSpec{
		kind: "device_cohort", state: "expired",
		promoted: clockSitelessCut.Add(-40 * day), expires: clockSitelessCut.Add(-10 * day), evidenceTo: clockSitelessCut.Add(-41 * day)}, false)
	f.verdict(t, "V16 lapsed past the cutoff but revoked an hour inside it (revoked_at is its latest instant)", verdictSpec{
		kind: "session", site: s6, state: "revoked",
		promoted: six.Add(-30 * day), expires: six.Add(-20 * day), evidenceTo: six.Add(-31 * day), revoked: at(six.Add(h))}, true)
	f.verdict(t, "V17 lapsed past the cutoff but its evidence runs to an hour inside it", verdictSpec{
		kind: "session", site: s6, state: "expired",
		promoted: six.Add(-30 * day), expires: six.Add(-20 * day), evidenceTo: six.Add(h)}, true)

	// --- holds ---
	f.hold(t, s6, "sess-held", v2)
	f.hold(t, s6, "sess-v5", v5)
	f.hold(t, s1, "sess-x", uuid.NewString()) // a session held on ANOTHER site than D8's

	// --- decisions ---
	f.decision(t, "D1 6-month site, an hour past the cutoff", s6, "sess-a", six.Add(-h), false)
	f.decision(t, "D2 6-month site, an hour inside the cutoff", s6, "sess-b", six.Add(h), true)
	f.decision(t, "D3 6-month site, a day past the cutoff, session still held", s6, "sess-held", six.Add(-day), true)
	f.decision(t, "D4 keep-forever site, 1990", forever, "sess-a", ancient, true)
	f.decision(t, "D5 soft-deleted site, 1990", softDel, "sess-a", ancient, true)
	f.decision(t, "D6 1-month site, an hour past the cutoff", s1, "sess-a", one.Add(-h), false)
	f.decision(t, "D7 1-month site, an hour inside the cutoff", s1, "sess-a", one.Add(h), true)
	f.decision(t, "D8 6-month site, past the cutoff, its session id held only on another site", s6, "sess-x", six.Add(-day), false)

	// --- scope rows ---
	f.scope(t, "SC1 V7's only row, 5 days past the cutoff", v7, s6, "sess-z", six.Add(-5*day), false)
	f.scope(t, "SC2 V6's row an hour inside the cutoff", v6, s6, "sess-y", six.Add(h), true)
	f.scope(t, "SC3 the live seal V3's row, 10 days past the cutoff", v3, s6, "sess-w", six.Add(-10*day), true)
	f.scope(t, "SC4 V14's row on a 2-year site, inside that period", v14, s24, "sess-q", two.Add(30*day), true)
	f.scope(t, "SC5 V15's only row, on a 6-month site, a day past its cutoff", v15, s6, "sess-r", six.Add(-day), false)
	f.scope(t, "SC6 V2's row, 2 days past the cutoff, session still held", v2, s6, "sess-held", six.Add(-2*day), true)
	f.scope(t, "SC7 V10's row on the keep-forever site, 1990", v10, forever, "sess-a", ancient, true)
	return f
}

// assertLedgerPreview checks a measurement made before any delete.
func assertLedgerPreview(t *testing.T, states []SweepTableState) {
	t.Helper()
	want := map[string]struct {
		due  map[string]int64
		held int64
	}{
		sweepTableDecisions: {map[string]int64{ruleSitePeriod: fixtureDecisionsDue}, fixtureDecisionsHeld},
		sweepTableScope:     {map[string]int64{ruleSitePeriod: fixtureScopeDue}, fixtureScopeHeld},
		sweepTableVerdicts:  {map[string]int64{ruleSitePeriod: fixtureVerdictsSiteDue, ruleSiteless: fixtureVerdictsSitelessDue}, fixtureVerdictsHeld},
	}
	for table, w := range want {
		st, ok := StateFor(states, table)
		if !ok {
			t.Errorf("preview has no %s", table)
			continue
		}
		for rule, n := range w.due {
			if got := st.DueFor(rule); got != n {
				t.Errorf("preview %s %s: %d due, want %d", table, rule, got, n)
			}
		}
		if st.Held != w.held {
			t.Errorf("preview %s: %d held, want %d", table, st.Held, w.held)
		}
	}
}

// TestLedgerSweepsDeleteExactlyWhatIsPastItsPeriod is the ledgers' contract: every row past its site's
// period (or, with no site, 12 months after it lapsed) goes, every guarded row stays, identified row by
// row; a verdict freed by its scope rows goes in the same run; the verify finds nothing left; a second run
// deletes nothing.
func TestLedgerSweepsDeleteExactlyWhatIsPastItsPeriod(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	requireNothingDueAtTheTestClockIn(t, c.DB(), ledgerTables...)
	f := seedLedgerFixture(t, c)

	s := onlyTables(ledgerTables...)
	for _, tbl := range ledgerTables {
		setBatch(t, s, tbl, ruleSitePeriod, 1) // one row per statement: every loop runs several batches
	}
	setBatch(t, s, sweepTableVerdicts, ruleSiteless, 1)
	batches := countBatches(s)

	rep, err := s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	assertLedgerPreview(t, rep.Before)
	for _, w := range []struct {
		table, rule string
		rows        int64
	}{
		{sweepTableDecisions, ruleSitePeriod, fixtureDecisionsDue},
		{sweepTableScope, ruleSitePeriod, fixtureScopeDue},
		{sweepTableVerdicts, ruleSitePeriod, fixtureVerdictsSiteDue},
		{sweepTableVerdicts, ruleSiteless, fixtureVerdictsSitelessDue},
	} {
		if got := rep.DeletedFor(w.table, w.rule).Rows; got != w.rows {
			t.Errorf("%s %s deleted %d rows, want %d", w.table, w.rule, got, w.rows)
		}
		// One row per batch: as many full batches as rows, then an empty one.
		if got := batches[w.table+"/"+w.rule]; got != int(w.rows)+1 {
			t.Errorf("%s %s ran %d batches, want %d", w.table, w.rule, got, w.rows+1)
		}
	}
	if rep.After == nil {
		t.Fatal("an -apply run reported no verify pass")
	}
	for _, st := range rep.After {
		if st.Overdue() != 0 {
			t.Errorf("verify: %s still has %d rows past their period", st.Table, st.Overdue())
		}
	}
	for table, held := range map[string]int64{sweepTableDecisions: fixtureDecisionsHeld, sweepTableScope: fixtureScopeHeld, sweepTableVerdicts: fixtureVerdictsHeld} {
		if st, _ := StateFor(rep.After, table); st.Held != held {
			t.Errorf("verify: %s %d held, want %d (the guards' rows are untouched)", table, st.Held, held)
		}
	}
	f.assertSurvivors(t)

	rep, err = s.run(ctx, c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for _, d := range rep.Deleted {
		if d.Rows != 0 {
			t.Errorf("second run: %s %s deleted %d rows, want 0", d.Table, d.Rule, d.Rows)
		}
	}
	f.assertSurvivors(t)
}

// TestLedgerSweepsDryRunDeletesNothing: without -apply the run counts exactly what the rules would take,
// and changes nothing.
func TestLedgerSweepsDryRunDeletesNothing(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClockIn(t, c.DB(), ledgerTables...)
	f := seedLedgerFixture(t, c)

	rep, err := onlyTables(ledgerTables...).run(context.Background(), c.DB(), SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	assertLedgerPreview(t, rep.Before)
	if rep.After != nil {
		t.Error("a dry run reported a verify pass")
	}
	for _, d := range rep.Deleted {
		if d.Rows != 0 {
			t.Errorf("dry run: %s %s deleted %d rows", d.Table, d.Rule, d.Rows)
		}
	}
	f.assertAllPresent(t)
}

// TestLedgerVerdictsNeverCascadeTheirScopeRows: with the scope step left out, a verdict whose scope rows
// are due anyway must still not go, because deleting it would take them by ON DELETE CASCADE, uncounted.
// The run then fails its verify (they are past their period) instead of quietly cascading.
func TestLedgerVerdictsNeverCascadeTheirScopeRows(t *testing.T) {
	c := dbtesting.OpenDB(t)
	requireNothingDueAtTheTestClockIn(t, c.DB(), ledgerTables...)
	f := seedLedgerFixture(t, c)

	s := onlyTables(sweepTableDecisions, sweepTableVerdicts) // no scope step
	rep, err := s.run(context.Background(), c.DB(), SweepOptions{Apply: true, Now: sweepClock})
	if !errors.Is(err, ErrSweepOverdue) {
		t.Fatalf("err = %v, want ErrSweepOverdue (V7 and V15 still due, their scope rows in place)", err)
	}
	if !strings.Contains(err.Error(), "2 rows of cerberus_verdicts") {
		t.Errorf("error %q does not say the 2 verdicts held back by their scope rows are left", err)
	}
	if got := rep.DeletedFor(sweepTableVerdicts, ruleSitePeriod).Rows + rep.DeletedFor(sweepTableVerdicts, ruleSiteless).Rows; got != fixtureVerdictsSiteDue-1+fixtureVerdictsSitelessDue-1 {
		t.Errorf("verdicts deleted %d, want %d (all due but V7 and V15)", got, fixtureVerdictsSiteDue-1+fixtureVerdictsSitelessDue-1)
	}
	for _, r := range f.rows {
		if r.table == sweepTableScope && !f.exists(t, r) {
			t.Errorf("scope row %q is gone: a verdict delete cascaded it", r.name)
		}
	}
}

// TestLedgerSiteCutoffsAreTheEventsCutoff pins ledgerSitesCTE to database.EventsRetentionCutoff, the page
// views' cutoff, for every period a site can have, at three clocks (the test clock, and the two nights
// Brussels changes its clocks in 2026) and under a session time zone that is not UTC: an hours-only
// interval must not move. A keep-forever site and a soft-deleted one are not swept at all.
func TestLedgerSiteCutoffsAreTheEventsCutoff(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	f := newLedgerFixture(t, c)
	periods := map[string]int{}
	var ids []string
	for _, m := range []int{1, 2, 3, 6, 12, 24, 36} {
		id := f.site(t, m, false)
		periods[id] = m
		ids = append(ids, id)
	}
	forever, softDel := f.site(t, 0, false), f.site(t, 6, true)
	ids = append(ids, forever, softDel)

	// The test clock's cutoffs as the other ledger tests write them out.
	written := map[int]time.Time{1: clockOneMonthSite, 6: clockSixMonthSite, 24: clockTwoYearSite}
	for m, want := range written {
		if got := database.EventsRetentionCutoff(m, sweepClock); !got.Equal(want) {
			t.Errorf("EventsRetentionCutoff(%d, test clock) = %s, the tests write %s", m, got, want)
		}
	}

	for _, clock := range []time.Time{
		sweepClock,
		time.Date(2026, time.March, 29, 1, 30, 0, 0, time.UTC),   // Brussels: CET -> CEST
		time.Date(2026, time.October, 25, 0, 30, 0, 0, time.UTC), // Brussels: CEST -> CET
	} {
		got := map[string]time.Time{}
		err := func() error {
			tx, err := c.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `SET LOCAL TimeZone = 'Europe/Brussels'`); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, `WITH `+ledgerSitesCTE+`
				SELECT site_id::text, cutoff FROM ledger_sites WHERE site_id = ANY($2::uuid[])`, clock, pq.Array(ids))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var cut time.Time
				if err := rows.Scan(&id, &cut); err != nil {
					return err
				}
				got[id] = cut
			}
			return rows.Err()
		}()
		if err != nil {
			t.Fatalf("read ledger_sites at %s: %v", clock, err)
		}
		for id, m := range periods {
			want := database.EventsRetentionCutoff(m, clock)
			if cut, ok := got[id]; !ok || !cut.Equal(want) {
				t.Errorf("at %s, a %d-month site's ledger cutoff = %v (present %v), want the events cutoff %s", clock, m, cut, ok, want)
			}
		}
		if _, ok := got[forever]; ok {
			t.Errorf("at %s, a keep-forever site is swept", clock)
		}
		if _, ok := got[softDel]; ok {
			t.Errorf("at %s, a soft-deleted site is swept", clock)
		}
	}
}
