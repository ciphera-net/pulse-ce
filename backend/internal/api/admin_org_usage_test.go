//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	billingpkg "github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
)

// fakeUsageStore answers the usage count per team, and records the window it was asked for.
type fakeUsageStore struct {
	mu      sync.Mutex
	counts  map[string]int64
	fail    map[string]bool
	windows map[string][2]time.Time
}

func (f *fakeUsageStore) GetOrgPageviewUsageRouted(_ context.Context, orgID string, start, end time.Time, _ func(context.Context) (int64, error)) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.windows == nil {
		f.windows = map[string][2]time.Time{}
	}
	f.windows[orgID] = [2]time.Time{start, end}
	if f.fail[orgID] {
		return 0, errors.New("boom")
	}
	return f.counts[orgID], nil
}

func (f *fakeUsageStore) ListAllSiteIDsByOrganizationID(context.Context, string) ([]string, error) {
	return nil, nil
}

// A free row created before 07-11-2026 still stores 5,000. The operator must see the 10,000 Pulse meters against.
func TestAdminOrgUsage_FreeRowReportsTheEntitledLimitNotTheStoredOne(t *testing.T) {
	store := &fakeUsageStore{counts: map[string]int64{"a": 4321}}
	row := &database.OrganizationBilling{OrganizationID: "a", PlanID: "free", PageviewLimit: 5000, SubscriptionStatus: ""}
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	u := resolveAdminOrgUsage(context.Background(), store, "a", row, now)

	if u.EventLimit != billingpkg.FreeEventLimit {
		t.Fatalf("event_limit = %d, want the free plan's %d (not the stored 5000)", u.EventLimit, billingpkg.FreeEventLimit)
	}
	if u.EventHardCeiling != billingpkg.FreeEventLimit*billingpkg.HardCeilingMultiplier {
		t.Fatalf("event_hard_ceiling = %d", u.EventHardCeiling)
	}
	if u.EventUsage == nil || *u.EventUsage != 4321 {
		t.Fatalf("event_usage = %v, want 4321", u.EventUsage)
	}
	if u.UsageWindowStart != "2026-11-01T00:00:00Z" || u.UsageWindowEnd != "2026-12-01T00:00:00Z" || u.UsageWindowAnchor {
		t.Fatalf("window = %s..%s anchored=%v, want the calendar month", u.UsageWindowStart, u.UsageWindowEnd, u.UsageWindowAnchor)
	}
}

// A canceled row keeps the plan it had; it is metered as free.
func TestAdminOrgUsage_CanceledRowIsMeteredAsFree(t *testing.T) {
	store := &fakeUsageStore{}
	row := &database.OrganizationBilling{OrganizationID: "c", PlanID: "business", PageviewLimit: 1_000_000, SubscriptionStatus: "canceled"}
	u := resolveAdminOrgUsage(context.Background(), store, "c", row, time.Now())
	if u.EventLimit != billingpkg.FreeEventLimit || u.EntitlementBasis != string(billingpkg.BasisCanceled) {
		t.Fatalf("got limit %d basis %q, want free / canceled", u.EventLimit, u.EntitlementBasis)
	}
}

// A paying team meters from its last payment, month by month.
func TestAdminOrgUsage_PaidRowUsesItsPlanAndPaymentAnchor(t *testing.T) {
	store := &fakeUsageStore{}
	paid := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	row := &database.OrganizationBilling{OrganizationID: "p", PlanID: "business", PageviewLimit: 250_000, SubscriptionStatus: "active", BillingSubscriptionID: "sub_1", LastPaymentAt: &paid}
	u := resolveAdminOrgUsage(context.Background(), store, "p", row, time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC))
	if u.EventLimit != 250_000 || u.EntitlementBasis != string(billingpkg.BasisSubscribed) {
		t.Fatalf("got %d %q", u.EventLimit, u.EntitlementBasis)
	}
	if u.UsageWindowStart != "2026-11-15T09:00:00Z" || !u.UsageWindowAnchor {
		t.Fatalf("window start %s anchored=%v, want 15 Nov from the payment", u.UsageWindowStart, u.UsageWindowAnchor)
	}
}

