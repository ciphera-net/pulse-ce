package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// fixedWindows is a DataWindowReader answering one fixed set of windows.
type fixedWindows struct {
	w   database.SiteDataWindows
	err error
}

func (f fixedWindows) GetSiteDataWindows(_ context.Context, _ *database.Site, _ time.Time) (database.SiteDataWindows, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.w != nil {
		return f.w, nil
	}
	return database.SiteDataWindows{
		database.SurfaceDashboard: {From: "2026-03-30", Through: "2026-09-25"},
		database.SurfaceJourneys:  {From: "2026-03-30", Through: "2026-09-24"},
		database.SurfaceSearch:    {From: "2026-03-01", Through: "2026-09-22"},
		database.SurfaceCDN:       {From: "2026-03-07", Through: "2026-09-25"},
		database.SurfaceUptime:    nil,
	}, nil
}

func scopedTestSite() *database.Site {
	org := "00000000-0000-0000-0000-0000000000aa"
	return &database.Site{ID: "11111111-1111-1111-1111-111111111111", OrganizationID: &org, Timezone: "Europe/Brussels", DataRetentionMonths: 36}
}

func memberRangeCtx(query string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/x"+query, nil)
	return c, w
}

// TestMemberRangeAllResolvesThePagesOwnWindow: All time is the SURFACE's data window,
// in the surface's calendar — Journeys ends yesterday, the dashboard today, CDN in UTC.
//
// MUTATION CHECK: make memberRange ignore `surface` (always read SurfaceDashboard) and
// the journeys and cdn cases go red.
func TestMemberRangeAllResolvesThePagesOwnWindow(t *testing.T) {
	site := scopedTestSite()
	brussels, _ := time.LoadLocation("Europe/Brussels")
	for _, tc := range []struct {
		surface    database.Surface
		wantStart  time.Time
		wantEndDay string
		loc        *time.Location
	}{
		{database.SurfaceDashboard, time.Date(2026, 3, 30, 0, 0, 0, 0, brussels), "2026-09-25", brussels},
		{database.SurfaceJourneys, time.Date(2026, 3, 30, 0, 0, 0, 0, brussels), "2026-09-24", brussels},
		{database.SurfaceCDN, time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC), "2026-09-25", time.UTC},
	} {
		c, w := memberRangeCtx("?period=all")
		start, end, ok := memberRange(c, fixedWindows{}, site, tc.surface, "", "", PeriodAll)
		if !ok {
			t.Fatalf("%s: memberRange refused period=all (code %d)", tc.surface, w.Code)
		}
		if !start.Equal(tc.wantStart) {
			t.Errorf("%s: start = %s, want %s", tc.surface, start, tc.wantStart)
		}
		if got := end.In(tc.loc).Format("2006-01-02"); got != tc.wantEndDay {
			t.Errorf("%s: end day = %s, want %s", tc.surface, got, tc.wantEndDay)
		}
		// The last day's final microsecond — never the next midnight (see period.go).
		if end.In(tc.loc).Hour() != 23 || end.Nanosecond() != 999999000 {
			t.Errorf("%s: end = %s, want 23:59:59.999999 on the last day", tc.surface, end.In(tc.loc))
		}
	}
}

// TestMemberRangeAllIsNotCappedAtAYear is the reason All time needs the server at all:
// a window past 366 days must resolve, where the same span as explicit dates is refused.
//
// MUTATION CHECK: route period=all through parseDateRange's explicit-dates branch (with
// start/end filled from the window) and the first assertion goes red.
func TestMemberRangeAllIsNotCappedAtAYear(t *testing.T) {
	site := scopedTestSite()
	long := fixedWindows{w: database.SiteDataWindows{
		database.SurfaceDashboard: {From: "2024-01-01", Through: "2026-09-25"},
	}}
	c, w := memberRangeCtx("?period=all")
	start, end, ok := memberRange(c, long, site, database.SurfaceDashboard, "", "", PeriodAll)
	if !ok {
		t.Fatalf("period=all over ~1,000 days was refused (code %d, %s)", w.Code, w.Body.String())
	}
	loc := database.SiteLocation(site)
	if got := start.In(loc).Format("2006-01-02") + ".." + end.In(loc).Format("2006-01-02"); got != "2024-01-01..2026-09-25" {
		t.Errorf("resolved span = %s, want the whole 999-day window 2024-01-01..2026-09-25", got)
	}
	// Control: the same span as explicit dates keeps its 400.
	c, w = memberRangeCtx("")
	if _, _, ok := memberRange(c, long, site, database.SurfaceDashboard, "2024-01-01", "2026-09-25", ""); ok || w.Code != http.StatusBadRequest {
		t.Errorf("explicit dates over 366 days: ok=%v code=%d, want the 400 kept", ok, w.Code)
	}
}

