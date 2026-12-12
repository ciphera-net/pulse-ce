//go:build !community

package api

// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry): DeleteTeamCascade
// direct-call tests — the extraction's own contract (a typed stage on
// failure, counts + first_delete on success), independent of which HTTP
// caller reaches it. The cascade's existing HTTP behaviour is covered,
// unchanged, by billing_org_delete_test.go (through the customer-facing
// DeleteOrganizationHandler since PULSE-94 Phase 7 deleted the legacy
// ciphera-id-facing route) — this file does not repeat that coverage, it
// pins what the extraction ADDED. DB-backed; self-skips without
// TEST_DATABASE_URL.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestDeleteTeamCascadeSucceedsAndRecordsTheAuditReason(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, _ := seedDeletableOrg(t, db)

	var canceledCustomer, canceledSub string
	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, customerID, subscriptionID string) error {
			canceledCustomer, canceledSub = customerID, subscriptionID
			return nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	result, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: db}, orgID,
		TeamDeleteOpts{AuditReason: "account_deletion"})
	if err != nil {
		t.Fatalf("DeleteTeamCascade: %v", err)
	}
	if !result.FirstDelete {
		t.Error("FirstDelete = false on a first call, want true")
	}
	if canceledCustomer != "cst_del" || canceledSub != "sub_del" {
		t.Errorf("Mollie cancel called with (%q, %q), want (cst_del, sub_del)", canceledCustomer, canceledSub)
	}
	if result.SitesDeleted != 1 {
		t.Errorf("SitesDeleted = %d, want 1", result.SitesDeleted)
	}
	if result.MembersDeleted == 0 {
		t.Error("MembersDeleted = 0, want at least the seeded owner")
	}
	if result.SubscriptionCanceled != "sub_del" {
		t.Errorf("SubscriptionCanceled = %q, want %q", result.SubscriptionCanceled, "sub_del")
	}

	if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, orgID); n != 0 {
		t.Fatalf("organizations row survives the cascade, want it gone outright (PULSE-94 Phase 7: never tombstoned)")
	}

	var raw []byte
	if err := db.DB().QueryRow(
		`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'org_deleted'`, orgID,
	).Scan(&raw); err != nil {
		t.Fatalf("read org_deleted audit row: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	if payload["reason"] != "account_deletion" {
		t.Errorf("audit payload reason = %v, want %q", payload["reason"], "account_deletion")
	}
}

// A caller that leaves AuditReason unset (the customer-facing
// DeleteOrganizationHandler, organizations.go) gets a payload with no
// "reason" key at all, not even an empty string.
func TestDeleteTeamCascadeLeavesAuditPayloadUnchangedWithNoReason(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, _ := seedDeletableOrg(t, db)

	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, _ string) error { return nil },
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if _, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: db}, orgID, TeamDeleteOpts{}); err != nil {
		t.Fatalf("DeleteTeamCascade: %v", err)
	}

	var raw []byte
	if err := db.DB().QueryRow(
		`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'org_deleted'`, orgID,
	).Scan(&raw); err != nil {
		t.Fatalf("read org_deleted audit row: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	if _, present := payload["reason"]; present {
		t.Errorf(`audit payload carries a "reason" key = %v with no AuditReason set, want absent`, payload["reason"])
	}
}

// A failure carries its STAGE, and stops before anything is destroyed —
// pins the error contract this extraction added (billing_org_delete_test.go
// already pins the HTTP behaviour through DeleteOrganizationHandler).
func TestDeleteTeamCascadeFailureCarriesTheStage(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, _ := seedDeletableOrg(t, db)

	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, _ string) error {
			return errors.New("mollie 500: try again")
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	_, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: db}, orgID, TeamDeleteOpts{})
	if err == nil {
		t.Fatal("DeleteTeamCascade: want an error on a failed Mollie cancel")
	}
	tderr, ok := AsTeamDeleteError(err)
	if !ok {
		t.Fatalf("error is not a *TeamDeleteError: %v (%T)", err, err)
	}
	if tderr.Stage != StageSubscriptionCancel {
		t.Errorf("Stage = %q, want %q", tderr.Stage, StageSubscriptionCancel)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`, orgID); n == 0 {
		t.Error("billing row destroyed despite an aborted cascade")
	}
}

// A repeat call after a first success is a clean no-op: no error, no counts,
// FirstDelete=false — the property every retrying caller (ciphera-id's
// webhook, and Phase 4's own erase path re-running after a partial failure)
// depends on.
func TestDeleteTeamCascadeIsIdempotent(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID, _ := seedDeletableOrg(t, db)

	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, _ string) error { return nil },
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if _, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: db}, orgID, TeamDeleteOpts{}); err != nil {
		t.Fatalf("first DeleteTeamCascade: %v", err)
	}

	result, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: db}, orgID, TeamDeleteOpts{})
	if err != nil {
		t.Fatalf("repeat DeleteTeamCascade: %v", err)
	}
	if result.FirstDelete {
		t.Error("FirstDelete = true on a repeat call, want false")
	}
	if result.SitesDeleted != 0 || result.MembersDeleted != 0 || result.RolesDeleted != 0 {
		t.Errorf("repeat call reported non-zero counts: %+v, want all zero", result)
	}
	if n := countAudit(t, db, orgID, "org_deleted"); n != 1 {
		t.Errorf("org_deleted audit rows = %d, want still 1 after an idempotent retry", n)
	}
}
