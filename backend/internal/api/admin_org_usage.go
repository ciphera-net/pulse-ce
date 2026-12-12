//go:build !community

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	billingpkg "github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// adminOrgUsage is what an operator needs to answer "how close is this team to its allowance": the limit Pulse
// actually meters against, and the events counted in the current window.
//
// 🔴 `pageview_limit` on the billing row is NOT that limit. A canceled row keeps the plan it had while it is metered as
// free; and until 28-11-2026 every free team read 5,000 while the free plan is 10,000 events (billing.FreeEventLimit):
// no free team had a billing row (production held four, all paid), and the 5,000 was the admin list's own default for a
// missing row, the number the two inserts that create a free row also wrote. Warden showed that column on every free
// team. The three now write billingstate.FreeEventLimit, and the limit Warden shows is still this one: the limit and the
// window come from billing.ResolveEntitlement and billing.UsageWindow, the calls GetSubscriptionHandler and the usage
// checker make, so the operator's number, the customer's billing page and enforcement cannot disagree.
//
// 🔑 TWO SOURCES FOR THE COUNT, by the size of the question.
//
//   - One team (GET /internal/admin/orgs/:id): counted NOW, one query, as the customer's own billing page does.
//   - Every team (GET /internal/admin/orgs): the usage checker's last measurement (workspace_usage, written every 6
//     hours by the pass that already counts every team), one Postgres read for the whole list. Counting live here
//     ran one ClickHouse count per team on every list load, on the dashboards' pool, and a slow ClickHouse made the
//     whole list late: the list also feeds the team pickers of three other Warden pages, which then broke with it.
//     A stored count is used only for the team's CURRENT window (a measurement of last month, or of the window
//     before a payment re-anchored it, is not this one's), and says when it was measured.
//
// A count that could not be read is null with `event_usage_error`, never 0: "nothing counted" and "could not count"
// are opposite answers. A count not yet measured in this window is null with neither.
type adminOrgUsage struct {
	EventLimit        int64   `json:"event_limit"`
	EventHardCeiling  int64   `json:"event_hard_ceiling"`
	EntitlementBasis  string  `json:"entitlement_basis"`
	EventUsage        *int64  `json:"event_usage"`
	EventUsageError   *string `json:"event_usage_error,omitempty"`
	UsageMeasuredAt   *string `json:"usage_measured_at,omitempty"`
	UsageWindowStart  string  `json:"usage_window_start"`
	UsageWindowEnd    string  `json:"usage_window_end"`
	UsageWindowAnchor bool    `json:"usage_window_anchored"`
}

// adminUsageTimeout bounds the team page's live count.
const adminUsageTimeout = 8 * time.Second

// entitlementAndWindow is the limit and the current window of a team, and the window's bounds. billing nil means the
// team has no billing row.
func entitlementAndWindow(b *database.OrganizationBilling, now time.Time) (adminOrgUsage, time.Time, time.Time) {
	var ent billingpkg.Entitlement
	if b == nil {
		ent = billingpkg.ResolveEntitlement(billingpkg.EntitlementInput{HasBillingRow: false})
	} else {
		ent = billingpkg.ResolveEntitlement(billingpkg.EntitlementInputForRow(b.SubscriptionStatus, b.PageviewLimit, b.BillingSubscriptionID))
	}
	start, end, anchored := billingpkg.UsageWindow(now, b.UsageAnchor())
	return adminOrgUsage{
		EventLimit:        ent.PlanLimit,
		EventHardCeiling:  ent.HardCeiling,
		EntitlementBasis:  string(ent.Basis),
		UsageWindowStart:  start.UTC().Format(time.RFC3339),
		UsageWindowEnd:    end.UTC().Format(time.RFC3339),
		UsageWindowAnchor: anchored,
	}, start, end
}

// resolveAdminOrgUsage counts one team's current window now: the team page.
func resolveAdminOrgUsage(ctx context.Context, db billingpkg.CHUsageStore, orgID string, b *database.OrganizationBilling, now time.Time) adminOrgUsage {
	out, start, end := entitlementAndWindow(b, now)
	uctx, cancel := context.WithTimeout(ctx, adminUsageTimeout)
	defer cancel()
	n, err := getOrgPageviewUsage(uctx, db, orgID, start, end)
	if err != nil {
		slog.Warn("admin org usage: count failed", "component", "admin", "orgID", orgID, "error", err)
		msg := "The event count could not be read."
		out.EventUsageError = &msg
		return out
	}
	measured := now.UTC().Format(time.RFC3339)
	out.EventUsage, out.UsageMeasuredAt = &n, &measured
	return out
}

// storedAdminOrgUsage is one list row's usage from the checker's last measurement. stored nil means the team was
// never measured; a measurement of another window than the current one is not used.
func storedAdminOrgUsage(b *database.OrganizationBilling, stored *database.WorkspaceUsage, now time.Time) adminOrgUsage {
	out, start, _ := entitlementAndWindow(b, now)
	if stored == nil || !sameInstant(stored.WindowStart, start) || !stored.WindowEnd.After(now) {
		return out
	}
	n := stored.Pageviews
	measured := stored.MeasuredAt.UTC().Format(time.RFC3339)
	out.EventUsage, out.UsageMeasuredAt = &n, &measured
	return out
}

// sameInstant reports whether a stored window start is the current window's start, to the microsecond: both are
// computed the same way (a calendar month's first instant, or the meter's anchor, OrganizationBilling.UsageAnchor,
// rolled forward by months) from values Postgres stores at microsecond precision.
func sameInstant(stored, current time.Time) bool {
	return stored.Truncate(time.Microsecond).Equal(current.Truncate(time.Microsecond))
}

// mergeAdminOrgUsage adds the usage keys to one encoded list row.
func mergeAdminOrgUsage(row map[string]json.RawMessage, u adminOrgUsage) error {
	raw, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("encode usage: %w", err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return fmt.Errorf("decode usage: %w", err)
	}
	for k, v := range keys {
		row[k] = v
	}
	return nil
}

// listAdminOrgUsages is every list row's usage, from one read of the stored measurements. A failed read marks every
// row with the error and the list still answers: the list's names are what three other pages need.
func listAdminOrgUsages(ctx context.Context, db *database.Client, orgs []*database.OrganizationBilling, now time.Time) []adminOrgUsage {
	ids := make([]string, len(orgs))
	for i, o := range orgs {
		ids[i] = o.OrganizationID
	}
	stored, err := db.ListWorkspaceUsage(ctx, ids)
	out := make([]adminOrgUsage, len(orgs))
	for i, o := range orgs {
		if err != nil {
			out[i], _, _ = entitlementAndWindow(o, now)
			msg := "The stored event counts could not be read."
			out[i].EventUsageError = &msg
			continue
		}
		var s *database.WorkspaceUsage
		if u, ok := stored[o.OrganizationID]; ok {
			s = &u
		}
		out[i] = storedAdminOrgUsage(o, s, now)
	}
	if err != nil {
		slog.Warn("admin org list: stored usage read failed", "component", "admin", "error", err)
	}
	return out
}
