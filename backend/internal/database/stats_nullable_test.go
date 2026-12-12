package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// These tests pin the F11 fix: "nullable state over sentinel values", applied to
// the four per-session averages on Stats and DailyStat.
//
// Before this, every no-data case shipped as 0 — COALESCE(AVG(...), 0) — so a
// session whose beacon carried no duration entered the average as a hard zero.
// Measured on production (30d, ciphera.net): 130 of 314 sessions had no duration
// signal and dragged the tile to 63s where the measured answer was 107s — a 41%
// understatement presented as a measurement. A range with no sessions at all
// reported "0% bounce, 0s duration", indistinguishable from a real zero.
//
// The rules pinned here:
//   - avg_duration averages ONLY sessions with a duration signal (a beacon
//     duration, or >=2 pageviews so a gap is measurable), and is NULL when none has one.
//   - avg_scroll_depth / avg_visible_duration are NULL when no session measured them.
//   - bounce_rate is NULL only when there are no sessions (it is computable for
//     any population), never coalesced to 0.
//
// MUTATION CHECK: restore any COALESCE(..., 0) on these aggregates, or drop the
// duration-signal filter, and the corresponding case fails.

func seedStatsEvent(t *testing.T, db *database.Client, siteID, sessionID string, at time.Time, duration *int, scroll *int) {
	t.Helper()
	_, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, duration, scroll_depth)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, $5, $6)`,
		uuid.New().String(), siteID, sessionID, at, duration, scroll)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

func iptr(v int) *int { return &v }

// seedStatsEventVisitor writes a pageview carrying an explicit visitor_id
// (migration 163) so a fixture can make PEOPLE differ from SESSIONS — the
// distinction the worked-example denominators turn on. No duration or scroll:
// these rows exist to be counted, not measured.
func seedStatsEventVisitor(t *testing.T, db *database.Client, siteID, sessionID, visitorID string, at time.Time) {
	t.Helper()
	_, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
		VALUES ($1, $2, $3, $4, 'pageview', '/', 'desktop', $5)`,
		uuid.New().String(), siteID, sessionID, visitorID, at)
	if err != nil {
		t.Fatalf("insert event with visitor: %v", err)
	}
}

