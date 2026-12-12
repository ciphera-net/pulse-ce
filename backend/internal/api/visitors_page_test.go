package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The Visitors page's API additions without a database: the summary route beside the profile's :key, the period
// before, and the two new parameters. The reads behind them are proven against ClickHouse in internal/database.

// TestVisitorsSummaryRouteBesideTheKeyRoute: /sites/:id/visitors/summary is a static segment beside the profile's
// /sites/:id/visitors/:key, registered in main's order: each request reaches its own handler, and the profile's
// nested routes are untouched. A visitor key is 32 hex characters, so "summary" is never one.
func TestVisitorsSummaryRouteBesideTheKeyRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	named := func(name string) gin.HandlerFunc {
		return func(c *gin.Context) { c.String(http.StatusOK, name+":"+c.Param("key")) }
	}
	r.GET("/sites/:id/visitors", named("list"))
	r.GET("/sites/:id/visitors/summary", named("summary"))
	r.GET("/sites/:id/visitors/:key", named("profile"))
	r.GET("/sites/:id/visitors/:key/visits", named("visits"))
	r.GET("/sites/:id/visitors/:key/visits/:visitKey/events", named("events"))

	key := strings.Repeat("ab", 16)
	for path, want := range map[string]string{
		"/sites/s/visitors":                               "list:",
		"/sites/s/visitors/summary":                       "summary:",
		"/sites/s/visitors/" + key:                        "profile:" + key,
		"/sites/s/visitors/" + key + "/visits":            "visits:" + key,
		"/sites/s/visitors/" + key + "/visits/x:1/events": "events:" + key,
		"/sites/s/visitors/summaryx":                      "profile:summaryx",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("GET %s = %d %q, want 200 %q", path, w.Code, w.Body.String(), want)
		}
	}
}

// TestVisitorPreviousRange: whole site-local days move by calendar days, as the dashboard's previousDateRange does,
// so a DST change inside a window never makes the two differ by a day; a rolling window moves by its own length.
//
// MUTATION: compute every range by duration (start minus its length) and the 30-day row across the 25-10 change lands
// an hour off a midnight.
func TestVisitorPreviousRange(t *testing.T) {
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, brussels) }

	// Last 30 days ending 20-11-2026: 22-10 to 20-11, across the clocks going back on 25-10.
	ps, pe := visitorPreviousRange(day(2026, 10, 22), endOfLocalDay(day(2026, 11, 20)), brussels)
	if !ps.Equal(day(2026, 9, 22)) || !pe.Equal(endOfLocalDay(day(2026, 10, 21))) {
		t.Errorf("30 days: previous = %s .. %s, want 22-09 00:00 .. the end of 21-10", ps.In(brussels), pe.In(brussels))
	}
	// Today: yesterday, whole.
	ps, pe = visitorPreviousRange(day(2026, 11, 20), endOfLocalDay(day(2026, 11, 20)), brussels)
	if !ps.Equal(day(2026, 11, 19)) || !pe.Equal(endOfLocalDay(day(2026, 11, 19))) {
		t.Errorf("today: previous = %s .. %s, want 19-11 whole", ps.In(brussels), pe.In(brussels))
	}
	// A rolling 24 hours: the 24 hours before it.
	now := time.Date(2026, 11, 20, 11, 30, 0, 0, time.UTC)
	ps, pe = visitorPreviousRange(now.Add(-24*time.Hour), now, brussels)
	if !pe.Equal(now.Add(-24*time.Hour).Add(-time.Microsecond)) || pe.Sub(ps) != 24*time.Hour {
		t.Errorf("24h: previous = %s .. %s, want the 24 hours ending just before the window", ps, pe)
	}
	// A start the visitor floor clamped is not a midnight: the window moves by its length.
	floor := time.Date(2026, 8, 26, 11, 17, 46, 0, time.UTC)
	ps, pe = visitorPreviousRange(floor, endOfLocalDay(day(2026, 11, 20)), brussels)
	if !pe.Before(floor) || !ps.Before(floor) {
		t.Errorf("clamped: previous = %s .. %s, want it wholly before the floor", ps, pe)
	}
}

// TestVisitorParamsRefuseUnknownValues: only= takes the three tabs, include= the one part each endpoint answers;
// anything else is a 400, and absent is the old request.
func TestVisitorParamsRefuseUnknownValues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := func(query string) (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/x?"+query, nil)
		return c, w
	}
	for query, want := range map[string]database.VisitorOnly{"": "", "only=converted": database.VisitorOnlyConverted, "only=went_on": database.VisitorOnlyWentOn, "only=one_page": database.VisitorOnlyOnePage} {
		c, w := ctx(query)
		if got, ok := parseVisitorOnly(c); !ok || got != want || w.Code != http.StatusOK {
			t.Errorf("%q: only = %q (%v, %d), want %q", query, got, ok, w.Code, want)
		}
	}
	for _, query := range []string{"only=all", "only=Converted", "only=converted,went_on"} {
		c, w := ctx(query)
		if _, ok := parseVisitorOnly(c); ok || w.Code != http.StatusBadRequest {
			t.Errorf("%q: ok %v, status %d, want a 400", query, ok, w.Code)
		}
	}
	for query, want := range map[string]bool{"": false, "include=day": true, "include=day,day": true} {
		c, w := ctx(query)
		if got, ok := parseVisitorsInclude(c, visitorsIncludeDay); !ok || got != want || w.Code != http.StatusOK {
			t.Errorf("%q: include day = %v (%v, %d), want %v", query, got, ok, w.Code, want)
		}
	}
	for _, query := range []string{"include=campaign", "include=day,hours", "include=bogus"} {
		c, w := ctx(query)
		if _, ok := parseVisitorsInclude(c, visitorsIncludeDay); ok || w.Code != http.StatusBadRequest {
			t.Errorf("%q on the list: ok %v, status %d, want a 400", query, ok, w.Code)
		}
	}
}
