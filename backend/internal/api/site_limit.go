package api

import (
	"context"
	"fmt"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// teamSiteLimit is how many sites a team may have (0: no cap, as plans.SiteLimit answers for legacy plan ids): the
// site limit of the offer its current subscription was created at (organization_billing.agreed_offer_id) while that
// agreement holds, else its plan's (ruling D12, 03-12-2026: the site limit comes with the offer; plan
// an internal note §6a). The agreement is cleared by any plan change and
// when the subscription ends (migration 286), so the team falls back to its plan's limit at exactly those moments;
// sites it already has stay.
//
// agreed reports that the limit is the offer's own (it carried a site limit), which the refusal at the limit words
// differently (siteLimitRefusal). No billing row is the free tier. An agreement whose offer cannot be read is an error,
// never a quiet fall back to the plan's lower limit, which would refuse a site the team pays for.
func teamSiteLimit(ctx context.Context, db agreedOfferReader, ob *database.OrganizationBilling) (limit int, agreed bool, err error) {
	if ob == nil {
		return plans.SiteLimit("free"), false, nil
	}
	if ob.AgreedOfferID == "" {
		return plans.SiteLimit(ob.PlanID), false, nil
	}
	return agreedOfferSiteLimit(ctx, db, ob)
}

// siteLimitReader is what readSiteLimit asks the database.
type siteLimitReader interface {
	agreedOfferReader
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	ListSitesByOrganizationID(ctx context.Context, orgID string) ([]*database.Site, error)
}

// siteLimit is a team's site limit and where the team stands against it.
type siteLimit struct {
	// PlanID is the team's plan ("free" with no billing row).
	PlanID string
	// Limit is teamSiteLimit's answer (0: no cap), Agreed whether it is an accepted offer's own.
	Limit  int
	Agreed bool
	// Reached: the team has as many live sites as the limit allows, or more.
	Reached bool
}

// readSiteLimit is the one reading of "may this team add a site": POST /sites refuses at it
// (PLAN_LIMIT_EXCEEDED), and the app's look-up says it before the person presses "Add site".
func readSiteLimit(ctx context.Context, db siteLimitReader, orgID string) (siteLimit, error) {
	billing, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		return siteLimit{}, fmt.Errorf("read the team's billing: %w", err)
	}
	out := siteLimit{PlanID: "free"}
	if billing != nil {
		out.PlanID = billing.PlanID
	}
	out.Limit, out.Agreed, err = teamSiteLimit(ctx, db, billing)
	if err != nil {
		return siteLimit{}, fmt.Errorf("read the team's site limit: %w", err)
	}
	if out.Limit > 0 {
		sites, err := db.ListSitesByOrganizationID(ctx, orgID)
		if err != nil {
			return siteLimit{}, fmt.Errorf("count the team's sites: %w", err)
		}
		out.Reached = len(sites) >= out.Limit
	}
	return out, nil
}

// siteLimitRefusal is the answer to a site added past the team's limit (403 PLAN_LIMIT_EXCEEDED). The dashboard shows
// it as it stands. A limit agreed in an offer is worded as ruling D16 (03-12-2026) has it: a list plan would not
// raise it, so the remedy is Ciphera, not an upgrade.
func siteLimitRefusal(planID string, limit int, agreed bool) string {
	if agreed {
		return fmt.Sprintf("Agreed limit reached (%d sites). Contact Ciphera to add more sites.", limit)
	}
	return fmt.Sprintf("%s plan is limited to %d site(s). Please upgrade.", planID, limit)
}