func TestStatsAveragesAreNullableNotZero(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	base := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	// Session A: single pageview, measured duration 100s, scroll 80.
	seedStatsEvent(t, db, site.ID, "sess-measured-aaaaaaaaaaaaaaaaaa", base, iptr(100), iptr(80))
	// Session B: single pageview, NO duration beacon, NO scroll — unmeasured.
	seedStatsEvent(t, db, site.ID, "sess-unmeasured-bbbbbbbbbbbbbbbb", base.Add(time.Minute), nil, nil)

	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	stats, err := db.GetStatsForDateRange(context.Background(), site.ID, start, end, "UTC")
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}

	if stats.Visitors != 2 || stats.Pageviews != 2 {
		t.Fatalf("visitors/pageviews = %d/%d, want 2/2", stats.Visitors, stats.Pageviews)
	}
	// The unmeasured session must be EXCLUDED from the average, not counted as 0s.
	if stats.AvgDuration == nil {
		t.Errorf("avg_duration = nil, want 100 (one measured session)")
	} else if *stats.AvgDuration < 99 || *stats.AvgDuration > 101 {
		t.Errorf("avg_duration = %v, want 100 — an unmeasured session was averaged in as a hard zero", *stats.AvgDuration)
	}
	if stats.AvgScrollDepth == nil {
		t.Errorf("avg_scroll_depth = nil, want 80 (one measured session)")
	} else if *stats.AvgScrollDepth < 79 || *stats.AvgScrollDepth > 81 {
		t.Errorf("avg_scroll_depth = %v, want 80", *stats.AvgScrollDepth)
	}
	if stats.BounceRate == nil {
		t.Errorf("bounce_rate = nil, want 100 (two single-pageview sessions — computable for any population)")
	}

	// A range with NO sessions: every average is NULL, never a fabricated zero.
	emptyStats, err := db.GetStatsForDateRange(context.Background(), site.ID, start.AddDate(0, -1, 0), end.AddDate(0, -1, 0), "UTC")
	if err != nil {
		t.Fatalf("GetStatsForDateRange(empty): %v", err)
	}
	if emptyStats.Visitors != 0 {
		t.Fatalf("empty range visitors = %d, want 0", emptyStats.Visitors)
	}
	for name, v := range map[string]*float64{
		"bounce_rate":          emptyStats.BounceRate,
		"avg_duration":         emptyStats.AvgDuration,
		"avg_scroll_depth":     emptyStats.AvgScrollDepth,
		"avg_visible_duration": emptyStats.AvgVisibleDuration,
	} {
		if v != nil {
			t.Errorf("empty range %s = %v, want nil — a no-data case shipped as a sentinel zero", name, *v)
		}
	}

	// The filtered sibling must follow the identical rules.
	fstats, err := db.GetFilteredStatsForDateRange(context.Background(), site.ID, start, end,
		[]database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"desktop"}}})
	if err != nil {
		t.Fatalf("GetFilteredStatsForDateRange: %v", err)
	}
	if fstats.AvgDuration == nil || *fstats.AvgDuration < 99 || *fstats.AvgDuration > 101 {
		t.Errorf("filtered avg_duration = %v, want 100", fstats.AvgDuration)
	}

	// A session with NO duration beacon but TWO pageviews HAS a signal (the gap).
	seedStatsEvent(t, db, site.ID, "sess-gap-cccccccccccccccccccccc", base.Add(2*time.Minute), nil, nil)
	seedStatsEvent(t, db, site.ID, "sess-gap-cccccccccccccccccccccc", base.Add(2*time.Minute+30*time.Second), nil, nil)
	gapStats, err := db.GetStatsForDateRange(context.Background(), site.ID, start, end, "UTC")
	if err != nil {
		t.Fatalf("GetStatsForDateRange(gap): %v", err)
	}
	// Sessions with a signal: measured (100s) + gap (30s) → average 65s.
	if gapStats.AvgDuration == nil {
		t.Errorf("avg_duration with gap session = nil, want 65")
	} else if *gapStats.AvgDuration < 64 || *gapStats.AvgDuration > 66 {
		t.Errorf("avg_duration with gap session = %v, want 65 ((100+30)/2, unmeasured session excluded)", *gapStats.AvgDuration)
	}
}

func TestTimeSeriesAveragesAreNullableNotZero(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// One unmeasured session on a fixed past day.
	at := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	seedStatsEvent(t, db, site.ID, "sess-unmeasured-dddddddddddddddd", at, nil, nil)

	start := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 8, 13, 23, 59, 59, 999999000, time.UTC)

	// The filtered day path reads raw events.
	stats, err := db.GetTimeSeriesStats(context.Background(), site.ID, start, end, "day",
		[]database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"desktop"}}}, "UTC")
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	for _, s := range stats {
		day := s.Date.Format("2006-01-02")
		switch {
		case s.Pageviews == 0:
			// An EMPTY bucket ships nulls, never fabricated zeros.
			if s.BounceRate != nil || s.AvgDuration != nil || s.AvgScrollDepth != nil || s.AvgVisibleDuration != nil {
				t.Errorf("empty bucket %s carries non-nil averages (%v %v %v %v), want all nil",
					day, s.BounceRate, s.AvgDuration, s.AvgScrollDepth, s.AvgVisibleDuration)
			}
		default:
			// The populated bucket's only session is unmeasured: duration/scroll
			// are nil; bounce is computable (100).
			if s.AvgDuration != nil {
				t.Errorf("bucket %s avg_duration = %v, want nil (its one session carries no duration signal)", day, *s.AvgDuration)
			}
			if s.AvgScrollDepth != nil {
				t.Errorf("bucket %s avg_scroll_depth = %v, want nil", day, *s.AvgScrollDepth)
			}
			if s.BounceRate == nil {
				t.Errorf("bucket %s bounce_rate = nil, want 100", day)
			}
		}
	}
}

