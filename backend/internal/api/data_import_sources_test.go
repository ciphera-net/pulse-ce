package api

// GET /sites/:id/data-imports/sources (PULSE-118; design
// an internal note §3.10b M11-b): the route the frontend's
// `useImportSources` hook reads before it shows the site-settings Import tab at all. Integration
// tests self-skip without TEST_DATABASE_URL via dbtesting.OpenDB, same as the upload-route tests.

import (
	"net/http"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func (f *uploadFixture) sourcesPath() string { return f.path("/sources") }

// Any site member may read the sources list — no requirePerm, unlike the write routes (§3.9, same
// rule as the upload-window and status routes).
//
// MUTATION CHECK: put requirePerm(permissions.IntegrationsManage) on the route and the viewer call
// goes 403 — red.
func TestDataImportSourcesAnyMemberCanRead(t *testing.T) {
	f := newUploadFixture(t)
	viewer := f.routerAs(t, f.viewer)
	w := send(viewer, http.MethodGet, f.sourcesPath(), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("a member without integrations.manage: %d %s, want 200", w.Code, w.Body.String())
	}
	body := uploadBody(t, w)
	sources, ok := body["sources"].([]any)
	if !ok || len(sources) == 0 {
		t.Fatalf("sources = %v, want at least one available source", body["sources"])
	}
}

// The response lists EXACTLY the available sources, in sourceid.All()'s order, with an unavailable
// source ABSENT, never `enabled: false`. The expected set is DERIVED from sourceid.All(),
// sourceid.UploadEnabled and the fixture's own (empty) pull registry — never hard-coded to "only
// Plausible" — because M6-M9 each add an upload source to sourceid.UploadEnabled on their own
// branches, and a hard-coded expectation here would break at merge for a reason that has nothing to
// do with this route. The fixture's router mounts with an empty dataimport.Registry (see
// routerAs), so every pull source is unavailable regardless of any flag, and the derivation below
// matches that.
//
// MUTATION CHECK: make listSources emit every sourceid.All() entry with `enabled:
// sourceid.UploadEnabled(id)` instead of skipping the disabled ones, and this goes red.
func TestDataImportSourcesListsExactlyTheEnabledUploadSources(t *testing.T) {
	f := newUploadFixture(t)
	body := uploadBody(t, send(f.router, http.MethodGet, f.sourcesPath(), nil))
	raw, ok := body["sources"].([]any)
	if !ok {
		t.Fatalf("sources did not decode as a list: %v", body["sources"])
	}

	emptyRegistry := dataimport.NewRegistry()
	var want []string
	for _, id := range sourceid.All() {
		kind, ok := sourceid.KindOf(id)
		if !ok {
			continue
		}
		if sourceid.IsUploadKind(kind) {
			if sourceid.UploadEnabled(id) {
				want = append(want, id)
			}
			continue
		}
		if pullSourceAvailable(id, false, emptyRegistry) {
			want = append(want, id)
		}
	}
	// * This test cannot pass vacuously: at least one source (Plausible, M2-o) must be available
	// * today, or the assertions below would hold trivially for an empty list.
	if len(want) == 0 {
		t.Fatal("sanity: derived zero available sources — sourceid's set moved in a way that leaves nothing enabled")
	}
	if len(raw) != len(want) {
		t.Fatalf("sources = %v (%d entries), want exactly the %d available sources %v", raw, len(raw), len(want), want)
	}
	for i, entry := range raw {
		row, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("entry %d is not an object: %v", i, entry)
		}
		wantID := want[i]
		wantKind, _ := sourceid.KindOf(wantID)
		if row["source"] != wantID {
			t.Errorf("entry %d source = %v, want %q (sourceid.All() order)", i, row["source"], wantID)
		}
		if row["kind"] != wantKind {
			t.Errorf("entry %d kind = %v, want %q", i, row["kind"], wantKind)
		}
		if row["enabled"] != true {
			t.Errorf("entry %d enabled = %v, want true — an unavailable source must be absent, never enabled:false", i, row["enabled"])
		}
	}
	for _, id := range sourceid.All() {
		found := false
		for _, w := range want {
			if w == id {
				found = true
			}
		}
		if found {
			continue
		}
		for _, entry := range raw {
			if entry.(map[string]any)["source"] == id {
				t.Errorf("%q is not available (not upload-enabled and has no registered pull adapter): it must not appear, got %v", id, entry)
			}
		}
	}
}

