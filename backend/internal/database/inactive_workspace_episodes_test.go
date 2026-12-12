package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestInactivityEpisodeLedger drives the inactive-workspace rule's ledger (migration 270) through one episode: open
// (and a second open returning the same one), both warnings, the decisions, the deletion mark, a confirmation and an
// ID outcome, and the close; then the members query and the single-workspace inactivity row.
//
// MUST FAIL ON: two open episodes for one workspace, a second open moving the first's dates, a second warning without
// the first or moving the deletion earlier, decisions rewritten after the deletion, a kept member without an outcome,
// a repeat confirmation or outcome overwriting the first, a closed episode still listed as open, the member counts of
// other workspaces wrong, GetInactivityRow reading another workspace.
func TestInactivityEpisodeLedger(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	day := func(s string) time.Time {
		v, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// A team of two; the second person is also in another team.
	team := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, team)
	alone := dbtesting.SeedOrgMember(t, db, team, "owner")
	both := dbtesting.SeedOrgMember(t, db, team, "member")
	other := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, other)
	dbtesting.SeedOrgMemberAs(t, db, other, both, "member")
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM inactive_workspace_episodes WHERE organization_id = $1`, team)
	})

	members, err := db.ListInactivityWorkspaceMembers(ctx, team)
	if err != nil {
		t.Fatal(err)
	}
	others := map[string]int{}
	for _, m := range members {
		others[m.UserID] = m.OtherWorkspaces
	}
	if len(members) != 2 || others[alone] != 0 || others[both] != 1 {
		t.Fatalf("members %+v: want both people, the second in one other workspace", members)
	}

	lastData := day("2026-10-02")
	ep, created, err := db.OpenInactivityEpisode(ctx, database.InactivityEpisode{
		OrganizationID: team, QuietSince: at("2026-10-02T10:00:00Z"), DeletionOn: day("2026-12-31"),
		LastActiveOn: day("2026-10-01"), LastDataOn: &lastData,
	})
	if err != nil || !created {
		t.Fatalf("open: created=%v err=%v", created, err)
	}
	again, created, err := db.OpenInactivityEpisode(ctx, database.InactivityEpisode{
		OrganizationID: team, QuietSince: at("2026-11-01T00:00:00Z"), DeletionOn: day("2027-02-01"), LastActiveOn: day("2026-11-01"),
	})
	if err != nil || created || again.ID != ep.ID || !again.DeletionOn.Equal(day("2026-12-31")) {
		t.Fatalf("a second open: created=%v id=%s deletion=%v err=%v; want the first episode, unchanged", created, again.ID, again.DeletionOn, err)
	}
	if ep.LastDataOn == nil || !ep.LastDataOn.Equal(lastData) || !ep.LastActiveOn.Equal(day("2026-10-01")) {
		t.Errorf("stored days: active %v, data %v", ep.LastActiveOn, ep.LastDataOn)
	}

	// A second warning before the first is refused; the first, then the second (which may only move the date later).
	if err := db.RecordInactivityWarning(ctx, ep.ID, true, at("2026-12-24T09:00:00Z"), day("2026-12-31"), nil); err == nil {
		t.Fatal("a second warning was recorded before the first")
	}
	if err := db.RecordInactivityWarning(ctx, ep.ID, false, at("2026-12-01T11:00:00Z"), day("2026-12-31"),
		map[string]bool{alone: true, both: false}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordInactivityWarning(ctx, ep.ID, true, at("2026-12-24T09:00:00Z"), day("2026-12-20"),
		map[string]bool{alone: true, both: false}); err != nil {
		t.Fatal(err)
	}
	open, err := db.ListOpenInactivityEpisodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got database.InactivityEpisode
	for _, e := range open {
		if e.ID == ep.ID {
			got = e
		}
	}
	if got.FirstWarningAt == nil || got.SecondWarningAt == nil || !got.DeletionOn.Equal(day("2026-12-31")) {
		t.Fatalf("after both warnings: %+v; want both stamped and the date not moved earlier", got)
	}

	// Decisions, then the deletion mark; decisions are final after it.
	if err := db.RecordInactivityDecisions(ctx, ep.ID, []database.InactivityDecision{
		{UserID: alone, AccountToo: true}, {UserID: both, KeptReason: "kept_member"},
	}, at("2026-12-31T10:30:00Z")); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkInactivityDeleted(ctx, ep.ID, at("2026-12-31T10:31:00Z")); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordInactivityDecisions(ctx, ep.ID, nil, at("2026-12-31T11:00:00Z")); err == nil {
		t.Fatal("decisions were rewritten after the deletion")
	}
	people, err := db.ListInactivityMembers(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	byUser := map[string]database.InactivityMember{}
	for _, p := range people {
		byUser[p.UserID] = p
	}
	if p := byUser[alone]; !p.AtDeletion || !p.AccountToo || !p.ToldAccountToo || p.IDDoneAt != nil {
		t.Errorf("alone: %+v; want at deletion, account too, told so, not yet erased", p)
	}
	if p := byUser[both]; !p.AtDeletion || p.AccountToo || p.IDOutcome != "kept_member" || p.IDDoneAt == nil {
		t.Errorf("both: %+v; want at deletion, kept, its outcome recorded at once", p)
	}

	// The confirmation and the outcome are written once.
	if err := db.MarkInactivityConfirmed(ctx, ep.ID, alone, at("2026-12-31T10:32:00Z")); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkInactivityConfirmed(ctx, ep.ID, alone, at("2026-12-31T12:00:00Z")); err != nil {
		t.Fatal(err)
	}
	if err := db.SetInactivityIDOutcome(ctx, ep.ID, alone, "erased", at("2026-12-31T11:30:00Z")); err != nil {
		t.Fatal(err)
	}
	if err := db.SetInactivityIDOutcome(ctx, ep.ID, alone, "not_found", at("2026-12-31T12:30:00Z")); err != nil {
		t.Fatal(err)
	}
	people, _ = db.ListInactivityMembers(ctx, ep.ID)
	for _, p := range people {
		if p.UserID == alone && (p.ConfirmedAt == nil || !p.ConfirmedAt.Equal(at("2026-12-31T10:32:00Z")) || p.IDOutcome != "erased") {
			t.Errorf("alone after repeats: %+v; want the first confirmation time and outcome", p)
		}
	}

	// HasInactivityWarning: an open warned episode; then closed.
	if warned, err := db.HasInactivityWarning(ctx, team); err != nil || !warned {
		t.Errorf("HasInactivityWarning = %v, %v; want true", warned, err)
	}
	if closed, err := db.CloseInactivityEpisode(ctx, ep.ID, database.InactivityClosedCompleted); err != nil || !closed {
		t.Fatalf("close: %v, %v", closed, err)
	}
	if closed, _ := db.CloseInactivityEpisode(ctx, ep.ID, database.InactivityClosedCompleted); closed {
		t.Error("a second close reported closing")
	}
	if warned, _ := db.HasInactivityWarning(ctx, team); warned {
		t.Error("HasInactivityWarning is true for a closed episode")
	}
	open, _ = db.ListOpenInactivityEpisodes(ctx)
	for _, e := range open {
		if e.ID == ep.ID {
			t.Error("a closed episode is still listed as open")
		}
	}
	// A new episode can open once the old one is closed.
	if _, created, err := db.OpenInactivityEpisode(ctx, database.InactivityEpisode{
		OrganizationID: team, QuietSince: at("2027-01-05T00:00:00Z"), DeletionOn: day("2027-04-05"), LastActiveOn: day("2027-01-05"),
	}); err != nil || !created {
		t.Fatalf("a new episode after the close: created=%v err=%v", created, err)
	}

	// GetInactivityRow reads the workspace named and no other; nil for one that does not exist.
	row, err := db.GetInactivityRow(ctx, team)
	if err != nil || row == nil || row.OrganizationID != team || row.Members != 2 {
		t.Fatalf("GetInactivityRow(team) = %+v, %v", row, err)
	}
	if row, err := db.GetInactivityRow(ctx, "00000000-0000-4000-8000-000000000000"); err != nil || row != nil {
		t.Fatalf("GetInactivityRow(absent) = %+v, %v; want nil", row, err)
	}
}
