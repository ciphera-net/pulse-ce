package database

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// GetOrganizationBySlug (organization_slug.go): one team by its slug, or nil, nil. DB-backed; selected in CI by
// ci/selectors/test/integration/internal/database/organization-by-slug.txt.

// slugTestSeedOrg inserts a team under a chosen slug, onboarded or not, and registers its deletion.
func slugTestSeedOrg(t *testing.T, c *Client, name, slug string, onboarded bool) string {
	t.Helper()
	id := uuid.New().String()
	stamp := "NULL"
	if onboarded {
		stamp = "NOW()"
	}
	if _, err := c.getDB().Exec(`
		INSERT INTO organizations (id, name, slug, created_at, updated_at, onboarding_completed_at)
		VALUES ($1, $2, $3, NOW(), NOW(), `+stamp+`)`, id, name, slug); err != nil {
		t.Fatalf("seed team %q: %v", slug, err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM organizations WHERE id = $1`, id) })
	return id
}

// The team comes back whole, scanned exactly as GetOrganizationByID scans it, whether or not it has been
// onboarded, and a team beside it does not take its place.
//
// MUTATION CHECK: select another column list than GetOrganizationByID's, or drop the onboarding scan, and the two
// reads differ; filter on name instead of slug and the neighbour is returned.
func TestGetOrganizationBySlugReturnsTheTeamAsByIDReadsIt(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	slug := "slug-read-" + uuid.New().String()
	onboarded := slugTestSeedOrg(t, c, "Slug Read", slug, true)
	notOnboarded := slugTestSeedOrg(t, c, "Slug Read", slug+"-b", false)

	for _, tc := range []struct{ id, slug string }{{onboarded, slug}, {notOnboarded, slug + "-b"}} {
		got, err := c.GetOrganizationBySlug(ctx, tc.slug)
		if err != nil || got == nil {
			t.Fatalf("GetOrganizationBySlug(%q) = %v, %v", tc.slug, got, err)
		}
		if got.ID != tc.id || got.Slug != tc.slug {
			t.Errorf("GetOrganizationBySlug(%q) = team %s (%q), want %s", tc.slug, got.ID, got.Slug, tc.id)
		}
		byID, err := c.GetOrganizationByID(ctx, tc.id)
		if err != nil || byID == nil {
			t.Fatalf("GetOrganizationByID(%s) = %v, %v", tc.id, byID, err)
		}
		if !reflect.DeepEqual(got, byID) {
			t.Errorf("GetOrganizationBySlug and GetOrganizationByID read the same team differently:\n by slug %+v\n by id   %+v", got, byID)
		}
	}
	if got, _ := c.GetOrganizationBySlug(ctx, slug); got == nil || got.OnboardingCompletedAt == nil {
		t.Errorf("the onboarded team came back without its onboarding stamp: %+v", got)
	}
	if got, _ := c.GetOrganizationBySlug(ctx, slug+"-b"); got == nil || got.OnboardingCompletedAt != nil {
		t.Errorf("the team that was never onboarded came back with a stamp: %+v", got)
	}
}

// No team under the slug is (nil, nil), not an error, and the lookup is exact: a differently cased spelling of a
// slug that exists is a slug that does not.
//
// MUTATION CHECK: compare lower(slug) and the upper-case spelling finds the team.
func TestGetOrganizationBySlugAbsentAndExact(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	slug := "slug-exact-" + uuid.New().String()
	slugTestSeedOrg(t, c, "Slug Exact", slug, false)

	if got, err := c.GetOrganizationBySlug(ctx, "no-such-slug-"+uuid.New().String()); got != nil || err != nil {
		t.Errorf("GetOrganizationBySlug of an absent slug = %v, %v, want nil, nil", got, err)
	}
	if got, err := c.GetOrganizationBySlug(ctx, strings.ToUpper(slug)); got != nil || err != nil {
		t.Errorf("GetOrganizationBySlug of the upper-case spelling = %v, %v, want nil, nil", got, err)
	}
	if got, err := c.GetOrganizationBySlug(ctx, ""); got != nil || err != nil {
		t.Errorf("GetOrganizationBySlug of the empty slug = %v, %v, want nil, nil", got, err)
	}
}

// A lookup that fails is an error and never "there is no such team": a caller that creates the team when the
// answer is nil must be able to tell an absent team from a database that did not answer.
func TestGetOrganizationBySlugFailureIsAnErrorNotAbsent(t *testing.T) {
	c := testDB(t)
	failed, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := c.GetOrganizationBySlug(failed, "anything"); err == nil || got != nil {
		t.Errorf("GetOrganizationBySlug on a cancelled context = %v, %v, want nil and an error", got, err)
	}
}
