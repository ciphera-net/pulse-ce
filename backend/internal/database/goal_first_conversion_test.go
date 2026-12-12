package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestGoalFirstConversionState: migration 262's two columns and the sweep's three statements against the real schema.
// Selected in CI by goal-first-conversion.txt.
//
// MUST FAIL ON: a goal from before the migration watched (its first conversion is history); a new goal not watched; a
// deleted site's, a demo site's or a converted goal listed; a write on a stale cursor; a conversion recorded twice or
// for an event the goal no longer counts.
func TestGoalFirstConversionState(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	before := time.Now().Add(-time.Second)

	listed := func(t *testing.T, ids ...string) map[string]database.GoalAwaitingFirstConversion {
		t.Helper()
		all, err := db.ListGoalsAwaitingFirstConversion(ctx, 10000)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]database.GoalAwaitingFirstConversion{}
		for _, g := range all {
			for _, id := range ids {
				if g.GoalID == id {
					out[id] = g
				}
			}
		}
		return out
	}

	goal, err := db.CreateGoal(ctx, site.ID, "Newsletter signup", "signup")
	if err != nil {
		t.Fatal(err)
	}
	got := listed(t, goal.ID)[goal.ID]
	if got.GoalID == "" || got.CheckedUntil.Before(before) || got.EventName != "signup" || got.OrganizationID != org || got.SiteID != site.ID {
		t.Fatalf("a goal created now: %+v, want it watched from its creation", got)
	}

	t.Run("a goal from before the migration is never watched", func(t *testing.T) {
		old, err := db.CreateGoal(ctx, site.ID, "Old goal", "old_event")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().Exec(`UPDATE goals SET first_conversion_checked_until = NULL WHERE id = $1`, old.ID); err != nil {
			t.Fatal(err)
		}
		if _, ok := listed(t, old.ID)[old.ID]; ok {
			t.Error("a goal with no cursor (created before migration 262) is listed")
		}
	})

	t.Run("deleted and demo sites are not read", func(t *testing.T) {
		deleted, demo := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org)
		gd, err := db.CreateGoal(ctx, deleted.ID, "On a deleted site", "e1")
		if err != nil {
			t.Fatal(err)
		}
		gm, err := db.CreateGoal(ctx, demo.ID, "On a demo site", "e2")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, deleted.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().Exec(`UPDATE sites SET is_demo = true WHERE id = $1`, demo.ID); err != nil {
			t.Fatal(err)
		}
		if l := listed(t, gd.ID, gm.ID); len(l) != 0 {
			t.Errorf("listed %v, want neither", l)
		}
	})

	t.Run("the cursor moves only from where it was read", func(t *testing.T) {
		from := listed(t, goal.ID)[goal.ID].CheckedUntil
		to := from.Add(10 * time.Minute)
		if ok, err := db.AdvanceGoalFirstConversionCheck(ctx, goal.ID, from.Add(-time.Minute), to); err != nil || ok {
			t.Errorf("a stale cursor moved it: %v %v", ok, err)
		}
		if ok, err := db.AdvanceGoalFirstConversionCheck(ctx, goal.ID, from, to); err != nil || !ok {
			t.Fatalf("the cursor did not move: %v %v", ok, err)
		}
		if at := listed(t, goal.ID)[goal.ID].CheckedUntil; !at.Equal(to) {
			t.Errorf("cursor at %v, want %v", at, to)
		}
	})

	t.Run("a first conversion is recorded once, for the event the goal counts", func(t *testing.T) {
		from := listed(t, goal.ID)[goal.ID].CheckedUntil
		to := from.Add(10 * time.Minute)
		if ok, err := db.RecordGoalFirstConversion(ctx, goal.ID, "renamed_event", from, to, "2026-11-07"); err != nil || ok {
			t.Errorf("recorded for an event the goal does not count: %v %v", ok, err)
		}
		if ok, err := db.RecordGoalFirstConversion(ctx, goal.ID, "signup", from.Add(-time.Minute), to, "2026-11-07"); err != nil || ok {
			t.Errorf("recorded on a stale cursor: %v %v", ok, err)
		}
		if ok, err := db.RecordGoalFirstConversion(ctx, goal.ID, "signup", from, to, "2026-11-07"); err != nil || !ok {
			t.Fatalf("not recorded: %v %v", ok, err)
		}
		var day string
		if err := db.DB().QueryRow(`SELECT first_conversion_on::text FROM goals WHERE id = $1`, goal.ID).Scan(&day); err != nil || day != "2026-11-07" {
			t.Errorf("first_conversion_on %q %v, want 2026-11-07", day, err)
		}
		if ok, err := db.RecordGoalFirstConversion(ctx, goal.ID, "signup", to, to.Add(time.Minute), "2026-11-08"); err != nil || ok {
			t.Errorf("recorded twice: %v %v", ok, err)
		}
		if _, ok := listed(t, goal.ID)[goal.ID]; ok {
			t.Error("a converted goal is still listed")
		}
		if ok, err := db.AdvanceGoalFirstConversionCheck(ctx, goal.ID, to, to.Add(time.Minute)); err != nil || ok {
			t.Errorf("a converted goal's cursor moved: %v %v", ok, err)
		}
	})
}
