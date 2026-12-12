package notifications

import (
	"encoding/json"
	"testing"
)

// §5.2 — payload allow-list rejection: 'email' field
func TestPrivacy_RejectEmailInPayload(t *testing.T) {
	p := json.RawMessage(`{"invoice_id":"x","amount":100,"currency":"EUR","error_code":"x","retry_at":"2026-04-19T00:00:00Z","email":"alice@example.com"}`)
	if err := ValidatePayload(BillingPaymentFailed, p); err == nil {
		t.Fatal("payload with 'email' field must be rejected by ValidatePayload")
	}
}

// §5.2 — payload allow-list rejection: 'ip_address' field
func TestPrivacy_RejectIPAddressInPayload(t *testing.T) {
	p := json.RawMessage(`{"invoice_id":"x","amount":100,"currency":"EUR","error_code":"x","retry_at":"2026-04-19T00:00:00Z","ip_address":"1.2.3.4"}`)
	if err := ValidatePayload(BillingPaymentFailed, p); err == nil {
		t.Fatal("payload with 'ip_address' field must be rejected")
	}
}

// §5.2 — payload allow-list rejection: 'user_agent' field
func TestPrivacy_RejectUserAgentInPayload(t *testing.T) {
	p := json.RawMessage(`{"site_id":"x","user_agent":"Mozilla/5.0 ..."}`)
	if err := ValidatePayload(SiteAdded, p); err == nil {
		t.Fatal("payload with 'user_agent' field must be rejected")
	}
}

// §5.1 — unknown notification type rejected
func TestPrivacy_UnknownTypeRejected(t *testing.T) {
	if err := ValidatePayload(NotificationType("brand_new_unregistered_type"), json.RawMessage(`{}`)); err == nil {
		t.Fatal("unknown notification type must be rejected — no implicit registration")
	}
}

// §0.2 — types without underscore safely return empty Category (no silent miscategorization)
func TestPrivacy_MalformedTypeReturnsEmptyCategory(t *testing.T) {
	cases := []NotificationType{"billingpaymentfailed", "system", ""}
	for _, c := range cases {
		got := c.Category()
		if got != "" {
			t.Errorf("malformed type %q must return empty Category, got %q (silent miscategorization!)", c, got)
		}
		if got.IsCritical() {
			t.Errorf("malformed type %q must NOT be classified as critical", c)
		}
	}
}