// TestPageTimeLandsInItsOwnBucket pins WHERE a page's time is counted when a visit
// straddles a bucket boundary. The LAG/LEAD windows span the WHOLE query range
// while the bucket CTEs group by (bucket, session_id, visit_no), so the two rows
// of one visit can sit in different buckets.
//
// Before 04-09-2026 the gap was attributed by LAG to the LATER row — 20 seconds
// spent on a 12:00 page showed up in the 12:01 bucket, next to a page nobody had
// measured. PageTimeExpr attributes time to the page it was spent on (LEAD), so
// the 12:00 bucket carries the 20 s and the 12:01 bucket — whose only page is the
// visit's last, with no beacon — is unmeasured (nil), never a fabricated 0.
//
// The second case gives both pages an old-script beacon: the first page's 15 s
// beacon is smaller than its 20 s gap and wins; the last page keeps its own 7 s.
//
// MUTATION CHECK: swap LEAD back to LAG in PageTimeExpr, or drop the
// `(PageTimeExpr) IS NOT NULL` signal for a bucket-local COUNT(*) > 1, and one of
// the assertions below goes red.
func TestPageTimeLandsInItsOwnBucket(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)

	for _, tc := range []struct {
		name          string
		firstBeacon   *int
		lastBeacon    *int
		want1200      float64
		want1201Nil   bool
		want1201Value float64
	}{
		{"no beacons: the gap belongs to the 12:00 page, the last page is unmeasured", nil, nil, 20, true, 0},
		{"old-script beacons: min(beacon, gap) on the first page, own beacon on the last", iptr(15), iptr(7), 15, false, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := dbtesting.SeedSite(t, db, org)
			t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

			// One session, two pageviews 20s apart straddling a minute boundary.
			sess := "sess-crossbucket-eeeeeeeeeeeeeee"
			seedStatsEvent(t, db, site.ID, sess, time.Date(2026, 8, 12, 12, 0, 50, 0, time.UTC), tc.firstBeacon, nil)
			seedStatsEvent(t, db, site.ID, sess, time.Date(2026, 8, 12, 12, 1, 10, 0, time.UTC), tc.lastBeacon, nil)

			start := time.Date(2026, 8, 12, 11, 58, 0, 0, time.UTC)
			end := time.Date(2026, 8, 12, 12, 3, 0, 0, time.UTC)

			stats, err := db.GetTimeSeriesStats(context.Background(), site.ID, start, end, "minute", nil, "UTC")
			if err != nil {
				t.Fatalf("GetTimeSeriesStats(minute): %v", err)
			}

			got := map[string]*float64{}
			for _, s := range stats {
				got[s.Date.UTC().Format("15:04")] = s.AvgDuration
			}
			if _, ok := got["12:00"]; !ok {
				t.Fatalf("no 12:00 bucket in the series")
			}
			if _, ok := got["12:01"]; !ok {
				t.Fatalf("no 12:01 bucket in the series")
			}

			if got["12:00"] == nil {
				t.Errorf("12:00 bucket avg_duration = nil — the time spent on the 12:00 page was not attributed to it")
			} else if *got["12:00"] < tc.want1200-0.5 || *got["12:00"] > tc.want1200+0.5 {
				t.Errorf("12:00 bucket avg_duration = %v, want %v", *got["12:00"], tc.want1200)
			}

			if tc.want1201Nil {
				if got["12:01"] != nil {
					t.Errorf("12:01 bucket avg_duration = %v, want nil — its only page is the visit's last and carried no beacon; a number here is fabricated", *got["12:01"])
				}
			} else if got["12:01"] == nil {
				t.Errorf("12:01 bucket avg_duration = nil, want %v (the last page's own beacon)", tc.want1201Value)
			} else if *got["12:01"] < tc.want1201Value-0.5 || *got["12:01"] > tc.want1201Value+0.5 {
				t.Errorf("12:01 bucket avg_duration = %v, want %v", *got["12:01"], tc.want1201Value)
			}
		})
	}
}
