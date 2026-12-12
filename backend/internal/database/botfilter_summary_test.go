package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The Settings page's counts by rule, Postgres half (internal/api/bot_filter_summary.go): each window counted on its
// own, one site only, and only what the bot filter or the previous filter still keeps out.
func TestBotFilterSummaryCountsPerWindow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensureQuarantinePartitions(t, db)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")
	other := seedSite(t, db, "UTC")
	end := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	starts := []time.Time{end.Add(-24 * time.Hour), end.Add(-7 * 24 * time.Hour)}

	// Arrival: the bot filter's reasons per window (migration 278); the previous filter's reason and every other drop
	// reason are not the bot filter's, and neither is another site's.
	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: end.Add(-2 * time.Hour), Reason: "bot_known_bot", Drops: 5},
		{SiteID: site, Host: siteHost(site), BucketHour: end.Add(-3 * 24 * time.Hour), Reason: "bot_known_bot", Drops: 7},
		{SiteID: site, Host: siteHost(site), BucketHour: end.Add(-2 * time.Hour), Reason: "bot_datacenter", Drops: 2},
		{SiteID: site, Host: siteHost(site), BucketHour: end.Add(-8 * 24 * time.Hour), Reason: "bot_datacenter", Drops: 100},
		{SiteID: site, Host: siteHost(site), BucketHour: end.Add(-2 * time.Hour), Reason: "quarantined", Drops: 9},
		{SiteID: site, Host: siteHost(site), BucketHour: end.Add(-2 * time.Hour), Reason: "session_dedup", Drops: 4},
		{SiteID: other, Host: siteHost(other), BucketHour: end.Add(-2 * time.Hour), Reason: "bot_known_bot", Drops: 50},
	}); err != nil {
		t.Fatal(err)
	}
	turned, err := db.BotFilterTurnedAway(ctx, site, starts, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(turned) != 2 || fmt.Sprint(turned["bot_known_bot"]) != "[5 12]" || fmt.Sprint(turned["bot_datacenter"]) != "[2 2]" {
		t.Errorf("turned away: got %v, want bot_known_bot [5 12] and bot_datacenter [2 2] only", turned)
	}

	// The previous filter's page views: not restored, page views only, this site, inside the window.
	quarantine := func(siteID, event string, at time.Time, restored bool) {
		t.Helper()
		var restoredAt any
		if restored {
			restoredAt = at.Add(time.Minute)
		}
		mustExecT(t, db, `
			INSERT INTO quarantined_events (id, site_id, session_id, event_name, path, browser, os, device_type,
				language, screen_resolution, timestamp, quarantined_at, detection_reason, detection_method, confidence_score,
				restored_at)
			VALUES ($1, $2, $3, $4, '/q', 'Chrome', 'Windows', 'desktop', 'en-US', '1111x777', $5, $5,
				'known_bot', 'instant', 1, $6)`, uuid.New().String(), siteID, uuid.New().String(), event, at, restoredAt)
	}
	quarantine(site, "pageview", end.Add(-2*time.Hour), false)       // both windows
	quarantine(site, "pageview", end.Add(-3*24*time.Hour), false)    // 7 days only
	quarantine(site, "pageview", end.Add(-8*24*time.Hour), false)    // before both
	quarantine(site, "pageview", end.Add(time.Minute), false)        // after the end
	quarantine(site, "outbound_click", end.Add(-2*time.Hour), false) // not a page view
	quarantine(site, "pageview", end.Add(-2*time.Hour), true)        // given back
	quarantine(other, "pageview", end.Add(-2*time.Hour), false)      // another site
	earlier, err := db.BotFilterEarlierPageviews(ctx, site, starts, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(earlier) != 2 || earlier[0] != 1 || earlier[1] != 2 {
		t.Errorf("earlier page views: got %v, want [1 2]", earlier)
	}

	// No windows asked, nothing read.
	if got, err := db.BotFilterEarlierPageviews(ctx, site, nil, end); err != nil || len(got) != 0 {
		t.Errorf("no windows: got %v, %v", got, err)
	}
}
