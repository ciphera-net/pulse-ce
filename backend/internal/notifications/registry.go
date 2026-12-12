package notifications

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// payloadSchemas maps each type to a fresh instance of its payload struct.
var payloadSchemas = map[NotificationType]func() any{
	BillingPaymentFailed:        func() any { return &BillingPaymentFailedPayload{} },
	BillingPlanRenewed:          func() any { return &BillingPlanRenewedPayload{} },
	BillingUsageLimit:           func() any { return &BillingUsageLimitPayload{} },
	BillingSubscriptionCanceled: func() any { return &BillingSubscriptionCanceledPayload{} },
	BillingInvoiceSent:          func() any { return &BillingInvoiceSentPayload{} },
	BillingCreditNote:           func() any { return &BillingCreditNotePayload{} },
	BillingPageview80:           func() any { return &BillingUsageLimitPayload{} },
	BillingPageview90:           func() any { return &BillingUsageLimitPayload{} },
	BillingPageview100:          func() any { return &BillingUsageLimitPayload{} },
	UptimeMonitorDown:           func() any { return &UptimeMonitorDownPayload{} },
	UptimeMonitorRecovered:      func() any { return &UptimeMonitorRecoveredPayload{} },
	UptimeSSLExpiring:           func() any { return &UptimeSSLExpiringPayload{} },
	SecurityNewDeviceLogin:      func() any { return &SecurityNewDeviceLoginPayload{} },
	SecurityPasswordChange:      func() any { return &SecurityPasswordChangedPayload{} },
	Security2FAEnabled:          func() any { return &Security2FAEnabledPayload{} },
	SecurityAPIKeyCreated:       func() any { return &SecurityAPIKeyCreatedPayload{} },
	SiteAdded:                   func() any { return &SiteAddedPayload{} },
	SiteInstallSilent:           func() any { return &SiteInstallSilentPayload{} },
	SiteInstallRecovered:        func() any { return &SiteInstallRecoveredPayload{} },
	SiteEventsRejected:          func() any { return &SiteEventsRejectedPayload{} },
	SitePagesDecayed:            func() any { return &SitePagesDecayedPayload{} },
	SiteExportReady:             func() any { return &SiteExportReadyPayload{} },
	SitePagespeedDrop:           func() any { return &SitePagespeedDropPayload{} },
	SitePagespeedRecovered:      func() any { return &SitePagespeedRecoveredPayload{} },
	SiteImportCompleted:         func() any { return &SiteImportCompletedPayload{} },
	SiteImportStopped:           func() any { return &SiteImportStoppedPayload{} },
	SiteReportReady:             func() any { return &SiteReportReadyPayload{} },
	SiteTrafficSpike:            func() any { return &SiteTrafficAnomalyPayload{} },
	SiteTrafficDrop:             func() any { return &SiteTrafficAnomalyPayload{} },
	SiteContentDecay:            func() any { return &SiteContentDecayPayload{} },
	SiteTrafficFell:             func() any { return &SiteTrafficChangePayload{} }, // retired 06-11-2026
	SiteTrafficRose:             func() any { return &SiteTrafficChangePayload{} }, // retired 06-11-2026
	TeamMemberInvited:           func() any { return &TeamMemberInvitedPayload{} },
	TeamMemberJoined:            func() any { return &TeamMemberJoinedPayload{} },
	TeamRoleChanged:             func() any { return &TeamRoleChangedPayload{} },
	TeamMemberJoinedViaLink:     func() any { return &TeamMemberJoinedViaLinkPayload{} },
	SystemAnnouncement:          func() any { return &SystemAnnouncementPayload{} },
	SystemMaintenance:           func() any { return &SystemMaintenancePayload{} },
	LifecycleNoSite:             func() any { return &LifecycleNoSitePayload{} },
	LifecycleFirstData:          func() any { return &LifecycleFirstDataPayload{} },
	LifecycleInstallStalled:     func() any { return &LifecycleInstallStalledPayload{} },
	LifecycleInstallNote:        func() any { return &LifecycleInstallStalledPayload{} }, // the same schema
	LifecycleInstallFinal:       func() any { return &LifecycleInstallStalledPayload{} }, // the same schema
	LifecycleInstallLive:        func() any { return &LifecycleInstallStalledPayload{} }, // the same schema
	LifecycleInstallLast:        func() any { return &LifecycleInstallStalledPayload{} }, // the same schema
	LifecycleWelcomeNote:        func() any { return &LifecycleWelcomeNotePayload{} },
	LifecycleDormant:            func() any { return &LifecycleDormantPayload{} },
	SummaryWeekly:               func() any { return &SummaryWeeklyPayload{} },
	SummaryMonthly:              func() any { return &SummaryMonthlyPayload{} },
	SummaryYearly:               func() any { return &SummaryYearlyPayload{} },
	SummaryDaily:                func() any { return &SummaryDailyPayload{} },
	SiteIntegrationStopped:      func() any { return &SiteIntegrationStoppedPayload{} },
	SiteIntegrationReady:        func() any { return &SiteIntegrationReadyPayload{} },
	BillingPlanEnding:           func() any { return &BillingPlanEndingPayload{} },
	BillingPlanEnded:            func() any { return &BillingPlanEndedPayload{} },
	BillingRenewalUpcoming:      func() any { return &BillingRenewalUpcomingPayload{} },
	BillingPaymentReminder:      func() any { return &BillingPaymentReminderPayload{} },
	SiteInstallStillSilent:      func() any { return &SiteInstallSilentPayload{} }, // the "went quiet" email's schema
	UptimeSSLExpiringSoon:       func() any { return &UptimeSSLExpiringPayload{} }, // the 14-day email's schema
	UptimeSSLExpired:            func() any { return &UptimeSSLExpiringPayload{} }, // the 14-day email's schema
	UptimeMonitorStillDown:      func() any { return &UptimeMonitorStillDownPayload{} },
	UptimeDomainExpiring:        func() any { return &UptimeDomainExpiringPayload{} },
	UptimeAlertsOff:             func() any { return &UptimeAlertsOffPayload{} },
	SiteGoalFirstConversion:     func() any { return &SiteGoalFirstConversionPayload{} },
	SiteBestDay:                 func() any { return &SiteBestDayPayload{} },
	SiteVisitMilestone:          func() any { return &SiteVisitMilestonePayload{} },
	SitePerformanceFirstReport:  func() any { return &SitePerformanceReportPayload{} },
	SitePerformanceReport:       func() any { return &SitePerformanceReportPayload{} }, // the same schema
	SiteShareLinkEnabled:        func() any { return &SiteShareLinkEnabledPayload{} },
	BillingCardExpiring:         func() any { return &BillingCardExpiringPayload{} },
	BillingPaymentMethodUpdated: func() any { return &BillingPaymentMethodUpdatedPayload{} },
	BillingRetriesEnded:         func() any { return &BillingRetriesEndedPayload{} },
	BillingOfferMade:            func() any { return &BillingOfferPayload{} },
	BillingOfferEnding:          func() any { return &BillingOfferPayload{} },
	AccountInactiveWarning:      func() any { return &AccountInactiveWarningPayload{} },
	AccountInactiveDeleted:      func() any { return &AccountInactiveDeletedPayload{} },
	AccountDataDeletionNotice:   func() any { return &AccountDataDeletionNoticePayload{} },
	IdentitySetupLink:           func() any { return &IdentitySetupLinkPayload{} },
}

