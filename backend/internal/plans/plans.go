// Package plans holds the entitlement math for every billing plan, keyed by the
// plan id string stored in organization_billing.plan_id.
//
// TWO plans are sold (decision 11-09-2026, design doc
// an internal note §4):
//
//   - "free"     — labelled Personal. 5 sites, 6 months, the smallest API budget.
//   - "business" — the one paid plan. It INHERITS the numbers the former "team"
//     plan carried (24 months, 500k API units, 5 keys) and takes team's price
//     column; it is not the old 10-site / 36-month business. 25 sites.
//
// Site limits were raised on 02-12-2026 (ruling): free 1 → 5 and business
// 5 → 25, with the granted and the retired plans moved with them so that no
// granted plan sits at or below free. SiteLimit below holds every number.
//
// "solo" and "team" are RETIRED as purchasable plans on the same date: their
// priceCatalog entries are gone, so no checkout can start on them, but their
// ids stay valid everywhere — a row that still says "solo" (one exists in
// production and it is ours) keeps the entitlements it was sold (its site
// limit rose with free's on 02-12-2026), and
// api.AllowedBillingPlanID keeps accepting the id so a grant or read never
// 400s on a legacy row. Unpriced ≠ unlisted; that is the pattern the
// grant-only tiers established, below.
//
// Four tiers are GRANT-ONLY and deliberately have no priceCatalog entry:
// "pioneer" (comp tier for early testers), "opensource" (the open-source
// program, 02-09-2026), "startups" (the startups program, 05-09-2026) and
// "nonprofit" (registered nonprofits and NGOs, 30-11-2026). They
// are entitled through AdminGrantPlan, never bought
// — "priced at €0" is forbidden in this codebase (F-A22), "not priced, entitled
// by grant" is the safe pattern. Being unpriced is what keeps them out of
// checkout; being absent from api.AllowedBillingPlanID would only keep them out
// of the GRANT handler, which is the bug pioneer shipped with.
//
// Every plan id has its OWN case arm in every switch below, on purpose. Until
// 11-09-2026 "opensource" and "startups" rode inside team's arm because they
// mirror team's numbers; the day team stopped being the reference plan, that
// coupling would have let a single edit move three tiers at once — or drop two
// of them into `default` silently. The mirror invariants are pinned by tests
// (TestOpenSourceMirrorsTeam, TestStartupsMirrorsTeam, TestNonprofitMirrorsOpenSource, TestBusinessInheritsTeam)
// rather than by sharing a case label. The plan id is never "oss": that token
// already means EU VAT One-Stop-Shop throughout this codebase. "startups" is a
// separate id rather than a reuse of "opensource" because the plan id is what
// the billing page LABELS: a startup shown as "Open Source" would be a false
// claim about the customer, and the programmes have different eligibility and
// different trades. "nonprofit" is a third id for the same reason: a nonprofit shown as "Open Source" would be a false
// claim, and its entitlements are the open-source plan's exactly (grants run a year and a person renews them).
package plans

import "github.com/ciphera/pulse-backend/internal/edition"

// PlanEndRetentionHoldDays is how long a team keeps its older data after a paid plan or a grant ends (ruling
// D16, 06-11-2026): for this many days its sites keep the retention of the plan it left, then the free plan's applies
// and the next purge deletes what is older (database.planEndRetentionHoldSet, database.siteRetentionMonths).
const PlanEndRetentionHoldDays = 30

// SiteRetentionMonths is how many months of data every site of an organization keeps: its plan's
// maximum, never a per-site setting (ruling R26, 06-11-2026). planID is the organization's
// organization_billing.plan_id, "" when it has no billing row. Every reader of a site's retention
// resolves it here, the retention purge included, so a plan change moves it by itself.
//
// No billing row, an empty id and "free" are the free tier, as everywhere else in this codebase
// (database.GetOrganizationBilling, billing.ResolveEntitlement). An id this package does not know (a
// legacy Stripe "price_…" id, or a plan added to billing before it was added here) keeps the LONGEST
// retention any plan has, never the free tier's: this value decides what the purge deletes, and
// keeping a few months too many is undone by the next purge once the id is known, while deleting a
// paying organization's data is undone by nothing.
func SiteRetentionMonths(planID string) int {
	if edition.IsCommunity() {
		return communityRetentionMonths()
	}
	if planID == "" {
		planID = "free"
	}
	if _, known := planOrder[planID]; known {
		return maxRetentionMonths(planID)
	}
	return longestRetentionMonths()
}

// longestRetentionMonths is the longest retention any known plan keeps (planOrder is the list of
// known plan ids).
func longestRetentionMonths() int {
	longest := 0
	for id := range planOrder {
		if m := maxRetentionMonths(id); m > longest {
			longest = m
		}
	}
	return longest
}

// MaxRetentionMonths returns the maximum data retention months for a billing plan.
func MaxRetentionMonths(planID string) int {
	if edition.IsCommunity() {
		return communityRetentionMonths()
	}
	return maxRetentionMonths(planID)
}

func maxRetentionMonths(planID string) int {
	switch planID {
	case "business":
		return 24
	case "team":
		return 24
	case "pioneer":
		return 24
	case "opensource":
		return 24
	case "startups":
		return 24
	case "nonprofit":
		return 24
	case "solo":
		return 12
	default:
		return 6
	}
}

