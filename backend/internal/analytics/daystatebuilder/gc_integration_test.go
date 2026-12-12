package daystatebuilder_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// settlingGenerations returns the generations ds_total_settling holds for (site, day).
func settlingGenerations(t *testing.T, db *sql.DB, siteID, day string) map[uint64]bool {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT generation FROM ds_total_settling WHERE site_id = {site_id:UUID} AND day = {day:Date}`,
		chdriver.Named("site_id", siteID), chdriver.Named("day", day))
	if err != nil {
		t.Fatalf("settlingGenerations: %v", err)
	}
	defer rows.Close()
	out := map[uint64]bool{}
	for rows.Next() {
		var g uint64
		if err := rows.Scan(&g); err != nil {
			t.Fatalf("settlingGenerations: scan: %v", err)
		}
		out[g] = true
	}
	return out
}

// cleanupSiteState removes every day-state row a test wrote for siteIDs when the test ends. A
// collector test's pins keep an hour partition live for every later test on the same server (the
// drop rule is server-wide by design), so a leftover pin from one run can stop another run's
// expected drop.
func cleanupSiteState(t *testing.T, db *sql.DB, siteIDs ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, table := range daystate.LogicalTables() {
			for _, tier := range []daystate.Tier{daystate.Settled, daystate.Settling} {
				for _, id := range siteIDs {
					_, _ = db.ExecContext(context.Background(),
						"DELETE FROM "+daystate.TableName(table, tier)+" WHERE site_id = {site_id:UUID}", chdriver.Named("site_id", id))
				}
			}
		}
	})
}

// TestCollectorDropsOnlyWhatNoReadCanPin is the PULSE-296 collector end to end on a real
// ClickHouse: a superseded generation in an old hour goes, the current generation and a quiet
// day's current generation stay, a settling row superseded by a NEWER settled row (a day rebuilt
// after the settling horizon) goes, and the first pass after start drops nothing at all.
//
// Mutation checks: making ReadSettlingSnapshot keep every tier's newest row (dropping the
// `WHERE settling = 1` / `LIMIT 1 BY`) keeps day3's settling generation; letting
// settlingPartitionDroppable ignore prev drops on the first pass.
func TestCollectorDropsOnlyWhatNoReadCanPin(t *testing.T) {
	db := chTestDB(t)
	ctx := context.Background()
	siteID := uuid.New().String()
	now := time.Now().UTC()
	h0 := now.Truncate(time.Hour)
	day := now.Format("2006-01-02")
	day2 := now.AddDate(0, 0, -1).Format("2006-01-02")
	day3 := now.AddDate(0, 0, -3).Format("2006-01-02")
	cleanupSiteState(t, db, siteID)

	// day: generation 1 built 7 h ago, superseded by generation 3 built this hour.
	insertMetaRow(t, db, daystate.Settling, siteID, day, 1, h0.Add(-7*time.Hour))
	insertTotalRow(t, db, daystate.Settling, siteID, day, 1, h0.Add(-7*time.Hour))
	insertMetaRow(t, db, daystate.Settling, siteID, day, 3, h0)
	insertTotalRow(t, db, daystate.Settling, siteID, day, 3, h0)
	// day2: a quiet day whose CURRENT generation was built 8 h ago (pins its hour).
	insertMetaRow(t, db, daystate.Settling, siteID, day2, 2, h0.Add(-8*time.Hour))
	insertTotalRow(t, db, daystate.Settling, siteID, day2, 2, h0.Add(-8*time.Hour))
	// day3: settling generation 4 built 9 h ago, superseded by settled generation 7.
	insertMetaRow(t, db, daystate.Settling, siteID, day3, 4, h0.Add(-9*time.Hour))
	insertTotalRow(t, db, daystate.Settling, siteID, day3, 4, h0.Add(-9*time.Hour))
	insertMetaRow(t, db, daystate.Settled, siteID, day3, 7, h0)
	insertTotalRow(t, db, daystate.Settled, siteID, day3, 7, h0)

	first, err := daystatebuilder.ReadSettlingSnapshot(ctx, db)
	if err != nil {
		t.Fatalf("ReadSettlingSnapshot: %v", err)
	}
	pins := map[string]time.Time{}
	for _, p := range first.Pins {
		if p.SiteID == siteID {
			pins[p.Day.Format("2006-01-02")] = p.BuiltAt
		}
	}
	if len(pins) != 2 || !pins[day].Equal(h0) || !pins[day2].Equal(h0.Add(-8*time.Hour)) {
		t.Fatalf("pins for the site = %v, want day@%s and day2@%s only (day3's newest generation is settled)",
			pins, h0, h0.Add(-8*time.Hour))
	}

	if _, _, err := daystatebuilder.DropSupersededSettlingPartitions(ctx, db, nil, first); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if g := settlingGenerations(t, db, siteID, day); !g[1] || !g[3] {
		t.Fatalf("after the first pass day's generations = %v, want 1 and 3 (no previous snapshot, nothing dropped)", g)
	}

	second, err := daystatebuilder.ReadSettlingSnapshot(ctx, db)
	if err != nil {
		t.Fatalf("ReadSettlingSnapshot (second): %v", err)
	}
	if _, _, err := daystatebuilder.DropSupersededSettlingPartitions(ctx, db, first, second); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if g := settlingGenerations(t, db, siteID, day); g[1] || !g[3] {
		t.Fatalf("day's generations = %v, want only 3 (1 superseded in a dead hour)", g)
	}
	if g := settlingGenerations(t, db, siteID, day2); !g[2] {
		t.Fatalf("day2's generations = %v, want 2 kept (current, pins its hour)", g)
	}
	if g := settlingGenerations(t, db, siteID, day3); g[4] {
		t.Fatalf("day3's settling generations = %v, want none (superseded by settled generation 7)", g)
	}
	if n := totalRowCount(t, db, daystate.Settled, siteID); n != 1 {
		t.Fatalf("settled rows = %d, want 1 (generation 7 untouched)", n)
	}
}

// TestGCPassRehomesAQuietDay: a (site, day) whose current settling generation is older than
// RehomeAge is rebuilt by the pass, so its generation moves to this hour. Mutation check: making
// rehomeDue return nothing leaves the generation unchanged.
func TestGCPassRehomesAQuietDay(t *testing.T) {
	pg := pgTestDB(t)
	ch := chIntegrationDB(t)
	ctx := context.Background()
	siteID := insertTestSite(t, pg)
	setWatermark(t, ch, 1000)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	builder := daystate.NewBuilder(ch)
	res, err := builder.BuildChunk(ctx, daystate.BuildChunkInput{
		SiteID: siteID, TZ: "UTC", Loc: time.UTC, Days: []time.Time{today},
		Tier: daystate.Settling, BuiltLSN: 1000, BuiltCommitTime: time.Now(),
	})
	if err != nil {
		t.Fatalf("BuildChunk: %v", err)
	}
	before := res.Generation

	loop := &daystatebuilder.Loop{
		Cfg:             &daystatebuilder.Config{RehomeAge: time.Millisecond, GCInterval: time.Minute},
		CH:              ch,
		PG:              pg,
		Builder:         builder,
		Ready:           daystatebuilder.NewReadinessState(),
		PreCutWatermark: precut.Watermark,
	}
	time.Sleep(5 * time.Millisecond)
	snap := loop.GCPass(ctx, nil)
	if snap == nil {
		t.Fatal("GCPass returned no snapshot")
	}

	var after uint64
	if err := ch.QueryRowContext(ctx,
		`SELECT generation FROM ds_meta_settling FINAL WHERE site_id = {site_id:UUID} AND day = {day:Date}`,
		chdriver.Named("site_id", siteID), chdriver.Named("day", today.Format("2006-01-02"))).Scan(&after); err != nil {
		t.Fatalf("read back ds_meta_settling: %v", err)
	}
	if after <= before {
		t.Fatalf("current generation after the pass = %d, want > %d (rebuilt by re-home)", after, before)
	}
}

// TestCollectorDeletesSupersededRowsInsideALivePartition: the row-level pass reclaims superseded
// generations inside the CURRENT hour's partition, which a partition drop can never touch. Generation
// 2 is current when the previous pass snapshots; 3 is built after it. Only 1 may go: 2 was current at
// the snapshot (a read may have pinned it then) and 3 is newer. A first pass (no previous snapshot)
// deletes nothing, and a (site, day) the snapshot did not pin is untouched.
//
// Mutation checks: comparing `generation <=` instead of `<` deletes 2; taking the CURRENT snapshot
// instead of the previous one deletes 2 as well.
func TestCollectorDeletesSupersededRowsInsideALivePartition(t *testing.T) {
	db := chTestDB(t)
	ctx := context.Background()
	siteID := uuid.New().String()
	other := uuid.New().String()
	h0 := time.Now().UTC().Truncate(time.Hour)
	day := time.Now().UTC().Format("2006-01-02")
	cleanupSiteState(t, db, siteID, other)

	for _, g := range []uint64{1, 2} {
		insertMetaRow(t, db, daystate.Settling, siteID, day, g, h0.Add(time.Duration(g)*time.Second))
		insertTotalRow(t, db, daystate.Settling, siteID, day, g, h0.Add(time.Duration(g)*time.Second))
	}
	prev, err := daystatebuilder.ReadSettlingSnapshot(ctx, db)
	if err != nil {
		t.Fatalf("ReadSettlingSnapshot: %v", err)
	}
	insertMetaRow(t, db, daystate.Settling, siteID, day, 3, h0.Add(3*time.Second))
	insertTotalRow(t, db, daystate.Settling, siteID, day, 3, h0.Add(3*time.Second))
	// A (site, day) that appears only after the snapshot: never pinned by it, never touched.
	insertTotalRow(t, db, daystate.Settling, other, day, 1, h0)
	insertTotalRow(t, db, daystate.Settling, other, day, 2, h0)

	if n, err := daystatebuilder.DeleteSupersededSettlingRows(ctx, db, nil); err != nil || n != 0 {
		t.Fatalf("first pass (no previous snapshot): deleted %d, err %v; want 0, nil", n, err)
	}
	if _, err := daystatebuilder.DeleteSupersededSettlingRows(ctx, db, prev); err != nil {
		t.Fatalf("DeleteSupersededSettlingRows: %v", err)
	}
	if g := settlingGenerations(t, db, siteID, day); g[1] || !g[2] || !g[3] {
		t.Fatalf("generations after the row pass = %v, want 2 and 3 (1 superseded before the snapshot)", g)
	}
	if g := settlingGenerations(t, db, other, day); !g[1] || !g[2] {
		t.Fatalf("an unpinned (site, day) lost rows: %v", g)
	}
}
