package database

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// CreateDemoSite (demo_site.go): the demo site in ONE statement. DB-backed; selected in CI by
// ci/selectors/test/integration/internal/database/demo-site-create.txt. The demo site is ONE row per database
// (seedDemoSite refuses a leftover), so every test here fails loudly, naming the row, when one is already there,
// and deletes what it made.

// createDemoSiteSpec is a spec no other test's site collides with: its own domain, its own owner, its own team.
func createDemoSiteSpec(orgID string) DemoSiteSpec {
	first := time.Date(2025, 9, 23, 0, 0, 0, 0, time.UTC).Add(-2 * time.Hour) // a site-local midnight in Oslo, in UTC
	return DemoSiteSpec{
		UserID:          uuid.New().String(),
		OrganizationID:  orgID,
		Domain:          "demo-create-" + uuid.New().String() + ".example",
		Name:            "Demo Create Test",
		Timezone:        "Europe/Oslo",
		RetentionMonths: 13,
		CreatedAt:       first,
		FirstEventAt:    first,
		LastEventAt:     time.Date(2026, 10, 20, 17, 30, 0, 123456000, time.UTC),
		UptimeEnabled:   true,
	}
}

// createDemoSiteOrFail creates the demo site and registers its deletion.
func createDemoSiteOrFail(t *testing.T, c *Client, spec DemoSiteSpec) *Site {
	t.Helper()
	site, err := c.CreateDemoSite(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateDemoSite: %v", err)
	}
	t.Cleanup(func() {
		if _, err := c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, site.ID); err != nil {
			t.Errorf("delete the demo site %s: %v", site.ID, err)
		}
	})
	return site
}

// The demo's row is the row CreateSite writes, field for field, except in the columns the demo is DEFINED by.
// CreateSite's own comment warns that its literals drift from the schema: this is the test that makes a change to
// either list, that the other does not follow, fail here and not in a customer's privacy settings.
//
// MUTATION CHECK: change any literal of CreateDemoSite's INSERT that CreateSite also names (collect_geo_data 'full'
// to 'country', filter_bots true to false, ...) and the row differs in a field that is not listed.
func TestCreateDemoSiteEqualsCreateSiteExceptWhereTheDemoDiffers(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	demoSiteGetNoneOrFail(t, c)
	orgID := seedOrg(t, c)

	ordinary, err := c.CreateSite(ctx, uuid.New().String(), &orgID, "ordinary-"+uuid.New().String()+".example.com", "Ordinary", "Europe/Oslo")
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, ordinary.ID) })

	demo := createDemoSiteOrFail(t, c, createDemoSiteSpec(orgID))

	// The fields the demo differs in, by design: its identity, and the seven columns the plan names. Not
	// DataRetentionMonths: like every site's, it is its team's plan's, and the two sites share a team.
	// SiteKey is identity too: every site row gets its own from the column's default (migration 289).
	mayDiffer := map[string]bool{
		"ID": true, "UserID": true, "Domain": true, "DisplayDomain": true, "Name": true, "Slug": true, "SiteKey": true,
		"AutoGroupDynamicPaths": true, "UptimeEnabled": true, "IsVerified": true,
		"IsDemo": true, "FirstEventAt": true, "LastEventAt": true, "CreatedAt": true, "UpdatedAt": true,
	}
	a, b := reflect.ValueOf(*ordinary), reflect.ValueOf(*demo)
	var unexpected []string
	for i := 0; i < a.NumField(); i++ {
		name := a.Type().Field(i).Name
		if mayDiffer[name] {
			continue
		}
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			unexpected = append(unexpected, name)
		}
	}
	if len(unexpected) > 0 {
		t.Errorf("the demo site differs from an ordinary site in %v, which are not columns the demo is defined by", unexpected)
	}

	// And the differences are the demo's, not some other value.
	if demo.AutoGroupDynamicPaths {
		t.Error("auto_group_dynamic_paths is true: the path-cardinality job would take the synthetic site")
	}
	if !demo.IsDemo {
		t.Error("is_demo is false")
	}
	// The demo site's INSERT names no site_key (demo_site.go): the column's default is what gives it one.
	if !IsSiteKey(demo.SiteKey) || !IsSiteKey(ordinary.SiteKey) || demo.SiteKey == ordinary.SiteKey {
		t.Errorf("site keys %q (demo) and %q (ordinary): each must be a key of its own", demo.SiteKey, ordinary.SiteKey)
	}
	if !demo.IsVerified {
		t.Error("is_verified is false")
	}
	if demo.IsPublic {
		t.Error("is_public is true: the demo is served by the public gate's is_demo clause, not by a share link")
	}
	if !demo.UptimeEnabled {
		t.Error("uptime_enabled is false")
	}
	// * The team has no billing row, so the free tier's 6 months; the spec's 13 goes to the stored mirror only.
	if demo.DataRetentionMonths != 6 {
		t.Errorf("DataRetentionMonths = %d, want the team's plan's (free: 6)", demo.DataRetentionMonths)
	}
	var stored int
	if err := c.getDB().QueryRow(`SELECT data_retention_months FROM sites WHERE id = $1`, demo.ID).Scan(&stored); err != nil || stored != 13 {
		t.Errorf("sites.data_retention_months = %d (%v), want the spec's 13", stored, err)
	}
	if demo.OrganizationID == nil || *demo.OrganizationID != orgID {
		t.Errorf("organization_id = %v, want %s", demo.OrganizationID, orgID)
	}
	if want := strings.ReplaceAll(demo.Domain, ".", "-"); demo.Slug != want {
		t.Errorf("slug = %q, want %q (the domain with its dots as hyphens, as CreateSite derives it)", demo.Slug, want)
	}
}

