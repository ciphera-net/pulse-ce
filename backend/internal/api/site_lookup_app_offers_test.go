//go:build !community

package api

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

func (b *slaTeamBook) GetBillingOffer(_ context.Context, offerID string) (*database.BillingOffer, error) {
	return b.offers[offerID], nil
}

func TestSiteLookupApp_ATeamAtItsLimitIsToldBeforeTheLook(t *testing.T) {
	env := newSLAEnv(t)
	// The free plan (no billing row) allows 5 sites.
	env.book.siteCount[slaTeam] = 5
	ans := env.look(t, "example.com")
	if ans.Add != "limit" || ans.Limit == nil || ans.Limit.Sites != 5 || ans.Limit.Agreed || ans.Look != nil {
		t.Fatalf("at the free limit: %+v limit %+v; want add limit, 5 sites, not agreed, no look", ans, ans.Limit)
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for a team at its limit", got)
	}
	// Its own site still reads as its own: who holds the address is answered before the limit.
	if ans := env.look(t, "mine.com"); ans.Add != "yours" || ans.SiteID != slaOwnSite {
		t.Errorf("its own site at the limit: %+v; want yours", ans)
	}
	// One site fewer, and the address can be added.
	env.book.siteCount[slaTeam] = 4
	if ans := env.look(t, "example.com"); ans.Add != "ok" || ans.Limit != nil {
		t.Errorf("one under the limit: %+v; want ok", ans)
	}

	// A limit agreed in an accepted offer says so: the remedy is not an upgrade.
	agreed := 2
	env.book.plan[slaTeam], env.book.offerOf[slaTeam] = "business", "offer-1"
	env.book.offers["offer-1"] = &database.BillingOffer{SiteLimit: &agreed}
	env.book.siteCount[slaTeam] = 2
	ans = env.look(t, "moved.net")
	if ans.Add != "limit" || ans.Limit == nil || ans.Limit.Sites != 2 || !ans.Limit.Agreed {
		t.Errorf("at an agreed limit: %+v limit %+v; want add limit, 2 sites, agreed", ans, ans.Limit)
	}
}

// slaOffers are the accepted offers slaTeamBook answers GetBillingOffer from. The Community Edition has no billing
// (site_lookup_app_offers_community_test.go).
type slaOffers = map[string]*database.BillingOffer
