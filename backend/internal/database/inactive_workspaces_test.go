package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListInactivityRows reads what the inactive-workspace rule needs: the members and their newest use and joining,
// the newest event of the live sites (a soft-deleted site's events do not count), the paid plan, and an orphan with no
// member at all.
//
// MUST FAIL ON: an older member's use or a deleted site's event read as the newest, a free or never-subscribed plan
// read as paying, a past_due or active paid plan read as free, an orphan left out (it has no member row to join from).
func TestListInactivityRows(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	day := func(s string) time.Time {
		v, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// A team of two: one used Pulse on 1 November, the other on 16 November; one live site with an event on
	// 2 November, and a deleted site with a later event that must not count.
	team := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, team)
	a := dbtesting.SeedOrgMember(t, db, team, "owner")
	b := dbtesting.SeedOrgMember(t, db, team, "member")
	exec(`UPDATE organization_members SET last_active_at = $3, joined_at = $4 WHERE organization_id = $1 AND user_id = $2`,
		team, a, day("2026-11-01"), day("2026-10-01"))
	exec(`UPDATE organization_members SET last_active_at = $3, joined_at = $4 WHERE organization_id = $1 AND user_id = $2`,
		team, b, day("2026-11-16"), day("2026-10-05"))
	live := dbtesting.SeedSite(t, db, team)
	exec(`UPDATE sites SET last_event_at = $2 WHERE id = $1`, live.ID, day("2026-11-02"))
	gone := dbtesting.SeedSite(t, db, team)
	exec(`UPDATE sites SET last_event_at = $2, deleted_at = now() WHERE id = $1`, gone.ID, day("2026-11-30"))

	// Paying on an active paid plan; then past_due (still paying); and a free plan that is not.
	paying := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, paying, "solo")
	exec(`UPDATE organization_billing SET subscription_status = 'active' WHERE organization_id = $1`, paying)
	dunning := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, dunning, "solo")
	exec(`UPDATE organization_billing SET subscription_status = 'past_due' WHERE organization_id = $1`, dunning)
	free := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, free, "free")
	exec(`UPDATE organization_billing SET subscription_status = 'active' WHERE organization_id = $1`, free)
	canceled := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, canceled, "solo")
	exec(`UPDATE organization_billing SET subscription_status = 'canceled' WHERE organization_id = $1`, canceled)

	// An orphan: no member, no site.
	orphan := dbtesting.SeedOrg(t, db)

	rows, err := db.ListInactivityRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.InactivityRow{}
	for _, r := range rows {
		got[r.OrganizationID] = r
	}

	r, ok := got[team]
	if !ok {
		t.Fatal("the team is missing")
	}
	if r.Members != 2 || r.Paying || r.HasDemo {
		t.Errorf("team: members %d paying %t demo %t, want 2 false false", r.Members, r.Paying, r.HasDemo)
	}
	if r.LastActiveAt == nil || !r.LastActiveAt.Equal(day("2026-11-16")) {
		t.Errorf("team: last active %v, want the newer member's 16 November", r.LastActiveAt)
	}
	if r.LastJoinedAt == nil || !r.LastJoinedAt.Equal(day("2026-10-05")) {
		t.Errorf("team: last joined %v, want 5 October", r.LastJoinedAt)
	}
	if r.LastEventAt == nil || !r.LastEventAt.Equal(day("2026-11-02")) {
		t.Errorf("team: last event %v, want the live site's 2 November (the deleted site's 30 November must not count)", r.LastEventAt)
	}

	for org, want := range map[string]bool{paying: true, dunning: true, free: false, canceled: false} {
		if r, ok := got[org]; !ok || r.Paying != want {
			t.Errorf("billing row %s: present %t paying %t, want paying %t", org, ok, r.Paying, want)
		}
	}

	r, ok = got[orphan]
	if !ok {
		t.Fatal("the orphan is missing: a workspace with no member must still be read")
	}
	if r.Members != 0 || r.LastActiveAt != nil || r.LastEventAt != nil || r.Paying {
		t.Errorf("orphan: %+v, want no members, no activity, no events, not paying", r)
	}
}

