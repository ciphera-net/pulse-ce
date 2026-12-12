package database_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// These tests pin the F10 fix: GetTimeSeriesStats buckets on
// DATE_TRUNC(..., timestamp AT TIME ZONE tz) — a `timestamp WITHOUT time zone`
// holding the site's WALL CLOCK — which the driver scanned as UTC and JSON then
// stamped `Z`. The wire said `2026-08-12T03:00:00Z` for an event that actually
// happened at 01:02 UTC (03:02 Brussels): the instant on the wire was a lie by
// the site's UTC offset, and any consumer that honoured the Z (a chart library,
// the CLI, a warehouse loader) was shifted by the VIEWER's offset on top.
//
// After the fix the bucket is rebound into the site's zone before it leaves the
// database layer: the wall-clock fields are unchanged (03:00), the instant is
// true (01:00 UTC), and the JSON carries the site's real offset (+02:00).
//
// The end-to-end assertion uses a FIXED past date (August = CEST, +02:00) so DST
// cannot move the expectation, and a NEGATIVE-offset zone case (America/New_York)
// because a bug of this shape can cancel out under a positive offset test alone.
//
// MUTATION CHECK: drop the rebind (return the scanned value unchanged) and every
// assertion on Location/instant/JSON offset here goes red.
func TestTimeSeriesBucketsCarrySiteOffset(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	// A fixed instant: 2026-08-12 01:02:47 UTC = 03:02:47 Europe/Brussels (CEST).
	eventUTC := time.Date(2026, 8, 12, 1, 2, 47, 0, time.UTC)
	_, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4)`,
		uuid.New().String(), site.ID, uuid.New().String()[:32], eventUTC)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	brussels, _ := time.LoadLocation("Europe/Brussels")

	start := time.Date(2026, 8, 12, 0, 0, 0, 0, brussels)
	end := time.Date(2026, 8, 12, 23, 59, 59, 999999000, brussels)

	stats, err := db.GetTimeSeriesStats(context.Background(), site.ID, start, end, "hour", nil, "Europe/Brussels")
	if err != nil {
		t.Fatalf("GetTimeSeriesStats(hour): %v", err)
	}

	var bucket *time.Time
	for _, s := range stats {
		if s.Pageviews > 0 {
			d := s.Date
			bucket = &d
		}
	}
	if bucket == nil {
		t.Fatalf("no non-empty hour bucket returned")
	}

	// Wall clock: the site's own reading of the hour.
	if got := bucket.Format("15:04"); got != "03:00" {
		t.Errorf("bucket wall clock = %s, want 03:00 (Brussels)", got)
	}
	// Instant: converting to UTC must give the TRUE hour, not the wall clock re-labelled.
	if got := bucket.UTC().Format("15:04"); got != "01:00" {
		t.Errorf("bucket instant in UTC = %s, want 01:00 — the wire value is off by the site's offset", got)
	}
	// Wire format: JSON must carry the site's real offset, never a bare Z.
	raw, _ := json.Marshal(bucket)
	if !strings.Contains(string(raw), "+02:00") {
		t.Errorf("JSON encoding %s does not carry the site's +02:00 offset", raw)
	}
}

// TestTimeSeriesDayBucketsAreSiteLocalMidnight covers the day interval and the
// negative-offset zone: an event late in the UTC evening belongs to the SAME day
// in Brussels but the PREVIOUS day in New York, and the day bucket must be the
// site-local midnight as a true instant.
func TestTimeSeriesDayBucketsAreSiteLocalMidnight(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	// 2026-08-12 01:02:47 UTC = Aug 11, 21:02 in New York (EDT, -04:00).
	eventUTC := time.Date(2026, 8, 12, 1, 2, 47, 0, time.UTC)
	_, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4)`,
		uuid.New().String(), site.ID, uuid.New().String()[:32], eventUTC)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// No dashboard_daily row confirms 2026-08-11, so the UNFILTERED day path computes it live
	// from the event above (since D2, PULSE-236; it used to read daily_stats).

	ny, _ := time.LoadLocation("America/New_York")
	start := time.Date(2026, 8, 10, 0, 0, 0, 0, ny)
	end := time.Date(2026, 8, 12, 23, 59, 59, 999999000, ny)

	assertDayBuckets := func(label string, filters []database.DimensionFilter) {
		t.Helper()
		stats, err := db.GetTimeSeriesStats(context.Background(), site.ID, start, end, "day", filters, "America/New_York")
		if err != nil {
			t.Fatalf("GetTimeSeriesStats(day, %s): %v", label, err)
		}
		found := false
		for _, s := range stats {
			if s.Pageviews == 0 {
				continue
			}
			found = true
			// The event belongs to the site's Aug 11, not the UTC Aug 12.
			if got := s.Date.Format("2006-01-02"); got != "2026-08-11" {
				t.Errorf("%s: day bucket = %s, want 2026-08-11 (the New York day containing the event)", label, got)
			}
			// The bucket instant must be New York midnight, not a Z-labelled wall clock.
			if got := s.Date.UTC().Format("2006-01-02T15:04"); got != "2026-08-11T04:00" {
				t.Errorf("%s: day bucket instant = %sZ, want 2026-08-11T04:00Z (midnight EDT)", label, got)
			}
			raw, _ := json.Marshal(s.Date)
			if !strings.Contains(string(raw), "-04:00") {
				t.Errorf("%s: JSON encoding %s does not carry the site's -04:00 offset", label, raw)
			}
		}
		if !found {
			t.Fatalf("%s: no non-empty day bucket returned", label)
		}
	}

	// Unfiltered: the day path, computed live (no confirmed dashboard_daily row).
	assertDayBuckets("unfiltered", nil)
	// Filtered: served from raw events — the same bucket contract must hold.
	assertDayBuckets("filtered", []database.DimensionFilter{
		{Dimension: "device", Operator: "is", Values: []string{"desktop"}},
	})
}
