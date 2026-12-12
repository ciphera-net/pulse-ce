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
)

// TestOpenDayStateMatchesRawBuildForToday (PULSE-349): Today's card reads are answered from the
// open day's per-day state (DAYSTATE_OPEN_DAY on), so that answer must equal the raw ClickHouse
// build of Today: the headline, the day series, the lists — and the HOUR series, which on the raw
// build ends at the current local hour (hour_grid's toStartOfHour(least(end_date, series_end)))
// and must not be zero-filled to midnight from state. Asia/Kolkata (+05:30): a whole-hour
// truncation would cut its current hour.
//
// Mutation: neutralise the lastHour bound in mergeSeriesHour, or compute it with time.Truncate
// (absolute time), and the SeriesHour comparison fails.
func TestOpenDayStateMatchesRawBuildForToday(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	loc := mustLoc(t, "Asia/Kolkata")
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	elapsed := now.Sub(today)
	if elapsed < 10*time.Minute {
		t.Skip("too close to the site's local midnight for an open-day fixture")
	}
	siteID := uuid.New().String()
	var events []rawEvent
	// Five visitors, each with ONE session_id for the day (session ids rotate at the site's midnight,
	// so a real visitor never has two on one day — the raw series counts uniqExact(session), state
	// counts visitor keys, and the two agree only on data shaped like this), several of them
	// returning for a second visit later in the day.
	for i := 0; i < 12; i++ {
		ts := today.Add(time.Duration(int64(elapsed) * int64(i+1) / 14))
		vid := fmt.Sprintf("v%d", i%5)
		events = append(events,
			rawEvent{sessionID: "s-" + vid, visitorID: vid, path: fmt.Sprintf("/p/%d", i%7),
				country: []string{"IN", "BE", "US"}[i%3], city: "City", browser: "Chrome", os: "Linux", ts: ts,
				duration: ptr(float64(10 + i))},
			rawEvent{sessionID: "s-" + vid, visitorID: vid, path: "/second",
				country: []string{"IN", "BE", "US"}[i%3], city: "City", browser: "Chrome", os: "Linux", ts: ts.Add(time.Minute)},
		)
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9500)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
		SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{today},
		Tier: daystate.Settling, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk(today): %v", err)
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, today, today.AddDate(0, 0, 1), loc, false)
	// SeriesEnd at ten past the current LOCAL hour (a pure parameter of both builds' grids): in a
	// +05:30 zone a UTC-hour truncation of it lands on the previous local :30 and would drop the
	// current hour, so the mutation below fails deterministically, not only in a half-hour's
	// first thirty minutes.
	ln := time.Now().In(loc)
	in.SeriesEnd = time.Now().Add(-(time.Duration(ln.Minute())*time.Minute + time.Duration(ln.Second())*time.Second + time.Duration(ln.Nanosecond()))).Add(10 * time.Minute)
	in.Interval = "hour"
	in.Limit = chdash.SharedBuildListLimit

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	got, err := chClient.GetSharedBuildDaystateResult(context.Background(), in, "on")
	if err != nil {
		t.Fatalf("GetSharedBuildDaystateResult (open day on): %v", err)
	}

	assertStatsEqual(t, got.Dash.Stats, raw.Stats)
	assertSeriesEqual(t, "SeriesDay", got.Dash.SeriesDay, raw.SeriesDay)
	assertSeriesEqual(t, "SeriesHour", got.Dash.SeriesHour, raw.SeriesHour)
	le := in.SeriesEnd.In(loc)
	wantHours := le.Hour() + 1
	if len(raw.SeriesHour) != wantHours {
		t.Fatalf("fixture sanity: raw SeriesHour has %d buckets, want %d (local midnight to the current hour)", len(raw.SeriesHour), wantHours)
	}
	assertIntMapEqual(t, "pages", pageSetByPath(got.Dash.TopPages), pageSetByPath(raw.TopPages))
	assertIntMapEqual(t, "countries", countryVisitorsByValue(got.Dash.Countries), countryVisitorsByValue(raw.Countries))
	if raw.Stats.Visitors != 5 || raw.Stats.Pageviews != 24 {
		t.Fatalf("fixture sanity: visitors=%d pageviews=%d, want 5 / 24", raw.Stats.Visitors, raw.Stats.Pageviews)
	}
}
