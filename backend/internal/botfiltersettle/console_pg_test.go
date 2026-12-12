package botfiltersettle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The console's Postgres half against real Postgres (self-skips without TEST_DATABASE_URL; CI's `test` workflow runs
// this package with it): a release is recorded once and the first one stands, the loop reads it back, and the table
// refuses an empty reason and a site that does not exist.
func TestConsoleDBRecordsAReleaseOnceAndTheLoopReadsIt(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM botfilter_releases WHERE site_id = $1`, site.ID) })
	c := NewConsoleDB(db.GetDB)
	const operator = "44444444-4444-4444-8444-444444444444"

	recorded, err := c.RecordRelease(ctx, site.ID, "s-1", operator, "a reader on a slow line")
	if err != nil || !recorded {
		t.Fatalf("first release: recorded=%v err=%v", recorded, err)
	}
	recorded, err = c.RecordRelease(ctx, site.ID, "s-1", "55555555-5555-4555-8555-555555555555", "again")
	if err != nil || recorded {
		t.Fatalf("a second release of the same visit must keep the first: recorded=%v err=%v", recorded, err)
	}
	var gotOperator, gotReason string
	if err := db.DB().QueryRow(`SELECT operator_id, reason FROM botfilter_releases WHERE site_id = $1 AND session_id = 's-1'`, site.ID).
		Scan(&gotOperator, &gotReason); err != nil {
		t.Fatal(err)
	}
	if gotOperator != operator || gotReason != "a reader on a slow line" {
		t.Fatalf("the first release must stand: %q %q", gotOperator, gotReason)
	}

	released, err := Released(db.GetDB)(ctx, []string{site.ID})
	if err != nil || !released[site.ID+"|s-1"] || len(released) != 1 {
		t.Fatalf("the loop must read the release back: %v %v", released, err)
	}
	if other, err := Released(db.GetDB)(ctx, []string{uuid.NewString()}); err != nil || len(other) != 0 {
		t.Fatalf("another site's releases must be empty: %v %v", other, err)
	}

	if _, err := c.RecordRelease(ctx, site.ID, "s-2", operator, ""); err == nil {
		t.Fatal("an empty reason must be refused by the table")
	}
	if _, err := c.RecordRelease(ctx, uuid.NewString(), "s-3", operator, "a reason"); err == nil {
		t.Fatal("a release on a site that does not exist must be refused")
	}

	// dbtesting.SeedSite returns the id and the team only; the domain is the one it writes.
	s, err := c.Site(ctx, site.ID)
	if err != nil || s == nil || s.ID != site.ID || s.Domain != "test-"+site.ID+".example.com" || s.OrgID != orgID {
		t.Fatalf("Site: %+v %v", s, err)
	}
	if missing, err := c.Site(ctx, uuid.NewString()); err != nil || missing != nil {
		t.Fatalf("a missing site reads as nil: %+v %v", missing, err)
	}
	sites, err := c.Sites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range sites {
		found = found || x.ID == site.ID
	}
	if !found {
		t.Fatal("Sites must list the seeded site")
	}
}

// Only the bot filter's reasons are read, each under its rule (migration 278 lets the table hold them); the other
// drop reasons and the hours outside the window are left out.
func TestConsoleDBIngestFilteredReadsOnlyBotReasons(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM site_ingest_drops WHERE site_id = $1`, site.ID) })
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	for _, row := range []struct {
		at     time.Time
		reason string
		n      int
	}{
		{hour, "quarantined", 9}, {hour, "bot_datacenter", 40}, {hour.Add(-time.Hour), "bot_datacenter", 2}, {hour, "bot_known_bot", 7},
		{hour.Add(-5 * time.Hour), "bot_known_bot", 100}, // outside the window
	} {
		if _, err := db.DB().Exec(`INSERT INTO site_ingest_drops (site_id, bucket_hour, reason, drops) VALUES ($1, $2, $3, $4)`,
			site.ID, row.at, row.reason, row.n); err != nil {
			t.Fatal(err)
		}
	}
	got, err := NewConsoleDB(db.GetDB).IngestFiltered(ctx, hour.Add(-time.Hour), hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got[site.ID]) != 2 || got[site.ID][botfilter.Datacenter] != 42 || got[site.ID][botfilter.KnownBot] != 7 {
		t.Fatalf("want datacenter 42 and known_bot 7 only, got %v", got[site.ID])
	}
}

// The manual hold's record (cmd/botfilter-settle -hold) against real Postgres: the first record of a visit stands,
// and the table refuses an empty note and a site that does not exist.
func TestConsoleDBRecordsAManualHoldOnce(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM botfilter_manual_holds WHERE site_id = $1`, site.ID) })
	c := NewConsoleDB(db.GetDB)
	const operator = "44444444-4444-4444-8444-444444444444"

	if ok, err := c.RecordManualHold(ctx, site.ID, "m-1", operator, "clickless visits, read by hand"); err != nil || !ok {
		t.Fatalf("first record: %v %v", ok, err)
	}
	if ok, err := c.RecordManualHold(ctx, site.ID, "m-1", "55555555-5555-4555-8555-555555555555", "again"); err != nil || ok {
		t.Fatalf("a second record of the same visit must keep the first: %v %v", ok, err)
	}
	var gotOperator, gotNote string
	if err := db.DB().QueryRow(`SELECT operator_id, note FROM botfilter_manual_holds WHERE site_id = $1 AND session_id = 'm-1'`, site.ID).
		Scan(&gotOperator, &gotNote); err != nil {
		t.Fatal(err)
	}
	if gotOperator != operator || gotNote != "clickless visits, read by hand" {
		t.Fatalf("the first record must stand: %q %q", gotOperator, gotNote)
	}
	if _, err := c.RecordManualHold(ctx, site.ID, "m-2", operator, ""); err == nil {
		t.Fatal("an empty note must be refused by the table")
	}
	if _, err := c.RecordManualHold(ctx, uuid.NewString(), "m-3", operator, "a note"); err == nil {
		t.Fatal("a record on a site that does not exist must be refused")
	}
}
