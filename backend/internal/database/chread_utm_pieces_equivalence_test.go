package database_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The UTM breakdown read in pieces (chdash.Client.GetUTMDimensionCH over DASHBOARD_CH_MAX_ROWS in one read; 20-11-2026,
// the campaign breakdowns over a month for connected assistants, the public API and the export): pieces of whole
// site-local days, each under the cap, merged. It must answer exactly what one read answers. The fixture is
// TestCHUTMDimensionEquivalence's: the SAME visitor tagged on the 24th and on the 25th (two pieces here) must count as
// ONE visitor, an orphan custom event is attributed to its sentinel visit, and each dimension's population is gated
// on its own column. Day one holds four rows and day two two, so a cap of 4 refuses the range in one read (six rows)
// and admits each day: an answer at all proves the pieces ran, and a cap of 3 (day one alone over it) keeps the
// guard's refusal.
//
// MUTATIONS: sum per-piece visitor counts instead of merging their states ("email" counts the returning visitor
// twice); drop the per-piece setup drop (the second piece's stage tables already exist: an error); drop the pieces
// path (the cap-4 read is ErrTooManyRows).
func TestCHUTMDimensionInPiecesEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	day1, day2 := utmFixture(t, c, siteID)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	start := day1
	end := day2.AddDate(0, 0, 1).Add(-time.Microsecond)
	one := chClient(t)
	pieces := chClientMaxRows(t, 4)

	for _, dim := range []string{"utm_medium", "utm_source", "utm_campaign"} {
		want := utmDimensionCH(t, one, siteID, dim, start, end, 10)
		got := utmDimensionCH(t, pieces, siteID, dim, start, end, 10)
		assertUTMStatsEqual(t, dim+": one read against pieces", want, got)
	}

	// The returning visitor across the two pieces is one visitor, as in one read.
	byValue := map[string]*database.UTMStat{}
	for _, s := range utmDimensionCH(t, pieces, siteID, "utm_medium", start, end, 10) {
		byValue[s.Value] = s
	}
	if s := byValue["email"]; s == nil || s.Visitors != 2 || s.Pageviews != 3 {
		t.Fatalf("in pieces: utm_medium=email must be 2 visitors and 3 qualifying events, got %+v", s)
	}

	// A day over the cap on its own cannot be read under it: the guard's refusal stays.
	tooSmall := chClientMaxRows(t, 3)
	in := database.TodaySinglePassInput{SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc, SeriesEnd: end, Limit: 10, CountryLimit: 250, GoalsLimit: 100}
	if _, err := tooSmall.GetUTMDimensionCH(context.Background(), in, "utm_medium", time.Now(), 2*time.Second, "", nil, nil, 10); !errors.Is(err, chdash.ErrTooManyRows) {
		t.Fatalf("a cap under one day's rows: err = %v, want ErrTooManyRows", err)
	}
}

// chClientMaxRows is chClient with DASHBOARD_CH_MAX_ROWS set: the row guard on, at n rows.
func chClientMaxRows(t *testing.T, n int) *chdash.Client {
	t.Helper()
	c, err := chdash.NewClient(context.Background(), chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr(t)},
		Database:        "default",
		Username:        os.Getenv("CLICKHOUSE_USERNAME"),
		Password:        os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns:    4,
		MaxIdleConns:    4,
		ConnMaxLifetime: time.Minute,
		DialTimeout:     5 * time.Second,
		MaxRows:         n,
	})
	if err != nil {
		t.Fatalf("chClientMaxRows: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
