//go:build !community

package api

import (
	"context"
	"fmt"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// agreedOfferReader is how teamSiteLimit (site_limit.go) reads the offer a team's subscription was agreed at.
type agreedOfferReader = offerReader

// agreedOfferSiteLimit is teamSiteLimit for a team whose subscription was agreed at an offer
// (organization_billing.agreed_offer_id): the offer's own site limit when it carries one, else the plan's.
func agreedOfferSiteLimit(ctx context.Context, db agreedOfferReader, ob *database.OrganizationBilling) (limit int, agreed bool, err error) {
	offer, err := db.GetBillingOffer(ctx, ob.AgreedOfferID)
	if err != nil {
		return 0, false, err
	}
	if offer == nil {
		return 0, false, fmt.Errorf("agreed offer %s not found", ob.AgreedOfferID)
	}
	return siteLimitWithOffer(ob.PlanID, offer), offer.SiteLimit != nil, nil
}

// siteLimitWithOffer is teamSiteLimit once the agreed offer has been read (nil: no agreement).
func siteLimitWithOffer(planID string, offer *database.BillingOffer) int {
	if offer != nil && offer.SiteLimit != nil {
		return *offer.SiteLimit
	}
	return plans.SiteLimit(planID)
}
