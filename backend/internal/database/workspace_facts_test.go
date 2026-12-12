package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListSegmentFactsUsageAndTraffic: the last segment facts (migration 261), against the real schema. Selected in CI
// by segment-facts.txt's TestListSegmentFacts.
//
// MUST FAIL ON: a measurement written for a workspace that does not exist, or kept after it is deleted; a stale
// measurement answered as a fact; a usage percentage answered after its billing window ended; the percentage rounded
// up; a traffic row with a negative count; the daily pass's per-workspace "last measured" missing a workspace or
// naming one never measured; a reach answer that leaves an existing workspace without a row, writes one for an id
// that is not a workspace, or keeps a workspace's old count once it is absent from the next answer.
func TestListSegmentFactsUsageAndTraffic(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	facts := func(t *testing.T, org string) database.SegmentFacts {
		t.Helper()
		all, err := db.ListSegmentFacts(ctx, now, 5)
		if err != nil {
			t.Fatalf("the fact queries do not run against the schema: %v", err)
		}
		if f, ok := all[org]; ok {
			return *f
		}
		return database.SegmentFacts{}
	}
	count := func(t *testing.T, table, org string) int {
		t.Helper()
		var n int
		if err := db.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE organization_id = $1`, org).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	start, end := now.AddDate(0, 0, -6), now.AddDate(0, 0, 24)

	t.Run("usage: whole per cent of the limit, rounded down, while fresh", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if err := db.RecordWorkspaceUsage(ctx, org, start, end, 8_399, 10_000, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.UsagePct == nil || *f.UsagePct != 83 {
			t.Errorf("8,399 of 10,000: %v, want 83", f.UsagePct)
		}
		if err := db.RecordWorkspaceUsage(ctx, org, start, end, 25_000, 10_000, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.UsagePct == nil || *f.UsagePct != 250 || count(t, "workspace_usage", org) != 1 {
			t.Errorf("a second measurement replaces the first: %v, %d rows", f.UsagePct, count(t, "workspace_usage", org))
		}
		if err := db.RecordWorkspaceUsage(ctx, org, start, end, 9_000, 10_000, now.Add(-database.UsageFactFreshness-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.UsagePct != nil {
			t.Errorf("a measurement older than %s: %v, want no fact", database.UsageFactFreshness, *f.UsagePct)
		}
		if err := db.RecordWorkspaceUsage(ctx, org, now.AddDate(0, -1, 0), now.Add(-time.Minute), 9_000, 10_000, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.UsagePct != nil {
			t.Errorf("a fresh measurement of a billing window that ended a minute ago: %v, want no fact", *f.UsagePct)
		}
		gone := uuid.NewString()
		if err := db.RecordWorkspaceUsage(ctx, gone, start, end, 1, 10_000, now); err != nil || count(t, "workspace_usage", gone) != 0 {
			t.Errorf("a workspace that does not exist: %v, %d rows, want nothing written", err, count(t, "workspace_usage", gone))
		}
		other := dbtesting.SeedOrg(t, db)
		if err := db.RecordWorkspaceUsage(ctx, other, start, end, 1, 0, now); err != nil || count(t, "workspace_usage", other) != 0 {
			t.Errorf("a limit of 0: %v, want nothing written", err)
		}
	})

	t.Run("traffic: the newest daily measurement, while fresh", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if f := facts(t, org); f.Pageviews30d != nil || f.CustomEvents30d != nil {
			t.Errorf("never measured: %v %v", f.Pageviews30d, f.CustomEvents30d)
		}
		if err := db.RecordWorkspaceTraffic(ctx, org, 0, 0, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.Pageviews30d == nil || *f.Pageviews30d != 0 || f.CustomEvents30d == nil || *f.CustomEvents30d != 0 {
			t.Errorf("a measured zero is a fact: %v %v", f.Pageviews30d, f.CustomEvents30d)
		}
		if err := db.RecordWorkspaceTraffic(ctx, org, 120_000, 37, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.Pageviews30d == nil || *f.Pageviews30d != 120_000 || *f.CustomEvents30d != 37 {
			t.Errorf("replaced: %v %v", f.Pageviews30d, f.CustomEvents30d)
		}
		if err := db.RecordWorkspaceTraffic(ctx, org, 5, 5, now.Add(-database.TrafficFactFreshness-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, org); f.Pageviews30d != nil {
			t.Errorf("a measurement older than %s: %v, want no fact", database.TrafficFactFreshness, *f.Pageviews30d)
		}
		if err := db.RecordWorkspaceTraffic(ctx, org, -1, 0, now); err == nil {
			t.Error("a negative count was written")
		}
		gone := uuid.NewString()
		if err := db.RecordWorkspaceTraffic(ctx, gone, 1, 1, now); err != nil || count(t, "workspace_traffic", gone) != 0 {
			t.Errorf("a workspace that does not exist: %v", err)
		}
	})

	t.Run("the daily pass reads each workspace's last measurement", func(t *testing.T) {
		recent, older, never := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		if err := db.RecordWorkspaceTraffic(ctx, recent, 1, 0, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordWorkspaceTraffic(ctx, older, 1, 0, now.Add(-25*time.Hour)); err != nil {
			t.Fatal(err)
		}
		measured, err := db.WorkspaceTrafficMeasured(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if at, ok := measured[recent]; !ok || !at.Equal(now.Add(-time.Hour)) {
			t.Errorf("the workspace measured an hour ago: %v %v", at, ok)
		}
		if at, ok := measured[older]; !ok || !at.Equal(now.Add(-25*time.Hour)) {
			t.Errorf("the workspace measured 25 hours ago: %v %v (each workspace its own time, not the newest)", at, ok)
		}
		if at, ok := measured[never]; ok {
			t.Errorf("a workspace never measured is named, at %v", at)
		}
	})

	t.Run("reach: every workspace a row, 0 included; ids that are not workspaces ignored", func(t *testing.T) {
		hit, quiet := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
		gone := uuid.NewString()
		at := now.Add(-time.Hour)
		if err := db.RecordWorkspaceReach(ctx, map[string]int{hit: 2, gone: 5}, at); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, hit); f.MembersUnreachable == nil || *f.MembersUnreachable != 2 {
			t.Errorf("the workspace Iris named: %v, want 2", f.MembersUnreachable)
		}
		if f := facts(t, quiet); f.MembersUnreachable == nil || *f.MembersUnreachable != 0 {
			t.Errorf("a workspace Iris did not name: %v, want a measured 0", f.MembersUnreachable)
		}
		if count(t, "workspace_reach", gone) != 0 {
			t.Error("an id that is not a workspace got a row")
		}
		var missing int
		if err := db.DB().QueryRow(`
			SELECT count(*) FROM organizations o
			 WHERE NOT EXISTS (SELECT 1 FROM workspace_reach r WHERE r.organization_id = o.id AND r.measured_at = $1)`,
			at).Scan(&missing); err != nil {
			t.Fatal(err)
		}
		if missing != 0 {
			t.Errorf("%d existing workspaces have no row from the answer, want every one", missing)
		}

		if err := db.RecordWorkspaceReach(ctx, map[string]int{quiet: 1}, at); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, hit); f.MembersUnreachable == nil || *f.MembersUnreachable != 0 || count(t, "workspace_reach", hit) != 1 {
			t.Errorf("absent from the next answer: %v (%d rows), want one row at 0", f.MembersUnreachable, count(t, "workspace_reach", hit))
		}
		if f := facts(t, quiet); f.MembersUnreachable == nil || *f.MembersUnreachable != 1 {
			t.Errorf("named in the next answer: %v, want 1", f.MembersUnreachable)
		}

		if err := db.RecordWorkspaceReach(ctx, map[string]int{hit: 3}, now.Add(-database.TrafficFactFreshness-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if f := facts(t, hit); f.MembersUnreachable != nil {
			t.Errorf("an answer older than %s: %v, want no fact", database.TrafficFactFreshness, *f.MembersUnreachable)
		}
		if err := db.RecordWorkspaceReach(ctx, map[string]int{hit: -1}, now); err == nil {
			t.Error("a negative count was written")
		}
	})

	t.Run("the daily pass reads the newest reach answer", func(t *testing.T) {
		// Its own workspace: each test's workspaces are deleted when it ends, so on a fresh database none other may exist.
		org := dbtesting.SeedOrg(t, db)
		future := now.Add(48 * time.Hour) // newer than any other test's row
		if err := db.RecordWorkspaceReach(ctx, nil, future); err != nil || count(t, "workspace_reach", org) != 1 {
			t.Fatalf("an empty answer: %v, %d rows, want the workspace's measured zero", err, count(t, "workspace_reach", org))
		}
		at, err := db.WorkspaceReachMeasuredAt(ctx)
		if err != nil || at == nil || !at.Equal(future) {
			t.Errorf("reach measured at %v %v, want %v", at, err, future)
		}
	})

	t.Run("a deleted workspace takes its rows with it", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if err := db.RecordWorkspaceUsage(ctx, org, start, end, 1, 10, now); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordWorkspaceTraffic(ctx, org, 1, 1, now); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordWorkspaceReach(ctx, map[string]int{org: 1}, now); err != nil || count(t, "workspace_reach", org) != 1 {
			t.Fatalf("reach before the delete: %v", err)
		}
		if _, err := db.DeleteOrganizationRow(ctx, org); err != nil {
			t.Fatal(err)
		}
		if count(t, "workspace_usage", org) != 0 || count(t, "workspace_traffic", org) != 0 || count(t, "workspace_reach", org) != 0 {
			t.Error("a deleted workspace's measurements outlived it")
		}
	})
}
