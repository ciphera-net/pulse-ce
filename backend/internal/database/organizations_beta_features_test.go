package database_test

// Migration 247: a team's beta-features switch (Settings → Team → Beta). DB-backed; self-skips without
// TEST_DATABASE_URL. Selected in CI by ci/selectors/test/integration/internal/database/beta-features.txt.

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestSetBetaFeatures_SwitchesTheTeamAndTheListFollows(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Beta Team", "beta-team-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)

	// A new team starts with beta features off.
	got, err := db.GetOrganizationByID(ctx, org.ID)
	if err != nil || got == nil {
		t.Fatalf("GetOrganizationByID: %v, %v", got, err)
	}
	if got.BetaFeaturesEnabled {
		t.Fatal("a new team has beta features on")
	}

	on, err := db.SetBetaFeatures(ctx, org.ID, true)
	if err != nil || on == nil {
		t.Fatalf("SetBetaFeatures(true): %v, %v", on, err)
	}
	if !on.BetaFeaturesEnabled || on.Name != "Beta Team" {
		t.Errorf("after switching on: %+v", on)
	}
	ids, err := db.BetaFeatureTeamIDs(ctx)
	if err != nil {
		t.Fatalf("BetaFeatureTeamIDs: %v", err)
	}
	if !slices.Contains(ids, org.ID) {
		t.Error("the team is not listed after switching on")
	}
	if got, _ := db.GetOrganizationByID(ctx, org.ID); got == nil || !got.BetaFeaturesEnabled {
		t.Errorf("GetOrganizationByID after switching on = %+v", got)
	}
	if got, _ := db.GetOrganizationBySlug(ctx, org.Slug); got == nil || !got.BetaFeaturesEnabled {
		t.Errorf("GetOrganizationBySlug after switching on = %+v", got)
	}
	// A rename reads the column back too, and leaves it alone.
	renamed, err := db.UpdateOrganization(ctx, org.ID, "Beta Team 2", nil)
	if err != nil || renamed == nil || !renamed.BetaFeaturesEnabled {
		t.Fatalf("UpdateOrganization kept beta features? %+v, %v", renamed, err)
	}

	off, err := db.SetBetaFeatures(ctx, org.ID, false)
	if err != nil || off == nil || off.BetaFeaturesEnabled {
		t.Fatalf("SetBetaFeatures(false): %+v, %v", off, err)
	}
	ids, err = db.BetaFeatureTeamIDs(ctx)
	if err != nil {
		t.Fatalf("BetaFeatureTeamIDs: %v", err)
	}
	if slices.Contains(ids, org.ID) {
		t.Error("the team is still listed after switching off")
	}
}

func TestSetBetaFeatures_NoSuchTeamIsNil(t *testing.T) {
	db := dbtesting.OpenDB(t)
	got, err := db.SetBetaFeatures(context.Background(), uuid.New().String(), true)
	if err != nil || got != nil {
		t.Errorf("SetBetaFeatures(unknown team) = %+v, %v; want nil, nil", got, err)
	}
}

// ListTeamBetaRows (Warden's Switches and betas page): every team once, in id order, with its beta-features switch as
// SetBetaFeatures left it.
func TestListTeamBetaRows_ListsEveryTeamWithItsSwitch(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	on, err := db.CreateOrganizationWithOwner(ctx, "Beta Rows On", "beta-rows-on-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, on.ID)
	off, err := db.CreateOrganizationWithOwner(ctx, "Beta Rows Off", "beta-rows-off-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, off.ID)
	if got, err := db.SetBetaFeatures(ctx, on.ID, true); err != nil || got == nil {
		t.Fatalf("SetBetaFeatures: %+v, %v", got, err)
	}

	rows, err := db.ListTeamBetaRows(ctx)
	if err != nil {
		t.Fatalf("ListTeamBetaRows: %v", err)
	}
	ids := make([]string, 0, len(rows))
	seen := map[string]int{}
	for _, r := range rows {
		ids = append(ids, r.ID)
		seen[r.ID]++
		switch r.ID {
		case on.ID:
			if !r.BetaFeatures {
				t.Error("the team that switched beta features on reads off")
			}
		case off.ID:
			if r.BetaFeatures {
				t.Error("the team that did not switch beta features on reads on")
			}
		}
	}
	if seen[on.ID] != 1 || seen[off.ID] != 1 {
		t.Errorf("the two teams appear %d and %d times; want once each", seen[on.ID], seen[off.ID])
	}
	if !slices.IsSorted(ids) {
		t.Error("the teams are not in id order")
	}
}
