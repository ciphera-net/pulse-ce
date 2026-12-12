//go:build community

package api

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// The Community Edition has no billing, so no team's subscription was agreed at an offer: teamSiteLimit
// (site_limit.go) never needs to read one, and its plan's limit is the answer.

type agreedOfferReader interface{}

func agreedOfferSiteLimit(_ context.Context, _ agreedOfferReader, ob *database.OrganizationBilling) (limit int, agreed bool, err error) {
	return plans.SiteLimit(ob.PlanID), false, nil
}
