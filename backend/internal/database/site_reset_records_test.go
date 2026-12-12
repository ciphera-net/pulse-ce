package database_test

// The Postgres half of a site reset once ClickHouse is the system of record (migration 241, Phase 4
// §4A.13): the reset's transaction writes a record with a version bound instead of deleting Postgres
// events, keeps one pending record per site, and turns into a whole-site deletion when the site is
// deleted meanwhile. The ClickHouse half is internal/sitereset's (its tests need both databases).

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

type resetRow struct {
	pending, completed int
	reason             string
	version            *int64
	eventsDone         bool
}

func readResetRow(t *testing.T, c *database.Client, siteID string) resetRow {
	t.Helper()
	var r resetRow
	if err := c.DB().QueryRow(`
		SELECT count(*) FILTER (WHERE completed_at IS NULL), count(*) FILTER (WHERE completed_at IS NOT NULL),
		       COALESCE(max(reason) FILTER (WHERE completed_at IS NULL), ''),
		       max(version_through) FILTER (WHERE completed_at IS NULL),
		       COALESCE(bool_or(events_done_at IS NOT NULL) FILTER (WHERE completed_at IS NULL), false)
		  FROM event_deletions WHERE site_id = $1`, siteID).Scan(&r.pending, &r.completed, &r.reason, &r.version, &r.eventsDone); err != nil {
		t.Fatalf("read event_deletions: %v", err)
	}
	return r
}

var analyticsOnly = []database.ResetModule{database.ResetModuleAnalytics}

// The ClickHouse-mode transaction: a record with the bound, no Postgres events DELETE (one path per
// mode), every derived table reset as before. A second reset while one is pending keeps ONE row and
// raises its bound, and sends both phases round again.
//
// MUTATION CHECKS (11-10-2026): GREATEST replaced by EXCLUDED's value fails the "lower bound" step;
// dropping `events_done_at = NULL` from the conflict update fails the "phase reset" step; deleting
// Postgres events in this mode too fails the "one path" step.
func TestSiteResetRecordKeepsOneRowAndRaisesItsBound(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureEventPartitionsBack(t, c, 1)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupDeletions(t, c, site.ID)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })
	insertEvent(t, c, site.ID, time.Now().Add(-time.Hour), "pageview", false)
	if _, err := c.DB().Exec(derivedTableSeeds["legacy_aggregator_state"], site.ID); err != nil {
		t.Fatal(err)
	}

	_, rec, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, analyticsOnly, 2_000)
	if err != nil {
		t.Fatalf("reset on clickhouse: %v", err)
	}
	if rec.VersionThrough != 2_000 || rec.ID == 0 {
		t.Fatalf("record = %+v, want id set and bound 2000", rec)
	}
	var events, derived int
	if err := c.DB().QueryRow(`SELECT (SELECT count(*) FROM events WHERE site_id = $1), (SELECT count(*) FROM legacy_aggregator_state WHERE site_id = $1)`, site.ID).Scan(&events, &derived); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Errorf("one path: Postgres events of the site = %d after a ClickHouse-mode reset, want 1 (untouched)", events)
	}
	if derived != 0 {
		t.Errorf("legacy_aggregator_state of the site = %d after the reset, want 0", derived)
	}
	if r := readResetRow(t, c, site.ID); r.pending != 1 || r.reason != database.EventDeletionSiteReset || r.version == nil || *r.version != 2_000 {
		t.Fatalf("after the first reset: %+v", r)
	}

	if err := c.MarkSiteResetEventsDone(ctx, rec.ID, 2_000, 7, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !readResetRow(t, c, site.ID).eventsDone {
		t.Fatal("phase 1 not marked done")
	}
	// A lower bound never lowers it.
	if _, rec2, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, analyticsOnly, 1_000); err != nil || rec2.ID != rec.ID || rec2.VersionThrough != 2_000 {
		t.Fatalf("lower bound: record %+v, err %v; want the same row with bound 2000", rec2, err)
	}
	// A later one raises it and sends phase 1 round again.
	if _, rec3, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, analyticsOnly, 3_000); err != nil || rec3.ID != rec.ID || rec3.VersionThrough != 3_000 {
		t.Fatalf("higher bound: record %+v, err %v; want the same row with bound 3000", rec3, err)
	}
	r := readResetRow(t, c, site.ID)
	if r.pending != 1 || r.completed != 0 || *r.version != 3_000 {
		t.Fatalf("after three resets: %+v; want one pending row with bound 3000", r)
	}
	if r.eventsDone {
		t.Error("phase reset: a raised bound kept the old phase 1 as done")
	}

	// The Postgres path is unchanged: it deletes the events and writes no record.
	if _, err := c.ResetSiteData(ctx, site.ID, analyticsOnly); err != nil {
		t.Fatal(err)
	}
	if err := c.DB().QueryRow(`SELECT count(*) FROM events WHERE site_id = $1`, site.ID).Scan(&events); err != nil || events != 0 {
		t.Errorf("Postgres-mode reset left %d events (%v), want 0", events, err)
	}
}

