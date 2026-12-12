package notifications

import "testing"

func TestNotificationTypeCategory(t *testing.T) {
	tests := []struct {
		typ      NotificationType
		expected Category
	}{
		{BillingPaymentFailed, CategoryBilling},
		{BillingRetriesEnded, CategoryBilling},
		{UptimeMonitorDown, CategoryUptime},
		{SecurityNewDeviceLogin, CategorySecurity},
		{SiteAdded, CategorySite},
		{TeamMemberInvited, CategoryTeam},
		{SystemAnnouncement, CategorySystem},
		// * The weekly's category comes from its prefix; the monthly's is its whole key, so the two summaries are
		// * opted out of separately.
		{SummaryWeekly, CategorySummary},
		{SummaryMonthly, CategorySummaryMonthly},
		{SummaryYearly, CategorySummaryYearly},
		{SummaryDaily, CategorySummaryDaily},
		{SiteBestDay, CategorySite},
		{SiteVisitMilestone, CategorySite},
		// * The setup link files under Iris's identity category, which nobody can switch off (iris migration 065).
		{IdentitySetupLink, CategoryIdentity},
	}
	for _, tt := range tests {
		if got := tt.typ.Category(); got != tt.expected {
			t.Errorf("%s.Category() = %v, want %v", tt.typ, got, tt.expected)
		}
	}
}

func TestCategoryIsCritical(t *testing.T) {
	if !CategoryBilling.IsCritical() {
		t.Error("billing should be critical")
	}
	if !CategorySecurity.IsCritical() {
		t.Error("security should be critical")
	}
	if CategoryUptime.IsCritical() {
		t.Error("uptime should not be critical")
	}
	// * identity is critical in Iris (004): the setup link goes whatever the person's email settings say.
	if !CategoryIdentity.IsCritical() {
		t.Error("identity should be critical")
	}
}

func TestNotificationTypeCategory_RejectsInvalidShape(t *testing.T) {
	tests := []struct {
		name string
		typ  NotificationType
	}{
		{"no underscore (typo)", NotificationType("billingpaymentfailed")},
		{"bare category name", NotificationType("system")},
		{"empty string", NotificationType("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.typ.Category()
			if got != "" {
				t.Errorf("invalid type %q: Category() = %q, want \"\" (empty)", tt.typ, got)
			}
			if got.IsCritical() {
				t.Errorf("invalid type %q must NOT be critical", tt.typ)
			}
		})
	}
}
