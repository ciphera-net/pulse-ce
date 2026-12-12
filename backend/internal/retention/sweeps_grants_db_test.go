//go:build !community

package retention

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// allSweepTables is every table the production sweeper sweeps.
var allSweepTables = []string{sweepTableApplications, sweepTableOrgAuditLog, sweepTableDecisions, sweepTableScope, sweepTableVerdicts,
	sweepTableSealedNames, sweepTableSealedEmails, sweepTableIdentityKeys}

// sweepRoleGrant is what the sweeps' role may do with one relation. Columns are sorted; nil means none.
type sweepRoleGrant struct {
	wholeTableSelect bool
	delete           bool
	selectCols       []string // checked only when the SELECT is per column
	updateCols       []string
}

// expectedSweepRoleGrants is sweepGrantsSQL as a table: every relation in the schema not named here must
// carry no privilege at all, of any kind, for the role.
var expectedSweepRoleGrants = map[string]sweepRoleGrant{
	"org_audit_log":          {wholeTableSelect: true, delete: true},
	"organizations":          {selectCols: []string{"id"}},
	"sites":                  {selectCols: []string{"data_retention_months", "deleted_at", "id"}},
	"cerberus_session_holds": {selectCols: []string{"session_id", "site_id", "verdict_id"}},
	"cerberus_decisions":     {delete: true, selectCols: []string{"decided_at", "id", "session_id", "site_id"}},
	"cerberus_verdict_scope": {delete: true, selectCols: []string{"added_at", "session_id", "site_id", "verdict_id"}},
	"cerberus_verdicts": {delete: true, selectCols: []string{
		"evidence_to", "expires_at", "id", "promoted_at", "revoked_at", "scope_site_id", "state", "subject_kind"}},
	"opensource_applications": {delete: true, updateCols: []string{"grant_ended_at"}, selectCols: []string{
		"claim_expires_at", "claimed_at", "created_at", "decided_at", "grant_ended_at", "id", "kind", "organization_id", "status"}},
	"organization_billing": {selectCols: []string{"organization_id", "plan_id", "subscription_status"}},
	// Team names (migration 260): the ids and the departure only, never a key, a key id, a tag or a row.
	"team_sealed_names":  {delete: true, selectCols: []string{"organization_id", "recipient_id", "sender_id", "sender_left_at"}},
	"team_sealed_emails": {delete: true, selectCols: []string{"organization_id", "recipient_id", "sender_id", "sender_left_at"}},
	"team_identity_keys": {delete: true, selectCols: []string{"user_id"}},
	"deleted_users":      {selectCols: []string{"deleted_at", "user_id"}},
}