// §3.3 — every NotificationType resolves to a known Category (no orphans)
func TestPrivacy_EveryTypeHasKnownCategory(t *testing.T) {
	allTypes := []NotificationType{
		BillingPaymentFailed, BillingPlanRenewed, BillingUsageLimit,
		BillingSubscriptionCanceled, BillingInvoiceSent, BillingCreditNote,
		BillingPageview80, BillingPageview90, BillingPageview100,
		UptimeMonitorDown, UptimeMonitorRecovered, UptimeSSLExpiring,
		SecurityNewDeviceLogin, SecurityPasswordChange, Security2FAEnabled, SecurityAPIKeyCreated,
		SiteAdded, SiteInstallSilent, SiteInstallRecovered, SiteEventsRejected, SiteExportReady, SitePagespeedDrop, SitePagespeedRecovered,
		SitePagesDecayed, SiteImportCompleted, SiteImportStopped, SiteReportReady,
		TeamMemberInvited, TeamMemberJoined, TeamRoleChanged,
		SystemAnnouncement, SystemMaintenance,
		LifecycleNoSite,
		LifecycleFirstData,
		LifecycleInstallStalled,
		LifecycleInstallNote,
		LifecycleInstallFinal,
		LifecycleInstallLive,
		LifecycleInstallLast,
		LifecycleWelcomeNote,
		LifecycleDormant,
		SummaryWeekly,
		SummaryMonthly,
		SummaryYearly,
		SummaryDaily,
		SiteBestDay,
		SiteVisitMilestone,
		// The performance-report emails (pulse.performance_report.v1).
		SitePerformanceFirstReport, SitePerformanceReport,
		// Wave 1 (iris migration 046).
		SiteIntegrationStopped, SiteIntegrationReady, BillingPlanEnding, BillingPlanEnded,
		BillingRenewalUpcoming, BillingPaymentReminder, SiteInstallStillSilent,
		// The journeys' next steps (iris migration 049).
		UptimeSSLExpiringSoon, UptimeSSLExpired, UptimeMonitorStillDown, BillingCardExpiring,
		// A domain expiry check's warning (iris migration 066).
		UptimeDomainExpiring,
		// A check's alerts switched off after failed sends (iris migration 067).
		UptimeAlertsOff,
		// The automatic tries of a failed payment ended (iris migration 068).
		BillingRetriesEnded,
		// The moment emails (iris migration 051).
		SiteGoalFirstConversion, SiteShareLinkEnabled,
		// The "a member joined" email (iris migration 057).
		TeamMemberJoinedViaLink,
		// A team's payment method changed.
		BillingPaymentMethodUpdated, BillingOfferMade, BillingOfferEnding,
		// The inactive-workspace rule (iris migration 055).
		AccountInactiveWarning, AccountInactiveDeleted, AccountDataDeletionNotice,
		// The setup link a person asks for on a phone (iris migration 065).
		IdentitySetupLink,
		// The retired detectors. Their producers are gone but their constants
		// and payload schemas remain, because stored production events still
		// render (92 of them under the first three) — so the category and
		// payload-schema guarantees must still hold for them. The first three
		// (18-08-2026) were missing from this literal until
		// TestPrivacy_AllTypesLiteralIsExhaustive was written, which is what
		// that test exists to prevent; the traffic watcher's two follow
		// (06-11-2026).
		SiteTrafficSpike, SiteTrafficDrop, SiteContentDecay,
		SiteTrafficFell, SiteTrafficRose,
	}
	known := map[Category]bool{
		CategoryBilling: true, CategoryUptime: true, CategorySecurity: true,
		CategorySite: true, CategoryTeam: true, CategorySystem: true,
		CategoryLifecycle: true, CategorySummary: true, CategorySummaryMonthly: true, CategorySummaryYearly: true, CategorySummaryDaily: true,
		CategoryAccount: true, CategoryIdentity: true,
	}
	for _, t1 := range allTypes {
		c := t1.Category()
		if !known[c] {
			t.Errorf("type %q resolves to unknown Category %q — privacy classification cannot apply", t1, c)
		}
	}
}