// No billing row: free, and still counted.
func TestAdminOrgUsage_NoBillingRow(t *testing.T) {
	store := &fakeUsageStore{counts: map[string]int64{"n": 7}}
	u := resolveAdminOrgUsage(context.Background(), store, "n", nil, time.Now())
	if u.EventLimit != billingpkg.FreeEventLimit || u.EntitlementBasis != string(billingpkg.BasisNoBillingRow) || u.EventUsage == nil || *u.EventUsage != 7 {
		t.Fatalf("got %+v", u)
	}
}

// A failed count is null with an error, never a zero; the encoded row carries `event_usage: null`.
func TestAdminOrgUsage_FailedCountIsNullNotZero(t *testing.T) {
	store := &fakeUsageStore{fail: map[string]bool{"f": true}}
	u := resolveAdminOrgUsage(context.Background(), store, "f", nil, time.Now())
	if u.EventUsage != nil || u.EventUsageError == nil {
		t.Fatalf("got usage %v error %v, want nil and a message", u.EventUsage, u.EventUsageError)
	}
	row := map[string]json.RawMessage{"organization_id": json.RawMessage(`"f"`)}
	if err := mergeAdminOrgUsage(row, u); err != nil {
		t.Fatal(err)
	}
	if string(row["event_usage"]) != "null" {
		t.Fatalf("event_usage encoded as %s, want null", row["event_usage"])
	}
	if _, ok := row["event_usage_error"]; !ok {
		t.Fatal("event_usage_error missing")
	}
	if string(row["organization_id"]) != `"f"` {
		t.Fatal("existing key changed")
	}
}

// The live count says when it was counted: now.
func TestAdminOrgUsage_LiveCountIsStampedNow(t *testing.T) {
	store := &fakeUsageStore{counts: map[string]int64{"l": 5}}
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	u := resolveAdminOrgUsage(context.Background(), store, "l", nil, now)
	if u.UsageMeasuredAt == nil || *u.UsageMeasuredAt != "2026-11-27T12:00:00Z" {
		t.Fatalf("usage_measured_at = %v, want now", u.UsageMeasuredAt)
	}
}

// ── the list: the usage checker's stored measurement, for the current window only ──

var listNow = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func freeRow(id string) *database.OrganizationBilling {
	return &database.OrganizationBilling{OrganizationID: id, PlanID: "free", PageviewLimit: 5000}
}

// A measurement of this month is the list's count, with the entitled limit and the time it was measured.
func TestStoredAdminOrgUsage_ThisWindowIsUsed(t *testing.T) {
	measured := time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)
	stored := &database.WorkspaceUsage{
		WindowStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Pageviews: 4321, PlanLimit: 10000, MeasuredAt: measured,
	}
	u := storedAdminOrgUsage(freeRow("a"), stored, listNow)
	if u.EventLimit != billingpkg.FreeEventLimit {
		t.Fatalf("event_limit = %d, want the free plan's %d (not the stored 5000)", u.EventLimit, billingpkg.FreeEventLimit)
	}
	if u.EventUsage == nil || *u.EventUsage != 4321 || u.EventUsageError != nil {
		t.Fatalf("event_usage = %v (error %v), want 4321", u.EventUsage, u.EventUsageError)
	}
	if u.UsageMeasuredAt == nil || *u.UsageMeasuredAt != "2026-11-27T06:00:00Z" {
		t.Fatalf("usage_measured_at = %v, want the checker's measurement time", u.UsageMeasuredAt)
	}
}