// What the spec says is what is stored, to the microsecond, and the row reads back through GetSiteByID unchanged:
// the insert returns the same hydrated site every other read does.
//
// MUTATION CHECK: write created_at from LastEventAt (or take NOW() for it) and the dates below differ.
func TestCreateDemoSiteWritesTheSpecWhole(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	demoSiteGetNoneOrFail(t, c)
	orgID := seedOrg(t, c)
	spec := createDemoSiteSpec(orgID)
	demo := createDemoSiteOrFail(t, c, spec)

	if demo.UserID != spec.UserID || demo.Domain != spec.Domain || demo.Name != spec.Name || demo.Timezone != spec.Timezone {
		t.Errorf("identity not stored as given: user %s domain %s name %q tz %s", demo.UserID, demo.Domain, demo.Name, demo.Timezone)
	}
	if !demo.CreatedAt.Equal(spec.CreatedAt) {
		t.Errorf("created_at = %s, want %s", demo.CreatedAt, spec.CreatedAt)
	}
	if demo.FirstEventAt == nil || !demo.FirstEventAt.Equal(spec.FirstEventAt) {
		t.Errorf("first_event_at = %v, want %s", demo.FirstEventAt, spec.FirstEventAt)
	}
	if demo.LastEventAt == nil || !demo.LastEventAt.Equal(spec.LastEventAt) {
		t.Errorf("last_event_at = %v, want %s", demo.LastEventAt, spec.LastEventAt)
	}
	if got := demo.DeriveInstallStatus(spec.LastEventAt.Add(time.Hour)); got != InstallStatusActive {
		t.Errorf("an hour after last_event_at the install status is %q, want %q (a stalled site is mailed)", got, InstallStatusActive)
	}
	byID, err := c.GetSiteByID(ctx, demo.ID)
	if err != nil || byID == nil {
		t.Fatalf("GetSiteByID(%s) = %v, %v", demo.ID, byID, err)
	}
	if differing := demoSiteGetDiffering(demo, byID); len(differing) > 0 {
		t.Errorf("CreateDemoSite's RETURNING and GetSiteByID read the same site differently, in the fields %v", differing)
	}
	live, err := c.GetDemoSite(ctx)
	if err != nil || live == nil || live.ID != demo.ID {
		t.Errorf("GetDemoSite = %s, %v, want the new site %s", demoSiteGetText(live), err, demo.ID)
	}
}

