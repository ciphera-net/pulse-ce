package aggregator

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestBuildDueListDefinitionTierFromTheDatabase (PUL-97): buildDueList's source (c) reads, from rollup_state and
// funnels, every funnels day stamped before one of its site's funnel definitions and not dirty, and offers it in the
// definition tier with the day's stamp as its scope. A day stamped after the definition is current; a dirty day is
// the dirty tier's (it rewrites every funnel); a site with no funnel has nothing stale.
//
// MUTATION CHECKS: drop `dirty_since IS NULL` from loadFunnelDefinitionStaleDays → the query returns the dirty day;
// compare with <= instead of < → the day stamped at the definition appears; leave source (c) out of buildDueList →
// the stale day is not offered.
func TestBuildDueListDefinitionTierFromTheDatabase(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	other := dbtesting.SeedSite(t, c, org)
	ctx := context.Background()
	now := time.Now().UTC()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id IN ($1, $2)`, site.ID, other.ID)
		_, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id IN ($1, $2)`, site.ID, other.ID)
	})

	f, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "definition-tier", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defined := now.Add(-48 * time.Hour).Truncate(time.Microsecond)
	if _, err := c.DB().Exec(`UPDATE funnels SET definition_changed_at = $2 WHERE id = $1`, f.ID, defined); err != nil {
		t.Fatal(err)
	}
	stamp := func(siteID, date string, computedAt time.Time, dirty bool) {
		t.Helper()
		var dirtySince any
		if dirty {
			dirtySince = now.Add(-time.Hour)
		}
		if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at, dirty_since)
			VALUES ($1, $2::date, 'funnels', $3, $4)`, siteID, date, computedAt, dirtySince); err != nil {
			t.Fatal(err)
		}
	}
	before := defined.Add(-time.Hour)
	stamp(site.ID, "2026-01-05", before, false)                 // stale: offered, scope = its stamp
	stamp(site.ID, "2026-01-06", defined.Add(time.Hour), false) // stamped after the definition: current
	stamp(site.ID, "2026-01-07", defined, false)                // stamped AT the definition: current
	stamp(site.ID, "2026-01-08", before, true)                  // dirty: the dirty tier's
	stamp(other.ID, "2026-01-05", before, false)                // a site with no funnel: nothing stale

	rows, err := loadFunnelDefinitionStaleDays(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	var mine []funnelStaleRow
	for _, r := range rows {
		if r.siteID == site.ID || r.siteID == other.ID {
			mine = append(mine, r)
		}
	}
	if len(mine) != 1 || mine[0].siteID != site.ID || mine[0].date != "2026-01-05" || !mine[0].computedAt.Equal(before) {
		t.Fatalf("stale funnels days = %+v, want only %s 2026-01-05 stamped %v", mine, site.ID, before)
	}

	w := NewRollupWriter(c, time.Hour)
	due, _, err := w.buildDueList(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	var def, dirty *rollupDueItem
	for i := range due {
		if due[i].siteID != site.ID {
			continue
		}
		switch due[i].date {
		case "2026-01-05":
			def = &due[i]
		case "2026-01-08":
			dirty = &due[i]
		case "2026-01-06", "2026-01-07":
			t.Errorf("%s (stamped at or after the definition) is due: %+v", due[i].date, due[i])
		}
	}
	if def == nil {
		t.Fatal("the stale day 2026-01-05 is not offered")
	}
	if def.tier != rollupTierDefinition || def.dayKind != DayKindDefinition || def.kind != RollupKindFunnels || !def.funnelsChangedAfter.Equal(before) {
		t.Errorf("the stale day is offered as %+v, want the definition tier, scoped to its stamp %v", *def, before)
	}
	if dirty == nil || dirty.tier != rollupTierDirty || !dirty.funnelsChangedAfter.IsZero() {
		t.Errorf("the dirty day is offered as %+v, want the dirty tier with no scope (it rewrites every funnel)", dirty)
	}
}
