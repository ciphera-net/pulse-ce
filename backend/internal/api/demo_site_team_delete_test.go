//go:build !community

package api

// The team that holds the demo site cannot be deleted (DeleteOrganizationHandler, organizations.go; an internal note
// 20-10-2026-pulse-demo-real-app-design.md §5b E8). DB-backed; self-skips without TEST_DATABASE_URL, and is selected in
// CI by ci/selectors/test/integration/internal/api/demo-fence-readonly.txt. It reuses the fixtures of the team-delete
// tests (billing_org_delete_test.go): a team with billing and a live Mollie subscription, roles, an owner, an API key
// and a site, plus the one demo site.

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// demoTeamFootprint counts what a team delete would destroy, so "nothing happened" is the same numbers before and after.
func demoTeamFootprint(t *testing.T, db *database.Client, orgID string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for name, q := range map[string]string{
		"sites":         `SELECT COUNT(*) FROM sites WHERE organization_id = $1`,
		"demo sites":    `SELECT COUNT(*) FROM sites WHERE organization_id = $1 AND is_demo`,
		"members":       `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`,
		"roles":         `SELECT COUNT(*) FROM organization_roles WHERE organization_id = $1`,
		"api_keys":      `SELECT COUNT(*) FROM api_keys WHERE organization_id = $1`,
		"billing":       `SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`,
		"organizations": `SELECT COUNT(*) FROM organizations WHERE id = $1`,
		"audit rows":    `SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1`,
	} {
		out[name] = countRows(t, db, q, orgID)
	}
	return out
}

func TestDemoSiteTeamCannotBeDeleted(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, owner := seedDeletableOrg(t, db)
	demo := dbtesting.SeedDemoSite(t, db, orgID)

	var mollieCalls int
	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(context.Context, string, string) error {
			mollieCalls++
			return nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	before := demoTeamFootprint(t, db, orgID)
	if before["demo sites"] != 1 || before["sites"] != 2 || before["billing"] != 1 || before["members"] != 1 {
		t.Fatalf("the fixture is not what the test needs: %v", before)
	}

	r := orgDeleteRouter(db, owner)
	w := doOrgDelete(t, r, orgID)
	if w.Code != http.StatusForbidden {
		t.Fatalf("delete of the team that holds the demo site = %d (%s), want 403", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] != "This team holds the demo site and cannot be deleted" {
		t.Fatalf("body = %q (%v), want the demo-team refusal", w.Body.String(), err)
	}

	// * Nothing happened: the cascade's first step is the Mollie cancel, and every row it would delete is still there.
	if mollieCalls != 0 {
		t.Errorf("Mollie cancel called %d times: the refusal must come before the cascade's first step", mollieCalls)
	}
	if after := demoTeamFootprint(t, db, orgID); !reflect.DeepEqual(before, after) {
		t.Errorf("the refused delete changed the team's rows:\n before %v\n after  %v", before, after)
	}
	if got, err := db.IsDemoSite(context.Background(), demo.ID); err != nil || !got {
		t.Errorf("IsDemoSite(demo) after the refused delete = %v, %v, want true, nil", got, err)
	}

	// * Control: the same team, once it holds no demo site, deletes as any team does, so the 403 above was the fence and
	// * not the fixture.
	if _, err := db.DB().Exec(`UPDATE sites SET is_demo = false WHERE id = $1`, demo.ID); err != nil {
		t.Fatalf("clear is_demo: %v", err)
	}
	if w := doOrgDelete(t, r, orgID); w.Code != http.StatusOK {
		t.Fatalf("delete of the same team without a demo site = %d (%s), want 200", w.Code, w.Body.String())
	}
	if mollieCalls != 1 {
		t.Errorf("Mollie cancel called %d times by the delete that went through, want 1", mollieCalls)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, orgID); n != 0 {
		t.Errorf("the team survives its delete: %d rows", n)
	}
}

// The demo-team refusal comes AFTER the handler's own checks of the caller, so a caller the handler refuses anyway gets
// exactly the refusal any team gives: a user outside the team gets the membership check's 404 (which exists so as not
// to reveal that the team exists, let alone that it holds the demo site), and a member who is not the owner is told only
// that. Moving the demo check above either check fails this test.
func TestDemoSiteTeamDeleteChecksTheCallerFirst(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, _ := seedDeletableOrg(t, db)
	dbtesting.SeedDemoSite(t, db, orgID)
	admin := dbtesting.SeedOrgMemberAs(t, db, orgID, uuid.New().String(), "admin")

	for _, tc := range []struct {
		name, caller string
		code         int
		message      string
	}{
		{"a user outside the team", uuid.New().String(), http.StatusNotFound, "Not found."},
		{"a member who is not the owner", admin, http.StatusForbidden, "Only the owner can do this."},
	} {
		w := doOrgDelete(t, orgDeleteRouter(db, tc.caller), orgID)
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: body %q: %v", tc.name, w.Body.String(), err)
		}
		if w.Code != tc.code || body["error"] != tc.message {
			t.Errorf("%s: delete = %d %q, want %d %q: the demo-team refusal must come after the checks of the caller", tc.name, w.Code, body["error"], tc.code, tc.message)
		}
	}
}

// A read that fails refuses too: a delete that cannot be told safe does not run. The fault is the same shape as
// TestBillingOrgDeleteBillingReadErrorAborts: a test-local column rename makes the demo-site read fail with a real
// Postgres error, restored before the assertions on the data.
func TestDemoSiteTeamDeleteFailsClosedWhenTheDemoReadFails(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, owner := seedDeletableOrg(t, db)

	var mollieCalls int
	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(context.Context, string, string) error {
			mollieCalls++
			return nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	before := demoTeamFootprint(t, db, orgID)
	if _, err := db.DB().Exec(`ALTER TABLE sites RENAME COLUMN is_demo TO is_demo_broken`); err != nil {
		t.Fatalf("inject fault: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := db.DB().Exec(`ALTER TABLE sites RENAME COLUMN is_demo_broken TO is_demo`); err != nil {
			t.Fatalf("RESTORE FAULT INJECTION FAILED — schema left broken: %v", err)
		}
	}
	defer restore()

	w := doOrgDelete(t, orgDeleteRouter(db, owner), orgID)
	restore()

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete with a failing demo-site read = %d (%s), want 500", w.Code, w.Body.String())
	}
	if mollieCalls != 0 {
		t.Errorf("Mollie cancel called %d times during a refused delete", mollieCalls)
	}
	if after := demoTeamFootprint(t, db, orgID); !reflect.DeepEqual(before, after) {
		t.Errorf("the refused delete changed the team's rows:\n before %v\n after  %v", before, after)
	}
}
