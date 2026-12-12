package database_test

// OrgHasUsableInviteLink: the Getting Started checklist's "Invite a teammate" fact. DB-backed (TEST_DATABASE_URL);
// selected in CI by ci/selectors/test/integration/internal/database/onboarding-has-invite.txt.

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func usable(t *testing.T, db *database.Client, org string) bool {
	t.Helper()
	got, err := db.OrgHasUsableInviteLink(context.Background(), org)
	if err != nil {
		t.Fatalf("OrgHasUsableInviteLink: %v", err)
	}
	return got
}

func TestOrgHasUsableInviteLink_OnlyALinkSomebodyCanStillJoinWith(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	other := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, other)

	if usable(t, db, org) {
		t.Fatal("an org without links reports one")
	}
	seedInviteLink(t, db, other, "member", nil)
	if usable(t, db, org) {
		t.Fatal("another org's link counts")
	}

	_, l := seedInviteLink(t, db, org, "member", nil)
	if !usable(t, db, org) {
		t.Fatal("an active link does not count")
	}

	if _, err := db.DB().Exec(`UPDATE organization_invite_links SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, l.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if usable(t, db, org) {
		t.Fatal("an expired link counts")
	}

	two := 2
	_, l2 := seedInviteLink(t, db, org, "member", &two)
	if !usable(t, db, org) {
		t.Fatal("a link with uses left does not count")
	}
	if _, err := db.DB().Exec(`UPDATE organization_invite_links SET use_count = 2 WHERE id = $1`, l2.ID); err != nil {
		t.Fatalf("use up: %v", err)
	}
	if usable(t, db, org) {
		t.Fatal("a used-up link counts")
	}

	_, l3 := seedInviteLink(t, db, org, "member", nil)
	if err := db.RevokeInviteLink(context.Background(), l3.ID, org); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if usable(t, db, org) {
		t.Fatal("a revoked link counts")
	}
}
