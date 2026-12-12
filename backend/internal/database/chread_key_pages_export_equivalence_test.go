package database_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-236 C3: the API-key pages export (GetTopPagesWithVisitors) is answered on ClickHouse by
// the Pages table's arm, keeping only (path, pageviews, visitors). This pins that projection to the
// Postgres leaf over pagesTableFixture — a session with two visits, one visitor across two
// sessions, a legacy session without visitor_id — unfiltered, cut inside the ranking, and under
// row filters. The leaf counts its visitor key per (path, session) and the Pages table per (path,
// visit); the fixture's two-visit session is the case where those groupings differ, and they agree
// because its pageviews carry one visitor_id. The multi-day state arm equals this raw statement on
// both columns (TestBuildAndMergePagesTableEquivalence), so this oracle covers it by transitivity.
//
// The leaf orders by (pageviews, visitors) with no final tie-break and ClickHouse adds `path`, so
// rows are compared per path, and each limit is chosen so the cut never falls inside a tie (checked
// below against the full Postgres ranking).
func TestCHKeyPagesExportEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	pagesTableFixture(t, c, siteID)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	today := rrDayStart(0)
	end := rrLiveEnd(today)
	type row struct{ pv, vis int }
	key := func(path string, pv, vis int) string { return fmt.Sprintf("%s pv=%d vis=%d", path, pv, vis) }

	full, err := c.GetTopPagesWithVisitors(ctx, siteID, today, end, 100, nil)
	if err != nil {
		t.Fatalf("GetTopPagesWithVisitors: %v", err)
	}

	cases := []struct {
		label   string
		limit   int
		filters []database.DimensionFilter
	}{
		{"unfiltered", 10, nil},
		{"unfiltered limit 2 (cut inside the ranking)", 2, nil},
		{"country filter", 10, []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}},
		{"page filter", 10, []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/pricing"}}}},
	}
	for _, tc := range cases {
		if tc.filters == nil && tc.limit < len(full) {
			if full[tc.limit-1].Pageviews == full[tc.limit].Pageviews && full[tc.limit-1].Visitors == full[tc.limit].Visitors {
				t.Fatalf("%s: the fixture puts a tie across the cut at %d — choose another limit", tc.label, tc.limit)
			}
		}
		pg, err := c.GetTopPagesWithVisitors(ctx, siteID, today, end, tc.limit, tc.filters)
		if err != nil {
			t.Fatalf("%s: GetTopPagesWithVisitors: %v", tc.label, err)
		}
		if len(pg) == 0 {
			t.Fatalf("%s: Postgres returned no rows — the fixture no longer exercises this case", tc.label)
		}
		chRows := pagesTableCH(t, cc, siteID, today, end, tc.limit, tc.filters)

		pgSet := map[string]bool{}
		for _, r := range pg {
			pgSet[key(r.Path, r.Pageviews, r.Visitors)] = true
		}
		chSet := map[string]bool{}
		for i, r := range chRows {
			chSet[key(r.Path, int(r.Pageviews), int(r.Visitors))] = true
			if i > 0 {
				p := chRows[i-1]
				if r.Pageviews > p.Pageviews || (r.Pageviews == p.Pageviews && r.Visitors > p.Visitors) {
					t.Errorf("%s: ClickHouse row %d (%s %d/%d) ranks above its predecessor (%s %d/%d)", tc.label, i, r.Path, r.Pageviews, r.Visitors, p.Path, p.Pageviews, p.Visitors)
				}
			}
		}
		if len(pgSet) != len(chSet) {
			t.Errorf("%s: %d Postgres rows %v, %d ClickHouse rows %v", tc.label, len(pgSet), pgSet, len(chSet), chSet)
			continue
		}
		for k := range pgSet {
			if !chSet[k] {
				t.Errorf("%s: Postgres row %q missing on ClickHouse (%v)", tc.label, k, chSet)
			}
		}
	}

	// The fixture must exercise the per-visit vs per-session grouping and the legacy key, or the
	// equality above proves less than it claims.
	byPath := map[string]row{}
	for _, r := range full {
		byPath[r.Path] = row{r.Pageviews, r.Visitors}
	}
	if r := byPath["/landing"]; r != (row{3, 2}) {
		t.Errorf("fixture: /landing must have 3 pageviews from 2 visitors (one of them across two visits of one session), got %+v", r)
	}
	if r := byPath["/pricing"]; r != (row{3, 2}) {
		t.Errorf("fixture: /pricing must have 3 pageviews from 2 visitor keys (one visitor in two sessions, one legacy session), got %+v", r)
	}
}
