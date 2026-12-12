package database_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// TestCHDashboardRowGuardSkipsOversizedRange needs a real ClickHouse — same reason as
// TestCHDashboardMemoryCapForcesCleanFallback and every other TestCHDashboard* test in this
// file. It runs in .woodpecker/cdc-test.yml's chdash-equivalence step, named explicitly in that
// step's own `-run` selector (that step's selector is a hand-maintained list, not a wildcard, so
// a new test needs adding there to actually execute against a real server). The separate
// `TestCHDashboard.*` wildcard in .woodpecker/test.yml's own selector already reaches this name
// too — scripts/check-ci-test-selection.sh checks only that file, and this test needs no
// `ci-selection-exempt` marker there, because the wildcard already covers it; it skips harmlessly
// in that step's own `integration` run (no TEST_CLICKHOUSE_ADDR there), same as its siblings.

// chClientWithMaxRows is chClient (chdash_test_helper_test.go) plus a row-count cap — the one
// field that test helper's signature has no room for, since every OTHER chdash test in this
// package leaves the guard disabled (the zero default).
func chClientWithMaxRows(t *testing.T, maxRows int) *chdash.Client {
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
		MaxRows:         maxRows,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// chMarksEngineUser is the ClickHouse user every real dashboard-engine statement runs as
// (CLICKHOUSE_USERNAME in this test's own environment, set by cdc-test.yml's chdash-equivalence
// step to "pulse_dashboard") — chMarksReachedSince's own user filter below.
func chMarksEngineUser() string {
	if u := os.Getenv("CLICKHOUSE_USERNAME"); u != "" {
		return u
	}
	return "pulse_dashboard"
}

// chMarksReachedSince reports whether any "CREATE TEMPORARY TABLE ch_marks" statement reached
// ClickHouse at or after `since` — read from system.query_log on the admin connection (the
// restricted pulse_dashboard engine user holds no grant on system.* and was never meant to).
// SYSTEM FLUSH LOGS is required first: query_log is buffered and a read immediately after a
// query can otherwise see nothing even though the query really ran.
//
// 🔴 THREE traps, all measured directly against real runs of this exact test:
//
//   - Binds `since` as a NAMED, EXPLICITLY-TYPED `{since:DateTime64(6)}` parameter — never a
//     bare, untyped "?" positional one. Measured directly: a plain "?" placeholder for a Go
//     time.Time, with no column or explicit type to infer from, serialises at DateTime's
//     whole-SECOND resolution regardless of which column (DateTime OR DateTime64) it is then
//     compared against — so a `since` of, say, 16.950s got sent as 16.000000s, and every row
//     from EARLIER in that same second (as early as 16.294s — strictly BEFORE `since`, not
//     after) satisfied `>= since` once both sides lost the same sub-second part. This is the
//     exact binding discipline chdash.Client's own production statements already use
//     (today_single_pass_ch_sql.go's `{start_date:DateTime64(6)}` etc.) — this test must use it
//     too, for the identical reason.
//   - Filters on `event_time_microseconds`, never the plain `event_time` (DateTime, whole-second
//     resolution) — a second belt on top of the explicit parameter type, since this test issues
//     several guard checks within the same wall-clock second by construction (a refusal is
//     near-instant).
//   - Filters on `user = chMarksEngineUser()`, because THIS QUERY'S OWN TEXT contains the literal
//     substring the LIKE pattern matches ('%CREATE TEMPORARY TABLE ch_marks%' is itself a run of
//     the characters "CREATE TEMPORARY TABLE ch_marks") — so without the user filter, every past
//     invocation of this very function, logged under the admin connection's own user, satisfies
//     its own LIKE pattern and self-matches as a false "ch_marks reached ClickHouse". The real
//     engine statements run as a different, fixed user (chMarksEngineUser), so filtering on it
//     excludes this function's own query rows unconditionally rather than trying to exclude the
//     LIKE pattern's text some other way.
func chMarksReachedSince(t *testing.T, admin *sql.DB, since time.Time) bool {
	t.Helper()
	if _, err := admin.ExecContext(context.Background(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("chMarksReachedSince: SYSTEM FLUSH LOGS: %v", err)
	}
	row := admin.QueryRowContext(context.Background(), `
		SELECT count() FROM system.query_log
		 WHERE event_time_microseconds >= {since:DateTime64(6)} AND user = {user:String}
		   AND query LIKE '%CREATE TEMPORARY TABLE ch_marks%'`,
		chdriver.Named("since", since.UTC()), chdriver.Named("user", chMarksEngineUser()))
	var n int
	if err := row.Scan(&n); err != nil {
		t.Fatalf("chMarksReachedSince: query system.query_log: %v", err)
	}
	return n > 0
}

// TestCHDashboardRowGuardSkipsOversizedRange is PULSE-254's own required proof. A build whose
// estimated row count exceeds DASHBOARD_CH_MAX_ROWS must refuse BEFORE a single setup statement
// reaches ClickHouse — classified as too_many_rows, never the generic ch_error bucket a setup
// stage's own MEMORY_LIMIT_EXCEEDED would otherwise land in — and a build within the cap must
// succeed completely unchanged.
func TestCHDashboardRowGuardSkipsOversizedRange(t *testing.T) {
	c, siteID := rrSetup(t)
	const seeded = 5
	// Anchored directly off rrDayStart(0) (site-local midnight), never through rrTodayTS: this
	// test asserts an EXACT absolute row count (seeded == 5), unlike the equivalence suite, which
	// only ever compares two engines against the identical window and so stays correct even when
	// rrTodayTS's documented near-midnight leniency (ago > 30m landing before today) drops rows
	// from both sides alike. A fixed count has no such cover — today.Add(1..5 * time.Minute) falls
	// inside [StartDate, EndDate] (midnight .. next midnight) unconditionally, regardless of the
	// wall-clock time the suite happens to run at.
	today := rrDayStart(0)
	for i := 0; i < seeded; i++ {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("rowguard-s%d", i), visitorID: fmt.Sprintf("rowguard-v%d", i),
			path: "/a", browser: "Chrome", country: "BE",
			ts: today.Add(time.Duration(i+1) * time.Minute),
		})
	}
	// chRawConn authenticates as the CDC admin user (its own doc comment) — the one connection in
	// this test with SELECT on system.query_log, which the restricted pulse_dashboard engine user
	// (chClientWithMaxRows) never holds and was never meant to.
	admin := chRawConn(t)
	chLoadSiteFixture(t, c, admin, siteID)

	in := tspInput(siteID, "hour", 10, false)

	// --- cap below the seeded row count: every build must refuse, cleanly, before ch_marks ---
	low := chClientWithMaxRows(t, seeded-2)

	since := time.Now()
	_, err := low.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err == nil {
		t.Fatal("GetDashboardCH: want an error under a cap below the seeded row count, got nil (success)")
	}
	if !errors.Is(err, chdash.ErrTooManyRows) {
		t.Errorf("GetDashboardCH error does not wrap chdash.ErrTooManyRows: %v", err)
	}
	if got := chdash.ClassifyError(err); got != chdash.ErrorClassTooManyRows {
		t.Errorf("ClassifyError(GetDashboardCH's error) = %q, want %q", got, chdash.ErrorClassTooManyRows)
	}
	if chMarksReachedSince(t, admin, since) {
		t.Error("GetDashboardCH: a CREATE TEMPORARY TABLE ch_marks statement reached ClickHouse despite the row guard refusing the build")
	}

	since = time.Now()
	_, err = low.GetDashboardCHFiltered(context.Background(), in, time.Now(), time.Second, "", nil, "")
	if err == nil {
		t.Fatal("GetDashboardCHFiltered: want an error under a cap below the seeded row count, got nil (success)")
	}
	if !errors.Is(err, chdash.ErrTooManyRows) {
		t.Errorf("GetDashboardCHFiltered error does not wrap chdash.ErrTooManyRows: %v", err)
	}
	if got := chdash.ClassifyError(err); got != chdash.ErrorClassTooManyRows {
		t.Errorf("ClassifyError(GetDashboardCHFiltered's error) = %q, want %q", got, chdash.ErrorClassTooManyRows)
	}
	if chMarksReachedSince(t, admin, since) {
		t.Error("GetDashboardCHFiltered: a CREATE TEMPORARY TABLE ch_marks statement reached ClickHouse despite the row guard refusing the build")
	}

	// --- cap at/above the seeded row count: the build proceeds and succeeds unchanged ---
	high := chClientWithMaxRows(t, seeded*10)
	dash, err := high.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetDashboardCH with a sufficient cap: %v", err)
	}
	if dash.Stats == nil || dash.Stats.Pageviews != seeded {
		t.Fatalf("GetDashboardCH with a sufficient cap: want %d pageviews, got %+v", seeded, dash.Stats)
	}

	dashFiltered, err := high.GetDashboardCHFiltered(context.Background(), in, time.Now(), time.Second, "", nil, "")
	if err != nil {
		t.Fatalf("GetDashboardCHFiltered with a sufficient cap: %v", err)
	}
	if dashFiltered.Stats == nil || dashFiltered.Stats.Pageviews != seeded {
		t.Fatalf("GetDashboardCHFiltered with a sufficient cap: want %d pageviews, got %+v", seeded, dashFiltered.Stats)
	}
}

