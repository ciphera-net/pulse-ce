//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"
)

// TestCHSiteEventsAgreeWithTheMeter: Warden's Sites page (chdash GetSiteEventsCH, 30-11-2026) counts each site's
// billed events over a month exactly as the usage meter (GetOrgPageviewUsageCH) counts that site alone over the same
// window, a team's sites add up to the meter's count of the team, and both match a hand count, so a bug shared by the
// two cannot pass by agreement.
//
// The fixture puts a different reason to count or not in each row: an excluded row (without `excluded = false` site A
// reads 2 this month), a custom event (every event counts since 07-11-2026), a row a microsecond before the month and
// one at its first instant (a window that is not the meter's half-open one moves one of them), and another team's site
// loaded beside them, which a list that does not name it never counts.
func TestCHSiteEventsAgreeWithTheMeter(t *testing.T) {
	c, orgID, siteA, siteB, siteOther := chBillingUsageSetup(t)
	cc := chClient(t)
	ch := chRawConn(t)
	ctx := context.Background()

	now := time.Now().UTC()
	m0 := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	m1, prev := m0.AddDate(0, 1, 0), m0.AddDate(0, -1, 0)

	// Last month: 2 on site A, and its last microsecond.
	biInsertPageview(t, c, siteA.ID, prev.Add(48*time.Hour), "")
	biInsertPageview(t, c, siteA.ID, prev.Add(50*time.Hour), "")
	biInsertPageview(t, c, siteA.ID, m0.Add(-time.Microsecond), "")
	// This month: site A's first instant and an excluded row; site B's custom event; the other team's 4.
	biInsertPageview(t, c, siteA.ID, m0, "")
	excludedID := biInsertPageview(t, c, siteA.ID, m0.Add(time.Minute), "")
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excludedID); err != nil {
		t.Fatalf("mark excluded: %v", err)
	}
	biInsertPageview(t, c, siteB.ID, m0.Add(time.Hour), "signup")
	for i := 0; i < 4; i++ {
		biInsertPageview(t, c, siteOther.ID, m0.Add(2*time.Hour), "")
	}

	chLoadSiteFixture(t, c, ch, siteA.ID)
	chLoadSiteFixture(t, c, ch, siteB.ID)
	chLoadSiteFixture(t, c, ch, siteOther.ID)

	team, err := c.ListAllSiteIDsByOrganizationID(ctx, orgID)
	if err != nil {
		t.Fatalf("ListAllSiteIDsByOrganizationID: %v", err)
	}

	got, err := cc.GetSiteEventsCH(ctx, team, m0, m1, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetSiteEventsCH: %v", err)
	}
	want := map[string]int64{siteA.ID: 1, siteB.ID: 1}
	if len(got) != len(want) {
		t.Fatalf("this month = %v, want %v (the other team's site is not in the list)", got, want)
	}
	var sum int64
	for id, w := range want {
		if got[id] != w {
			t.Errorf("site %s this month = %d, want %d", id, got[id], w)
		}
		meter, err := cc.GetOrgPageviewUsageCH(ctx, []string{id}, m0, m1, time.Now(), time.Second)
		if err != nil {
			t.Fatalf("GetOrgPageviewUsageCH for %s: %v", id, err)
		}
		if meter != got[id] {
			t.Errorf("site %s: the Sites page says %d, the meter counts %d for the same window", id, got[id], meter)
		}
		sum += got[id]
	}
	teamMeter, err := cc.GetOrgPageviewUsageCH(ctx, team, m0, m1, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH for the team: %v", err)
	}
	if teamMeter != sum {
		t.Errorf("the team's sites add up to %d, the meter counts the team %d", sum, teamMeter)
	}

	// Last month, the microsecond before this one included; site B had nothing and has no entry.
	last, err := cc.GetSiteEventsCH(ctx, team, prev, m0, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetSiteEventsCH for last month: %v", err)
	}
	if len(last) != 1 || last[siteA.ID] != 3 {
		t.Errorf("last month = %v, want site A 3 and nothing for site B", last)
	}

	// The other team's site, named: its own 4.
	other, err := cc.GetSiteEventsCH(ctx, []string{siteOther.ID}, m0, m1, time.Now(), time.Second)
	if err != nil || other[siteOther.ID] != 4 {
		t.Errorf("the other team's site = %v, %v; want 4", other, err)
	}

	if none, err := cc.GetSiteEventsCH(ctx, nil, m0, m1, time.Now(), time.Second); err != nil || none == nil || len(none) != 0 {
		t.Errorf("an empty site list = %v, %v; want an empty answer, without a query", none, err)
	}
}