// Last month's measurement is not this month's count: null, with no error (not yet measured in this window).
func TestStoredAdminOrgUsage_AnotherWindowIsNotUsed(t *testing.T) {
	stored := &database.WorkspaceUsage{
		WindowStart: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		Pageviews: 9999, PlanLimit: 10000, MeasuredAt: time.Date(2026, 10, 31, 23, 0, 0, 0, time.UTC),
	}
	u := storedAdminOrgUsage(freeRow("b"), stored, listNow)
	if u.EventUsage != nil || u.EventUsageError != nil || u.UsageMeasuredAt != nil {
		t.Fatalf("a measurement of last month must not stand for this one: %+v", u)
	}
}

// A payment re-anchors a paying team's window: a measurement of the window before it is not this one's, even though
// that window has not ended.
func TestStoredAdminOrgUsage_ReanchoredWindowIsNotUsed(t *testing.T) {
	paid := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	row := &database.OrganizationBilling{OrganizationID: "c", PlanID: "business", PageviewLimit: 250000,
		SubscriptionStatus: "active", BillingSubscriptionID: "sub_1", LastPaymentAt: &paid}
	stored := &database.WorkspaceUsage{
		WindowStart: time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC),
		Pageviews: 120000, PlanLimit: 250000, MeasuredAt: time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC),
	}
	u := storedAdminOrgUsage(row, stored, listNow)
	if u.EventUsage != nil {
		t.Fatalf("the window before the payment is not this one's: %+v", u)
	}
	// The same team, measured after the payment, in the new window: used.
	stored.WindowStart, stored.WindowEnd = paid, paid.AddDate(0, 1, 0)
	if u := storedAdminOrgUsage(row, stored, listNow); u.EventUsage == nil || *u.EventUsage != 120000 {
		t.Fatalf("a measurement of the current anchored window must be used: %+v", u)
	}
}

// Never measured: null, no error.
func TestStoredAdminOrgUsage_NoMeasurement(t *testing.T) {
	u := storedAdminOrgUsage(freeRow("d"), nil, listNow)
	if u.EventUsage != nil || u.EventUsageError != nil || u.EventLimit != billingpkg.FreeEventLimit {
		t.Fatalf("got %+v", u)
	}
}

// Through the real list route and the real table: a stored measurement of the current window is the row's count, a
// team with none reads null, and the stored 5,000 never becomes the limit. DB-backed (dbtesting skips it without a
// test database); selected by ci/selectors/test/integration/internal/api/admin-org-usage.txt.
func TestListAdminOrgsHandler_UsageFromTheStoredMeasurement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := orgDirectoryRouter(db, cfg)

	measured := seedBilledOrgWithDirectoryRow(t, db)
	unmeasured := seedBilledOrgWithDirectoryRow(t, db)
	start, end := billingpkg.CalendarMonth(time.Now())
	if err := db.RecordWorkspaceUsage(context.Background(), measured, start, end, 4321, 10000, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatalf("seed workspace usage: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM workspace_usage WHERE organization_id = $1`, measured) })

	w := getInternalAdmin(t, r, "/internal/admin/orgs")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Organizations []map[string]any `json:"organizations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	found := 0
	for _, row := range resp.Organizations {
		switch row["organization_id"] {
		case measured:
			found++
			if row["event_usage"] != float64(4321) || row["usage_measured_at"] == nil {
				t.Errorf("measured team: event_usage %v, usage_measured_at %v", row["event_usage"], row["usage_measured_at"])
			}
			if row["event_limit"] != float64(billingpkg.FreeEventLimit) {
				t.Errorf("measured team: event_limit %v, want %d", row["event_limit"], billingpkg.FreeEventLimit)
			}
		case unmeasured:
			found++
			if v, ok := row["event_usage"]; !ok || v != nil {
				t.Errorf("unmeasured team: event_usage present=%v value=%v, want the key with null", ok, v)
			}
			if _, ok := row["event_usage_error"]; ok {
				t.Errorf("unmeasured team carries an error; not measured yet is not a failure")
			}
		}
	}
	if found != 2 {
		t.Fatalf("found %d of the 2 seeded teams in the list", found)
	}
}
