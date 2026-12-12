package main

import (
	"strings"
	"testing"
)

// TestSitesVerifyRoute_RequiresSitesEditPermission pins the wiring the
// internal/api sites_verify_permission_test.go integration test cannot see
// on its own: that main.go actually registers POST /sites/:id/verify behind
// the same sites.edit gate its neighbours carry (PUT /sites/:id, DELETE
// /sites/:id/permanent). VerifySiteHandler enforces org ownership by itself,
// but the role-level check only exists if this line asks for it — a comment
// saying so cannot fail; this can.
func TestSitesVerifyRoute_RequiresSitesEditPermission(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}

	var mounts []string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, `"/sites/:id/verify"`) {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}

	if len(mounts) != 1 {
		t.Fatalf("/sites/:id/verify must be registered exactly once, found %d: %v", len(mounts), mounts)
	}
	if !strings.Contains(mounts[0], "requirePerm(permissions.SitesEdit)") {
		t.Fatalf("/sites/:id/verify is missing the sites.edit permission gate its neighbours carry:\n  %s", mounts[0])
	}
}

// TestSharedBuildsWiring_GatedOnConfigFlag pins the PULSE-282 F4 review blocker fix: main.go must
// construct chdash.NewSharedBuildStore() and assign it to chSharedBuilds ONLY inside an
// `if cfg.DashboardCHSharedBuildEnabled` guard, never unconditionally. Before this fix, main.go
// called chdash.NewSharedBuildStore() and wired it into DashboardEngineConfig.SharedBuilds on
// every boot regardless of any flag — reaching this file's own source text is the only seam
// available here (main()/run() is not unit-invokable without a live Postgres/ClickHouse), the
// same convention TestSitesVerifyRoute_RequiresSitesEditPermission above already uses.
func TestSharedBuildsWiring_GatedOnConfigFlag(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	text := string(src)

	const guard = "if cfg.DashboardCHSharedBuildEnabled {"
	const ctor = "chdash.NewSharedBuildStore()"

	guardIdx := strings.Index(text, guard)
	if guardIdx == -1 {
		t.Fatalf("main.go no longer guards SharedBuilds construction on cfg.DashboardCHSharedBuildEnabled — chSharedBuilds would be wired unconditionally again")
	}
	ctorIdx := strings.Index(text, ctor)
	if ctorIdx == -1 {
		t.Fatalf("main.go no longer calls %s at all", ctor)
	}
	// The constructor call must be the FIRST occurrence of ctor AFTER the guard opens, and before
	// the guard's own closing brace — i.e. actually inside the `if`, not merely somewhere later in
	// the file (which `strings.Index` order alone would not rule out).
	if ctorIdx < guardIdx {
		t.Fatalf("%s appears BEFORE the %q guard — it must be inside it", ctor, guard)
	}
	between := text[guardIdx:ctorIdx]
	if strings.Count(between, "{") != strings.Count(between, "}")+1 {
		t.Fatalf("%s is not inside the %q block (brace count suggests the guard already closed before this call):\n%s", ctor, guard, between)
	}
}

// TestSiteExportRoute_RequiresAnalyticsExportAndTheExpensiveTier pins the export's wiring
// (PULSE-132): GET /sites/:id/export is registered once, behind analytics.export — the same
// gate as the two export routes beside it — and on the "expensive" rate tier, because one
// request runs up to eighteen dashboard reads. The handler checks site ownership itself; the
// role gate and the tier exist only if this line asks for them.
func TestSiteExportRoute_RequiresAnalyticsExportAndTheExpensiveTier(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}

	var mounts []string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, `"/sites/:id/export"`) {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}

	if len(mounts) != 1 {
		t.Fatalf("/sites/:id/export must be registered exactly once, found %d: %v", len(mounts), mounts)
	}
	for _, want := range []string{
		"requirePerm(permissions.AnalyticsExport)",
		`api.TieredRateLimitMiddleware(rdb, cfg, "expensive")`,
		"api.ExportSiteHandler(db)",
	} {
		if !strings.Contains(mounts[0], want) {
			t.Errorf("/sites/:id/export is missing %s:\n  %s", want, mounts[0])
		}
	}
	if !strings.HasPrefix(mounts[0], "protected.GET(") {
		t.Errorf("/sites/:id/export must be on the authenticated protected group:\n  %s", mounts[0])
	}
}