// The demo slot is one per database, soft-deleted or not: a second demo site is ErrDemoSiteExists (a typed answer
// provisioning can name), and a domain collision with an ordinary site is NOT that error, because the two have
// different remedies.
//
// MUTATION CHECK: drop `pqErr.Constraint == sitesOneDemoSite` and the domain collision is reported as a taken slot;
// drop the whole branch and the second demo is a bare wrapped pq error.
func TestCreateDemoSiteTakenSlotIsErrDemoSiteExists(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	demoSiteGetNoneOrFail(t, c)
	orgID := seedOrg(t, c)

	first := createDemoSiteOrFail(t, c, createDemoSiteSpec(orgID))

	second, err := c.CreateDemoSite(ctx, createDemoSiteSpec(orgID))
	if !errors.Is(err, ErrDemoSiteExists) || second != nil {
		t.Errorf("a second demo site = %v, %v, want nil and ErrDemoSiteExists", second, err)
	}

	// Soft-deleted, the first one still holds the slot: the index has no deleted_at predicate.
	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, first.ID); err != nil {
		t.Fatalf("soft-delete: %v", err)
	}
	if _, err := c.CreateDemoSite(ctx, createDemoSiteSpec(orgID)); !errors.Is(err, ErrDemoSiteExists) {
		t.Errorf("a second demo site beside a SOFT-DELETED one = %v, want ErrDemoSiteExists", err)
	}

	// A domain collision with an ordinary site is something else. Remove the demo first so the slot is free and the
	// only unique index that can fire is the domain's.
	if _, err := c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, first.ID); err != nil {
		t.Fatalf("delete the first demo site: %v", err)
	}
	ordinary, err := c.CreateSite(ctx, uuid.New().String(), &orgID, "dup-"+uuid.New().String()+".example.com", "Holder", "UTC")
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, ordinary.ID) })
	spec := createDemoSiteSpec(orgID)
	spec.Domain = ordinary.Domain
	got, err := c.CreateDemoSite(ctx, spec)
	if err == nil || got != nil {
		t.Fatalf("a demo site on a taken domain = %v, %v, want nil and an error", got, err)
	}
	if errors.Is(err, ErrDemoSiteExists) {
		t.Errorf("a taken DOMAIN was reported as a taken demo slot: %v", err)
	}
}

// A spec no demo site can be made from is refused before the database is asked, and nothing is inserted.
//
// MUTATION CHECK: drop one case of validate and its row of this table inserts a site.
func TestCreateDemoSiteRefusesAnImpossibleSpec(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	demoSiteGetNoneOrFail(t, c)
	orgID := seedOrg(t, c)

	cases := []struct {
		name   string
		mutate func(*DemoSiteSpec)
	}{
		{"no owner", func(s *DemoSiteSpec) { s.UserID = "" }},
		{"no team", func(s *DemoSiteSpec) { s.OrganizationID = "" }},
		{"no domain", func(s *DemoSiteSpec) { s.Domain = "" }},
		{"no name", func(s *DemoSiteSpec) { s.Name = "" }},
		{"no timezone", func(s *DemoSiteSpec) { s.Timezone = "" }},
		{"retention 0 (keep forever)", func(s *DemoSiteSpec) { s.RetentionMonths = 0 }},
		{"negative retention", func(s *DemoSiteSpec) { s.RetentionMonths = -1 }},
		{"no created_at", func(s *DemoSiteSpec) { s.CreatedAt = time.Time{} }},
		{"no first_event_at", func(s *DemoSiteSpec) { s.FirstEventAt = time.Time{} }},
		{"no last_event_at", func(s *DemoSiteSpec) { s.LastEventAt = time.Time{} }},
		{"last event before the first", func(s *DemoSiteSpec) { s.LastEventAt = s.FirstEventAt.Add(-time.Second) }},
	}
	var rows []string
	for _, tc := range cases {
		spec := createDemoSiteSpec(orgID)
		tc.mutate(&spec)
		got, err := c.CreateDemoSite(ctx, spec)
		if err == nil || got != nil {
			t.Errorf("%s: CreateDemoSite = %v, %v, want nil and an error", tc.name, got, err)
			if got != nil {
				_, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, got.ID)
			}
			continue
		}
		rows = append(rows, tc.name)
	}
	sort.Strings(rows)
	var n int
	if err := c.getDB().QueryRow(`SELECT count(*) FROM sites WHERE is_demo`).Scan(&n); err != nil {
		t.Fatalf("count demo sites: %v", err)
	}
	if n != 0 {
		t.Errorf("%d demo site(s) exist after %d refused specs", n, len(rows))
	}
}
