package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// An event condition leaves every card's imported days out, as a pageview filter does: an import has no visitor
// to test (design 15-11-2026-event-and-outbound-link-filter-design.md §6.3).
func TestPlanMergePageLeavesImportedDaysOutUnderAnEventCondition(t *testing.T) {
	scope := &database.ImportScope{SiteID: "s", Timezone: "UTC",
		Coverage: &database.ImportCoverage{ImportID: "i", Source: "test", RangeStart: "2026-01-01", Through: "2026-06-30"}}
	pf := database.PageFilters{Events: []database.EventCondition{{Match: database.EventMatchIs, Events: []string{"signup"}}}}
	in := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	plan, err := scope.PlanMergePage(context.Background(), in, in.AddDate(0, 0, 7).Add(-time.Microsecond), pf)
	if err != nil || !plan.Filtered || plan.Merges() {
		t.Errorf("imported days in range: plan %+v (%v), want Filtered and nothing merged", plan, err)
	}
	out := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	plan, err = scope.PlanMergePage(context.Background(), out, out.AddDate(0, 0, 7).Add(-time.Microsecond), pf)
	if err != nil || plan.Filtered || plan.Merges() {
		t.Errorf("no imported day in range: plan %+v (%v), want nothing to say", plan, err)
	}
	var none *database.ImportScope
	if plan, err := none.PlanMergePage(context.Background(), in, in.AddDate(0, 0, 7), pf); err != nil || plan.Filtered {
		t.Errorf("no scope: plan %+v (%v), want the zero plan", plan, err)
	}
}