// §5.3 — every registered NotificationType has a payload schema (no untyped writes)
func TestPrivacy_EveryTypeHasPayloadSchema(t *testing.T) {
	allTypes := []NotificationType{
		BillingPaymentFailed, BillingPlanRenewed, BillingUsageLimit,
		BillingSubscriptionCanceled, BillingInvoiceSent, BillingCreditNote,
		BillingPageview80, BillingPageview90, BillingPageview100,
		UptimeMonitorDown, UptimeMonitorRecovered, UptimeSSLExpiring,
		SecurityNewDeviceLogin, SecurityPasswordChange, Security2FAEnabled, SecurityAPIKeyCreated,
		SiteAdded, SiteInstallSilent, SiteInstallRecovered, SiteEventsRejected, SiteExportReady, SitePagespeedDrop, SitePagespeedRecovered,
		SitePagesDecayed, SiteImportCompleted, SiteImportStopped, SiteReportReady,
		TeamMemberInvited, TeamMemberJoined, TeamRoleChanged,
		SystemAnnouncement, SystemMaintenance,
		LifecycleNoSite,
		LifecycleFirstData,
		LifecycleInstallStalled,
		LifecycleInstallNote,
		LifecycleInstallFinal,
		LifecycleInstallLive,
		LifecycleInstallLast,
		LifecycleWelcomeNote,
		LifecycleDormant,
		SummaryWeekly,
		SummaryMonthly,
		SummaryYearly,
		SummaryDaily,
		SiteBestDay,
		SiteVisitMilestone,
		// The performance-report emails (pulse.performance_report.v1).
		SitePerformanceFirstReport, SitePerformanceReport,
		// Wave 1 (iris migration 046).
		SiteIntegrationStopped, SiteIntegrationReady, BillingPlanEnding, BillingPlanEnded,
		BillingRenewalUpcoming, BillingPaymentReminder, SiteInstallStillSilent,
		// The journeys' next steps (iris migration 049).
		UptimeSSLExpiringSoon, UptimeSSLExpired, UptimeMonitorStillDown, BillingCardExpiring,
		// A domain expiry check's warning (iris migration 066).
		UptimeDomainExpiring,
		// A check's alerts switched off after failed sends (iris migration 067).
		UptimeAlertsOff,
		// The automatic tries of a failed payment ended (iris migration 068).
		BillingRetriesEnded,
		// The moment emails (iris migration 051).
		SiteGoalFirstConversion, SiteShareLinkEnabled,
		// The "a member joined" email (iris migration 057).
		TeamMemberJoinedViaLink,
		// A team's payment method changed.
		BillingPaymentMethodUpdated, BillingOfferMade, BillingOfferEnding,
		// The inactive-workspace rule (iris migration 055).
		AccountInactiveWarning, AccountInactiveDeleted, AccountDataDeletionNotice,
		// The setup link a person asks for on a phone (iris migration 065).
		IdentitySetupLink,
		// The retired detectors. Their producers are gone but their constants
		// and payload schemas remain, because stored production events still
		// render (92 of them under the first three) — so the category and
		// payload-schema guarantees must still hold for them. The first three
		// (18-08-2026) were missing from this literal until
		// TestPrivacy_AllTypesLiteralIsExhaustive was written, which is what
		// that test exists to prevent; the traffic watcher's two follow
		// (06-11-2026).
		SiteTrafficSpike, SiteTrafficDrop, SiteContentDecay,
		SiteTrafficFell, SiteTrafficRose,
	}
	for _, t1 := range allTypes {
		// An unregistered type rejects {} as malformed; a registered one rejects {} only for missing fields,
		// but the registry-lookup error message differs from the field-validation message.
		err := ValidatePayload(t1, json.RawMessage(`{}`))
		if err == nil {
			continue
		}
		// "unknown notification type" comes from the registry lookup miss.
		// Anything else (missing required field, decode error) means the type IS registered.
		if got := err.Error(); contains(got, "unknown notification type") {
			t.Errorf("type %q has no payload schema registered", t1)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestPrivacy_AllTypesLiteralIsExhaustive makes the two hand-written allTypes
// literals above honest.
//
// 🔴 THE HAZARD THIS CLOSES, found while adding lifecycle_no_site: neither
// TestPrivacy_EveryTypeHasKnownCategory nor TestPrivacy_EveryTypeHasPayloadSchema
// iterates the real type set. Both walk a literal somebody has to remember to
// extend, so adding a const to types.go made NEITHER of them fail — the two
// tests that exist precisely to catch an unclassified type were blind to every
// new one.
//
// KnownTypes() was written for exactly this ("so that a test in another package
// can be EXHAUSTIVE over the type set rather than over a list someone
// remembered to update") and had zero callers anywhere in the repo; its own doc
// comment names a consumer, internal/jobs.suppressibleFor, that does not exist.
// This is that caller. The literals stay, because they are readable and grouped
// by family; what changes is that forgetting to extend one is now a red test
// instead of silence.
func TestPrivacy_AllTypesLiteralIsExhaustive(t *testing.T) {
	inLiteral := map[NotificationType]bool{}
	for _, t1 := range allTypesUnderTest() {
		inLiteral[t1] = true
	}
	for _, t1 := range KnownTypes() {
		if !inLiteral[t1] {
			t.Errorf("type %q is registered but missing from the allTypes literals in this file — "+
				"add it there too, or the category and payload-schema guarantees never check it", t1)
		}
	}
	for t1 := range inLiteral {
		if _, ok := payloadSchemas[t1]; !ok {
			t.Errorf("type %q is in the allTypes literals but not in the registry", t1)
		}
	}
}

// allTypesUnderTest is the same list the two guarantee tests walk, extracted so
// the exhaustiveness check above compares against the identical set rather than
// a third copy of it.
func allTypesUnderTest() []NotificationType {
	return []NotificationType{
		BillingPaymentFailed, BillingPlanRenewed, BillingUsageLimit,
		BillingSubscriptionCanceled, BillingInvoiceSent, BillingCreditNote,
		BillingPageview80, BillingPageview90, BillingPageview100,
		UptimeMonitorDown, UptimeMonitorRecovered, UptimeSSLExpiring,
		SecurityNewDeviceLogin, SecurityPasswordChange, Security2FAEnabled, SecurityAPIKeyCreated,
		SiteAdded, SiteInstallSilent, SiteInstallRecovered, SiteEventsRejected, SiteExportReady, SitePagespeedDrop, SitePagespeedRecovered,
		SitePagesDecayed, SiteImportCompleted, SiteImportStopped, SiteReportReady,
		TeamMemberInvited, TeamMemberJoined, TeamRoleChanged,
		SystemAnnouncement, SystemMaintenance,
		LifecycleNoSite,
		LifecycleFirstData,
		LifecycleInstallStalled,
		LifecycleInstallNote,
		LifecycleInstallFinal,
		LifecycleInstallLive,
		LifecycleInstallLast,
		LifecycleWelcomeNote,
		LifecycleDormant,
		SummaryWeekly,
		SummaryMonthly,
		SummaryYearly,
		SummaryDaily,
		SiteBestDay,
		SiteVisitMilestone,
		// The performance-report emails (pulse.performance_report.v1).
		SitePerformanceFirstReport, SitePerformanceReport,
		// Wave 1 (iris migration 046).
		SiteIntegrationStopped, SiteIntegrationReady, BillingPlanEnding, BillingPlanEnded,
		BillingRenewalUpcoming, BillingPaymentReminder, SiteInstallStillSilent,
		// The journeys' next steps (iris migration 049).
		UptimeSSLExpiringSoon, UptimeSSLExpired, UptimeMonitorStillDown, BillingCardExpiring,
		// A domain expiry check's warning (iris migration 066).
		UptimeDomainExpiring,
		// A check's alerts switched off after failed sends (iris migration 067).
		UptimeAlertsOff,
		// The automatic tries of a failed payment ended (iris migration 068).
		BillingRetriesEnded,
		// The moment emails (iris migration 051).
		SiteGoalFirstConversion, SiteShareLinkEnabled,
		// The "a member joined" email (iris migration 057).
		TeamMemberJoinedViaLink,
		// A team's payment method changed.
		BillingPaymentMethodUpdated, BillingOfferMade, BillingOfferEnding,
		// The inactive-workspace rule (iris migration 055).
		AccountInactiveWarning, AccountInactiveDeleted, AccountDataDeletionNotice,
		// The setup link a person asks for on a phone (iris migration 065).
		IdentitySetupLink,
		// The retired detectors. Their producers are gone but their constants
		// and payload schemas remain, because stored production events still
		// render (92 of them under the first three) — so the category and
		// payload-schema guarantees must still hold for them. The first three
		// (18-08-2026) were missing from this literal until
		// TestPrivacy_AllTypesLiteralIsExhaustive was written, which is what
		// that test exists to prevent; the traffic watcher's two follow
		// (06-11-2026).
		SiteTrafficSpike, SiteTrafficDrop, SiteContentDecay,
		SiteTrafficFell, SiteTrafficRose,
	}
}
