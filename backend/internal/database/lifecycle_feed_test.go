package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The lifecycle feed's facts are what Dittofeed decides lifecycle messages from, so each one is pinned to the
// definition the matching lifecycle lookup uses (lifecycle_messages.go): live, non-demo sites; the earliest first
// event; the latest last event; the OLDEST site that never stored an event, with what reached ingest from it.
func TestListLifecycleFeedWorkspaces(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	find := func(t *testing.T, org string) database.LifecycleFeedWorkspace {
		t.Helper()
		rows, err := db.ListLifecycleFeedWorkspaces(ctx)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, r := range rows {
			if r.OrganizationID == org {
				return r
			}
		}
		t.Fatalf("workspace %s not listed", org)
		return database.LifecycleFeedWorkspace{}
	}
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	t.Run("a workspace with no site is listed with zero sites and null times", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		w := find(t, org)
		if w.Sites != 0 || w.SitesWithoutData != 0 || w.FirstDataAt != nil || w.LastDataAt != nil || w.Pending != nil {
			t.Errorf("got %+v, want an empty workspace", w)
		}
	})

	t.Run("the facts follow the lifecycle lookups' definitions", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		day := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

		withData := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1, last_event_at = $2 WHERE id = $3`, day, day.Add(48*time.Hour), withData.ID)
		laterData := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET first_event_at = $1, last_event_at = $2 WHERE id = $3`, day.Add(24*time.Hour), day.Add(72*time.Hour), laterData.ID)

		// * Two sites that never stored an event: the NEWER one is the pending site (the one an install reminder
		// * is about), whatever order they were inserted in.
		newer := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET created_at = $1, is_verified = true WHERE id = $2`, day.Add(10*time.Hour), newer.ID)
		exec(t, `INSERT INTO site_ingest_drops (site_id, bucket_hour, reason, drops) VALUES ($1, $2, 'quarantined', 87)`, newer.ID, day)
		older := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET created_at = $1 WHERE id = $2`, day.Add(5*time.Hour), older.ID)

		// * Neither a deleted site nor a demo site counts, whatever its timestamps say.
		deleted := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET deleted_at = now(), created_at = $1, first_event_at = $1, last_event_at = $2 WHERE id = $3`,
			day.Add(-240*time.Hour), day.Add(240*time.Hour), deleted.ID)
		dbtesting.SeedDemoSite(t, db, org)

		w := find(t, org)
		if w.Sites != 4 || w.SitesWithoutData != 2 {
			t.Errorf("sites %d without data %d, want 4 and 2", w.Sites, w.SitesWithoutData)
		}
		if w.FirstDataAt == nil || !w.FirstDataAt.Equal(day) {
			t.Errorf("first data at %v, want %v (the earliest first event of a live site)", w.FirstDataAt, day)
		}
		if w.LastDataAt == nil || !w.LastDataAt.Equal(day.Add(72*time.Hour)) {
			t.Errorf("last data at %v, want %v (the latest last event of a live site)", w.LastDataAt, day.Add(72*time.Hour))
		}
		if w.Pending == nil || w.Pending.SiteID != newer.ID {
			t.Fatalf("pending = %+v, want the newer site %s", w.Pending, newer.ID)
		}
		if !w.Pending.Verified || w.Pending.Dropped["quarantined"] != 87 || !w.Pending.CreatedAt.Equal(day.Add(10*time.Hour)) {
			t.Errorf("pending site facts = %+v", w.Pending)
		}
		if w.Pending.Domain != "" {
			t.Error("the pending site carries a domain: the feed holds no name")
		}
	})

	t.Run("plan and beta come from the workspace's own rows", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		if w := find(t, org); w.PlanID != "" || w.Beta {
			t.Errorf("a workspace with no billing row: plan %q beta %v", w.PlanID, w.Beta)
		}
		exec(t, `INSERT INTO organization_billing (organization_id, plan_id) VALUES ($1, 'business')`, org)
		exec(t, `UPDATE organizations SET beta_features_enabled = true WHERE id = $1`, org)
		if w := find(t, org); w.PlanID != "business" || !w.Beta {
			t.Errorf("plan %q beta %v, want business and true", w.PlanID, w.Beta)
		}
	})
}

// The state table outlives its workspace (no foreign key), and only a row whose workspace is gone may be
// forgotten: that is what makes erasure in Dittofeed impossible to skip.
func TestLifecycleFeedState(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	at := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	if err := db.RecordLifecycleFeedSent(ctx, org, "hash-1", at); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordLifecycleFeedSent(ctx, org, "hash-2", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	state := func() *database.LifecycleFeedState {
		rows, err := db.ListLifecycleFeedState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range rows {
			if rows[i].OrganizationID == org {
				return &rows[i]
			}
		}
		return nil
	}
	s := state()
	if s == nil || s.TraitsHash != "hash-2" || !s.SentAt.Equal(at.Add(time.Hour)) || !s.WorkspaceExists {
		t.Fatalf("state = %+v, want the second send and a live workspace", s)
	}

	// * A live workspace's row is never forgotten.
	if err := db.ForgetLifecycleFeedWorkspace(ctx, org); err != nil {
		t.Fatal(err)
	}
	if state() == nil {
		t.Fatal("the row of a live workspace was forgotten")
	}

	// * The workspace is deleted: the row survives it and reports it gone; then it can be forgotten.
	if _, err := db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, org); err != nil {
		t.Fatal(err)
	}
	if s := state(); s == nil || s.WorkspaceExists {
		t.Fatalf("after the deletion state = %+v, want the row, marked gone", s)
	}
	if err := db.ForgetLifecycleFeedWorkspace(ctx, org); err != nil {
		t.Fatal(err)
	}
	if state() != nil {
		t.Fatal("the row of a deleted workspace was not forgotten")
	}
}