// TestMemberRangeAllWithNoDataAnswersForToday: a surface with no data at all is a
// well-formed question — today, empty — never an error.
func TestMemberRangeAllWithNoDataAnswersForToday(t *testing.T) {
	site := scopedTestSite()
	c, w := memberRangeCtx("?period=all")
	start, end, ok := memberRange(c, fixedWindows{}, site, database.SurfaceUptime, "", "", PeriodAll)
	if !ok {
		t.Fatalf("no-data surface refused (code %d)", w.Code)
	}
	loc := database.SiteLocation(site)
	today := time.Now().In(loc).Format("2006-01-02")
	if start.In(loc).Format("2006-01-02") != today || end.In(loc).Format("2006-01-02") != today {
		t.Errorf("no-data All time = %s..%s, want today %s", start, end, today)
	}
}

// TestMemberRangeWindowFailureIs500: the request was well-formed, so a failed window
// read is the server's fault — never a 400, and never the database error's text.
func TestMemberRangeWindowFailureIs500(t *testing.T) {
	c, w := memberRangeCtx("?period=all")
	_, _, ok := memberRange(c, fixedWindows{err: errors.New("pq: secret internal detail")}, scopedTestSite(), database.SurfaceDashboard, "", "", PeriodAll)
	if ok || w.Code != http.StatusInternalServerError {
		t.Fatalf("window failure: ok=%v code=%d, want a 500", ok, w.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] == "" || strings.Contains(body["error"], "secret") {
		t.Errorf("window failure body leaks or is empty: %q", w.Body.String())
	}
}

// TestMemberRangeOtherPeriodsAreParseDateRange: nothing but `all` changes.
func TestMemberRangeOtherPeriodsAreParseDateRange(t *testing.T) {
	site := scopedTestSite()
	for _, p := range []string{"today", "yesterday", "7d", "30d", "month", "year"} {
		c, _ := memberRangeCtx("?period=" + p)
		gs, ge, ok := memberRange(c, fixedWindows{err: errors.New("must not be read")}, site, database.SurfaceDashboard, "", "", p)
		ws, we, err := parseDateRange("", "", site.Timezone, p)
		if !ok || err != nil || !gs.Equal(ws) || !ge.Equal(we) {
			t.Errorf("period %s: memberRange=%s..%s ok=%v, parseDateRange=%s..%s err=%v", p, gs, ge, ok, ws, we, err)
		}
	}
}

// TestDataWindowCacheKeyMovesWithWhatTheWindowDependsOn: an edit to the zone or the
// retention, an import appearing or going, or a midnight, must never be answered from the
// old entry.
func TestDataWindowCacheKeyMovesWithWhatTheWindowDependsOn(t *testing.T) {
	now := time.Date(2026, 9, 25, 21, 30, 0, 0, time.UTC) // 23:30 Brussels, 02:30 Karachi next day
	base := scopedTestSite()
	k := dataWindowCacheKey(base, now)
	// Paris and Brussels share an offset, so the local DAY is the same and only the zone
	// component can tell the two keys apart (a zone on another day would pass anyway).
	tz := *base
	tz.Timezone = "Europe/Paris"
	ret := *base
	ret.DataRetentionMonths = 6
	// An import completing (or being deleted) moves the dashboard's floor.
	imp := *base
	through := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	imp.ImportThrough = &through
	for name, other := range map[string]string{
		"timezone":  dataWindowCacheKey(&tz, now),
		"retention": dataWindowCacheKey(&ret, now),
		"import":    dataWindowCacheKey(&imp, now),
		"midnight":  dataWindowCacheKey(base, now.Add(time.Hour)),
	} {
		if other == k {
			t.Errorf("cache key unchanged by %s: %s", name, k)
		}
	}
}
