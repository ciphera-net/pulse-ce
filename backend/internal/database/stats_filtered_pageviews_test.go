package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * GetFilteredStatsForDateRange used to compute pageviews as COUNT(*) over a
// * CTE that is already GROUP BY session_id. That CTE holds exactly one row per
// * session, so COUNT(*) and COUNT(DISTINCT session_id) were identically equal
// * by construction — filtered pageviews always equalled filtered visitors, in
// * every filtered view of the product. Against production on 07-08-2026 the
// * query reported 4 pageviews where the true figure was 140.
// *
// * The invariant worth defending is not "pageviews is some number" but
// * "filtering does not change what pageviews MEANS". So this asserts the
// * filtered and unfiltered paths agree on a dataset where every event matches
// * the filter — if the two ever disagree again, one of them is counting
// * sessions.
// *
// * A live database is required: the bug was in SQL that a mocked store would
// * have happily returned the right answer for. That is why it survived to
// * production in the first place.
func TestFilteredStatsPageviewsCountEventsNotSessions(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureEventsPartitions(t, c)

	ctx := context.Background()

	// * One visitor reading three pages, one visitor reading one. Four
	// * pageviews, two visitors — numbers chosen so that every wrong answer is
	// * a different number: the session count is 2, the event count is 4.
	now := time.Now().UTC()
	base := now.Add(-2 * time.Hour)
	chrome := "Chrome"

	sessionA := uuid.New().String()
	sessionB := uuid.New().String()
	insertPageview(t, c, site.ID, sessionA, "/one", chrome, base)
	insertPageview(t, c, site.ID, sessionA, "/two", chrome, base.Add(1*time.Minute))
	insertPageview(t, c, site.ID, sessionA, "/three", chrome, base.Add(2*time.Minute))
	insertPageview(t, c, site.ID, sessionB, "/one", chrome, base.Add(3*time.Minute))

	from := now.Add(-24 * time.Hour)
	to := now.Add(1 * time.Hour)

	filters := []database.DimensionFilter{
		{Dimension: "browser", Operator: "is", Values: []string{chrome}},
	}
	filtered, err := c.GetFilteredStatsForDateRange(ctx, site.ID, from, to, filters)
	if err != nil {
		t.Fatalf("filtered stats: %v", err)
	}

	if filtered.Visitors != 2 {
		t.Errorf("filtered visitors = %d, want 2", filtered.Visitors)
	}
	if filtered.Pageviews != 4 {
		t.Errorf("filtered pageviews = %d, want 4 — a value equal to the visitor count means the query is counting sessions, not events", filtered.Pageviews)
	}

	// * Every seeded event matches the filter, so the unfiltered aggregate must
	// * return exactly the same figures. This is the assertion that actually
	// * holds the line: it fails whenever the two implementations drift apart,
	// * whichever of them is wrong.
	unfiltered, err := c.GetStatsForDateRange(ctx, site.ID, from, to, "UTC")
	if err != nil {
		t.Fatalf("unfiltered stats: %v", err)
	}
	if unfiltered.Pageviews != filtered.Pageviews {
		t.Errorf("unfiltered pageviews = %d but filtered = %d; an all-matching filter must not change the number",
			unfiltered.Pageviews, filtered.Pageviews)
	}
	if unfiltered.Visitors != filtered.Visitors {
		t.Errorf("unfiltered visitors = %d but filtered = %d; an all-matching filter must not change the number",
			unfiltered.Visitors, filtered.Visitors)
	}
}

// ensureEventsPartitions creates the partitions this test's rows land in.
//
// events is PARTITION BY RANGE (timestamp) and an insert with no matching
// partition fails outright, so a fresh database cannot accept an event until
// its month exists. Production creates them with create_monthly_partition;
// calling the same function here keeps the test on the real mechanism rather
// than a test-only table that could drift from it.
//
// Both the current month and the previous one, because the seeded events are
// relative to now: a run in the first hours of a month would otherwise write
// into a month that does not exist yet.
func ensureEventsPartitions(t *testing.T, c *database.Client) {
	t.Helper()
	// ⚠️ THE EDGES ARE LOAD-BEARING, not defensive, and both were measured
	// red on the 31-08→01-09 UTC boundary: fixtures insert at now()+1h
	// (daysAgo(0), fingerprint suite), which lands in NEXT month during the
	// last hour of any month (pipeline 1117); and the population suite seeds
	// a row at now()-40d, which is month -2 for the first ~9 days of every
	// month (pipeline 1120 — it passed locally only because a dev database
	// accumulates partitions a fresh CI database never had). -2..+1 covers
	// every insert the fixtures actually make; a new deeper fixture must
	// widen this in the same commit.
	for _, monthsAhead := range []int{-2, -1, 0, 1} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

// insertPageview writes one pageview event. excluded is set explicitly rather
// than left NULL: the stats queries filter on `excluded = false`, and NULL is
// not false in SQL, so a NULL here would silently drop the row and the test
// would pass by finding nothing.
func insertPageview(t *testing.T, c *database.Client, siteID, sessionID, path, browser string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', $5, $6, false)`,
		id, siteID, sessionID, path, browser, ts,
	)
	if err != nil {
		t.Fatalf("insert pageview: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id)
	})
}

// * GetTopPagesWithVisitors returns GetTopPages' path, pageviews and distinct-session
// * count in the narrow TopPageWithVisitors shape, and that count is PEOPLE. If the visitor column were wired to the same expression as
// * pageviews, one person who reloaded would read as several visitors — a defect no
// * mocked store could catch because the mock returns whatever it was told to. (Until
// * 21-10-2026, D8, the keyed top-pages export floored filtered rows on this column.)
func TestTopPagesWithVisitorsCountsPeopleSeparatelyFromPageviews(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureEventsPartitions(t, c)

	now := time.Now().UTC()
	base := now.Add(-2 * time.Hour)
	chrome := "Chrome"

	// * One visitor reloading /checkout four times, and two visitors reading
	// * /pricing once each. Chosen so pageviews and visitors disagree in both
	// * directions of the comparison: /checkout has MORE pageviews and FEWER
	// * visitors than /pricing.
	reloader := uuid.New().String()
	for i := 0; i < 4; i++ {
		insertPageview(t, c, site.ID, reloader, "/checkout", chrome, base.Add(time.Duration(i)*time.Minute))
	}
	insertPageview(t, c, site.ID, uuid.New().String(), "/pricing", chrome, base.Add(10*time.Minute))
	insertPageview(t, c, site.ID, uuid.New().String(), "/pricing", chrome, base.Add(11*time.Minute))

	pages, err := c.GetTopPagesWithVisitors(context.Background(), site.ID,
		now.Add(-24*time.Hour), now.Add(time.Hour), 50, nil)
	if err != nil {
		t.Fatalf("top pages with visitors: %v", err)
	}

	got := map[string][2]int{}
	for _, p := range pages {
		got[p.Path] = [2]int{p.Pageviews, p.Visitors}
	}

	if got["/checkout"] != [2]int{4, 1} {
		t.Errorf("/checkout = %v pageviews/visitors, want [4 1] — four reloads by one person", got["/checkout"])
	}
	if got["/pricing"] != [2]int{2, 2} {
		t.Errorf("/pricing = %v pageviews/visitors, want [2 2]", got["/pricing"])
	}
}
