package database_test

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * TestBaselineTimezoneChangedAt reads the audit entry the Unwatched
// * `timezone_changed` condition rests on.
// *
// * ⚠️ The entry lives in org_audit_log with the site id inside the JSONB
// * PAYLOAD, not in a column — org_audit_log is org-scoped. A query that looked
// * for a site_id column would compile, return nothing, and silently make the
// * condition unreachable.
func TestBaselineTimezoneChangedAt(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	h := database.NewBaselineHistory(c)

	at, err := h.SiteTimezoneChangedAt(t.Context(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !at.IsZero() {
		t.Fatalf("a site that never moved must return the zero time, got %v", at)
	}

	if err := c.InsertAuditLog(t.Context(), org, nil, nil, "site_timezone_changed", "site",
		map[string]string{"site_id": site.ID, "from": "UTC", "to": "Europe/Brussels"}); err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })

	at, err = h.SiteTimezoneChangedAt(t.Context(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if at.IsZero() {
		t.Fatal("the audit entry was written but not found — is the query looking for a site_id COLUMN?")
	}
	if time.Since(at) > time.Hour {
		t.Fatalf("the returned instant looks wrong: %v", at)
	}

	// A different site must not inherit it.
	otherSite := dbtesting.SeedSite(t, c, org)
	at, err = h.SiteTimezoneChangedAt(t.Context(), otherSite.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !at.IsZero() {
		t.Fatalf("another site in the same org must not inherit the change, got %v", at)
	}
}

// 🔴 TestBaselineSitesExcludeSoftDeleted pins the one clause that keeps the
// page-decay watcher off a site the customer has deleted.
//
// A soft-deleted site keeps its row for a SEVEN-DAY grace period
// (internal/retention/soft_delete_purge.go) while vanishing from every
// customer-facing read. ListBaselineSites had no `deleted_at` filter, so the
// fleet sweep went on judging it.
//
// 🔑 The sibling watcher already had this right: ListStalledSites
// (sites.go:794) opens `WHERE deleted_at IS NULL`. Two queries in one feature
// disagreeing about a filter is the tell that one of them is wrong.
//
// MUTATION CHECK: remove `WHERE deleted_at IS NULL` from ListBaselineSites and
// this fails.
func TestBaselineSitesExcludeSoftDeletedOnes(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	live := dbtesting.SeedSite(t, c, org)
	gone := dbtesting.SeedSite(t, c, org)

	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, gone.ID); err != nil {
		t.Fatalf("soft-delete: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`UPDATE sites SET deleted_at = NULL WHERE id = $1`, gone.ID) })

	sites, err := c.ListBaselineSites(t.Context())
	if err != nil {
		t.Fatalf("ListBaselineSites: %v", err)
	}

	var sawLive, sawGone bool
	for _, s := range sites {
		if s.ID == live.ID {
			sawLive = true
		}
		if s.ID == gone.ID {
			sawGone = true
		}
	}
	if !sawLive {
		t.Errorf("the live site is missing from the fleet sweep — the filter is too wide")
	}
	if sawGone {
		t.Fatalf("a SOFT-DELETED site is still in the fleet sweep. The page-decay watcher would judge "+
			"a site the customer deleted and can no longer see anywhere in the product (site %s).", gone.ID)
	}
}
