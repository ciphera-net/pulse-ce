//go:build !community

package api

import (
	"context"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/billing"
)

// ─── PULSE-236 Track H — the billing_usage surface's internal/api wiring ──────────────────────
//
// Every handler in this package that reads an organization's pageview usage for a customer-
// facing number (GetSubscriptionHandler) or an enforcement decision (refreshHardCeilingFlag,
// CancelSubscriptionHandler's immediate-cancel branch) calls getOrgPageviewUsage below instead of
// db.GetOrgPageviewUsage directly, so the CH_READ_BILLING_USAGE flag governs every one of them
// from one place. This mirrors DashboardEngineConfig/SetDashboardEngineConfig immediately above
// it in dashboard_engine.go (same package-level config + setter shape, same reason: a handler
// needs the shared *chdash.Client at CALL time, set once at boot, without threading it through
// every function signature that might eventually read billing usage).

// billingUsageCHConfig is the installed, mutex-guarded config getOrgPageviewUsage reads. Zero
// value (no SetBillingUsageCHConfig call — every test in this package, and any deployment that
// never wires it) is a SAFE, fully-off config: Client nil makes billing.GetOrgPageviewUsageCH's
// own chArm return ErrCHUsageClientUnconfigured rather than panic, and that error only ever
// reaches a caller if the installed CHReadModeResolver's mode says to attempt ClickHouse at all —
// which, with no resolver installed either (also every test's default), it never does.
type billingUsageCHConfig struct {
	mu              sync.RWMutex
	client          *chdash.Client
	timeout         time.Duration
	watermarkBudget time.Duration
}

var billingUsageCH billingUsageCHConfig

// SetBillingUsageCHConfig installs the shared ClickHouse engine client and the per-attempt
// timeout/watermark budget the billing_usage surface's ClickHouse arm uses — called once at boot
// by cmd/server/main.go, reusing the SAME *chdash.Client and the SAME DashboardCHTimeout/
// DashboardCHWatermarkBudget the dashboard engine already opened and resolved (R1, plan §5: one
// ClickHouse replica, one pool to it — never a second).
func SetBillingUsageCHConfig(client *chdash.Client, timeout, watermarkBudget time.Duration) {
	billingUsageCH.mu.Lock()
	defer billingUsageCH.mu.Unlock()
	billingUsageCH.client = client
	billingUsageCH.timeout = timeout
	billingUsageCH.watermarkBudget = watermarkBudget
}

func getBillingUsageCHConfig() (*chdash.Client, time.Duration, time.Duration) {
	billingUsageCH.mu.RLock()
	defer billingUsageCH.mu.RUnlock()
	return billingUsageCH.client, billingUsageCH.timeout, billingUsageCH.watermarkBudget
}

// getOrgPageviewUsage is the billing_usage surface's call-site replacement for
// db.GetOrgPageviewUsage(ctx, orgID, start, end) everywhere in this package. db is
// billing.CHUsageStore — both *database.Client and SubscriptionStore satisfy it structurally
// (SubscriptionStore declares the same two methods for exactly this reason) — so every existing
// caller, concrete or interface-typed, swaps its GetOrgPageviewUsage call for this one with no
// other change.
func getOrgPageviewUsage(ctx context.Context, db billing.CHUsageStore, orgID string, start, end time.Time) (int64, error) {
	client, timeout, watermarkBudget := getBillingUsageCHConfig()
	return billing.GetOrgPageviewUsageCH(ctx, db, client, orgID, start, end, timeout, watermarkBudget)
}