// TestListInactivityMemberFacts reads every member of every workspace for the operator's inactivity view: when they
// joined, when they last used Pulse, and how many OTHER workspaces they are in.
//
// MUST FAIL ON: a member's own workspace counted among their others (a person in one workspace must read 0, or the
// page says their account stays when it goes); a member of two workspaces read as in none; a member who never used
// Pulse given a time; a workspace's members attributed to another.
func TestListInactivityMemberFacts(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	one := dbtesting.SeedOrg(t, db)
	two := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, one)
	dbtesting.SeedBuiltinRoles(t, db, two)
	alone := dbtesting.SeedOrgMember(t, db, one, "owner")
	shared := dbtesting.SeedOrgMember(t, db, one, "member")
	dbtesting.SeedOrgMemberAs(t, db, two, shared, "owner")
	used := time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC)
	if _, err := db.DB().Exec(`UPDATE organization_members SET last_active_at = $3 WHERE organization_id = $1 AND user_id = $2`,
		one, shared, used); err != nil {
		t.Fatal(err)
	}

	facts, err := db.ListInactivityMemberFacts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.InactivityMemberFact{}
	for _, f := range facts {
		if f.OrganizationID == one || f.OrganizationID == two {
			got[f.OrganizationID+"/"+f.UserID] = f
		}
	}
	if len(got) != 3 {
		t.Fatalf("read %d memberships of the two workspaces, want 3: %+v", len(got), got)
	}
	if f := got[one+"/"+alone]; f.OtherWorkspaces != 0 || f.LastActiveAt != nil || f.JoinedAt == nil {
		t.Errorf("the member in one workspace: %+v, want 0 others, no use, a joining time", f)
	}
	if f := got[one+"/"+shared]; f.OtherWorkspaces != 1 || f.LastActiveAt == nil || !f.LastActiveAt.Equal(used) {
		t.Errorf("the shared member in the first workspace: %+v, want 1 other and the use on 3 November", f)
	}
	if f := got[two+"/"+shared]; f.OtherWorkspaces != 1 || f.LastActiveAt != nil {
		t.Errorf("the shared member in the second workspace: %+v, want 1 other and no use there", f)
	}
}

// TestGetInactivityHistory counts what the rule has done: deleted workspaces (an open, undeleted episode is not one)
// and erased accounts (a kept one is not).
//
// MUST FAIL ON: an episode counted before its deletion; a member counted whose account was kept.
func TestGetInactivityHistory(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	before, err := db.GetInactivityHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deleted, waiting := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM inactive_workspace_episodes WHERE organization_id IN ($1, $2)`, deleted, waiting)
	})
	var gone, open string
	if err := db.DB().QueryRow(`
		INSERT INTO inactive_workspace_episodes (organization_id, quiet_since, deletion_on, last_active_on, deleted_at)
		VALUES ($1, '2026-09-26', '2026-12-25', '2026-09-26', now()) RETURNING id`, deleted).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if err := db.DB().QueryRow(`
		INSERT INTO inactive_workspace_episodes (organization_id, quiet_since, deletion_on, last_active_on)
		VALUES ($1, '2026-09-26', '2026-12-25', '2026-09-26') RETURNING id`, waiting).Scan(&open); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ outcome string }{{"erased"}, {"kept_member"}} {
		if _, err := db.DB().Exec(`
			INSERT INTO inactive_workspace_members (episode_id, user_id, at_deletion, id_outcome, id_done_at)
			VALUES ($1, gen_random_uuid(), true, $2, now())`, gone, m.outcome); err != nil {
			t.Fatal(err)
		}
	}
	after, err := db.GetInactivityHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d := after.WorkspacesDeleted - before.WorkspacesDeleted; d != 1 {
		t.Errorf("deleted workspaces grew by %d, want 1 (the open episode is not a deletion)", d)
	}
	if d := after.AccountsErased - before.AccountsErased; d != 1 {
		t.Errorf("erased accounts grew by %d, want 1 (a kept account is not erased)", d)
	}
}
