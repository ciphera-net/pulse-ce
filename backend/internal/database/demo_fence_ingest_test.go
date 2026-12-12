package database

import (
	"context"
	"testing"
)

// * The ingest fence for the demo site (api.CreateEventHandler, an internal note
// * section 5b, E8) reads site.IsDemo off the row GetSiteByDomain returns, through api.WithSiteDomainCache, which only
// * copies the struct. This is the half of that chain a unit test cannot see: the real SQL. Every handler test hands the
// * handler a Site directly, so a lookup narrowed to fewer columns (a lighter read for the hot path is a natural thing to
// * want) would stop selecting is_demo, the flag would read false for the demo site, the fence would never engage, and
// * every one of those tests would stay green.
// *
// * The control is the ordinary site read the same way: a flag that read true for everything would fence every site's
// * events away and lose real traffic, which is worse.
// *
// * MUTATION CHECK: select the row without is_demo in GetSiteByDomain, or scan the column into the wrong field, and the
// * demo case goes red.
// *
// * 🔑 Since 06-11-2026 ingest reads the site through GetSiteForIngestDomain (exact, else the www twin), so each case
// * reads the row both ways: the fence depends on the ingest lookup, and GetSiteByDomain still serves site creation.
func TestGetSiteByDomainCarriesIsDemo(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	demo := seedDemoSite(t, c, orgID)

	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"an ordinary site is not the demo site", ordinary.ID, false},
		{"the demo site is", demo.ID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var domain string
			if err := c.getDB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, tc.id).Scan(&domain); err != nil {
				t.Fatalf("read the seeded site's domain: %v", err)
			}
			for _, lookup := range []struct {
				name string
				get  func(context.Context, string) (*Site, error)
			}{
				{"GetSiteByDomain", c.GetSiteByDomain},
				{"GetSiteForIngestDomain", c.GetSiteForIngestDomain},
			} {
				got, err := lookup.get(context.Background(), domain)
				if err != nil || got == nil {
					t.Fatalf("%s(%q) = %v, %v; want the seeded site", lookup.name, domain, got, err)
				}
				if got.ID != tc.id {
					t.Fatalf("%s(%q) returned site %s, want %s", lookup.name, domain, got.ID, tc.id)
				}
				if got.IsDemo != tc.want {
					t.Errorf("%s(%q).IsDemo = %v, want %v — ingest decides whether to store the event from this flag", lookup.name, domain, got.IsDemo, tc.want)
				}
			}
		})
	}
}
