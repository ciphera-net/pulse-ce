package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// teamOwnerAnswer answers GetTeamOwner with fixed values, so the recipient rule is tested without a database.
type teamOwnerAnswer struct {
	owner *database.TeamOwner
	err   error
}

func (a teamOwnerAnswer) GetTeamOwner(context.Context, string) (*database.TeamOwner, error) {
	return a.owner, a.err
}

// TestBillingRecipient: a team's invoice, credit-note and failed-payment emails go to its owner, by user id
// (ruling R141, 07-12-2026). A team with no owner, or one that is gone, gives "" and no error (the sender sends
// nothing and counts it); a failed read is the error (the sender counts a failure); two owners, a state Pulse prevents,
// give the one GetTeamOwner returns, the earliest.
//
// MUST FAIL ON: a recipient for a team with no owner, a swallowed read error, or a gone team read as a failure.
func TestBillingRecipient(t *testing.T) {
	readErr := errors.New("connection refused")
	for _, tc := range []struct {
		name    string
		answer  teamOwnerAnswer
		want    string
		wantErr error
	}{
		{"the owner", teamOwnerAnswer{owner: &database.TeamOwner{UserID: "u-owner", Owners: 1}}, "u-owner", nil},
		{"two owners, the earliest", teamOwnerAnswer{owner: &database.TeamOwner{UserID: "u-earliest", Owners: 2}}, "u-earliest", nil},
		{"no owner", teamOwnerAnswer{}, "", nil},
		{"the team is gone", teamOwnerAnswer{err: database.ErrNoSuchWorkspace}, "", nil},
		{"a failed read", teamOwnerAnswer{err: readErr}, "", readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := database.BillingRecipient(context.Background(), tc.answer, "org-1")
			if got != tc.want || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Errorf("BillingRecipient = %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// TestGetTeamOwner runs the billing emails' recipient lookup against the migrated schema: the member holding the team's
// owner role, never a member who joined first or an owner role of another team; nobody for a team with none; and, for
// two owners (a state the guarded transfer prevents), the earliest-joined with the count.
func TestGetTeamOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	joinedAt := func(t *testing.T, org, user string, at time.Time) {
		t.Helper()
		if _, err := db.DB().Exec(`UPDATE organization_members SET joined_at = $3 WHERE organization_id = $1 AND user_id = $2`,
			org, user, at); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

	t.Run("a team that does not exist", func(t *testing.T) {
		if o, err := db.GetTeamOwner(ctx, uuid.NewString()); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("GetTeamOwner: %+v %v, want ErrNoSuchWorkspace", o, err)
		}
	})

	t.Run("a team with no owner", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, org)
		dbtesting.SeedOrgMember(t, db, org, "member")
		dbtesting.SeedOrgMember(t, db, org, "admin")
		if o, err := db.GetTeamOwner(ctx, org); err != nil || o != nil {
			t.Errorf("GetTeamOwner: %+v %v, want nobody", o, err)
		}
	})

	t.Run("the owner, not a member who joined first", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, org)
		member := dbtesting.SeedOrgMember(t, db, org, "member")
		joinedAt(t, org, member, start.Add(-time.Hour))
		owner := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, owner, start)
		o, err := db.GetTeamOwner(ctx, org)
		if err != nil || o == nil || o.UserID != owner || o.Owners != 1 {
			t.Fatalf("GetTeamOwner: %+v %v, want %s, one owner", o, err, owner)
		}
		// * Ownership moves (the guarded transfer: the owner role to another member, the old owner made an admin):
		// * the next read names the new owner.
		var ownerRole, adminRole string
		if err := db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'owner'`, org).Scan(&ownerRole); err != nil {
			t.Fatal(err)
		}
		if err := db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'admin'`, org).Scan(&adminRole); err != nil {
			t.Fatal(err)
		}
		for user, role := range map[string]string{owner: adminRole, member: ownerRole} {
			if _, err := db.DB().Exec(`UPDATE organization_members SET role_id = $3 WHERE organization_id = $1 AND user_id = $2`,
				org, user, role); err != nil {
				t.Fatal(err)
			}
		}
		if o, err := db.GetTeamOwner(ctx, org); err != nil || o == nil || o.UserID != member || o.Owners != 1 {
			t.Errorf("after the transfer: %+v %v, want %s, one owner", o, err, member)
		}
	})

	t.Run("two owners: the earliest, and the count", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, org)
		later := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, later, start.Add(time.Hour))
		earliest := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, earliest, start)
		o, err := db.GetTeamOwner(ctx, org)
		if err != nil || o == nil || o.UserID != earliest || o.Owners != 2 {
			t.Errorf("GetTeamOwner: %+v %v, want %s with two owners", o, err, earliest)
		}
	})

	t.Run("an owner role of another team does not count", func(t *testing.T) {
		org, other := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, other)
		user := dbtesting.SeedOrgMember(t, db, org, "member")
		var ownerOfOther string
		if err := db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'owner'`, other).Scan(&ownerOfOther); err != nil {
			t.Fatal(err)
		}
		// * A membership row pointing at another team's owner role: the join on the role's team drops it.
		if _, err := db.DB().Exec(`UPDATE organization_members SET role_id = $3 WHERE organization_id = $1 AND user_id = $2`,
			org, user, ownerOfOther); err != nil {
			t.Fatal(err)
		}
		if o, err := db.GetTeamOwner(ctx, org); err != nil || o != nil {
			t.Errorf("GetTeamOwner: %+v %v, want nobody", o, err)
		}
	})
}
