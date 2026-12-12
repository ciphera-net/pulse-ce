package sitereset_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
	"github.com/ciphera/pulse-backend/internal/ingestch"
	"github.com/ciphera/pulse-backend/internal/sitereset"
)

// TestDriftCheckReportsNoLossAfterASiteReset (Phase 4 cut gates, §4A.14 "Gates 8–10 closed", item 4):
// with the cut on, the drift check compares each closed day's accepted count (Postgres
// ingest_accepted_daily) with the rows pulse.events holds. A site reset erases the site's rows; if the
// accepted counts survived it, every day the reset erased would read as a loss (PulseIngestDriftLoss)
// for as long as the day stays in the check. So: accept events through the real counter, land them,
// check (a missing row is seen as a loss — the check sees this site; then whole, no loss); reset the site
// on ClickHouse; check again → no loss for the site.
//
// MUTATION CHECK: the reset keeping the site's accepted counts (ingest_accepted_daily out of
// analyticsDerivedTables) reports every accepted event of the day as missing after the reset.
func TestDriftCheckReportsNoLossAfterASiteReset(t *testing.T) {
	applyDaystateSchema(t)
	eventstoretest.Install(t)
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	eventstoretest.CleanupSite(t, site)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM ingest_accepted_daily WHERE site_id = $1`, site)
		_, _ = c.DB().Exec(`DELETE FROM site_reset_records WHERE site_id = $1`, site)
		_, _ = c.DB().Exec(`DELETE FROM event_deletions WHERE site_id = $1`, site)
	})
	reader, err := chdash.NewClient(ctx, chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{os.Getenv("TEST_CLICKHOUSE_ADDR")}, Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })

	// A closed, settled UTC day inside the check's window.
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	const n = 6
	counter := ingestch.NewAcceptedCounter(ingestch.NewPGAcceptedStore(c.GetDB), time.Hour)
	events := make([]*database.Event, n)
	for i := range events {
		events[i] = &database.Event{ID: uuid.NewString(), SiteID: site, SessionID: uuid.NewString(), EventName: "pageview",
			Path: "/", Timestamp: day.Add(10*time.Hour + time.Duration(i)*time.Minute)}
		counter.Accepted(events[i])
	}
	counter.Flush()
	land := func(e *database.Event) {
		t.Helper()
		adminExec(t, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, excluded, device_type, timestamp, _version, _deleted)
			VALUES ({id:UUID}, {s:UUID}, {sess:String}, 'pageview', '/', false, 'desktop', {ts:DateTime64(6, 'UTC')}, {v:UInt64}, 0)`,
			clickhouse.Named("id", e.ID), clickhouse.Named("s", site), clickhouse.Named("sess", e.SessionID),
			clickhouse.Named("ts", e.Timestamp.UTC()), clickhouse.Named("v", uint64(time.Now().UnixNano())))
	}
	for _, e := range events[:n-1] {
		land(e)
	}

	short := func() (missing uint64, found bool) {
		t.Helper()
		res, err := ingestch.NewDriftChecker(c.GetDB, reader, ingestch.DriftConfig{Target: ingestch.TargetEvents, Since: day}).Check(ctx)
		if err != nil {
			t.Fatalf("drift check: %v", err)
		}
		for _, dd := range res.Days {
			if !dd.Day.Equal(day) {
				continue
			}
			found = true
			if dd.Skipped != "" {
				t.Fatalf("the day was skipped (%s); want it compared", dd.Skipped)
			}
			for _, s := range dd.Short {
				if s.SiteID == site {
					return s.Accepted - s.Stored, true
				}
			}
		}
		if !found {
			t.Fatal("the day was not compared")
		}
		return 0, true
	}
	if m, _ := short(); m != 1 {
		t.Fatalf("one accepted event not landed: the check reports %d missing for the site; want 1 (it must see this site)", m)
	}
	land(events[n-1])
	if m, _ := short(); m != 0 {
		t.Fatalf("every accepted event landed: %d missing; want none", m)
	}

	if _, err := sitereset.ResetSiteData(ctx, c, site, analytics); err != nil {
		t.Fatalf("ResetSiteData: %v", err)
	}
	var left uint64
	if err := eventstoretest.Admin(t).QueryRow(ctx, `SELECT count() FROM pulse.events FINAL WHERE site_id = {s:UUID} AND _deleted = 0`,
		clickhouse.Named("s", site)).Scan(&left); err != nil || left != 0 {
		t.Fatalf("after the reset pulse.events holds %d rows of the site (%v); want 0", left, err)
	}
	if m, _ := short(); m != 0 {
		t.Fatalf("after the site reset the drift check reports %d of the site's events missing: the reset erased the rows and kept the accepted counts", m)
	}
}
