package database_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestCHDashboardRowGuardIsFilterAware is PULSE-297's proof. A filtered build is measured against
// every row of the sessions its filter admits (chdash's estimateFilteredRowCountQueryFmt) — what
// its window-function stages actually read — not the range's unfiltered row count.
//
// Fixture (one day, 30 rows): 8 sessions with two /a pageviews each (16 rows); one session that
// views /b then /c (2 rows); one session that views /d once and /e eleven times (12 rows). Cap 10.
//   - unfiltered: 30 > 10 → refused (unchanged);
//   - page is /b: its session holds 2 rows → built, and the filtered numbers are the /b row alone;
//   - page is /a: its sessions hold 16 rows → refused before ch_marks;
//   - page is /d: ONE admitted row, but its session holds 12 rows, all of which the entry/exit
//     qualification stage reads → refused.
//
// Mutation checks: estimating every filtered build with the unfiltered count (the pre-PULSE-297
// shape) refuses /b; counting only the admitted rows (dropping the `session_id IN (…)` semi-join)
// admits /d.
func TestCHDashboardRowGuardIsFilterAware(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	seed := func(session, path string, minute int) {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: session, visitorID: "v-" + session, path: path, browser: "Chrome", country: "BE",
			ts: today.Add(time.Duration(minute) * time.Minute),
		})
	}
	for i := 0; i < 8; i++ {
		seed(fmt.Sprintf("rgf-a%d", i), "/a", 10*i+1)
		seed(fmt.Sprintf("rgf-a%d", i), "/a", 10*i+2)
	}
	seed("rgf-b", "/b", 100)
	seed("rgf-b", "/c", 101)
	seed("rgf-d", "/d", 200)
	for j := 0; j < 11; j++ {
		seed("rgf-d", "/e", 201+j)
	}
	admin := chRawConn(t)
	chLoadSiteFixture(t, c, admin, siteID)

	in := tspInput(siteID, "hour", 10, false)
	cc := chClientWithMaxRows(t, 10)
	ctx := context.Background()

	build := func(path string) (*database.TodayDashboard, error) {
		t.Helper()
		where, args, scope, err := chfilter.Compile([]database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{path}}}, "")
		if err != nil {
			t.Fatalf("chfilter.Compile(%s): %v", path, err)
		}
		return cc.GetDashboardCHFiltered(ctx, in, time.Now(), time.Second, where, args, scope)
	}

	if _, err := cc.GetDashboardCH(ctx, in, time.Now(), time.Second); !errors.Is(err, chdash.ErrTooManyRows) {
		t.Fatalf("unfiltered build, 30 rows under a 10-row cap: err = %v, want ErrTooManyRows", err)
	}

	dash, err := build("/b")
	if err != nil {
		t.Fatalf("page is /b (its session: 2 rows) under a 10-row cap: %v — the guard still counts the unfiltered range", err)
	}
	if dash.Stats == nil || dash.Stats.Pageviews != 1 {
		t.Fatalf("page is /b: pageviews = %+v, want 1", dash.Stats)
	}

	for _, tc := range []struct {
		path string
		rows int
	}{{"/a", 16}, {"/d", 12}} {
		since := time.Now()
		_, err := build(tc.path)
		if !errors.Is(err, chdash.ErrTooManyRows) {
			t.Fatalf("page is %s (qualifying sessions: %d rows) under a 10-row cap: err = %v, want ErrTooManyRows", tc.path, tc.rows, err)
		}
		if want := fmt.Sprintf("estimated %d rows in the filter's qualifying sessions", tc.rows); !strings.Contains(err.Error(), want) {
			t.Errorf("page is %s: refusal %q does not say %q", tc.path, err.Error(), want)
		}
		if chMarksReachedSince(t, admin, since) {
			t.Errorf("page is %s: ch_marks reached ClickHouse despite the guard refusing the build", tc.path)
		}
	}
}
