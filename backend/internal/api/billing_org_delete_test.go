//go:build !community

package api

// F-D2/D3/D6 integration tests for the team-delete cascade (25-08-2026),
// originally written against the legacy ciphera-id-facing
// InternalDeleteOrganizationHandler. Named TestBilling… so CI's
// `-run 'Billing'` selection picks them up. Self-skip without
// TEST_DATABASE_URL (dbtesting.OpenDB).
//
// 🔴 PULSE-94 Phase 7: InternalDeleteOrganizationHandler is deleted — Pulse
// has been the sole writer of team membership since Phase 5, and ciphera-id
// no longer calls it. Every test here now runs through the customer-facing
// route that shares the SAME cascade (DeleteTeamCascade, team_delete.go):
// DELETE /api/v1/organizations/:id, DeleteOrganizationHandler
// (organizations.go), session-authenticated as the team's owner instead of
// X-Internal-Secret.
//
// ⚠️ dbtesting.OpenDB's stub `organizations` table has NO cascades to the
// tables under test — which is exactly right here: everything asserted below
// is the APP-LAYER cleanup the cascade performs, never a test-only FK.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestBillingOrgDeleteCleansMirrorsKeysAndBillingAndIsIdempotent(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, owner := seedDeletableOrg(t, db)

	var canceledCustomer, canceledSub string
	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, customerID, subscriptionID string) error {
			canceledCustomer, canceledSub = customerID, subscriptionID
			return nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	r := orgDeleteRouter(db, owner)
	if w := doOrgDelete(t, r, orgID); w.Code != http.StatusOK {
		t.Fatalf("delete = %d (%s), want 200", w.Code, w.Body.String())
	}

	if canceledCustomer != "cst_del" || canceledSub != "sub_del" {
		t.Errorf("Mollie cancel called with (%q, %q), want (cst_del, sub_del)", canceledCustomer, canceledSub)
	}
	checks := map[string]string{
		"sites":         `SELECT COUNT(*) FROM sites WHERE organization_id = $1`,
		"members":       `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`,
		"roles":         `SELECT COUNT(*) FROM organization_roles WHERE organization_id = $1`,
		"api_keys":      `SELECT COUNT(*) FROM api_keys WHERE organization_id = $1`,
		"billing":       `SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`,
		"organizations": `SELECT COUNT(*) FROM organizations WHERE id = $1`, // the record itself, gone outright — never tombstoned (PULSE-94 Phase 7)
	}
	for name, q := range checks {
		if n := countRows(t, db, q, orgID); n != 0 {
			t.Errorf("%s: %d rows survive deletion, want 0", name, n)
		}
	}
	if n := countAudit(t, db, orgID, "org_deleted"); n != 1 {
		t.Fatalf("org_deleted audit rows = %d, want 1", n)
	}

	// Idempotent retry: 200 ("ok":true) again — since the org row (and this
	// caller's own owner membership) are gone, the SECOND call can no longer
	// authenticate as a member of it, so it now answers 404, not a repeat 200.
	// That is itself the idempotency property post-Phase-7: a caller with no
	// membership row left can never re-trigger the cascade.
	if w := doOrgDelete(t, r, orgID); w.Code != http.StatusNotFound {
		t.Fatalf("repeat delete = %d, want 404 (the caller's own membership is gone with the team)", w.Code)
	}
	if n := countAudit(t, db, orgID, "org_deleted"); n != 1 {
		t.Fatalf("org_deleted audit rows after the repeat call = %d, want still 1", n)
	}
}

// A failed Mollie cancel must abort BEFORE any destruction: the billing row —
// the only pointer to the live subscription — and every other row survive, so
// a retry can finish the job. (The old code's deeper bug, F-D2, was the READ
// error variant: GetOrganizationBilling's nil collapsed "no row" and "query
// failed", so a 3s timeout skipped this guard entirely and then deleted the
// billing row.)
func TestBillingOrgDeleteMollieCancelFailureAbortsBeforeAnyDeletion(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, owner := seedDeletableOrg(t, db)

	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, _ string) error {
			return errors.New("mollie 500: try again")
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	r := orgDeleteRouter(db, owner)
	if w := doOrgDelete(t, r, orgID); w.Code != http.StatusInternalServerError {
		t.Fatalf("delete with failing Mollie = %d, want 500", w.Code)
	}
	for name, q := range map[string]string{
		"billing": `SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`,
		"sites":   `SELECT COUNT(*) FROM sites WHERE organization_id = $1`,
		"members": `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`,
	} {
		if n := countRows(t, db, q, orgID); n == 0 {
			t.Errorf("%s rows destroyed despite aborted delete", name)
		}
	}
	if n := countAudit(t, db, orgID, "org_deleted"); n != 0 {
		t.Fatalf("aborted delete wrote %d org_deleted audit rows, want 0 — the old code audited before the work", n)
	}
}

// F-D2's discriminating test: a billing-row READ failure (not absence) must
// abort with NOTHING deleted. Fault injection is a test-local column rename —
// GetOrganizationBilling's SELECT then fails with a real Postgres error, which
// is exactly the "query failed" case the old code collapsed into nil and
// treated as free-tier. Restored via defer even on test failure.
func TestBillingOrgDeleteBillingReadErrorAborts(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, owner := seedDeletableOrg(t, db)

	var mollieCalls int
	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, _ string) error {
			mollieCalls++
			return nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if _, err := db.DB().Exec(`ALTER TABLE organization_billing RENAME COLUMN billing_customer_id TO billing_customer_id_broken`); err != nil {
		t.Fatalf("inject fault: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := db.DB().Exec(`ALTER TABLE organization_billing RENAME COLUMN billing_customer_id_broken TO billing_customer_id`); err != nil {
			t.Fatalf("RESTORE FAULT INJECTION FAILED — schema left broken: %v", err)
		}
	}
	defer restore()

	r := orgDeleteRouter(db, owner)
	w := doOrgDelete(t, r, orgID)
	restore()

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete with failing billing read = %d, want 500 — the old code fell through this guard", w.Code)
	}
	if mollieCalls != 0 {
		t.Errorf("Mollie called %d times during an aborted read", mollieCalls)
	}
	for name, q := range map[string]string{
		"billing": `SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`,
		"sites":   `SELECT COUNT(*) FROM sites WHERE organization_id = $1`,
		"members": `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`,
	} {
		if n := countRows(t, db, q, orgID); n == 0 {
			t.Errorf("%s rows destroyed despite billing-read failure — this is the F-D2 money-leak shape", name)
		}
	}
}
