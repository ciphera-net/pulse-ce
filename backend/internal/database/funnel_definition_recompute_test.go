package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// A saved funnel created or edited after its site's days were stored (migration 239).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// rollup_state confirms a (site, day) for kind 'funnels', not a funnel. Before migration 239 a
// funnel created after a day was written read that day as 0 (it has no row) and a funnel whose
// steps changed read the old steps' numbers, while the live preview of the same steps read the real
// ones. The oracle here is that preview (PreviewFunnelStats: every day computed live from raw
// events), run on the same engine as the saved read: the saved view must equal it until the day is
// rewritten, and must be served from storage again after. Both engines: the live scans read
// Postgres with the ctx untagged, ClickHouse with it tagged and CH_READ_FUNNELS on. The stored days
// are funnel_daily's, a ClickHouse table only since the Postgres one was retired: the writer writes
// them to, and the readers read them from, dbtesting's MemFunnelDaily (CH_READ_FUNNEL_ROLLUP on).

type fdrEngine struct {
	name string
	ctx  context.Context
}

// fdrEngines returns the two engines the saved-funnel reads run on, with the site's events copied
// into ClickHouse and the funnel arms installed for the ClickHouse one. Call it after
// dbtesting.UseMemFunnelDaily: its router replaces the store's, so it routes CH_READ_FUNNEL_ROLLUP
// on itself.
func fdrEngines(t *testing.T, c *database.Client, siteID string) []fdrEngine {
	t.Helper()
	cc := chClient(t)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	// 55 s per attempt, inside the pulse_dashboard profile's 60 s ceiling: these are one-day scans of a
	// small fixture, and the budget only matters on a loaded host.
	database.SetFunnelCHArms(cc.FunnelCHArms(55*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{
		database.CHFunnelsSurface:      config.CHReadOn,
		database.CHFunnelRollupSurface: config.CHReadOn,
	}}))
	t.Cleanup(func() { database.SetFunnelCHArms(nil); database.SetCHReadModeResolver(nil) })
	return []fdrEngine{
		{"postgres", context.Background()},
		{"clickhouse", analytics.WithSurface(context.Background(), database.CHFunnelsSurface)},
	}
}

// fdrShape is what a funnel view says, without exit pages (a preview and a saved view compute them
// the same way, and they are not stored).
func fdrShape(s *database.FunnelStats) string {
	out := ""
	for _, st := range s.Steps {
		med := "-"
		if st.MedianStepSeconds != nil {
			med = fmt.Sprintf("%.3f", *st.MedianStepSeconds)
		}
		out += fmt.Sprintf("[%d %s]", st.Visitors, med)
	}
	if s.MedianConvertSeconds != nil {
		out += fmt.Sprintf(" convert %.3f", *s.MedianConvertSeconds)
	}
	return out
}

func fdrDirty(t *testing.T, c *database.Client, siteID, kind string) (dirty, total int) {
	t.Helper()
	if err := c.DB().QueryRow(`SELECT count(*) FILTER (WHERE dirty_since IS NOT NULL), count(*) FROM rollup_state WHERE site_id = $1 AND kind = $2`,
		siteID, kind).Scan(&dirty, &total); err != nil {
		t.Fatal(err)
	}
	return dirty, total
}

