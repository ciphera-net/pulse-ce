package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PULSE-351 (pulse-backend#1087): ApplyEngagementBatch is the batched form of UpdateEventMetrics
// that the engagement buffer writes through. The property that makes buffering safe is pinned
// here against real SQL: a sequence of beacons applied one at a time with UpdateEventMetrics, and
// the same beacons merged in memory (EngagementUpdate.Merge) and written once with
// ApplyEngagementBatch, leave IDENTICAL rows — in events and in quarantined_events — and the
// batch reports exactly the ids neither table holds.

type engagementRow struct {
	duration, visible, engaged sql.NullFloat64
	scroll                     sql.NullInt64
}

func readEngagementRow(t *testing.T, c *database.Client, table, id string) engagementRow {
	t.Helper()
	var r engagementRow
	if err := c.DB().QueryRow(`SELECT duration, visible_duration, scroll_depth, engaged_duration FROM `+table+` WHERE id = $1`, id).
		Scan(&r.duration, &r.visible, &r.scroll, &r.engaged); err != nil {
		t.Fatalf("read %s %s: %v", table, id, err)
	}
	return r
}

func seedQuarantinedRow(t *testing.T, c *database.Client, siteID string, at time.Time) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO quarantined_events (id, site_id, session_id, event_name, path, browser, os, device_type,
			language, screen_resolution, timestamp, quarantined_at, detection_reason, detection_method, confidence_score)
		VALUES ($1, $2, 'q-sess', 'pageview', '/', 'Chrome', 'Windows', 'desktop', 'en-US', '1911x954', $3, $3, 'bot_ua', 'instant', 1.0)`,
		id, siteID, at); err != nil {
		t.Fatalf("seed quarantined row: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM quarantined_events WHERE id = $1`, id) })
	return id
}

