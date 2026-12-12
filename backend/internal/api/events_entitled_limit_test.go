//go:build !community

package api

import (
	"context"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// EntitlementLimitLoader (PULSE-166) is the one billing read
// ratelimit.EntitledSiteLimiter makes on a cache miss. mockSubscriptionStore
// (billing_handlers_test.go) already implements GetOrganizationBilling, which is
// the entire EntitlementBillingStore surface, so it doubles as the fake here.

func TestEntitlementLimitLoader_NoBillingRowResolvesFreeLimit(t *testing.T) {
	store := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return nil, nil // no organization_billing row
		},
	}
	loader := EntitlementLimitLoader(store)

	got, err := loader(context.Background(), "org-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != billing.FreeEventLimit {
		t.Errorf("no billing row: got %d, want the free limit %d", got, billing.FreeEventLimit)
	}
}

// TestEntitlementLimitLoader_GrantResolvesPlanLimit is a granted plan's shape: plan
// business, pageview_limit 20,000,000, an empty billing_subscription_id — a
// Warden grant, no Mollie subscription, no last_payment_at.
func TestEntitlementLimitLoader_GrantResolvesPlanLimit(t *testing.T) {
	store := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return &database.OrganizationBilling{
				OrganizationID:        orgID,
				PlanID:                "business",
				SubscriptionStatus:    "active",
				PageviewLimit:         20_000_000,
				BillingSubscriptionID: "", // grant, not a paid subscription
			}, nil
		},
	}
	loader := EntitlementLimitLoader(store)

	got, err := loader(context.Background(), "org-granted")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 20_000_000 {
		t.Errorf("grant: got %d, want the granted plan limit 20000000", got)
	}
}

func TestEntitlementLimitLoader_SubscribedResolvesPlanLimit(t *testing.T) {
	store := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return &database.OrganizationBilling{
				OrganizationID:        orgID,
				SubscriptionStatus:    "active",
				PageviewLimit:         1_000_000,
				BillingSubscriptionID: "sub_123",
			}, nil
		},
	}
	loader := EntitlementLimitLoader(store)

	got, err := loader(context.Background(), "org-2")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 1_000_000 {
		t.Errorf("subscribed: got %d, want 1000000", got)
	}
}

func TestEntitlementLimitLoader_CanceledResolvesFreeLimit(t *testing.T) {
	store := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return &database.OrganizationBilling{
				OrganizationID:     orgID,
				SubscriptionStatus: "canceled",
				PageviewLimit:      2_000_000, // stale limit must not leak through a canceled sub
			}, nil
		},
	}
	loader := EntitlementLimitLoader(store)

	got, err := loader(context.Background(), "org-3")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != billing.FreeEventLimit {
		t.Errorf("canceled: got %d, want the free limit %d", got, billing.FreeEventLimit)
	}
}

func TestEntitlementLimitLoader_DBErrorPropagates(t *testing.T) {
	wantErr := errors.New("connection refused")
	store := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return nil, wantErr
		},
	}
	loader := EntitlementLimitLoader(store)

	_, err := loader(context.Background(), "org-4")
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("error does not wrap the underlying DB error: %v", err)
	}
}