// A site belonging to a different organization answers exactly as every other upload route does:
// verifySiteOwnership's 403, never a 200 or a leak of what the caller cannot see. This route reuses
// h.importSite unchanged, so it inherits the same cross-tenant behaviour the rest of the surface is
// tested against (TestDashboardReadsCrossTenantAreForbidden, TestGetGSCAuthURLHandler_ForeignSite_Returns403).
//
// MUTATION CHECK: resolve the site with GetSiteByID directly, skipping verifySiteOwnership's org
// check, and this goes red.
func TestDataImportSourcesForeignSiteIsForbidden(t *testing.T) {
	f := newUploadFixture(t)
	otherOrg := dbtesting.SeedOrg(t, f.db)
	foreignSite := dbtesting.SeedSite(t, f.db, otherOrg)
	w := send(f.router, http.MethodGet, "/api/v1/sites/"+foreignSite.ID+"/data-imports/sources", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("a foreign org's site = %d %s, want 403", w.Code, w.Body.String())
	}
}

// A soft-deleted site takes no new history and shows none of it either: through its 7-day restore
// window the sources route answers exactly as importSite's DeletedAt check makes every other upload
// route answer — 404 "Site not found" — and a restore brings it back.
//
// MUTATION CHECK: drop the DeletedAt check from importSite (shared by every upload route, including
// this one) and this goes red.
func TestDataImportSourcesSoftDeletedSiteIsNotFound(t *testing.T) {
	f := newUploadFixture(t)
	if err := f.db.SoftDeleteSite(t.Context(), f.site.ID); err != nil {
		t.Fatal(err)
	}
	w := send(f.router, http.MethodGet, f.sourcesPath(), nil)
	if w.Code != http.StatusNotFound || uploadBody(t, w)["error"] != "Site not found" {
		t.Fatalf("a soft-deleted site = %d %s, want 404 Site not found", w.Code, w.Body.String())
	}
	if err := f.db.RestoreSite(t.Context(), f.site.ID); err != nil {
		t.Fatal(err)
	}
	if w := send(f.router, http.MethodGet, f.sourcesPath(), nil); w.Code != http.StatusOK {
		t.Fatalf("after restore = %d %s, want 200", w.Code, w.Body.String())
	}
}

// pullSourceAvailable pins the rule §3.12c amendment 3 states explicitly: GA4 needs its adapter
// REGISTERED **and** its beta open for the request's team (Google's one-way user cap for an unverified
// scope: the ga4-import beta, M5-i, OPS-27); every other pull source (Matomo) needs only registration —
// there is no Matomo gate, so a registered Matomo adapter is available the moment the import surface
// mounts it. This is a pure unit test (no database).
//
// MUTATION CHECK: change pullSourceAvailable to `registered || open` and GA4's "registered, beta
// closed" case goes red. Change pullSourceBetaOpen's default to `false` (i.e. require every pull
// source to have its own gate) and Matomo's "registered" case goes red.
func TestDataImportPullSourceNeedsRegistrationAndItsOwnGate(t *testing.T) {
	// * GA4 unregistered: unavailable, beta or no beta.
	if pullSourceAvailable(sourceid.GA4, true, dataimport.NewRegistry()) {
		t.Error("GA4 with an empty registry must be unavailable")
	}

	// * GA4 registered, beta closed for the team: still unavailable. Landing the adapter must not
	// * expose it beyond the organisations enrolled in it.
	ga4Registered := dataimport.NewRegistry(&dataimporttest.Fake{Name: sourceid.GA4, K: dataimport.KindOAuth})
	if pullSourceAvailable(sourceid.GA4, false, ga4Registered) {
		t.Error("a registered GA4 adapter with the beta closed must still be unavailable")
	}

	// * GA4 registered AND the beta open for the team: available.
	if !pullSourceAvailable(sourceid.GA4, true, ga4Registered) {
		t.Error("a registered GA4 adapter with the beta open must be available")
	}

	// * Matomo unregistered: unavailable — an adapter that hasn't registered can't be stepped.
	if pullSourceAvailable(sourceid.Matomo, true, dataimport.NewRegistry()) {
		t.Error("Matomo with an empty registry must be unavailable")
	}

	// * Matomo registered: available whatever GA4's beta says. It has no gate of its own (§3.12c
	// * amendment 3); registration is the whole gate.
	matomoRegistered := dataimport.NewRegistry(&dataimporttest.Fake{Name: sourceid.Matomo, K: dataimport.KindAPIKey})
	if !pullSourceAvailable(sourceid.Matomo, false, matomoRegistered) {
		t.Error("a registered Matomo adapter must be available: it has no gate of its own")
	}

	// * A nil registry (defensive: what MountDataImportSurface would get if a caller ever passed
	// * none) must not panic and must report every pull source unavailable.
	if pullSourceAvailable(sourceid.GA4, true, nil) {
		t.Error("a nil registry must report GA4 unavailable, not panic or report true")
	}
	if pullSourceAvailable(sourceid.Matomo, true, nil) {
		t.Error("a nil registry must report Matomo unavailable, not panic or report true")
	}
}