func TestApplyEngagementBatchEqualsBeaconByBeacon(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	if _, err := c.DB().ExecContext(ctx, `SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create_monthly_partition: %v", err)
	}
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	now := time.Now().UTC()

	f := func(v float64) *float64 { return &v }
	i := func(v int) *int { return &v }
	// Beacon sequences per row, deliberately out of order: a late smaller beacon, beacons that
	// omit measures, one that is the only one to report a measure.
	sequences := [][]database.EngagementUpdate{
		{{Duration: 10, VisibleDuration: f(5), ScrollDepth: i(50), EngagedDuration: f(4)}, {Duration: 3, VisibleDuration: f(2), ScrollDepth: i(10)}},
		{{Duration: 2}, {Duration: 8, ScrollDepth: i(30)}, {Duration: 6, EngagedDuration: f(5.5)}},
		{{Duration: 1.5}},
		{{Duration: 40, VisibleDuration: f(40)}, {Duration: 41, VisibleDuration: f(39), EngagedDuration: f(0)}},
	}

	type pair struct{ ref, got, table string }
	var pairs []pair
	var batch []database.EngagementUpdate
	for n, seq := range sequences {
		table := "events"
		var ref, got string
		if n == 3 { // one pair lives in quarantined_events: the batch must fall back to it
			table = "quarantined_events"
			ref, got = seedQuarantinedRow(t, c, site.ID, now), seedQuarantinedRow(t, c, site.ID, now)
		} else {
			ref, got = seedEventRow(t, c, site.ID, fmt.Sprintf("eb-ref-%d", n), now), seedEventRow(t, c, site.ID, fmt.Sprintf("eb-got-%d", n), now)
		}
		for _, b := range seq {
			if err := c.UpdateEventMetrics(ctx, ref, b.Duration, b.VisibleDuration, b.ScrollDepth, b.EngagedDuration); err != nil {
				t.Fatalf("UpdateEventMetrics: %v", err)
			}
		}
		merged := seq[0]
		for _, b := range seq[1:] {
			merged.Merge(b)
		}
		merged.EventID = got
		if n == 0 {
			merged.EventID = strings.ToUpper(got) // a client may send an upper-case id
		}
		batch = append(batch, merged)
		pairs = append(pairs, pair{ref, got, table})
	}
	absent := uuid.New().String()
	batch = append(batch, database.EngagementUpdate{EventID: absent, Duration: 9})

	applied, quarantined, missing, err := c.ApplyEngagementBatch(ctx, batch)
	if err != nil {
		t.Fatalf("ApplyEngagementBatch: %v", err)
	}
	if applied != 3 || quarantined != 1 || len(missing) != 1 || missing[0] != absent {
		t.Fatalf("applied=%d quarantined=%d missing=%v, want 3 1 [%s]", applied, quarantined, missing, absent)
	}
	for _, p := range pairs {
		ref, got := readEngagementRow(t, c, p.table, p.ref), readEngagementRow(t, c, p.table, p.got)
		if ref != got {
			t.Errorf("%s: beacon-by-beacon row %+v, batched row %+v", p.table, ref, got)
		}
	}

	// Re-applying the same batch (a retry after an error the caller could not see succeed)
	// changes nothing.
	if _, _, _, err := c.ApplyEngagementBatch(ctx, batch); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	for _, p := range pairs {
		ref, got := readEngagementRow(t, c, p.table, p.ref), readEngagementRow(t, c, p.table, p.got)
		if ref != got {
			t.Errorf("%s after re-apply: beacon-by-beacon row %+v, batched row %+v", p.table, ref, got)
		}
	}
}

// TestApplyEngagementBatchTouchedReturnsEveryUpdatedRow (Phase 4 step 4): the dual write keys each
// engagement row on what Postgres' UPDATE … RETURNING says — the row's own site_id and timestamp,
// to the microsecond — so the touched set must be exactly the rows the UPDATE changed: one per row
// (an id two rows share yields two, each with its own timestamp), the quarantined row marked as
// such, the update each received, and nothing for an id no row has. The rows are committed: their
// values are already in Postgres when the call returns.
func TestApplyEngagementBatchTouchedReturnsEveryUpdatedRow(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	if _, err := c.DB().ExecContext(ctx, `SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create_monthly_partition: %v", err)
	}
	if _, err := c.DB().ExecContext(ctx, `SELECT create_monthly_partition(-1)`); err != nil {
		t.Fatalf("create_monthly_partition: %v", err)
	}
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	shared := database.NewEventID()
	t1, t2 := now.Add(123457*time.Microsecond), now.Add(5*time.Minute+999999*time.Microsecond)
	for _, ts := range []time.Time{t1, t2} {
		if err := c.CreateEvent(ctx, &database.Event{ID: shared, SiteID: site.ID, SessionID: "tb", EventName: "pageview",
			Path: "/", DeviceType: "desktop", Timestamp: ts, CreatedAt: ts}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, shared) })
	q := seedQuarantinedRow(t, c, site.ID, now)
	f := func(v float64) *float64 { return &v }
	batch := []database.EngagementUpdate{
		{EventID: shared, Duration: 12, VisibleDuration: f(11)},
		{EventID: q, Duration: 3},
		{EventID: uuid.New().String(), Duration: 1},
	}
	applied, quarantined, missing, touched, err := c.ApplyEngagementBatchTouched(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	if applied != 1 || quarantined != 1 || len(missing) != 1 || len(touched) != 3 {
		t.Fatalf("applied=%d quarantined=%d missing=%v touched=%d, want 1 1 [1 id] 3", applied, quarantined, missing, len(touched))
	}
	seen := map[string]database.EngagementTouch{}
	for _, tc := range touched {
		if tc.SiteID != site.ID {
			t.Fatalf("touched row of site %s, want %s", tc.SiteID, site.ID)
		}
		seen[tc.EventID+"@"+tc.Timestamp.Format(time.RFC3339Nano)] = tc
	}
	for _, ts := range []time.Time{t1, t2} {
		tc, ok := seen[shared+"@"+ts.UTC().Format(time.RFC3339Nano)]
		if !ok {
			t.Fatalf("the row of %s at %s was not reported (got %v)", shared, ts, seen)
		}
		if tc.Quarantined || tc.Update.Duration != 12 || tc.Update.VisibleDuration == nil || *tc.Update.VisibleDuration != 11 {
			t.Fatalf("shared row reported as %+v", tc)
		}
	}
	var qt database.EngagementTouch
	for _, tc := range touched {
		if tc.EventID == q {
			qt = tc
		}
	}
	if !qt.Quarantined || qt.Update.Duration != 3 || !qt.Timestamp.Equal(now) {
		t.Fatalf("quarantined row reported as %+v", qt)
	}
	var d float64
	if err := c.DB().QueryRow(`SELECT min(duration) FROM events WHERE id = $1`, shared).Scan(&d); err != nil || d != 12 {
		t.Fatalf("the UPDATE did not commit before the touched rows were returned: %v %v", d, err)
	}
}