// fdrStale returns the site's funnels days stamped before one of its funnel definitions (PUL-97): the days the
// rollup writer's definition tier rewrites, by date. The same test as the writer's own query.
func fdrStale(t *testing.T, c *database.Client, siteID string) []string {
	t.Helper()
	rows, err := c.DB().Query(`SELECT rs.date::text FROM rollup_state rs
		WHERE rs.site_id = $1 AND rs.kind = 'funnels' AND rs.dirty_since IS NULL AND rs.computed_at IS NOT NULL
		  AND rs.computed_at < (SELECT max(definition_changed_at) FROM funnels WHERE site_id = $1)
		ORDER BY rs.date`, siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func fdrDefinedAt(t *testing.T, c *database.Client, funnelID string) time.Time {
	t.Helper()
	var at time.Time
	if err := c.DB().QueryRow(`SELECT definition_changed_at FROM funnels WHERE id = $1`, funnelID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// fdrDayPreviews caches one day's live preview per (engine, steps, day): the oracle does not change
// while the events do not, and recomputing it for every assertion only multiplies scans.
var fdrDayPreviews = map[string]int{}

// fdrAssertSavedEqualsPreview: on every engine, the saved funnel's stats over [from, to], its list
// entry and its daily trend equal the live preview of its current steps, and the preview is not
// empty (a 0 = 0 comparison would prove nothing).
func fdrAssertSavedEqualsPreview(t *testing.T, label string, c *database.Client, engines []fdrEngine, siteID, funnelID string, from, to time.Time) {
	t.Helper()
	end := to.AddDate(0, 0, 1).Add(-time.Microsecond)
	for _, e := range engines {
		f, err := c.GetFunnelByID(context.Background(), funnelID, siteID)
		if err != nil {
			t.Fatal(err)
		}
		preview, err := c.PreviewFunnelStats(e.ctx, siteID, f.Steps, from, end)
		if err != nil {
			t.Fatalf("%s %s: preview: %v", label, e.name, err)
		}
		if preview.Steps[0].Visitors == 0 || preview.Steps[len(preview.Steps)-1].Visitors == 0 {
			t.Fatalf("%s %s: fixture: the preview reaches nobody (%s)", label, e.name, fdrShape(preview))
		}
		saved, err := c.GetFunnelStats(e.ctx, funnelID, siteID, from, end, database.PageFilters{})
		if err != nil {
			t.Fatalf("%s %s: saved: %v", label, e.name, err)
		}
		if got, want := fdrShape(saved), fdrShape(preview); got != want {
			t.Fatalf("%s %s: saved stats %s, live preview %s — a stored day that predates the funnel's steps was served", label, e.name, got, want)
		}
		all, err := c.GetAllFunnelStats(e.ctx, siteID, from, end, database.PageFilters{})
		if err != nil {
			t.Fatalf("%s %s: list: %v", label, e.name, err)
		}
		if got := fdrShape(all[funnelID]); got != fdrShape(preview) {
			t.Fatalf("%s %s: list entry %s, live preview %s", label, e.name, got, fdrShape(preview))
		}
		trends, err := c.GetFunnelTrends(e.ctx, funnelID, siteID, from, end, "day", database.PageFilters{})
		if err != nil {
			t.Fatalf("%s %s: trends: %v", label, e.name, err)
		}
		for i, d := range trends.Dates {
			day, err := time.ParseInLocation("2006-01-02", d, from.Location())
			if err != nil {
				t.Fatal(err)
			}
			key := fmt.Sprintf("%s|%s|%v|%s", siteID, e.name, f.Steps, d)
			want, ok := fdrDayPreviews[key]
			if !ok {
				p, err := c.PreviewFunnelStats(e.ctx, siteID, f.Steps, day, day.AddDate(0, 0, 1).Add(-time.Microsecond))
				if err != nil {
					t.Fatal(err)
				}
				want = p.Steps[0].Visitors
				fdrDayPreviews[key] = want
			}
			if trends.Entered[i] != want {
				t.Fatalf("%s %s: trend %s entered %d, live preview of the day %d", label, e.name, d, trends.Entered[i], want)
			}
		}
	}
}

// TestFunnelCreatedOrEditedAfterItsDaysWereStored: a funnel created after the site's days were
// stored, and a funnel whose steps change, read those days live — equal to the live preview, on both
// engines — until the rollup writer rewrites them. Since PUL-97 creating and editing mark nothing dirty
// (a dirty day rewrites every funnel): the days are stale for that funnel (stamped before its definition),
// the writer's pass rewrites each outside the 3-day window for the changed funnel ALONE (the other
// funnel's planted row survives it), and after a full write the days are served from storage again; a
// rename changes nothing.
//
// MUTATION CHECKS: drop the per-funnel floor from funnelRollupConfirmedDays (or its SQL clause) →
// the new funnel reads 0 and the edited one its old steps' numbers; CreateFunnel or UpdateFunnel
// marks the days dirty again → the dirty counts; UpdateFunnel never bumps definition_changed_at → the
// edited funnel's old numbers and no stale days; always bumps it → the rename case; the step comparison
// ignores Value → the edit goes unnoticed; writeFunnelsDay ignores the scope → the planted row is
// recomputed; the writer leaves the definition tier out → the stale days stay; the trend reader keeps
// the site-day gate → the trend case.
func TestFunnelCreatedOrEditedAfterItsDaysWereStored(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	mem := dbtesting.UseMemFunnelDaily(t)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id = $1`, siteID)
	})

	from, to := rrDayStart(5), rrDayStart(1)
	pv := func(session, path string, ts time.Time) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(session), path: path, ts: ts})
	}
	// Per day: two sessions reach /pricing, one of them /signup; one blog reader reaches /pricing,
	// one does not. Day 3 has an extra signup, so /pricing and /signup counts never coincide.
	for i := 5; i >= 1; i-- {
		d := rrDayStart(i)
		k := fmt.Sprintf("d%d", i)
		pv(k+"a", "/", d.Add(9*time.Hour))
		pv(k+"a", "/pricing", d.Add(9*time.Hour+2*time.Minute))
		pv(k+"a", "/signup", d.Add(9*time.Hour+5*time.Minute))
		pv(k+"b", "/", d.Add(10*time.Hour))
		pv(k+"b", "/pricing", d.Add(10*time.Hour+90*time.Second))
		pv(k+"c", "/blog", d.Add(11*time.Hour))
		pv(k+"c", "/pricing", d.Add(11*time.Hour+40*time.Second))
		pv(k+"d", "/blog", d.Add(12*time.Hour))
		if i == 3 {
			pv(k+"e", "/", d.Add(13*time.Hour))
			pv(k+"e", "/signup", d.Add(13*time.Hour+3*time.Minute))
		}
	}
	engines := fdrEngines(t, c, siteID)

	a, err := c.CreateFunnel(ctx, siteID, "fdr-a", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	write := func() {
		t.Helper()
		if _, err := aggregator.WriteKindRollupRange(ctx, c, aggregator.RollupKindFunnels, siteID,
			time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC),
			time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES ($1, $2::date, 'dashboard', NOW())`,
		siteID, rrDayStart(2).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	if dirty, total := fdrDirty(t, c, siteID, "funnels"); dirty != 0 || total != 5 {
		t.Fatalf("fixture: %d of %d funnels days dirty after the write, want 0 of 5", dirty, total)
	}
	fdrAssertSavedEqualsPreview(t, "funnel stored with its days", c, engines, siteID, a.ID, from, to)

	// 1. A funnel created AFTER the days were stored: no row of its own, every day confirmed for the
	//    site. It reads them live, and its creation asked for the rewrite.
	b, err := c.CreateFunnel(ctx, siteID, "fdr-b", "", []database.FunnelStep{
		{Order: 0, Name: "Blog", Value: "/blog", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dirty, total := fdrDirty(t, c, siteID, "funnels")
	if dirty != 0 || total != 5 {
		t.Fatalf("after CreateFunnel %d of %d funnels days are dirty, want none of 5 (a dirty day rewrites every funnel)", dirty, total)
	}
	if stale := fdrStale(t, c, siteID); len(stale) != total {
		t.Fatalf("after CreateFunnel %d funnels days are stale (%v), want all %d", len(stale), stale, total)
	}
	if dirty, _ := fdrDirty(t, c, siteID, "dashboard"); dirty != 0 {
		t.Fatal("CreateFunnel dirtied the dashboard kind's day")
	}
	fdrAssertSavedEqualsPreview(t, "funnel created after its days", c, engines, siteID, b.ID, from, to)
	fdrAssertSavedEqualsPreview(t, "the older funnel beside it (still stored)", c, engines, siteID, a.ID, from, to)

	// 2a. The writer's pass (PUL-97, the definition tier): every stale day outside the site's 3-day window
	//     is rewritten for the new funnel alone. Funnel a's row, planted on day 3, survives it; the new
	//     funnel's day 3 is stored; the window's days are left to the writer's own window (not due yet).
	d3 := rrDayStart(3)
	aPlanted, ok := mem.Funnel(siteID, a.ID, d3.Format("2006-01-02"))[1]
	if !ok {
		t.Fatalf("fixture: no stored step 1 for funnel a on %s", d3.Format("2006-01-02"))
	}
	aPlanted.Reached = 777
	mem.Seed(siteID, d3.Format("2006-01-02"), aPlanted)
	aggregator.NewRollupWriter(c, time.Hour).RunOnce(ctx)
	if got := mem.Funnel(siteID, a.ID, d3.Format("2006-01-02"))[1].Reached; got != 777 {
		t.Fatalf("the definition tier recomputed the unchanged funnel a on %s (step 1 reached %d, want the planted 777)", d3.Format("2006-01-02"), got)
	}
	if rows := len(mem.Funnel(siteID, b.ID, d3.Format("2006-01-02"))); rows != 2 {
		t.Fatalf("the definition tier stored %d rows for the new funnel on %s, want 2", rows, d3.Format("2006-01-02"))
	}
	window := []string{rrDayStart(2).Format("2006-01-02"), rrDayStart(1).Format("2006-01-02")}
	if stale := fdrStale(t, c, siteID); fmt.Sprint(stale) != fmt.Sprint(window) {
		t.Fatalf("after the pass the stale days are %v, want only the window's %v", stale, window)
	}
	if dirty, _ := fdrDirty(t, c, siteID, "funnels"); dirty != 0 {
		t.Fatalf("the pass left %d funnels days dirty", dirty)
	}

	// 2b. The full rewrite: the days are clean and served from STORAGE for the new funnel (a planted value
	//     reaches the answer, which no live read could produce), and funnel a's planted row is recomputed.
	write()
	if got := mem.Funnel(siteID, a.ID, d3.Format("2006-01-02"))[1].Reached; got == 777 {
		t.Fatal("a full write did not recompute funnel a's planted row")
	}
	if stale := fdrStale(t, c, siteID); len(stale) != 0 {
		t.Fatalf("after the full write the days %v are still stale", stale)
	}
	if dirty, _ := fdrDirty(t, c, siteID, "funnels"); dirty != 0 {
		t.Fatalf("%d funnels days still dirty after the rewrite", dirty)
	}
	fdrAssertSavedEqualsPreview(t, "funnel created after its days, rewritten", c, engines, siteID, b.ID, from, to)
	planted, ok := mem.Funnel(siteID, b.ID, d3.Format("2006-01-02"))[1]
	if !ok {
		t.Fatalf("fixture: the rewrite stored no step 1 for the new funnel on %s", d3.Format("2006-01-02"))
	}
	planted.Reached = 999
	mem.Seed(siteID, d3.Format("2006-01-02"), planted)
	for _, e := range engines {
		s, err := c.GetFunnelStats(e.ctx, b.ID, siteID, d3, d3.AddDate(0, 0, 1).Add(-time.Microsecond), database.PageFilters{})
		if err != nil {
			t.Fatal(err)
		}
		if s.Steps[0].Visitors != 999 {
			t.Fatalf("%s: after the rewrite the day is not served from storage (entered %d, want the planted 999)", e.name, s.Steps[0].Visitors)
		}
	}
	write() // restores the planted row

	// 3. A rename (and a step's display name) changes no count: nothing is invalidated.
	beforeRename := fdrDefinedAt(t, c, a.ID)
	renamed := []database.FunnelStep{
		{Order: 0, Name: "Landing", Value: "/", Type: "exact"},
		{Order: 1, Name: "Plans", Value: "/pricing", Type: "exact"},
	}
	if _, err := c.UpdateFunnel(ctx, a.ID, siteID, "fdr-a renamed", "now described", renamed); err != nil {
		t.Fatal(err)
	}
	if got := fdrDefinedAt(t, c, a.ID); !got.Equal(beforeRename) {
		t.Fatalf("a rename moved definition_changed_at %v -> %v", beforeRename, got)
	}
	if dirty, _ := fdrDirty(t, c, siteID, "funnels"); dirty != 0 {
		t.Fatalf("a rename dirtied %d funnels days", dirty)
	}
	if stale := fdrStale(t, c, siteID); len(stale) != 0 {
		t.Fatalf("a rename made the days %v stale", stale)
	}

	// 4. A step edit: the stored days hold the old steps' numbers; the edited funnel reads them live
	//    and the edit asked for the rewrite.
	edited := []database.FunnelStep{
		{Order: 0, Name: "Landing", Value: "/", Type: "exact"},
		{Order: 1, Name: "Signup", Value: "/signup", Type: "exact"},
	}
	if _, err := c.UpdateFunnel(ctx, a.ID, siteID, "fdr-a renamed", "", edited); err != nil {
		t.Fatal(err)
	}
	if got := fdrDefinedAt(t, c, a.ID); !got.After(beforeRename) {
		t.Fatalf("a step edit did not move definition_changed_at (%v)", got)
	}
	// Every stored day: the five written above, and today's when the writer's pass (2a) found the site active,
	// which depends on where the seeded days fall against its discovery window at the hour the test runs.
	dirty, total = fdrDirty(t, c, siteID, "funnels")
	if dirty != 0 {
		t.Fatalf("after a step edit %d of %d funnels days are dirty, want none", dirty, total)
	}
	if stale := fdrStale(t, c, siteID); len(stale) != total {
		t.Fatalf("after a step edit %d funnels days are stale (%v), want all %d stored", len(stale), stale, total)
	}
	fdrAssertSavedEqualsPreview(t, "funnel edited after its days", c, engines, siteID, a.ID, from, to)
	fdrAssertSavedEqualsPreview(t, "the other funnel beside the edit (still stored)", c, engines, siteID, b.ID, from, to)
	write()
	fdrAssertSavedEqualsPreview(t, "funnel edited after its days, rewritten", c, engines, siteID, a.ID, from, to)
}

// TestFunnelsWriterKeepsADayDirtyWhenItsStampPredatesADefinition: the one race the reader's floor
// leaves open — a funnel's steps change after the writer's transaction began but before it listed
// the funnels. The write uses the new steps, but its stamp (the transaction's start) is older than
// the change, so the readers would refuse the day for that funnel; the writer leaves the day dirty
// so the next pass rewrites it with a later stamp, instead of the day being read live forever.
// Simulated by moving the funnel's definition_changed_at past the write's start.
//
// MUTATION CHECK: drop the staleStamp check in writeFunnelsDay → the day comes out clean, with a
// stamp the readers will never accept.
func TestFunnelsWriterKeepsADayDirtyWhenItsStampPredatesADefinition(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	mem := dbtesting.UseMemFunnelDaily(t)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id = $1`, siteID)
	})
	d := rrDayStart(2)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("k1"), path: "/", ts: d.Add(9 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("k1"), path: "/pricing", ts: d.Add(9*time.Hour + time.Minute)})
	f, err := c.CreateFunnel(ctx, siteID, "fdr-race", "", []database.FunnelStep{{Value: "/", Type: "exact"}, {Value: "/pricing", Type: "exact"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE funnels SET definition_changed_at = NOW() + interval '1 hour' WHERE id = $1`, f.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := aggregator.WriteKindRollupForDay(ctx, c, aggregator.RollupKindFunnels, siteID, d, d.AddDate(0, 0, 1), aggregator.DayKindBackfill); err != nil {
		t.Fatal(err)
	}
	var computed, dirty sql.NullTime
	if err := c.DB().QueryRow(`SELECT computed_at, dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		siteID, d.Format("2006-01-02")).Scan(&computed, &dirty); err != nil {
		t.Fatal(err)
	}
	if !dirty.Valid {
		t.Fatalf("the day came out clean (computed_at %v) although its stamp predates the funnel's definition: it would be read live forever", computed)
	}
	if rows := len(mem.Funnel(siteID, f.ID, d.Format("2006-01-02"))); rows != 2 {
		t.Fatalf("the write itself did not happen: %d rows, want 2", rows)
	}
	s, err := c.GetFunnelStats(ctx, f.ID, siteID, d, d.AddDate(0, 0, 1).Add(-time.Microsecond), database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Steps[0].Visitors != 1 || s.Steps[1].Visitors != 1 {
		t.Fatalf("the day reads %s, want the live 1/1", fdrShape(s))
	}
}
