package database

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// * Who holds an address a team wants for a site, against Postgres (SiteAddressHolder: the reading behind POST
// * /sites' "taken" and "pending deletion", and behind the app's look-up). Every handler test of the look-up hands
// * the handler a stand-in, so the query itself is proven only here: the "www." twin counts as the same address, a
// * site that waits to be deleted still holds it, the asking team's own sites answer before anybody else's, whose
// * a site is never comes back for another team, and one site can be left out.
// *
// * MUTATION CHECK: ask for the exact address alone (drop the twin) and both twin cases go red; add `deleted_at IS
// * NULL` to the WHERE and the two pending cases read free; compare nothing with orgID and "yours" reads taken;
// * drop the `id::text <> $2` and the left-out case reads yours.
func TestSiteAddressHolder(t *testing.T) {
	c := testDB(t)
	mine := seedOrg(t, c)
	theirs := seedOrg(t, c)
	ctx := context.Background()
	tag := uuid.New().String()[:10]
	at := func(name string) string { return name + "-" + tag + ".example.com" }

	ownLive := seedSiteAt(t, c, mine, at("own"), false)
	ownWWW := seedSiteAt(t, c, mine, "www."+at("ownwww"), false)
	ownBin := seedSiteAt(t, c, mine, at("ownbin"), true)
	seedSiteAt(t, c, theirs, at("their"), false)
	seedSiteAt(t, c, theirs, "www."+at("theirwww"), false)
	seedSiteAt(t, c, theirs, at("theirbin"), true)
	// * Both spellings registered before the twin counted: mine live under the bare address, theirs under "www.".
	bothMine := seedSiteAt(t, c, mine, at("both"), false)
	seedSiteAt(t, c, theirs, "www."+at("both"), false)
	// * Mine waits to be deleted under one spelling, theirs is live under the other.
	binBothMine := seedSiteAt(t, c, mine, at("binboth"), true)
	seedSiteAt(t, c, theirs, "www."+at("binboth"), false)

	cases := []struct {
		name       string
		host       string
		except     string
		want       AddressHolder
		wantSiteID string
	}{
		{"nobody has it", at("free"), "", AddressFree, ""},
		{"my live site", at("own"), "", AddressYours, ownLive},
		{"my live site registered with www. holds the bare address", at("ownwww"), "", AddressYours, ownWWW},
		{"my site that waits to be deleted, with its id to restore it", at("ownbin"), "", AddressPendingYours, ownBin},
		{"another team's live site", at("their"), "", AddressTaken, ""},
		{"another team's site registered with www. holds the bare address", at("theirwww"), "", AddressTaken, ""},
		{"another team's site that waits to be deleted", at("theirbin"), "", AddressTaken, ""},
		{"both spellings held: my live site answers first", at("both"), "", AddressYours, bothMine},
		{"both spellings held: my deleted site answers before their live one", at("binboth"), "", AddressPendingYours, binBothMine},
		{"a site asking about its own address is left out", at("own"), ownLive, AddressFree, ""},
		{"leaving my site out still shows the other team's twin", at("both"), bothMine, AddressTaken, ""},
	}
	for _, tc := range cases {
		got, siteID, err := c.SiteAddressHolder(ctx, tc.host, mine, tc.except)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want || siteID != tc.wantSiteID {
			t.Errorf("%s: holder %d site %q, want holder %d site %q", tc.name, got, siteID, tc.want, tc.wantSiteID)
		}
	}

	// * The same addresses, asked by the other team: my sites are taken to them, and no id of mine comes back.
	for _, host := range []string{at("own"), at("ownwww"), at("ownbin")} {
		got, siteID, err := c.SiteAddressHolder(ctx, host, theirs, "")
		if err != nil {
			t.Fatalf("the other team asking about %s: %v", host, err)
		}
		if got != AddressTaken || siteID != "" {
			t.Errorf("the other team asking about %s: holder %d site %q, want taken and no id", host, got, siteID)
		}
	}
	// * A caller without a team owns nothing.
	if got, siteID, err := c.SiteAddressHolder(ctx, at("own"), "", ""); err != nil || got != AddressTaken || siteID != "" {
		t.Errorf("no team asking about a held address: holder %d site %q err %v, want taken and no id", got, siteID, err)
	}
}
