package daystate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestSharedBuildDaystateMatchesRawBuildOverFortyDays (PULSE-346): card reads over
// DASHBOARD_CH_MAX_RANGE (745 h) are now answered by the shared build from per-day state alone, so
// that answer must equal the raw ClickHouse build (itself proven equal to the Postgres leaf
// elsewhere) over a range longer than the cap: forty America/New_York days crossing the
// 2026-03-08 DST change, a visitor returning across weeks (visitors are not additive), the
// headline, both series grains and the lists.
//
// Mutation: in MergeSeriesDaySQL or the shared build, drop one day of the pin (e.g. pass
// days[1:]) and the headline and series comparisons fail.
func TestSharedBuildDaystateMatchesRawBuildOverFortyDays(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "America/New_York")
	start := time.Date(2026, 2, 20, 0, 0, 0, 0, loc)
	days := make([]time.Time, 40)
	for i := range days {
		days[i] = start.AddDate(0, 0, i)
	}
	end := days[39].AddDate(0, 0, 1)

	var events []rawEvent
	for i, d := range days {
		for s := 0; s < 3; s++ {
			vid := fmt.Sprintf("v-%d-%d", i, s)
			if s == 0 && i%7 == 0 {
				vid = "weekly-returner"
			}
			events = append(events, rawEvent{sessionID: fmt.Sprintf("s-%d-%d", i, s), visitorID: vid,
				path: fmt.Sprintf("/p/%d", (i+s)%11), referrer: fmt.Sprintf("r%d.example", s), country: "US", city: "New York",
				browser: "Chrome", os: "Linux", ts: d.Add(time.Duration(2+s*7) * time.Hour), duration: ptr(float64(20 + s))})
		}
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9400)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range days {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, start, end, loc, false)
	in.Limit = chdash.SharedBuildListLimit
	if in.EndDate.Sub(in.StartDate) <= 745*time.Hour {
		t.Fatalf("fixture sanity: range %s is not over the 745 h cap", in.EndDate.Sub(in.StartDate))
	}

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	got, err := chClient.GetSharedBuildDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetSharedBuildDaystate: %v", err)
	}

	assertStatsEqual(t, got.Stats, raw.Stats)
	if raw.Stats.Visitors >= raw.Stats.Pageviews || raw.Stats.Visitors != 40*3-5 {
		t.Fatalf("fixture sanity: visitors=%d pageviews=%d, want the weekly returner counted once (%d)", raw.Stats.Visitors, raw.Stats.Pageviews, 40*3-5)
	}
	assertSeriesEqual(t, "SeriesDay", got.SeriesDay, raw.SeriesDay)
	assertSeriesEqual(t, "SeriesHour", got.SeriesHour, raw.SeriesHour)
	if len(raw.SeriesDay) != 40 {
		t.Fatalf("fixture sanity: %d day rows, want 40", len(raw.SeriesDay))
	}
	if want := 40*24 - 1; len(raw.SeriesHour) != want {
		t.Fatalf("fixture sanity: %d hour rows, want %d (the spring-forward day has 23 hours)", len(raw.SeriesHour), want)
	}
	assertIntMapEqual(t, "pages", pageSetByPath(got.TopPages), pageSetByPath(raw.TopPages))
	refs := func(rows []*database.TopReferrer) map[string]int {
		m := map[string]int{}
		for _, r := range rows {
			m[r.Referrer] = r.Visitors
		}
		return m
	}
	assertIntMapEqual(t, "referrers", refs(got.TopReferrers), refs(raw.TopReferrers))
}
