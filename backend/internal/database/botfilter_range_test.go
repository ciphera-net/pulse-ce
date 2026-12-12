package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The Bots widget's Postgres half (internal/api/bot_filter_range.go): page views turned away, cut into the site's own
// days or hours in Postgres, one site only, the bot filter's reasons only.
func TestBotFilterRangeCountsTurnedAwayByLocalBucket(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "Europe/Brussels")
	other := seedSite(t, db, "Europe/Brussels")
	loc, _ := time.LoadLocation("Europe/Brussels")
	day := time.Date(2026, 11, 28, 0, 0, 0, 0, loc) // UTC+1: 28-11 00:00 local is 27-11 23:00 UTC
	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: day.Add(-time.Hour), Reason: "bot_known_bot", Drops: 50},     // 27-11 local: outside
		{SiteID: site, Host: siteHost(site), BucketHour: day, Reason: "bot_known_bot", Drops: 5},                      // 28-11 00h local
		{SiteID: site, Host: siteHost(site), BucketHour: day.Add(23 * time.Hour), Reason: "bot_known_bot", Drops: 7},  // 28-11 23h local
		{SiteID: site, Host: siteHost(site), BucketHour: day.Add(24 * time.Hour), Reason: "bot_datacenter", Drops: 2}, // 29-11 00h local
		{SiteID: site, Host: siteHost(site), BucketHour: day.Add(time.Hour), Reason: "session_dedup", Drops: 9},       // not the bot filter's
		{SiteID: other, Host: siteHost(other), BucketHour: day, Reason: "bot_known_bot", Drops: 40},                   // another site
	}); err != nil {
		t.Fatal(err)
	}
	got, err := db.BotFilterTurnedAwayDays(ctx, site, "Europe/Brussels", day, day.AddDate(0, 0, 2), false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"bot_known_bot|2026-11-28": 12, "bot_datacenter|2026-11-29": 2}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %v", got, want)
	}
	for _, r := range got {
		if want[r.Reason+"|"+r.Bucket] != r.PageViews {
			t.Errorf("%s on %s: %d", r.Reason, r.Bucket, r.PageViews)
		}
	}
	hours, err := db.BotFilterTurnedAwayDays(ctx, site, "Europe/Brussels", day, day.AddDate(0, 0, 1), true)
	if err != nil {
		t.Fatal(err)
	}
	wantHours := map[string]int64{"2026-11-28T00": 5, "2026-11-28T23": 7}
	if len(hours) != len(wantHours) {
		t.Fatalf("hours %+v, want %v", hours, wantHours)
	}
	for _, r := range hours {
		if wantHours[r.Bucket] != r.PageViews {
			t.Errorf("hour %s: %d", r.Bucket, r.PageViews)
		}
	}
	if _, err := db.BotFilterTurnedAwayDays(ctx, site, "Not/AZone", day, day.AddDate(0, 0, 1), false); err == nil {
		t.Error("an unknown time zone was read as UTC instead of refused")
	}
}