// assertSweepRolePrivileges reads, for every relation in the schema, what the role may do, table by
// table and column by column, and compares it with expectedSweepRoleGrants.
func assertSweepRolePrivileges(t *testing.T, admin *sql.DB, role string) {
	t.Helper()
	rows, err := admin.Query(`
		SELECT c.relname,
		       has_table_privilege($1::name, c.oid, 'SELECT'), has_table_privilege($1::name, c.oid, 'INSERT'),
		       has_table_privilege($1::name, c.oid, 'UPDATE'), has_table_privilege($1::name, c.oid, 'DELETE'),
		       has_table_privilege($1::name, c.oid, 'TRUNCATE'), has_table_privilege($1::name, c.oid, 'REFERENCES'),
		       has_table_privilege($1::name, c.oid, 'TRIGGER'),
		       ARRAY(SELECT a.attname::text FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		               AND has_column_privilege($1::name, c.oid, a.attnum, 'SELECT') ORDER BY a.attname),
		       ARRAY(SELECT a.attname::text FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		               AND has_column_privilege($1::name, c.oid, a.attnum, 'UPDATE') ORDER BY a.attname),
		       ARRAY(SELECT a.attname::text FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		               AND (has_column_privilege($1::name, c.oid, a.attnum, 'INSERT')
		                    OR has_column_privilege($1::name, c.oid, a.attnum, 'REFERENCES')) ORDER BY a.attname)
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm', 'f')`, role)
	if err != nil {
		t.Fatalf("read the role's privileges: %v", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var sel, ins, upd, del, trunc, refs, trig bool
		var selCols, updCols, otherCols []string
		if err := rows.Scan(&name, &sel, &ins, &upd, &del, &trunc, &refs, &trig,
			pq.Array(&selCols), pq.Array(&updCols), pq.Array(&otherCols)); err != nil {
			t.Fatalf("scan: %v", err)
		}
		want, named := expectedSweepRoleGrants[name]
		seen[name] = named
		if ins || upd || trunc || refs || trig || len(otherCols) > 0 {
			t.Errorf("%s: INSERT %v, table UPDATE %v, TRUNCATE %v, REFERENCES %v, TRIGGER %v, insert/references columns %v; want none",
				name, ins, upd, trunc, refs, trig, otherCols)
		}
		if sel != want.wholeTableSelect {
			t.Errorf("%s: whole-table SELECT %v, want %v", name, sel, want.wholeTableSelect)
		}
		if del != want.delete {
			t.Errorf("%s: DELETE %v, want %v", name, del, want.delete)
		}
		if !want.wholeTableSelect && strings.Join(selCols, ",") != strings.Join(want.selectCols, ",") {
			t.Errorf("%s: readable columns %v, want %v", name, selCols, want.selectCols)
		}
		if strings.Join(updCols, ",") != strings.Join(want.updateCols, ",") {
			t.Errorf("%s: updatable columns %v, want %v", name, updCols, want.updateCols)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	var missing []string
	for name := range expectedSweepRoleGrants {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("tables the grants name are not in the schema: %v", missing)
	}
}

// TestRetentionSweepsRunUnderTheProductionGrants runs the PRODUCTION sweeper, every table, dry run and
// -apply, as a role holding exactly sweepGrantsSQL, over all three fixtures, and proves the role can do
// nothing else: privileges compared column by column over every relation in the schema, then the
// statements it must not be able to run, tried.
//
// 🔴 THIS IS THE ONLY TEST OF THE GRANTS. CI connects as a superuser, so every other test passes whatever
// privileges the statements need; a grant missing from sweepGrantsSQL would pass them all and fail the
// first production run with "permission denied".
func TestRetentionSweepsRunUnderTheProductionGrants(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	admin := c.DB()
	requireNothingDueAtTheTestClockIn(t, admin, allSweepTables...)
	db, role := openSweepRole(t, admin)

	assertSweepRolePrivileges(t, admin, role)

	audit := seedSweepFixture(t, c)
	ledgers := seedLedgerFixture(t, c)
	apps := seedAppFixture(t, c)
	names := newTeamNamesFixture(t, c)
	names.seed(t)
	seedTeamEmailTwins(t, names)

	s := newSweeper() // the production configuration: every table, the production batch sizes
	s.pause = 0
	rep, err := s.run(ctx, db, SweepOptions{Now: sweepClock})
	if err != nil {
		t.Fatalf("dry run as %s: %v", role, err)
	}
	if rep.Role != role {
		t.Errorf("the run reports role %q, want %q", rep.Role, role)
	}
	if got := len(rep.Before); got != len(allSweepTables) {
		t.Fatalf("the dry run measured %d tables, want %d", got, len(allSweepTables))
	}
	// The applications fixture's deleted teams carry org_deleted rows from 2000 (A3's team one, A5's
	// two), so the audit log's deleted_team rule takes those 2 teams' 3 rows as well, in the same run in
	// which the applications' clocks read them first: the order newSweeper explains, exercised whole.
	const appMarkerTeams, appMarkerRows = 2, 3
	auditState, _ := StateFor(rep.Before, sweepTableOrgAuditLog)
	if auditState.Teams != fixtureDeletedTeams+appMarkerTeams || auditState.DueFor(ruleDeletedTeam) != fixtureDeletedTeamRows+appMarkerRows ||
		auditState.DueFor(ruleAge) != fixtureAgeRows {
		t.Errorf("audit log preview: %d deleted teams, %d of their rows and %d aged rows due; want %d, %d and %d",
			auditState.Teams, auditState.DueFor(ruleDeletedTeam), auditState.DueFor(ruleAge),
			fixtureDeletedTeams+appMarkerTeams, fixtureDeletedTeamRows+appMarkerRows, fixtureAgeRows)
	}
	assertLedgerPreview(t, rep.Before)
	assertAppPreview(t, rep.Before)
	names.assertPreview(t, rep.Before)
	assertEmailTwinsPreview(t, rep.Before)

	rep, err = s.run(ctx, db, SweepOptions{Apply: true, Now: sweepClock})
	if err != nil {
		t.Fatalf("apply as %s: %v", role, err)
	}
	for _, st := range rep.After {
		if st.Overdue() != 0 || st.Unsettled() != 0 {
			t.Errorf("verify as %s: %s %d overdue, %d unsettled clocks", role, st.Table, st.Overdue(), st.Unsettled())
		}
	}
	if d := rep.DeletedFor(sweepTableOrgAuditLog, ruleDeletedTeam); d.Rows != fixtureDeletedTeamRows+appMarkerRows || d.Teams != fixtureDeletedTeams+appMarkerTeams {
		t.Errorf("deleted_team deleted %d rows of %d teams, want %d of %d", d.Rows, d.Teams,
			fixtureDeletedTeamRows+appMarkerRows, fixtureDeletedTeams+appMarkerTeams)
	}
	audit.assertSurvivors(t)
	ledgers.assertSurvivors(t)
	apps.assertApps(t, sweepClock)
	names.assertLeft(t, true)
	assertEmailTwinsLeft(t, names, true)

	// A key row's delete cascades its sealed rows, names and emails, as their tables' owner: the role's DELETE
	// on team_identity_keys is all it needs. (In a sweep its sealed rows are gone first; here two are not.)
	reader, sender := names.person(t, true, nil, false), names.person(t, true, nil, false)
	names.row(t, sender, reader, nil, false)
	if _, err := admin.Exec(`INSERT INTO team_sealed_emails (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed)
		SELECT organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, name_tag, sealed
		  FROM team_sealed_names WHERE sender_id = $1`, sender); err != nil {
		t.Fatalf("seed an email row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM team_identity_keys WHERE user_id = $1`, sender); err != nil {
		t.Fatalf("delete a key row with sealed rows as %s: %v", role, err)
	}
	var cascaded int
	if err := admin.QueryRow(`SELECT (SELECT count(*) FROM team_sealed_names WHERE sender_id = $1) + (SELECT count(*) FROM team_sealed_emails WHERE sender_id = $1)`,
		sender).Scan(&cascaded); err != nil || cascaded != 0 {
		t.Errorf("the key row's sealed rows survive its delete (%d, %v)", cascaded, err)
	}

	// And nothing else, by trying it.
	for _, refused := range []struct{ what, stmt string }{
		{"insert into org_audit_log", `INSERT INTO org_audit_log (id, org_id, action, resource_type) VALUES ('retsweeprefu', '` + uuid.NewString() + `', 'x', 'x')`},
		{"update org_audit_log", `UPDATE org_audit_log SET actor_email = NULL WHERE false`},
		{"read organizations.name", `SELECT name FROM organizations WHERE false`},
		{"delete from organizations", `DELETE FROM organizations WHERE false`},
		{"read a decision's evidence", `SELECT basis FROM cerberus_decisions WHERE false`},
		{"insert a decision", `INSERT INTO cerberus_decisions (id, site_id, session_id, action, rule_id, method) VALUES ('` + uuid.NewString() + `', '` + uuid.NewString() + `', 's', 'quarantine', 'r', 'instant')`},
		{"read a verdict's grounds", `SELECT grounds FROM cerberus_verdicts WHERE false`},
		{"update a verdict", `UPDATE cerberus_verdicts SET state = 'expired' WHERE false`},
		{"delete a hold", `DELETE FROM cerberus_session_holds WHERE false`},
		{"read an applicant's email", `SELECT contact_email FROM opensource_applications WHERE false`},
		{"read a whole application", `SELECT * FROM opensource_applications WHERE false`},
		{"change an application's decision", `UPDATE opensource_applications SET status = 'denied' WHERE false`},
		{"read a billing address", `SELECT billing_address FROM organization_billing WHERE false`},
		{"delete a billing row", `DELETE FROM organization_billing WHERE false`},
		{"read a site's domain", `SELECT domain FROM sites WHERE false`},
		{"change a site's period", `UPDATE sites SET data_retention_months = 0 WHERE false`},
		{"read a sealed team name", `SELECT sealed FROM team_sealed_names WHERE false`},
		{"read a name tag", `SELECT name_tag FROM team_sealed_names WHERE false`},
		{"read a team public key", `SELECT public_key FROM team_identity_keys WHERE false`},
		{"read a sealed private key", `SELECT sealed_private_key FROM team_identity_keys WHERE false`},
		{"un-stamp a departure", `UPDATE team_sealed_names SET sender_left_at = NULL WHERE false`},
		{"read a sealed team email", `SELECT sealed FROM team_sealed_emails WHERE false`},
		{"read an email tag", `SELECT email_tag FROM team_sealed_emails WHERE false`},
		{"read an email row's key ids", `SELECT recipient_key_id FROM team_sealed_emails WHERE false`},
		{"un-stamp an email row's departure", `UPDATE team_sealed_emails SET sender_left_at = NULL WHERE false`},
		{"write an email row", `INSERT INTO team_sealed_emails (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed) VALUES ('` + uuid.NewString() + `', '` + uuid.NewString() + `', '` + uuid.NewString() + `', '\x00', '\x00', '\x00', '\x01')`},
		{"publish a team key", `INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key) VALUES ('` + uuid.NewString() + `', '\x04', '\x00', '\x01')`},
		{"forget an erasure", `DELETE FROM deleted_users WHERE false`},
	} {
		_, err := db.ExecContext(ctx, refused.stmt)
		var pqErr *pq.Error
		if !errors.As(err, &pqErr) || pqErr.Code != "42501" {
			t.Errorf("%s as %s: err = %v, want permission denied (42501)", refused.what, role, err)
		}
	}
}