// TestReportRoutes_CarryTheirGates pins the growth reports' wiring (PULSE-133/134): each member
// route once, behind its permission (sites.edit to make, close or schedule a link; analytics.export
// to read the list and the PDF), and the anonymous routes on the public group WITHOUT the tiered
// limiter, which keys Redis on the request path — and that path carries the report's token.
func TestReportRoutes_CarryTheirGates(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	lines := strings.Split(string(src), "\n")
	mount := func(method, path string) string {
		t.Helper()
		var found []string
		for _, line := range lines {
			if strings.Contains(line, method+`("`+path+`"`) {
				found = append(found, strings.TrimSpace(line))
			}
		}
		if len(found) != 1 {
			t.Fatalf("%s %s must be registered exactly once, found %d: %v", method, path, len(found), found)
		}
		return found[0]
	}
	for _, r := range []struct{ method, path, perm string }{
		{"POST", "/sites/:id/reports", "permissions.SitesEdit"},
		{"GET", "/sites/:id/reports", "permissions.AnalyticsExport"},
		{"DELETE", "/sites/:id/reports/:rid", "permissions.SitesEdit"},
		{"GET", "/sites/:id/reports/:rid/pdf", "permissions.AnalyticsExport"},
		{"POST", "/sites/:id/report-schedules", "permissions.SitesEdit"},
		{"GET", "/sites/:id/report-schedules", "permissions.AnalyticsExport"},
		{"DELETE", "/sites/:id/report-schedules/:sid", "permissions.SitesEdit"},
		// The team-wide count Settings → Notifications reads carries the per-site list's gate.
		{"GET", "/report-schedules/summary", "permissions.AnalyticsExport"},
	} {
		line := mount("protected."+r.method, r.path)
		if !strings.Contains(line, "requirePerm("+r.perm+")") {
			t.Errorf("%s %s lacks requirePerm(%s):\n  %s", r.method, r.path, r.perm, line)
		}
	}
	for _, r := range []struct{ method, path string }{
		{"GET", "/reports/:token"},
		{"POST", "/reports/:token/unlock"},
		{"GET", "/reports/:token/pdf"},
	} {
		line := mount("public."+r.method, r.path)
		if strings.Contains(line, "TieredRateLimitMiddleware") {
			t.Errorf("%s %s uses the tiered limiter, which would write the token into a Redis key:\n  %s", r.method, r.path, line)
		}
	}
}

