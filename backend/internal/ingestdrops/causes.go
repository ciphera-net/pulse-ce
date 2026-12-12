package ingestdrops

import "github.com/ciphera/pulse-backend/internal/database"

// This file is the ONE place the eight-reason internal taxonomy is collapsed
// into the words a customer may see. Two surfaces read it — the customer
// endpoint GET /sites/:id/ingest-health and (Phase 2c) the producer that
// announces the same fact as a notification — and they must not be able to
// disagree, because a card saying "your events were rejected" next to a tab
// saying nothing was is the intent-vs-deployment trap this estate has already
// paid for once in `script_features`.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 THE THREE STRINGS BELOW ARE THE WHOLE AUTHORISED VOCABULARY.
// ══════════════════════════════════════════════════════════════════════════
// The reason slugs are operator taxonomy — `quarantined` names a Cerberus
// outcome — and publishing them to a site owner is the disclosure the per-site
// quarantine STATS endpoint was found leaking on 28-08-2026 (see
// internal/api/admin_ingest_drops.go:30). THREE causes were authorised in
// customer words on 14-09-2026 (design §13 Q4) and nothing else: no slug, no
// count, no day series, no reason a customer cannot act on.
//
// The same three strings are the enum in Iris's pulse.site_events_rejected.v1
// payload schema, so a producer that got a slug past this mapping would still
// be refused at produce time. Two independent gates, on purpose.

// CustomerCause is one of the three published strings. It is a distinct type
// from Reason so the compiler refuses to let one stand in for the other.
type CustomerCause string

const (
	// CausePlanCeiling: the plan's hard event ceiling was reached and events
	// past it were not stored. Actionable — upgrade, or wait for the period.
	CausePlanCeiling CustomerCause = "plan_ceiling"
	// CauseRateLimited: the site's own ingest rate limit refused a burst.
	// Actionable — the sender is sending faster than the plan allows.
	CauseRateLimited CustomerCause = "rate_limited"
	// CauseOutdatedScript: the script sent an event kind the current pipeline
	// no longer accepts. Actionable — update the snippet.
	CauseOutdatedScript CustomerCause = "outdated_script"
)

// alarmingReasons maps the THREE reasons that mean something is wrong onto
// their customer words, in the order they are published.
//
// It is an ordered slice and not a map, for a reason that would otherwise
// surface as a flapping API: Go randomises map iteration, so a map here would
// return the causes in a different order on every call and every client-side
// diff of the response would be noise.
//
// 🔴 The five reasons deliberately absent — page_rule_exclude, test_traffic,
// session_dedup, session_rate_limit, quarantined — are NOT an oversight and
// must not be added. They are Pulse working correctly: a page rule the customer
// wrote, traffic they marked as a test, a de-duplicated session, a per-session
// rate limit, a Cerberus quarantine. If they fed the boolean, every site that
// had ever configured an exclusion would report "rejected events" forever, and
// a row that is always on is a row people learn to skip.
var alarmingReasons = []struct {
	reason Reason
	cause  CustomerCause
}{
	{ReasonOverHardCeiling, CausePlanCeiling},
	{ReasonSiteRateLimit, CauseRateLimited},
	{ReasonRetiredEvent, CauseOutdatedScript},
}

// CustomerCauses collapses a drop ledger into the published causes, in the
// fixed order above.
//
// It returns an EMPTY slice, never nil: a nil slice marshals to
// `"causes": null`, and a `.map()` on null throws in the browser — the
// production incident the admin endpoint's own buckets field caused on the day
// it shipped (internal/database/ingest_drops.go:160-172).
func CustomerCauses(days []database.SiteIngestDropDay) []CustomerCause {
	out := []CustomerCause{}
	for _, m := range alarmingReasons {
		for _, d := range days {
			// ⚠️ `Byreas` really is the field's name (database/ingest_drops.go:44);
			// its JSON tag is the correct `by_reason`.
			if d.Byreas[string(m.reason)] > 0 {
				out = append(out, m.cause)
				break
			}
		}
	}
	return out
}

// AlarmingReasonSlugs is the three internal reasons, for a fleet-level query
// that needs to narrow candidates before the per-site call. Exported as slugs
// rather than as the mapping so a caller cannot accidentally publish one.
func AlarmingReasonSlugs() []string {
	out := make([]string, 0, len(alarmingReasons))
	for _, m := range alarmingReasons {
		out = append(out, string(m.reason))
	}
	return out
}