// Each phase is marked only for the bound it ran with: a reset that raised the bound meanwhile is not
// marked by the older run, and a record is never completed before its first phase.
func TestSiteResetPhasesAreMarkedOnlyForTheirOwnBound(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupDeletions(t, c, site.ID)
	_, rec, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, analyticsOnly, 5_000)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteSiteReset(ctx, rec.ID, 5_000, 1); err != nil {
		t.Fatal(err)
	}
	if r := readResetRow(t, c, site.ID); r.completed != 0 {
		t.Fatal("completed before phase 1")
	}
	if err := c.MarkSiteResetEventsDone(ctx, rec.ID, 4_999, 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	if readResetRow(t, c, site.ID).eventsDone {
		t.Fatal("phase 1 marked done by a run with another bound")
	}
	if err := c.MarkSiteResetEventsDone(ctx, rec.ID, 5_000, 11, time.Now()); err != nil {
		t.Fatal(err)
	}
	got, err := c.PendingSiteReset(ctx, site.ID)
	if err != nil || got == nil || got.EventsDoneAt == nil || got.StateGenerationThrough != 11 || got.VersionThrough != 5_000 {
		t.Fatalf("PendingSiteReset = %+v, %v; want phase 1 done, fence 11, bound 5000", got, err)
	}
	if err := c.CompleteSiteReset(ctx, rec.ID, 5_000, 3); err != nil {
		t.Fatal(err)
	}
	if r := readResetRow(t, c, site.ID); r.pending != 0 || r.completed != 1 {
		t.Fatalf("after completion: %+v", r)
	}
	if got, err := c.PendingSiteReset(ctx, site.ID); err != nil || got != nil {
		t.Errorf("PendingSiteReset after completion = %+v, %v; want nil", got, err)
	}
}

// A site deleted while its reset is pending: the pending row becomes the whole-site deletion, so the
// worker deletes everything of the site rather than only what preceded the reset.
//
// MUTATION CHECK (11-10-2026): migration 240's trigger function (ON CONFLICT DO NOTHING) fails this.
func TestSiteDeletedDuringAResetBecomesAWholeSiteDeletion(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupDeletions(t, c, site.ID)
	if _, _, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, analyticsOnly, 9_000); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSite(ctx, site.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	r := readResetRow(t, c, site.ID)
	if r.pending != 1 || r.reason != database.EventDeletionSiteDeleted || r.version != nil {
		t.Fatalf("after the site's deletion: %+v; want one pending 'site_deleted' row with no bound", r)
	}
}

// Beside a pending WHOLE-SITE deletion (a restored site whose record the worker refuses), a reset
// refuses and changes nothing, rather than reporting success with nothing recorded.
func TestSiteResetRefusesBesideAPendingWholeSiteDeletion(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupDeletions(t, c, site.ID)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, site.ID) })
	if _, err := c.DB().Exec(derivedTableSeeds["legacy_aggregator_state"], site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`INSERT INTO event_deletions (site_id, reason) VALUES ($1, 'site_deleted')`, site.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, analyticsOnly, 1)
	if !errors.Is(err, database.ErrWholeSiteDeletionPending) {
		t.Fatalf("err = %v, want ErrWholeSiteDeletionPending", err)
	}
	var derived int
	if err := c.DB().QueryRow(`SELECT count(*) FROM legacy_aggregator_state WHERE site_id = $1`, site.ID).Scan(&derived); err != nil || derived != 1 {
		t.Errorf("legacy_aggregator_state = %d (%v) after a refused reset, want 1: the transaction must roll back", derived, err)
	}
	if r := readResetRow(t, c, site.ID); r.pending != 1 || r.reason != database.EventDeletionSiteDeleted {
		t.Errorf("the whole-site record changed: %+v", r)
	}
}

// The table refuses a reset without its bound and a whole-site row with one.
func TestMigration241ConstraintsRefuseAMalformedRecord(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupDeletions(t, c, site.ID)
	for _, stmt := range []string{
		`INSERT INTO event_deletions (site_id, reason) VALUES ($1, 'site_reset')`,
		`INSERT INTO event_deletions (site_id, reason, version_through) VALUES ($1, 'site_deleted', 5)`,
		`INSERT INTO event_deletions (site_id, reason, events_done_at) VALUES ($1, 'orphan', now())`,
		`INSERT INTO event_deletions (site_id, reason) VALUES ($1, 'something_else')`,
	} {
		if _, err := c.DB().Exec(stmt, site.ID); err == nil {
			t.Errorf("accepted: %s", stmt)
		}
	}
}

// The spool check is the one condition phase 2 waits on besides the grace.
func TestSpoolHoldsBatchesThrough(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	var id int64
	if err := c.DB().QueryRow(`
		INSERT INTO ingest_spool (target, format, batch_version, dedup_token, row_count, oldest_created_at, payload)
		VALUES ('events', 1, 1000, 'site-reset-spool-test', 1, now(), '\x00') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM ingest_spool WHERE id = $1`, id) })
	for _, tc := range []struct {
		v    uint64
		want bool
	}{{999, false}, {1000, true}, {5000, true}} {
		got, err := c.SpoolHoldsBatchesThrough(ctx, tc.v)
		if err != nil || got != tc.want {
			t.Errorf("SpoolHoldsBatchesThrough(%d) = %v, %v; want %v", tc.v, got, err, tc.want)
		}
	}
}
