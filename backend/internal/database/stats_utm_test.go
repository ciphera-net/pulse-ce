package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// * The single-column UTM breakdown behind GET /api/public/v1/sites/:id/breakdown
// * (utm_source, utm_medium, utm_campaign). It must rank only TAGGED traffic —
// * untagged pageviews are the direct/organic majority and would bury every
// * real campaign — group each column on its own, and agree with the
// * dashboard's campaign table (GetCampaigns) on the same population.
func TestGetUTMDimensionStatsRanksOnlyTaggedTraffic(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	// * A freshly migrated database has NO events partitions (the migrations
	// * define create_monthly_partition and never call it; the server's
	// * partition manager does). The fixture spans up to three days back, so the
	// * previous month too.
	for _, m := range []int{-1, 0} {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create partition %d: %v", m, err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	when := time.Now().UTC().Add(-3 * 24 * time.Hour)
	insert := func(session string, offset int, source, medium, campaign any) {
		t.Helper()
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, utm_source, utm_medium, utm_campaign)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, $5, $6, $7)`,
			uuid.New().String(), site.ID, session, when.Add(time.Duration(offset)*time.Minute), source, medium, campaign); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	// * newsletter/email/autumn: 3 sessions. The first also views a second,
	// * UNTAGGED page — a tag only rides the landing pageview.
	for i := 0; i < 3; i++ {
		s := uuid.New().String()[:32]
		insert(s, i*10, "newsletter", "email", "autumn")
		if i == 0 {
			insert(s, i*10+1, nil, nil, nil)
		}
	}
	// * mastodon/social with no campaign: 2 sessions.
	for i := 0; i < 2; i++ {
		insert(uuid.New().String()[:32], 100+i, "mastodon", "social", nil)
	}
	// * 5 untagged sessions: the direct majority that must not appear.
	for i := 0; i < 5; i++ {
		insert(uuid.New().String()[:32], 200+i, nil, nil, "")
	}

	start := time.Now().UTC().AddDate(0, 0, -7)
	end := time.Now().UTC()

	type row struct {
		value               string
		visitors, pageviews int
	}
	check := func(dim string, want []row) {
		t.Helper()
		got, err := db.GetUTMDimensionStats(ctx, site.ID, start, end, 20, nil, dim)
		if err != nil {
			t.Fatalf("%s: %v", dim, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows %+v, want %d %+v", dim, len(got), got, len(want), want)
		}
		for i, w := range want {
			if got[i].Value != w.value || got[i].Visitors != w.visitors || got[i].Pageviews != w.pageviews {
				t.Errorf("%s row %d = {%q %d %d}, want %+v", dim, i, got[i].Value, got[i].Visitors, got[i].Pageviews, w)
			}
		}
	}
	check("utm_source", []row{{"newsletter", 3, 3}, {"mastodon", 2, 2}})
	check("utm_medium", []row{{"email", 3, 3}, {"social", 2, 2}})
	// * mastodon carried no campaign, and "" is untagged, so one row.
	check("utm_campaign", []row{{"autumn", 3, 3}})

	// * Agreement with the dashboard: summed per source, GetCampaigns counts
	// * the same visitors as the single-column breakdown.
	campaigns, err := db.GetCampaigns(ctx, site.ID, start, end, 20, nil)
	if err != nil {
		t.Fatalf("GetCampaigns: %v", err)
	}
	bySource := map[string]int{}
	for _, c := range campaigns {
		bySource[c.Source] += c.Visitors
	}
	if bySource["newsletter"] != 3 || bySource["mastodon"] != 2 || len(bySource) != 2 {
		t.Errorf("GetCampaigns disagrees with the breakdown: %+v", bySource)
	}

	// * The column is spliced into SQL, so anything outside the closed map is
	// * refused before a query is built.
	for _, bad := range []string{"utm_term", "utm_content", "country", "utm_source; DROP TABLE events"} {
		if _, err := db.GetUTMDimensionStats(ctx, site.ID, start, end, 20, nil, bad); err == nil {
			t.Errorf("%q was accepted as a utm dimension", bad)
		}
	}
}