// TestCHEventPropertyRowGuardCountsOnlyTheEventAsked (PUL-16): the event-property drill-down's row
// guard estimates the rows ITS statement reads — the one custom event asked about — not the site's
// whole traffic in range. Measured on production 09-10-2026 (largest site, 30 days): 57,397
// custom-event rows against 6,602,463 site-wide, so the site-wide estimate refused cheap drill-downs
// on busy sites; the Postgres fallback hid that, and without it the refusal became an error.
// Here: 6 pageviews and 2 "signup" events under a 4-row cap — the drill-down into "signup" must be
// answered (2 rows), while a cap of 1 still refuses it with ErrTooManyRows.
//
// MUTATION CHECK: pointing GetEventPropertyKeysCH back at checkRowGuard (the site-wide estimate,
// 8 rows) fails the first assertion with ErrTooManyRows.
func TestCHEventPropertyRowGuardCountsOnlyTheEventAsked(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	for i := 0; i < 6; i++ {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("evguard-pv%d", i), visitorID: fmt.Sprintf("evguard-v%d", i),
			path: "/a", ts: today.Add(time.Duration(i+1) * time.Minute),
		})
	}
	for i := 0; i < 2; i++ {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("evguard-pv%d", i), visitorID: fmt.Sprintf("evguard-v%d", i),
			eventName: "signup", path: "/a", ts: today.Add(time.Duration(i+10) * time.Minute),
		})
	}
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	start, end := today, today.AddDate(0, 0, 1).Add(-time.Microsecond)

	if _, err := chClientWithMaxRows(t, 4).GetEventPropertyKeysCH(context.Background(), siteID, "signup", start, end, "", nil, nil, time.Now(), time.Second); err != nil {
		t.Fatalf("drill-down into 2 signup rows under a 4-row cap failed: %v (the estimate counted more than the event asked about)", err)
	}
	if _, err := chClientWithMaxRows(t, 1).GetEventPropertyKeysCH(context.Background(), siteID, "signup", start, end, "", nil, nil, time.Now(), time.Second); !errors.Is(err, chdash.ErrTooManyRows) {
		t.Fatalf("drill-down into 2 signup rows under a 1-row cap: err = %v, want ErrTooManyRows (the guard must still refuse)", err)
	}
}
