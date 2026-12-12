//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestCHOrgEventsByMonthAgreesWithTheMeter: Warden's events history (chdash GetOrgEventsByMonthCH, 28-11-2026) counts
// each calendar month exactly as the usage meter (GetOrgPageviewUsageCH) counts that month as a window, and both match
// a hand count, so a bug shared by the two cannot pass by agreement.
//
// The fixture puts a different reason to count or not in each month: two sites of the team, an excluded row (without
// `excluded = false` the oldest month reads 5), a custom event (every event counts since 07-11-2026), a row at a
// month's first instant and one a microsecond before it (a month bucket that is not the meter's half-open window moves
// one of them), and another team's site loaded into ClickHouse beside them (without the site list, last month reads 8).
func TestCHOrgEventsByMonthAgreesWithTheMeter(t *testing.T) {
	c, orgID, siteA, siteB, siteOther := chBillingUsageSetup(t)
	cc := chClient(t)
	ch := chRawConn(t)
	ctx := context.Background()

	now := time.Now().UTC()
	m0 := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	m1, m2 := m0.AddDate(0, -1, 0), m0.AddDate(0, -2, 0)

	// Two months ago: 2 on site A, 1 on site B, and one excluded row that must never count.
	biInsertPageview(t, c, siteA.ID, m2.Add(48*time.Hour), "")
	biInsertPageview(t, c, siteA.ID, m2.Add(48*time.Hour), "")
	biInsertPageview(t, c, siteB.ID, m2.Add(50*time.Hour), "")
	excludedID := biInsertPageview(t, c, siteA.ID, m2.Add(52*time.Hour), "")
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excludedID); err != nil {
		t.Fatalf("mark excluded: %v", err)
	}
	// The last microsecond of that month belongs to it; the first instant of the next month does not.
	biInsertPageview(t, c, siteA.ID, m1.Add(-time.Microsecond), "")
	biInsertPageview(t, c, siteA.ID, m1, "")
	// Last month: 3 more on site A, and another team's 4, which are never this team's.
	for i := 0; i < 3; i++ {
		biInsertPageview(t, c, siteA.ID, m1.Add(72*time.Hour), "")
	}
	for i := 0; i < 4; i++ {
		biInsertPageview(t, c, siteOther.ID, m1.Add(72*time.Hour), "")
	}
	// This month: one custom event on site B.
	biInsertPageview(t, c, siteB.ID, m0.Add(time.Hour), "signup")

	chLoadSiteFixture(t, c, ch, siteA.ID)
	chLoadSiteFixture(t, c, ch, siteB.ID)
	chLoadSiteFixture(t, c, ch, siteOther.ID)

	siteIDs, err := c.ListAllSiteIDsByOrganizationID(ctx, orgID)
	if err != nil {
		t.Fatalf("ListAllSiteIDsByOrganizationID: %v", err)
	}

	// A month earlier than the fixture is in the range and holds nothing: it has no row.
	start, end := m2.AddDate(0, -1, 0), m0.AddDate(0, 1, 0)
	got, err := cc.GetOrgEventsByMonthCH(ctx, siteIDs, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgEventsByMonthCH: %v", err)
	}
	want := []database.OrgMonthEvents{{Month: m2, Events: 4}, {Month: m1, Events: 4}, {Month: m0, Events: 1}}
	if len(got) != len(want) {
		t.Fatalf("months = %+v, want %+v", got, want)
	}
	for i, w := range want {
		g := got[i]
		if !g.Month.Equal(w.Month) || g.Month.Location() != time.UTC || g.Events != w.Events {
			t.Errorf("month %d = %s (%s) %d events, want %s %d", i, g.Month, g.Month.Location(), g.Events, w.Month, w.Events)
		}
		meter, err := cc.GetOrgPageviewUsageCH(ctx, siteIDs, w.Month, w.Month.AddDate(0, 1, 0), time.Now(), time.Second)
		if err != nil {
			t.Fatalf("GetOrgPageviewUsageCH for %s: %v", w.Month.Format("2006-01"), err)
		}
		if meter != g.Events {
			t.Errorf("%s: the history says %d, the meter counts %d for the same month", w.Month.Format("2006-01"), g.Events, meter)
		}
	}

	if none, err := cc.GetOrgEventsByMonthCH(ctx, nil, start, end, time.Now(), time.Second); err != nil || len(none) != 0 {
		t.Errorf("an empty site list = %+v, %v; want nothing, without a query", none, err)
	}
}
