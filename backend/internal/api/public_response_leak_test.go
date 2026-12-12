package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * Keys that must never appear anywhere in a payload reachable from
// * /api/v1/public/*. These are internal tenant identifiers: harvesting them from
// * public dashboards lets an attacker correlate which domains belong to one
// * customer, and seeds any future object-level-authorization probe (F-10).
var forbiddenPublicKeys = []string{"user_id", "organization_id"}

// * Fields the dashboard and share pages actually render off `dashboard.site`.
// * Guards the opposite failure: "fixing" the leak by dropping the site payload
// * wholesale would blank the UI instead.
var requiredPublicSiteKeys = []string{
	"id", "domain", "name", "timezone",
	"collect_page_paths", "collect_referrers", "collect_geo_data",
	"collect_audience_data", "collect_device_info", "collect_screen_resolution",
}

// * fullySeededSite returns a site with the tenant identifiers populated, so a
// * leak shows up as a real value rather than an omitted zero field.
func fullySeededSite() *database.Site {
	orgID := "22222222-2222-2222-2222-222222222222"
	return &database.Site{
		ID:                      testSiteIDUUID,
		UserID:                  "11111111-1111-1111-1111-111111111111",
		OrganizationID:          &orgID,
		Domain:                  "example.com",
		Name:                    "Example",
		Slug:                    "example-com",
		Timezone:                "Europe/Brussels",
		IsPublic:                true,
		ExcludedPaths:           []string{"/admin"},
		CollectPagePaths:        true,
		CollectReferrers:        true,
		CollectDeviceInfo:       true,
		CollectGeoData:          "full",
		CollectScreenResolution: true,
		CollectAudienceData:     true,
		FilterBots:              true,
		DataRetentionMonths:     12,
		CreatedAt:               time.Now(),
		UpdatedAt:               time.Now(),
	}
}

// * findForbiddenKeys walks decoded JSON recursively and reports the path of every
// * forbidden key it finds. Recursive by design: a future change that nests a
// * *database.Site anywhere in one of these responses must fail this test too, not
// * just a change to the top-level `site` field.
func findForbiddenKeys(t *testing.T, node any, path string) []string {
	t.Helper()
	var found []string
	switch v := node.(type) {
	case map[string]any:
		for key, child := range v {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			for _, forbidden := range forbiddenPublicKeys {
				if key == forbidden {
					found = append(found, childPath)
				}
			}
			found = append(found, findForbiddenKeys(t, child, childPath)...)
		}
	case []any:
		for i, child := range v {
			found = append(found, findForbiddenKeys(t, child, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return found
}

func decodeJSON(t *testing.T, payload any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return decoded
}

func TestNewPublicSiteResponse_OmitsTenantIdentifiers(t *testing.T) {
	decoded := decodeJSON(t, NewPublicSiteResponse(fullySeededSite()))

	if leaked := findForbiddenKeys(t, decoded, ""); len(leaked) > 0 {
		t.Errorf("PublicSiteResponse leaked tenant identifiers at: %s", strings.Join(leaked, ", "))
	}

	for _, key := range requiredPublicSiteKeys {
		if _, ok := decoded[key]; !ok {
			t.Errorf("PublicSiteResponse is missing %q, which the dashboard and share pages render", key)
		}
	}
}

func TestNewPublicSiteResponse_NilSiteStaysNil(t *testing.T) {
	if got := NewPublicSiteResponse(nil); got != nil {
		t.Errorf("expected nil for a nil site, got %+v", got)
	}
}

// * The dual-routed dashboard handlers serve BOTH /api/v1/sites/:id/dashboard and
// * /api/v1/public/sites/:id/dashboard from the same struct, so this response type is
// * anonymous-readable by construction.
func TestDashboardResponses_NeverSerializeTenantIdentifiers(t *testing.T) {
	site := NewPublicSiteResponse(fullySeededSite())

	cases := []struct {
		name     string
		response any
	}{
		{"DashboardResponse", DashboardResponse{Site: site}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoded := decodeJSON(t, tc.response)

			if leaked := findForbiddenKeys(t, decoded, ""); len(leaked) > 0 {
				t.Errorf("%s leaked tenant identifiers at: %s", tc.name, strings.Join(leaked, ", "))
			}

			nested, ok := decoded["site"].(map[string]any)
			if !ok {
				t.Fatalf("%s: expected a `site` object in the payload", tc.name)
			}
			if _, ok := nested["domain"]; !ok {
				t.Errorf("%s: `site` object is present but empty — the UI renders site.domain", tc.name)
			}
		})
	}
}

// * Compile-time guard. If someone re-types the field back to *database.Site,
// * this stops compiling before any test gets a chance to run.
func TestDashboardResponseSiteFieldIsSanitizedType(t *testing.T) {
	var _ *PublicSiteResponse = DashboardResponse{}.Site
}
