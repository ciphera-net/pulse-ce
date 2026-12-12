package reprocess_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
)

// TestTriggerOnClickHouseDirtiesTheRollupDaysItRewrites (design §4A.14, "The funnels rollup kind after
// the cut"): once ClickHouse is the system of record a page-rule rewrite acts on pulse.events only, and
// the rollup writer keeps running for the funnels kind, whose readers serve a confirmed day whether or
// not it is dirty. So the rewrite dirty-marks, for every registered kind, the site-local days its
// rewritten rows reach: every day that meets [r - 26 h, r] for a rewritten row at r, because a funnel
// step counts up to 26 hours after the session's entry. Days no rewritten row reaches stay clean, and
// a second run, which changes nothing, marks nothing.
//
// A Brussels site, the rewritten row at 00:30 local on day X (22:30 UTC on X-1). Its funnel reach
// starts at 22:30 local on X-2 (an entry then, plus 26 hours, is this row), so X-2, X-1 and X are
// dirty and X-3 and X+1 are not. Marking UTC days would mark X-2 and X-1 and miss X.
//
// MUTATION CHECKS: no hook passed from rewriteOnClickHouse (no day dirty); the lookahead dropped (only
// X dirty); the site's timezone ignored (X clean).
func TestTriggerOnClickHouseDirtiesTheRollupDaysItRewrites(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	localNow := time.Now().In(loc)
	today := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	rewritten := today.AddDate(0, 0, -5)
	eventstoretest.SeedRow(t, site.ID, "/blog/post-1", rewritten.Add(30*time.Minute))              // 00:30 local: the previous UTC day
	eventstoretest.SeedRow(t, site.ID, "/pricing", rewritten.AddDate(0, 0, -10).Add(10*time.Hour)) // never rewritten

	day := func(back int) string { return rewritten.AddDate(0, 0, back).Format("2006-01-02") }
	days := []string{day(-10), day(-3), day(-2), day(-1), day(0), day(1)}
	clean := func() {
		t.Helper()
		for _, d := range days {
			if _, err := c.DB().Exec(`
				INSERT INTO rollup_state (site_id, date, kind, computed_at, duration_ms) VALUES ($1, $2::date, 'funnels', NOW() - interval '1 hour', 10)
				ON CONFLICT (site_id, date, kind) DO UPDATE SET dirty_since = NULL, computed_at = EXCLUDED.computed_at`, site.ID, d); err != nil {
				t.Fatal(err)
			}
		}
	}
	dirty := func() map[string]bool {
		t.Helper()
		rows, err := c.DB().Query(`SELECT date::text FROM rollup_state WHERE site_id = $1 AND kind = 'funnels' AND dirty_since IS NOT NULL`, site.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				t.Fatal(err)
			}
			out[d] = true
		}
		return out
	}

	clean()
	now := time.Now().UTC()
	rules := []pagerules.Rule{{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"}}
	if ran, err := reprocess.Trigger(ctx, c, site.ID, rules, nil, false, 6, &now); err != nil || !ran {
		t.Fatalf("Trigger = %v, %v; want true, nil", ran, err)
	}
	got := dirty()
	for _, d := range days {
		want := d == day(-2) || d == day(-1) || d == day(0)
		if got[d] != want {
			t.Errorf("funnels day %s dirty %v after the rewrite, want %v (the rewritten row's local day %s and the two before it, which its 26-hour funnel reach meets)", d, got[d], want, day(0))
		}
	}

	clean()
	if ran, err := reprocess.Trigger(ctx, c, site.ID, rules, nil, false, 6, &now); err != nil || !ran {
		t.Fatalf("second Trigger = %v, %v; want true, nil", ran, err)
	}
	if got := dirty(); len(got) != 0 {
		t.Errorf("a rewrite that changed nothing dirtied %v", got)
	}
}
