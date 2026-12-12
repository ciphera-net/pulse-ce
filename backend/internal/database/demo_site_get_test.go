package database

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strconv"
	"testing"
)

// GetDemoSite (sites.go): the live demo site, or (nil, nil). DB-backed; selected in CI by
// ci/selectors/test/integration/internal/database/demo-site-get.txt. The demo site is ONE row per database
// (seedDemoSite refuses a leftover), so the tests that need none say so and fail loudly when one is there.

// demoSiteGetNoneOrFail fails the test, naming the row, when the database already holds a demo site: a leftover
// from a killed run would otherwise make "there is none" fail as something that reads like a bug in GetDemoSite.
func demoSiteGetNoneOrFail(t *testing.T, c *Client) {
	t.Helper()
	var id string
	err := c.getDB().QueryRow(`SELECT id FROM sites WHERE is_demo LIMIT 1`).Scan(&id)
	if err == nil {
		t.Fatalf("a demo site already exists (%s); a previous run left it, delete it first", id)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("look for an existing demo site: %v", err)
	}
}

// demoSiteGetText renders a returned site for a failure message: its id and the two columns the lookup selects on,
// not the struct with its pointers.
func demoSiteGetText(s *Site) string {
	if s == nil {
		return "nil"
	}
	deleted := "not deleted"
	if s.DeletedAt != nil {
		deleted = "deleted at " + s.DeletedAt.Format("2006-01-02T15:04:05Z07:00")
	}
	return "site " + s.ID + " (is_demo " + strconv.FormatBool(s.IsDemo) + ", " + deleted + ")"
}

// demoSiteGetDiffering names the fields in which two hydrated sites differ (none when they are equal).
func demoSiteGetDiffering(a, b *Site) []string {
	var names []string
	va, vb := reflect.ValueOf(*a), reflect.ValueOf(*b)
	for i := 0; i < va.NumField(); i++ {
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			names = append(names, va.Type().Field(i).Name)
		}
	}
	return names
}

// With no demo site there is nothing to return, and an ordinary site, live in a team of its own, is not one:
// (nil, nil), not an error, not whichever site the database happens to hold.
//
// MUTATION CHECK: drop `is_demo AND` from GetDemoSite's WHERE and this returns the ordinary site.
func TestGetDemoSiteNoneIsNilNil(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	demoSiteGetNoneOrFail(t, c)
	seedSite(t, c, seedOrg(t, c))

	got, err := c.GetDemoSite(ctx)
	if err != nil || got != nil {
		t.Errorf("GetDemoSite with no demo site = %s, %v, want nil, nil", demoSiteGetText(got), err)
	}
}

// The demo site comes back whole, scanned exactly as GetSiteByID scans it, and an ordinary site beside it in the
// same team does not take its place.
//
// MUTATION CHECK: select another column list than siteColumns, or scan with another function than scanSiteRow,
// and the row stops equalling GetSiteByID's.
func TestGetDemoSiteReturnsTheDemoSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	orgID := seedOrg(t, c)
	seedSite(t, c, orgID) // an ordinary site beside the demo in the same team
	demo := seedDemoSite(t, c, orgID)

	got, err := c.GetDemoSite(ctx)
	if err != nil {
		t.Fatalf("GetDemoSite: %v", err)
	}
	if got == nil {
		t.Fatal("GetDemoSite = nil, want the demo site")
	}
	if got.ID != demo.ID || !got.IsDemo {
		t.Errorf("GetDemoSite = site %s (is_demo %v), want the demo site %s", got.ID, got.IsDemo, demo.ID)
	}
	if got.OrganizationID == nil || *got.OrganizationID != orgID {
		t.Errorf("GetDemoSite organization = %v, want %s", got.OrganizationID, orgID)
	}
	if got.DeletedAt != nil {
		t.Errorf("GetDemoSite returned a site deleted at %v", got.DeletedAt)
	}

	// * The same row, field for field, as the by-id read hydrates (derived fields included).
	byID, err := c.GetSiteByID(ctx, demo.ID)
	if err != nil || byID == nil {
		t.Fatalf("GetSiteByID(%s) = %v, %v", demo.ID, byID, err)
	}
	if differing := demoSiteGetDiffering(got, byID); len(differing) > 0 {
		t.Errorf("GetDemoSite and GetSiteByID read the same site differently, in the fields %v", differing)
	}
}

// A soft-deleted demo site is not the live one: (nil, nil), and the same row is returned again once restored.
//
// MUTATION CHECK: drop `AND deleted_at IS NULL` from GetDemoSite's WHERE and the soft-deleted site is returned.
func TestGetDemoSiteIgnoresASoftDeletedDemoSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	orgID := seedOrg(t, c)
	demo := seedDemoSite(t, c, orgID)

	if got, err := c.GetDemoSite(ctx); err != nil || got == nil || got.ID != demo.ID {
		t.Fatalf("GetDemoSite before the soft delete = %s, %v, want the demo site %s", demoSiteGetText(got), err, demo.ID)
	}

	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, demo.ID); err != nil {
		t.Fatalf("soft-delete the demo site: %v", err)
	}
	if got, err := c.GetDemoSite(ctx); err != nil || got != nil {
		t.Errorf("GetDemoSite with the demo site soft-deleted = %s, %v, want nil, nil", demoSiteGetText(got), err)
	}

	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = NULL WHERE id = $1`, demo.ID); err != nil {
		t.Fatalf("restore the demo site: %v", err)
	}
	if got, err := c.GetDemoSite(ctx); err != nil || got == nil || got.ID != demo.ID {
		t.Errorf("GetDemoSite after the restore = %s, %v, want the demo site %s", demoSiteGetText(got), err, demo.ID)
	}
}

// A lookup that fails is an error and never "there is no demo site": the generator and the public endpoint must be
// able to tell a missing site from a database that did not answer.
func TestGetDemoSiteFailureIsAnErrorNotNone(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	seedDemoSite(t, c, orgID)

	failed, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := c.GetDemoSite(failed); err == nil || got != nil {
		t.Errorf("GetDemoSite on a cancelled context = %s, %v, want nil and an error", demoSiteGetText(got), err)
	}
}