// KnownTypes returns every notification type the registry knows about, sorted.
//
// Exists so that a test in another package can be EXHAUSTIVE over the type set
// rather than over a list someone remembered to update. Go has no enum
// reflection, so the only defensible source of "all of them" is a table the
// code already depends on for something else — this one, which a type must be
// in to be storable at all.
//
// The send-suppression decision (internal/jobs.suppressibleFor) is the caller
// that needs it: it is a per-type security judgement, and a type that slipped
// into the product without one would silently take the default.
func KnownTypes() []NotificationType {
	out := make([]NotificationType, 0, len(payloadSchemas))
	for t := range payloadSchemas {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ValidatePayload verifies that `payload` decodes cleanly into the struct registered
// for `typ`, rejects unknown fields (DisallowUnknownFields), and ensures all schema
// fields are present (round-trip field-count check). Returns nil if valid.
func ValidatePayload(typ NotificationType, payload json.RawMessage) error {
	factory, ok := payloadSchemas[typ]
	if !ok {
		return fmt.Errorf("unknown notification type: %s", typ)
	}

	target := factory()
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fmt.Errorf("payload does not match schema for %s: %w", typ, err)
	}

	// Round-trip check: missing required fields would leave zero values. Detect by
	// comparing re-encoded output field count to input field count.
	reEncoded, err := json.Marshal(target)
	if err != nil {
		return err
	}
	var inputMap, outputMap map[string]any
	_ = json.Unmarshal(payload, &inputMap)
	_ = json.Unmarshal(reEncoded, &outputMap)
	if len(inputMap) != len(outputMap) {
		return fmt.Errorf("payload missing required fields for %s", typ)
	}
	return nil
}