// SiteLimit returns the maximum number of sites for a billing plan, or 0 for
// no cap. Ruling 02-12-2026: free is 5 (it was 1) and business is 25 (it
// was 5). The granted plans (pioneer, opensource, startups, nonprofit) and the
// retired team plan follow business at 25: left at 5 and 3 they would have sat
// at or below free. The retired solo plan follows free at 5. (pioneer was
// capped at 3 from 11-07-2026 until then.) The limit is read when a site is
// added and nowhere else, so a team that moves to a plan with a lower limit
// keeps the sites it has.
// Unknown/legacy plan ids (e.g. Stripe "price_…" Pro subscriptions still in
// the wild) are deliberately uncapped — the frontend mirrors this by returning
// null in getSitesLimitForPlan, and capping them retroactively would break
// real organizations. ⚠️ That makes `default` the DANGEROUS arm here: a plan
// id that falls out of this switch becomes uncapped, not restricted.
func SiteLimit(planID string) int {
	if edition.IsCommunity() {
		return 0
	}
	switch planID {
	case "free":
		return 5
	case "solo":
		return 5
	case "pioneer":
		return 25
	case "business":
		return 25
	case "team":
		return 25
	case "opensource":
		return 25
	case "startups":
		return 25
	case "nonprofit":
		return 25
	default:
		return 0
	}
}

// APIUnitsPerMonth returns the monthly public-API budget for a billing plan,
// measured in cost units rather than requests — one call spanning a year at
// hourly granularity is not the same load as one asking for yesterday's total.
//
// Every plan gets API access, including free. That is the pricing doctrine
// (plans differ on scale, never on features) and it is a real differentiator:
// Plausible gates its Stats API to Business, GoatCounter's hosted free tier has
// no API at all, and Simple Analytics puts raw export behind its Business plan.
//
// Calibration: a Grafana board polling one aggregate metric every 60s over a
// 7-day window costs 1 unit per call, ~43k units/month. That sits comfortably
// inside business and clearly outside free — which is the intended upgrade
// signal, and it is a scale limit rather than a feature gate.
func APIUnitsPerMonth(planID string) int64 {
	if edition.IsCommunity() {
		planID = CommunityMirrorsPlan
	}
	switch planID {
	case "business":
		return 500_000
	case "team":
		return 500_000
	case "opensource":
		return 500_000
	case "startups":
		return 500_000
	case "nonprofit":
		return 500_000
	case "pioneer":
		return 250_000
	case "solo":
		return 100_000
	default:
		// * free, and any unrecognised/legacy plan id. Deliberately the smallest
		// * budget: an unknown plan must not inherit the largest allowance.
		return 10_000
	}
}

// BarryQuestionsPerMonth is how many questions a team may ask Barry, the AI analyst, in a calendar month (UTC):
// 50 on Personal, 500 on Business (ruling, 10-11-2026, PUL-78). Every plan gets Barry, as every plan gets every
// feature; the allowance is a scale limit. The legacy and granted paid plans get Business's, and free or an unknown
// id gets the smallest, as APIUnitsPerMonth does. A question costs about CHF 0.001 to 0.002 on the model chosen
// (measured 10-11-2026), so the limit guards against scripted use, not against cost.
func BarryQuestionsPerMonth(planID string) int {
	if edition.IsCommunity() {
		planID = CommunityMirrorsPlan
	}
	switch planID {
	case "business", "team", "opensource", "startups", "nonprofit", "pioneer", "solo":
		return 500
	default:
		return 50
	}
}

// MaxAPIKeys returns how many live keys an organization may hold at once.
// A cap matters because per-key rate limits multiply: without it, an org can
// widen its own burst ceiling simply by minting more credentials.
func MaxAPIKeys(planID string) int {
	if edition.IsCommunity() {
		planID = CommunityMirrorsPlan
	}
	switch planID {
	case "business":
		return 5
	case "team":
		return 5
	case "opensource":
		return 5
	case "startups":
		return 5
	case "nonprofit":
		return 5
	case "pioneer":
		return 3
	case "solo":
		return 2
	default:
		return 1
	}
}

// MaxMCPConnectionsPerMember is how many live MCP connections (connected
// assistants) one person may hold in one organization, on every plan. They are
// counted apart from API keys (ruling 24-09-2026, PULSE-52): when one
// pool held both, a Personal user who had made a key could connect no
// assistant, and a team's allowance did not grow with the team. Each
// connection is still metered like a key (the organization's monthly budget,
// at most half of it per connection, its own burst), so the per-person bound
// is what keeps one person from multiplying the burst.
const MaxMCPConnectionsPerMember = 3

// planOrder maps plan IDs to their tier level for comparison. business stays
// above team even though the numbers are now equal: it is the only plan that
// can still be bought, and IsUpgrade's sole consumer uses the order to decide
// whether a plan change fires a GSC resync, never to price anything.
//
// It is also the list of KNOWN plan ids SiteRetentionMonths reads: a plan id
// missing here keeps the longest retention, not its own.
var planOrder = map[string]int{
	"free": 0, "solo": 1, "pioneer": 2, "team": 2, "opensource": 2, "startups": 2, "nonprofit": 2, "business": 3,
}

// IsUpgrade returns true if newPlan is a higher tier than oldPlan.
func IsUpgrade(oldPlan, newPlan string) bool {
	return planOrder[newPlan] > planOrder[oldPlan]
}
