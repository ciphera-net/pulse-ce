package database

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The two reads behind the demo site's write fence (demo_site_readonly.go). DB-backed; selected in CI by
// ci/selectors/test/integration/internal/database/demo-fence-readonly.txt. The demo site is ONE row per database
// (seedDemoSite refuses a leftover), and these tests assert on their own ids only.

func TestIsDemoSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	orgID := seedOrg(t, c)
	ordinary := seedSite(t, c, orgID)
	demo := seedDemoSite(t, c, orgID)

	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"the demo site", demo.ID, true},
		{"an ordinary site in the same team", ordinary.ID, false},
		{"an id no site has", uuid.New().String(), false},
	} {
		got, err := c.IsDemoSite(ctx, tc.id)
		if err != nil || got != tc.want {
			t.Errorf("IsDemoSite(%s) = %v, %v, want %v, nil", tc.name, got, err, tc.want)
		}
	}

	// * Postgres decides which spellings name the demo site, as it does for every handler's own lookup, so a
	// * spelling the dashboard's path parameter could carry cannot slip past the fence.
	hex := strings.ReplaceAll(demo.ID, "-", "")
	for name, id := range map[string]string{
		"upper case":                      strings.ToUpper(demo.ID),
		"braces":                          "{" + demo.ID + "}",
		"no hyphens":                      hex,
		"hyphens between groups of eight": hex[:8] + "-" + hex[8:16] + "-" + hex[16:24] + "-" + hex[24:],
	} {
		got, err := c.IsDemoSite(ctx, id)
		if err != nil || !got {
			t.Errorf("IsDemoSite(%s: %q) = %v, %v, want true, nil", name, id, got, err)
		}
	}

	// * An id Postgres cannot read as a uuid is not a site: (false, nil), so a malformed :id still reaches its handler.
	for name, id := range map[string]string{
		"empty":                 "",
		"text":                  "not-a-uuid",
		"one digit too many":    demo.ID + "0",
		"a urn prefix":          "urn:uuid:" + demo.ID,
		"a leading space":       " " + demo.ID,
		"a NUL byte":            demo.ID[:8] + "\x00" + demo.ID[8:],
		"bytes no encoding has": "\xff\xfe" + demo.ID,
	} {
		got, err := c.IsDemoSite(ctx, id)
		if err != nil || got {
			t.Errorf("IsDemoSite(%s: %q) = %v, %v, want false, nil", name, id, got, err)
		}
	}

	// * The soft-deleted row is still the demo's: restoring it is refused too.
	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, demo.ID); err != nil {
		t.Fatalf("soft-delete the demo site: %v", err)
	}
	if got, err := c.IsDemoSite(ctx, demo.ID); err != nil || !got {
		t.Errorf("IsDemoSite(a soft-deleted demo site) = %v, %v, want true, nil", got, err)
	}

	// * A lookup that fails is an error, never "not the demo": the fence refuses the write on it.
	failed, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := c.IsDemoSite(failed, demo.ID); err == nil || got {
		t.Errorf("IsDemoSite on a cancelled context = %v, %v, want false and an error", got, err)
	}
}

func TestOrgHoldsDemoSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	demoOrg := seedOrg(t, c)
	otherOrg := seedOrg(t, c)
	emptyOrg := seedOrg(t, c)
	seedSite(t, c, otherOrg)
	seedSite(t, c, demoOrg) // an ordinary site beside the demo in the same team
	demo := seedDemoSite(t, c, demoOrg)

	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"the team that holds the demo site", demoOrg, true},
		{"a team with only an ordinary site", otherOrg, false},
		{"a team with no site", emptyOrg, false},
		{"an id no team has", uuid.New().String(), false},
	} {
		got, err := c.OrgHoldsDemoSite(ctx, tc.id)
		if err != nil || got != tc.want {
			t.Errorf("OrgHoldsDemoSite(%s) = %v, %v, want %v, nil", tc.name, got, err, tc.want)
		}
	}

	// * Soft-deleted or not, the demo row is still held: deleting the team would destroy it.
	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, demo.ID); err != nil {
		t.Fatalf("soft-delete the demo site: %v", err)
	}
	if got, err := c.OrgHoldsDemoSite(ctx, demoOrg); err != nil || !got {
		t.Errorf("OrgHoldsDemoSite(a team whose demo site is soft-deleted) = %v, %v, want true, nil", got, err)
	}

	failed, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := c.OrgHoldsDemoSite(failed, demoOrg); err == nil || got {
		t.Errorf("OrgHoldsDemoSite on a cancelled context = %v, %v, want false and an error", got, err)
	}
}
