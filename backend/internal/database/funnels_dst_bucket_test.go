package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A DST fall-back local day is 25 wall-clock hours, and the funnel trends day
// bucket must cover ALL of it. The bucket-start advance was always
// calendar-aware (AddDate), but the bucket END used an absolute
// `start + 24h - 1s` — so the 25th hour of a fall-back day fell into NO
// bucket (the next bucket starts at the real next local midnight) and any
// entrant in that hour silently vanished from the trend.
//
// The fixture uses the NEXT European fall-back date (25-10-2026,
// Europe/Brussels: 03:00 CEST -> 02:00 CET), which is why the partition
// helper is asked for months ahead of now rather than behind.
//
// MUTATION CHECK: restore `bucketStart.Add(24*time.Hour - time.Second)` and
// the 25th-hour entrant disappears — this goes red.
func TestFunnelConversionDSTFallBackDayBucketCoversAll25Hours(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ctx := context.Background()

	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}
	dayStart := time.Date(2026, 10, 25, 0, 0, 0, 0, brussels)
	if got := dayStart.AddDate(0, 0, 1).Sub(dayStart); got != 25*time.Hour {
		t.Fatalf("fixture self-check: 25-10-2026 in Brussels must be a 25h day, got %s", got)
	}
	// Partitions for the fixture's month (relative to the test clock).
	now := time.Now().UTC()
	monthsAhead := (2026-now.Year())*12 + int(time.October-now.Month())
	for _, m := range []int{monthsAhead, monthsAhead + 1} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", m, err)
		}
	}

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "dst-bucket", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// The entrant lands in the 25th wall-clock hour of the fall-back day:
	// 23:30 local == dayStart + 24h30m absolute.
	insertFunnelPageview(t, c, site.ID, "dst-late", "/", "desktop", dayStart.Add(24*time.Hour+30*time.Minute))
	insertFunnelPageview(t, c, site.ID, "dst-late", "/pricing", "desktop", dayStart.Add(24*time.Hour+35*time.Minute))

	// `to` sits inside the 25th hour (23:45 local), past the entrant but
	// before the next local midnight, so the loop builds exactly one bucket
	// and the range clamp does not hide the defect being pinned.
	trends, err := c.GetFunnelTrends(ctx, funnel.ID, site.ID, dayStart, dayStart.Add(24*time.Hour+45*time.Minute), "day", database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel trends: %v", err)
	}
	if len(trends.Entered) != 1 {
		t.Fatalf("expected exactly one day bucket, got %d (%v)", len(trends.Entered), trends.Dates)
	}
	if got := trends.Entered[0]; got != 1 {
		t.Errorf("25th-hour entrant: got %d, want 1 — the day bucket must be calendar-aware, not start+24h", got)
	}
	if len(trends.Completed) != 1 || trends.Completed[0] != 1 {
		t.Errorf("25th-hour completion: got %v, want [1], in the same bucket as its entry", trends.Completed)
	}
}