// mainGoMounts returns every trimmed line of main.go that contains needle.
func mainGoMounts(t *testing.T, needle string) []string {
	t.Helper()
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	var found []string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, needle) {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

// TestRolesListRoute_IsReadableByEveryMemberOfTheTeam pins the role list's gate (R1): GET /roles
// is registered once, on rolesGroup (whose ResolveTeam + RequireTeam make membership of the team
// the gate), with NO requirePerm in front of it. Behind roles.manage only the owner could read
// it, and the Members and API keys pages load it together with their own data, so an admin got
// an error page on both. The permission catalogue beside it stays owner-only.
func TestRolesListRoute_IsReadableByEveryMemberOfTheTeam(t *testing.T) {
	list := mainGoMounts(t, `GET("/roles"`)
	if len(list) != 1 {
		t.Fatalf(`GET "/roles" must be registered exactly once, found %d: %v`, len(list), list)
	}
	if !strings.HasPrefix(list[0], "rolesGroup.GET(") || !strings.Contains(list[0], "api.ListRolesHandler(db)") {
		t.Fatalf("GET /roles must be rolesGroup's ListRolesHandler:\n  %s", list[0])
	}
	if strings.Contains(list[0], "requirePerm(") {
		t.Fatalf("GET /roles carries a permission gate again; every member of the team must be able to read it:\n  %s", list[0])
	}

	catalogue := mainGoMounts(t, `GET("/roles/permissions"`)
	if len(catalogue) != 1 || !strings.Contains(catalogue[0], "requirePerm(permissions.RolesManage)") {
		t.Fatalf("GET /roles/permissions must stay behind roles.manage, found: %v", catalogue)
	}

	for _, want := range []string{"rolesGroup.Use(api.ResolveTeam(db))", "rolesGroup.Use(api.RequireTeam())"} {
		if len(mainGoMounts(t, want)) != 1 {
			t.Errorf("rolesGroup no longer mounts %s: without it the role list has no membership gate at all", want)
		}
	}
}

// TestMemberRoleRoute_IsOnTheTeamWriteGroup pins R34's route: PUT
// /api/v1/organizations/:id/members/:userId/role, registered once, on organizationsGroup (the
// session team-write chain: auth, CSRF, JSON body, rate limit), served by
// ChangeOrganizationMemberRoleHandler, which itself refuses everyone but the team's owner.
func TestMemberRoleRoute_IsOnTheTeamWriteGroup(t *testing.T) {
	mounts := mainGoMounts(t, `"/:id/members/:userId/role"`)
	if len(mounts) != 1 {
		t.Fatalf("/:id/members/:userId/role must be registered exactly once, found %d: %v", len(mounts), mounts)
	}
	if !strings.HasPrefix(mounts[0], "organizationsGroup.PUT(") {
		t.Errorf("the change-role route must be a PUT on organizationsGroup:\n  %s", mounts[0])
	}
	if !strings.Contains(mounts[0], "api.ChangeOrganizationMemberRoleHandler(db)") {
		t.Errorf("the change-role route is not served by ChangeOrganizationMemberRoleHandler:\n  %s", mounts[0])
	}
}

// TestPaymentMethodUpdateRoutes_AreTheOwners pins the payment method update's two routes: the checkout and the read the
// Billing page makes on its return from Mollie, each registered once on the billing group behind billing.manage, which
// only the owner holds.
func TestPaymentMethodUpdateRoutes_AreTheOwners(t *testing.T) {
	for _, r := range []struct{ needle, handler string }{
		{`POST("/update-payment-method"`, "api.UpdatePaymentMethodHandler(db, cfg)"},
		{`GET("/payment-method-update"`, "api.PaymentMethodUpdateStatusHandler(db)"},
	} {
		found := mainGoMounts(t, r.needle)
		if len(found) != 1 {
			t.Fatalf("%s must be registered exactly once, found %d: %v", r.needle, len(found), found)
		}
		if !strings.HasPrefix(found[0], "billingGroup.") || !strings.Contains(found[0], "requirePerm(permissions.BillingManage)") || !strings.Contains(found[0], r.handler) {
			t.Errorf("%s must be billingGroup's %s behind billing.manage:\n  %s", r.needle, r.handler, found[0])
		}
	}
}

// TestPayNowRoute_IsTheOwners pins "Pay now" (ruling R164): registered once on the billing group behind billing.manage,
// which only the owner holds, as the card change it can open is, and handed the payment webhook's own code, so a Pay
// now Mollie says is paid within the wait is applied before the answer.
//
// It is open to every team (ruling R238, the beta billing-pay-now retired): no RequireFeature gate in front of it.
//
// MUTATION CHECK: register it with requirePerm(permissions.BillingView), and this fails; put a beta gate back in front
// of it, and this fails.
func TestPayNowRoute_IsTheOwners(t *testing.T) {
	found := mainGoMounts(t, `POST("/pay-now"`)
	if len(found) != 1 {
		t.Fatalf(`POST("/pay-now") must be registered exactly once, found %d: %v`, len(found), found)
	}
	if !strings.HasPrefix(found[0], "billingGroup.") || !strings.Contains(found[0], "requirePerm(permissions.BillingManage)") ||
		!strings.Contains(found[0], "api.PayNowHandler(db, cfg,") {
		t.Errorf("/pay-now must be billingGroup's api.PayNowHandler behind billing.manage:\n  %s", found[0])
	}
	if strings.Contains(found[0], "RequireFeature") {
		t.Errorf("/pay-now is open to every team (R238): no beta gate in front of it:\n  %s", found[0])
	}
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read the server wiring: %v", err)
	}
	text := string(src)
	i := strings.Index(text, `POST("/pay-now"`)
	if j := strings.Index(text[i:], ")))"); j < 0 || !strings.Contains(text[i:i+j], "api.NewMolliePaymentProcessor(") {
		t.Errorf("/pay-now is not handed the payment webhook's own code (api.NewMolliePaymentProcessor)")
	}
}

// TestBunnyConnectRoute_AsksTheSyncerForASweep pins the bunny.net connect's trigger: without it a new connection, a
// switch and a "Connect again" wait for the syncer's next tick, up to three hours.
func TestBunnyConnectRoute_AsksTheSyncerForASweep(t *testing.T) {
	found := mainGoMounts(t, `POST("/sites/:id/integrations/bunny"`)
	if len(found) != 1 {
		t.Fatalf("POST /sites/:id/integrations/bunny must be registered exactly once, found %d: %v", len(found), found)
	}
	if !strings.Contains(found[0], "api.ConnectBunnyHandler(db, cfg, bunnySyncer.TriggerSync)") {
		t.Errorf("the bunny.net connect is not handed the syncer's trigger:\n  %s", found[0])
	}
	if !strings.Contains(found[0], "requirePerm(permissions.IntegrationsManage)") {
		t.Errorf("the bunny.net connect lost its integrations.manage gate:\n  %s", found[0])
	}
}
