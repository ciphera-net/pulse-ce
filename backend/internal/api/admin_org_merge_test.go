//go:build !community

package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestMergeAdminOrgDirectoryFields_PreservesLargeIntegersExactly pins why the
// merge decodes into json.RawMessage: a generic `any` decode would carry the
// billing row's int64s through float64 and round anything above 2^53.
func TestMergeAdminOrgDirectoryFields_PreservesLargeIntegersExactly(t *testing.T) {
	billing := &database.OrganizationBilling{OrganizationID: "org-1", PageviewLimit: 9007199254740993}
	row, err := mergeAdminOrgDirectoryFields(billing, nil)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if got := string(row["pageview_limit"]); got != "9007199254740993" {
		t.Fatalf("pageview_limit = %s, want 9007199254740993 byte for byte", got)
	}
}

// TestMergeAdminOrgDirectoryFields_AbsentAndNullMeanDifferentThings: no
// directory row omits all four keys; a row with no onboarding stamp publishes
// the key as null.
func TestMergeAdminOrgDirectoryFields_AbsentAndNullMeanDifferentThings(t *testing.T) {
	billing := &database.OrganizationBilling{OrganizationID: "org-1"}

	row, err := mergeAdminOrgDirectoryFields(billing, map[string]database.OrganizationDirectoryRow{})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	for _, key := range []string{"name", "slug", "organization_created_at", "onboarding_completed_at"} {
		if _, ok := row[key]; ok {
			t.Fatalf("%s present for a team Pulse holds no row for", key)
		}
	}

	created := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	row, err = mergeAdminOrgDirectoryFields(billing, map[string]database.OrganizationDirectoryRow{
		"org-1": {Name: "North Studio", Slug: "north-studio", CreatedAt: created},
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if got := string(row["onboarding_completed_at"]); got != "null" {
		t.Fatalf("onboarding_completed_at = %s, want null for a row with no stamp", got)
	}
	if got := string(row["name"]); got != `"North Studio"` {
		t.Fatalf("name = %s", got)
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !strings.Contains(string(encoded), `"created_at":"0001-01-01T00:00:00Z"`) {
		t.Fatalf("the billing row's own created_at must survive untouched: %s", encoded)
	}
}
