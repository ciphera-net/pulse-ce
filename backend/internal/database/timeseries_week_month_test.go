package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestTimeSeriesWeekAndMonthBucketsPastAYear is the proof "All time" survives a site
// holding more than a year: a 420-day range the day interval refuses (366-day cap)
// answers in Monday-anchored weeks and first-of-month months, zero-filled, with every
// seeded pageview counted once and a returning visitor counted once per bucket.
//
// MUTATION CHECKS (each red here):
//   - count visitors as COUNT(DISTINCT session_id): the two-session visitor is 2;
//   - drop the generate_series zero-fill (select from bucket_stats alone): the bucket
//     count collapses to the four buckets holding data;
//   - bucket by DATE_TRUNC('day'): the dates stop being Mondays / first-of-month.
func TestTimeSeriesWeekAndMonthBucketsPastAYear(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, c, 15)
	ctx := context.Background()
	site := windowSite(t, c, "UTC", 36)

	now := time.Now().UTC()
	start := now.AddDate(0, 0, -420)
	if err := database.ValidateIntervalSpan("day", start, now); err == nil {
		t.Fatalf("control: a 420-day day-interval range must be refused, or this test proves nothing")
	}

	// One visitor, two sessions on two days of the SAME week (a Monday and its Wednesday,
	// ~200 days back); plus lone pageviews ~400 days back and yesterday.
	monday := now.AddDate(0, 0, -200)
	for monday.Weekday() != time.Monday {
		monday = monday.AddDate(0, 0, -1)
	}
	// The two days must share a MONTH too, or the month assertion below reads one of them in
	// the next month's bucket: a Monday in a month's last two days put the Wednesday in the
	// next month, which failed this test on every run for a week each month (16-22 October
	// 2026: Monday 30 March, Wednesday 1 April). A week earlier always fits.
	if monday.AddDate(0, 0, 2).Month() != monday.Month() {
		monday = monday.AddDate(0, 0, -7)
	}
	monday = time.Date(monday.Year(), monday.Month(), monday.Day(), 10, 0, 0, 0, time.UTC)
	visitor := uuid.New().String()[:32]
	for _, at := range []time.Time{monday, monday.AddDate(0, 0, 2)} {
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, excluded)
			VALUES ($1, $2, $3, $4, 'pageview', '/', 'desktop', $5, false)`,
			uuid.New().String(), site.ID, uuid.New().String()[:32], visitor, at); err != nil {
			t.Fatalf("insert visitor event: %v", err)
		}
	}
	insertEvent(t, c, site.ID, now.AddDate(0, 0, -400), "pageview", false)
	insertEvent(t, c, site.ID, now.AddDate(0, 0, -1), "pageview", false)

	for _, iv := range []string{"week", "month"} {
		if got := database.IntervalForSpan("day", start, now); got != "week" {
			t.Fatalf("IntervalForSpan(day, 420d) = %q, want week", got)
		}
		stats, err := c.GetTimeSeriesStats(ctx, site.ID, start, now, iv, nil, "UTC")
		if err != nil {
			t.Fatalf("%s: GetTimeSeriesStats: %v", iv, err)
		}
		// Expected bucket count: every week/month from the one containing `start` to the
		// one containing now, inclusive.
		want := 0
		for b := truncate(start, iv); !b.After(now); b = next(b, iv) {
			want++
		}
		if len(stats) != want {
			t.Fatalf("%s: %d buckets, want %d (zero-filled across the whole range)", iv, len(stats), want)
		}
		total := 0
		for _, s := range stats {
			total += s.Pageviews
			d := s.Date.UTC()
			if iv == "week" && d.Weekday() != time.Monday {
				t.Errorf("week bucket %s is not a Monday", d.Format("2006-01-02"))
			}
			if iv == "month" && d.Day() != 1 {
				t.Errorf("month bucket %s is not the 1st", d.Format("2006-01-02"))
			}
			if !d.Equal(truncate(d, iv)) {
				t.Errorf("%s bucket %s is not at its bucket's start", iv, s.Date)
			}
		}
		if total != 4 {
			t.Errorf("%s: %d pageviews across the buckets, want the 4 seeded", iv, total)
		}
		for _, s := range stats {
			if s.Date.UTC().Equal(truncate(monday, iv)) {
				if s.Pageviews < 2 {
					t.Errorf("%s: the visitor's bucket holds %d pageviews, want ≥2", iv, s.Pageviews)
				}
				if iv == "week" && s.Visitors != 1 {
					t.Errorf("week: the returning visitor counted %d times in one week, want 1", s.Visitors)
				}
			}
		}
	}
}

func truncate(t time.Time, iv string) time.Time {
	t = t.UTC()
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	if iv == "month" {
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	for d.Weekday() != time.Monday {
		d = d.AddDate(0, 0, -1)
	}
	return d
}

func next(t time.Time, iv string) time.Time {
	if iv == "month" {
		return t.AddDate(0, 1, 0)
	}
	return t.AddDate(0, 0, 7)
}
