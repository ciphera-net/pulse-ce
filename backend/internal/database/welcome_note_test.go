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

// TestGetFirstOwner runs the welcome note's lookup against the migrated schema: the workspace's earliest owner (the
// person who signed up), never a later owner or a member who joined first.
func TestGetFirstOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	joinedAt := func(t *testing.T, org, user string, at time.Time) {
		t.Helper()
		if _, err := db.DB().Exec(`UPDATE organization_members SET joined_at = $3 WHERE organization_id = $1 AND user_id = $2`,
			org, user, at); err != nil {
			t.Fatal(err)
		}
	}
	signup := time.Date(2026, 11, 6, 12, 30, 0, 0, time.UTC)

	t.Run("a workspace that does not exist", func(t *testing.T) {
		if o, err := db.GetFirstOwner(ctx, uuid.NewString()); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("GetFirstOwner: %+v %v, want ErrNoSuchWorkspace", o, err)
		}
	})

	t.Run("a workspace with no owner", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedOrgMember(t, db, org, "member")
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o != nil {
			t.Errorf("GetFirstOwner: %+v %v, want nobody", o, err)
		}
	})

	t.Run("the earliest owner, not a later owner or a member who joined first", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, org)
		first := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, first, signup)
		later := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, later, signup.Add(time.Hour))
		member := dbtesting.SeedOrgMember(t, db, org, "member")
		joinedAt(t, org, member, signup.Add(-time.Hour))
		o, err := db.GetFirstOwner(ctx, org)
		if err != nil || o == nil || o.UserID != first || !o.JoinedAt.Equal(signup) {
			t.Fatalf("GetFirstOwner: %+v %v, want %s joined %s", o, err, first, signup)
		}
		// * The first owner leaves: the next owner is the workspace's first owner now.
		if _, err := db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, org, first); err != nil {
			t.Fatal(err)
		}
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o == nil || o.UserID != later {
			t.Errorf("after the first owner left: %+v %v, want %s", o, err, later)
		}
	})

	t.Run("an owner role of another workspace does not count", func(t *testing.T) {
		org, other := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, other)
		user := dbtesting.SeedOrgMember(t, db, org, "member")
		var ownerOfOther string
		if err := db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'owner'`, other).Scan(&ownerOfOther); err != nil {
			t.Fatal(err)
		}
		// * A membership row pointing at another workspace's owner role: the join on the role's workspace drops it.
		if _, err := db.DB().Exec(`UPDATE organization_members SET role_id = $3 WHERE organization_id = $1 AND user_id = $2`,
			org, user, ownerOfOther); err != nil {
			t.Fatal(err)
		}
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o != nil {
			t.Errorf("GetFirstOwner: %+v %v, want nobody", o, err)
		}
	})

	// * InEarlierTeam (ruled 06-12-2026): the welcome note is for people new to Pulse, so it skips a first owner who
	// was already in another workspace before this one.
	t.Run("a first owner with no other workspace is new", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, org)
		owner := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, owner, signup)
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o == nil || o.UserID != owner || o.InEarlierTeam {
			t.Errorf("GetFirstOwner: %+v %v, want %s, not in an earlier team", o, err, owner)
		}
	})

	t.Run("a first owner already in another workspace before this one is not new", func(t *testing.T) {
		earlier, org := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, earlier)
		dbtesting.SeedBuiltinRoles(t, db, org)
		person := dbtesting.SeedOrgMember(t, db, earlier, "member")
		joinedAt(t, earlier, person, signup.Add(-24*time.Hour))
		dbtesting.SeedOrgMemberAs(t, db, org, person, "owner")
		joinedAt(t, org, person, signup)
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o == nil || o.UserID != person || !o.InEarlierTeam {
			t.Errorf("GetFirstOwner: %+v %v, want %s in an earlier team", o, err, person)
		}
	})

	t.Run("a workspace joined after this one does not make its first owner not new", func(t *testing.T) {
		org, later := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, org)
		dbtesting.SeedBuiltinRoles(t, db, later)
		person := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, person, signup)
		// * Invited somewhere else an hour after signing up, before the note's two hours: still new where they signed up.
		dbtesting.SeedOrgMemberAs(t, db, later, person, "member")
		joinedAt(t, later, person, signup.Add(time.Hour))
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o == nil || o.UserID != person || o.InEarlierTeam {
			t.Errorf("GetFirstOwner: %+v %v, want %s, not in an earlier team", o, err, person)
		}
	})

	t.Run("only the first owner's own earlier workspaces count", func(t *testing.T) {
		earlier, org := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		dbtesting.SeedBuiltinRoles(t, db, earlier)
		dbtesting.SeedBuiltinRoles(t, db, org)
		owner := dbtesting.SeedOrgMember(t, db, org, "owner")
		joinedAt(t, org, owner, signup)
		// * A teammate of this workspace who was in another one first does not make the first owner not new.
		teammate := dbtesting.SeedOrgMember(t, db, earlier, "owner")
		joinedAt(t, earlier, teammate, signup.Add(-24*time.Hour))
		dbtesting.SeedOrgMemberAs(t, db, org, teammate, "member")
		joinedAt(t, org, teammate, signup.Add(time.Minute))
		if o, err := db.GetFirstOwner(ctx, org); err != nil || o == nil || o.UserID != owner || o.InEarlierTeam {
			t.Errorf("GetFirstOwner: %+v %v, want %s, not in an earlier team", o, err, owner)
		}
	})
}
