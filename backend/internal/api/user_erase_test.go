//go:build !community

package api

// P6 per-user GDPR erasure (28-08-2026). Integration tests — self-skip without
// TEST_DATABASE_URL via dbtesting.OpenDB.
//
// ⚠️ dbtesting.OpenDB's stub tables carry no cascades to what is asserted here,
// which is the point: every deletion below is the APP-LAYER cascade the handler
// performs, never a test-only FK doing the work for it.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func eraseRouter(db *database.Client) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/internal/users/:user_id/erase", InternalEraseUserHandler(db, nil, nil, nil))
	return r
}

func callErase(t *testing.T, db *database.Client, userID string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	eraseRouter(db).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/users/"+userID+"/erase", nil))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// 🔴 PULSE-94 Phase 7: TestUserEraseEnsureMembershipHonoursUserTombstone used
// to sit here, pinning EnsureMembership's self-heal against an erased user —
// EnsureMembership is deleted, and every writer capable of resurrecting a
// membership row from a still-valid session went with it, so there is
// nothing left to self-heal and nothing left to refuse.

// The cascade removes the user from every organization, not just one. The
// pre-existing endpoint could only remove ONE membership from ONE named org.
func TestUserEraseRemovesEveryMembership(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgA, orgB := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
	user := uuid.New().String()
	other := uuid.New().String()
	for _, o := range []string{orgA, orgB} {
		dbtesting.SeedOrgMemberAs(t, db, o, user, "member")
	}
	// A bystander in one of the same orgs, to prove the delete is user-scoped.
	dbtesting.SeedOrgMemberAs(t, db, orgA, other, "member")
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE user_id IN ($1,$2)`, user, other)
		_, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, user)
	})

	ids, err := db.ListOrgIDsByUserID(ctx, user)
	if err != nil || len(ids) != 2 {
		t.Fatalf("ListOrgIDsByUserID: want 2 orgs, got %v (err=%v)", ids, err)
	}

	code, body := callErase(t, db, user)
	if code != http.StatusOK {
		t.Fatalf("erase: want 200, got %d (%v)", code, body)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_members WHERE user_id = $1`, user); n != 0 {
		t.Errorf("erased user still has %d membership(s)", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_members WHERE user_id = $1`, other); n != 1 {
		t.Errorf("the cascade removed a BYSTANDER's membership (rows left=%d, want 1)", n)
	}
}

// 🔑 The row survives, the email goes. org_audit_log is an ORGANIZATION's record
// of what was done to it — deleting entries would let one person's erasure
// rewrite another party's audit history. actor_email is the only part that
// names a human; actor_id is an opaque uuid that resolves to nobody once the
// account is gone.
func TestUserEraseClearsAuditEmailButKeepsTheRow(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	user := uuid.New().String()
	// ⚠️ The column is `org_id`, not `organization_id`, and `id` is a TEXT
	// primary key with no default — this table does not follow the shape the
	// rest of the schema uses, and assuming it does fails at insert time.
	if _, err := db.DB().Exec(
		`INSERT INTO org_audit_log (id, org_id, actor_id, actor_email, action, resource_type)
		 VALUES ($1,$2,$3,$4,'member_added','member')`,
		uuid.New().String(), org, user, "erased.person@example.com"); err != nil {
		t.Fatalf("seed audit row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE actor_id = $1`, user)
		_, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, user)
	})

	if code, body := callErase(t, db, user); code != http.StatusOK {
		t.Fatalf("erase: want 200, got %d (%v)", code, body)
	}

	if n := countRows(t, db, `SELECT COUNT(*) FROM org_audit_log WHERE actor_id = $1`, user); n != 1 {
		t.Errorf("the audit ROW must survive — an erasure must not rewrite an org's history (rows=%d)", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM org_audit_log WHERE actor_id = $1 AND actor_email IS NOT NULL`, user); n != 0 {
		t.Errorf("plaintext actor_email survived the erasure on %d row(s)", n)
	}
}

// Org-owned sites belong to the ORGANIZATION and must survive their creator's
// erasure — deleting them would destroy a surviving customer's analytics.
// Org-less sites have no other stakeholder and are deleted.
func TestUserEraseDeletesOrphanSitesOnlyNotOrgOwnedOnes(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	user := uuid.New().String()
	orgSite, orphanSite := uuid.New().String(), uuid.New().String()
	mk := func(id, slug string, orgID any) {
		if _, err := db.DB().Exec(
			`INSERT INTO sites (id, user_id, organization_id, domain, name, slug) VALUES ($1,$2,$3,$4,$5,$6)`,
			id, user, orgID, slug+".example", "P6 "+slug, slug); err != nil {
			t.Fatalf("seed site %s: %v", slug, err)
		}
	}
	mk(orgSite, "p6-org-"+orgSite[:8], org)
	mk(orphanSite, "p6-orphan-"+orphanSite[:8], nil)
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM sites WHERE user_id = $1`, user)
		_, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, user)
	})

	if code, body := callErase(t, db, user); code != http.StatusOK {
		t.Fatalf("erase: want 200, got %d (%v)", code, body)
	}

	if n := countRows(t, db, `SELECT COUNT(*) FROM sites WHERE id = $1`, orphanSite); n != 0 {
		t.Errorf("org-less site survived the erasure — nothing else would ever reach it")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM sites WHERE id = $1`, orgSite); n != 1 {
		t.Errorf("🔴 the cascade deleted an ORG-OWNED site — that is a surviving customer's analytics")
	}
}

// The tombstone is written FIRST, and a repeat erase is a clean no-op that
// reports first_erasure=false rather than erroring.
func TestUserEraseIsIdempotentAndTombstonesFirst(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	user := uuid.New().String()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, user) })

	if ts, err := db.IsUserTombstoned(ctx, user); err != nil || ts {
		t.Fatalf("precondition: user must not be tombstoned yet (ts=%v err=%v)", ts, err)
	}

	code, body := callErase(t, db, user)
	if code != http.StatusOK || body["first_erasure"] != true {
		t.Fatalf("first erase: want 200 + first_erasure=true, got %d %v", code, body)
	}
	if ts, err := db.IsUserTombstoned(ctx, user); err != nil || !ts {
		t.Fatalf("the tombstone must exist after an erase (ts=%v err=%v)", ts, err)
	}

	code, body = callErase(t, db, user)
	if code != http.StatusOK {
		t.Fatalf("repeat erase must be a clean no-op, got %d %v", code, body)
	}
	if body["first_erasure"] != false {
		t.Errorf("repeat erase must report first_erasure=false, got %v", body["first_erasure"])
	}
}

func TestUserEraseRejectsANonUUID(t *testing.T) {
	db := dbtesting.OpenDB(t)
	w := httptest.NewRecorder()
	eraseRouter(db).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/users/not-a-uuid/erase", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("want 400 for a non-UUID user_id, got %d", w.Code)
	}
}

// G17: erasure severs the GSC connections the user AUTHORISED — and only
// those. The response's count is asserted (not just the rows), because the
// caller reports it, and the deliberately_retained list must name the honest
// remainder: pre-168 rows with no recorded connector.
func TestUserEraseSeversTheConnectionsTheUserAuthorised(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, db)
	mine := dbtesting.SeedSite(t, db, orgID)
	legacy := dbtesting.SeedSite(t, db, orgID)
	userID := uuid.New().String()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, userID) })

	mkConn := func(siteID string, connector *string) {
		conn := &database.GSCConnection{
			SiteID: siteID, OrgID: orgID, GoogleEmail: "who@gmail.example",
			GSCProperty: "sc-domain:x.example", EncryptedTokens: []byte("sealed"),
			Status: "active", ConnectedByUserID: connector,
		}
		if err := db.CreateGSCConnection(ctx, conn); err != nil {
			t.Fatalf("seed gsc connection: %v", err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM gsc_connections WHERE id = $1`, conn.ID) })
	}
	mkConn(mine.ID, &userID)
	mkConn(legacy.ID, nil)

	code, body := callErase(t, db, userID)
	if code != http.StatusOK {
		t.Fatalf("erase: %d %v", code, body)
	}
	erased, _ := body["erased"].(map[string]any)
	if erased["gsc_connections_severed"] != float64(1) {
		t.Fatalf("gsc_connections_severed = %v, want 1", erased["gsc_connections_severed"])
	}
	if got, _ := db.GetGSCConnection(ctx, mine.ID); got != nil {
		t.Fatal("the erased user's connection survived the cascade")
	}
	if got, _ := db.GetGSCConnection(ctx, legacy.ID); got == nil {
		t.Fatal("a NULL-connector connection was severed — a guess that damages a surviving customer")
	}

	retained, _ := body["deliberately_retained"].([]any)
	var namesLegacy bool
	for _, r := range retained {
		if s, ok := r.(string); ok && strings.Contains(s, "gsc_connections.google_email") {
			namesLegacy = true
		}
	}
	if !namesLegacy {
		t.Fatal("the response does not name the pre-168 remainder — a partial must never read as complete")
	}
}

// ---------------------------------------------------------------------------
// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry): confirmed_organization_ids.
// ---------------------------------------------------------------------------

// callEraseWithBody sends a REAL body, distinguishing this from callErase's
// nil body (the legacy path) — the two must be tellable apart, which is the
// whole point of the pointer field on internalEraseUserRequest.
func callEraseWithBody(t *testing.T, db *database.Client, userID, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/internal/users/"+userID+"/erase", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	eraseRouter(db).ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// The legacy call (no body at all) must be byte-identical to before this
// field existed: no organizations_deleted key, same shape as every other
// test in this file already exercises.
func TestUserEraseLegacyCallHasNoOrganizationsDeletedKey(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, userID) })

	code, body := callErase(t, db, userID)
	if code != http.StatusOK {
		t.Fatalf("erase: want 200, got %d (%v)", code, body)
	}
	if _, present := body["organizations_deleted"]; present {
		t.Errorf(`legacy erase body carries "organizations_deleted" = %v, want the key absent entirely`, body["organizations_deleted"])
	}
}

// Naming the key at all — even with an empty list — routes through the
// blocker check. An empty confirmed list can never agree to anything, so a
// real blocker still refuses with the SAME 409 shape the internal
// erase-blockers route answers, and the account is left untouched.
func TestUserEraseWithAgreementRefusedWithoutAgreement(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":[]}`)
	if code != http.StatusConflict {
		t.Fatalf("erase with an empty agreement = %d, want 409 (%v)", code, body)
	}
	if body["error"] != "owns_organizations" {
		t.Errorf(`error = %v, want "owns_organizations"`, body["error"])
	}
	orgs, _ := body["organizations"].([]any)
	if len(orgs) != 1 {
		t.Fatalf("organizations = %v, want exactly the one blocking team", body["organizations"])
	}

	if ts, err := db.IsUserTombstoned(context.Background(), owner); err != nil || ts {
		t.Fatalf("the account was tombstoned despite a refused erase (ts=%v err=%v)", ts, err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, org); n == 0 {
		t.Error("the team's own copy was deleted despite a refused erase")
	}
}

// A team needing transfer_ownership is never destroyed by an erase, agreed
// or not — naming its id in confirmed_organization_ids changes nothing.
func TestUserEraseWithAgreementRefusedForTransferOwnership(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":["`+org+`"]}`)
	if code != http.StatusConflict {
		t.Fatalf("erase confirming a transfer_ownership team = %d, want 409 (%v)", code, body)
	}
	if ts, err := db.IsUserTombstoned(context.Background(), owner); err != nil || ts {
		t.Fatalf("the account was tombstoned despite a refused erase (ts=%v err=%v)", ts, err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`, org); n != 2 {
		t.Errorf("team membership rows = %d, want 2 (untouched)", n)
	}
}

// The full agreed path: the team is destroyed through DeleteTeamCascade
// BEFORE the person is erased, the audit row carries reason=account_deletion,
// and the response names what was destroyed.
func TestUserEraseWithAgreementDeletesTeamThenErasesPerson(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":["`+org+`"]}`)
	if code != http.StatusOK {
		t.Fatalf("agreed erase = %d, want 200 (%v)", code, body)
	}

	for name, q := range map[string]string{
		"sites":         `SELECT COUNT(*) FROM sites WHERE organization_id = $1`,
		"members":       `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`,
		"roles":         `SELECT COUNT(*) FROM organization_roles WHERE organization_id = $1`,
		"organizations": `SELECT COUNT(*) FROM organizations WHERE id = $1`,
	} {
		if n := countRows(t, db, q, org); n != 0 {
			t.Errorf("%s: %d rows survive the team's cascade, want 0", name, n)
		}
	}
	// The "organizations" count above already proves the row is gone outright
	// (PULSE-94 Phase 7: never tombstoned).
	if n := countAudit(t, db, org, "org_deleted"); n != 1 {
		t.Fatalf("org_deleted audit rows = %d, want 1", n)
	}

	tombstonedUser, err := db.IsUserTombstoned(context.Background(), owner)
	if err != nil || !tombstonedUser {
		t.Fatalf("the person was not erased after an agreed cascade: %v %v", tombstonedUser, err)
	}

	deleted, ok := body["organizations_deleted"].([]any)
	if !ok || len(deleted) != 1 {
		t.Fatalf("organizations_deleted = %v, want exactly the one destroyed team", body["organizations_deleted"])
	}
	entry, _ := deleted[0].(map[string]any)
	if entry["id"] != org {
		t.Errorf("organizations_deleted[0].id = %v, want %q", entry["id"], org)
	}
}

// A cascade failure must stop the erase before the person is touched — the
// account stays intact, the caller sees WHICH stage failed, and a retry can
// still pick the job back up.
func TestUserEraseWithAgreementCascadeFailureStopsBeforePersonErased(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	if _, err := db.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, billing_country, created_at, updated_at)
		VALUES ($1, 'cst_erase', 'sub_erase', 'solo', 'month', 100000, 'active', 'BE', NOW(), NOW())`, org); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner)
	})

	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, _ string) error {
			return errors.New("mollie 500: try again")
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":["`+org+`"]}`)
	if code != http.StatusBadGateway {
		t.Fatalf("erase with a failing cascade = %d, want 502 (%v)", code, body)
	}
	if body["error"] != "workspace_delete_failed" {
		t.Errorf(`error = %v, want "workspace_delete_failed"`, body["error"])
	}
	if body["organization_id"] != org {
		t.Errorf("organization_id = %v, want %q", body["organization_id"], org)
	}
	if body["stage"] != string(StageSubscriptionCancel) {
		t.Errorf("stage = %v, want %q", body["stage"], StageSubscriptionCancel)
	}
	deleted, _ := body["organizations_deleted"].([]any)
	if len(deleted) != 0 {
		t.Errorf("organizations_deleted = %v, want empty — nothing was destroyed before the failure", deleted)
	}

	if ts, err := db.IsUserTombstoned(context.Background(), owner); err != nil || ts {
		t.Fatalf("the person was erased despite an aborted cascade: %v %v", ts, err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`, org); n == 0 {
		t.Error("billing row destroyed despite an aborted cascade")
	}
}

// ---------------------------------------------------------------------------
// PULSE-91 review finding: an explicit JSON null for confirmed_organization_ids
// used to decode a *[]string field to nil exactly like the key being absent
// entirely, taking the legacy no-check path — which could erase a person who
// still solely owns a team. decodeEraseConfirmedOrgIDs (user_erase.go) fixes
// this by checking presence in a map[string]json.RawMessage BEFORE asking
// what the value is.
// ---------------------------------------------------------------------------

// An explicit `null` is a PRESENT key naming an EMPTY agreement — not "no
// key at all". It must route through the SAME blocker check an empty `[]`
// does, refuse with the SAME 409, and leave the account and its team
// untouched.
func TestUserEraseWithAgreementExplicitNullRefusesLikeAnEmptyList(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":null}`)
	if code != http.StatusConflict {
		t.Fatalf("erase with an explicit null agreement = %d, want 409 (%v)", code, body)
	}
	if body["error"] != "owns_organizations" {
		t.Errorf(`error = %v, want "owns_organizations"`, body["error"])
	}
	orgs, _ := body["organizations"].([]any)
	if len(orgs) != 1 {
		t.Fatalf("organizations = %v, want exactly the one blocking team", body["organizations"])
	}

	if ts, err := db.IsUserTombstoned(context.Background(), owner); err != nil || ts {
		t.Fatalf("the account was tombstoned despite an explicit-null (empty) agreement (ts=%v err=%v)", ts, err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, org); n == 0 {
		t.Error("the team's own copy was deleted despite an explicit-null (empty) agreement")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`, org); n != 1 {
		t.Errorf("team membership rows = %d, want 1 (untouched)", n)
	}
}

// A body that is not a JSON object at all — here a bare array — must be
// refused with 400, not silently read as "no confirmed_organization_ids key"
// (which would take the legacy path) and not accepted as if it named
// anything. The wording guard (organization_wording_guard_test.go) scans
// this package for "organization"/"workspace" in a customer-visible
// sentence, so the message is asserted here too.
func TestUserEraseWithNonObjectBodyReturns400(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()

	code, body := callEraseWithBody(t, db, userID, `["not", "an", "object"]`)
	if code != http.StatusBadRequest {
		t.Fatalf("erase with a non-object body = %d, want 400 (%v)", code, body)
	}
	errMsg, _ := body["error"].(string)
	if errMsg == "" {
		t.Fatalf(`body = %v, want a non-empty "error"`, body)
	}
	if organizationOrWorkspaceWord.MatchString(errMsg) {
		t.Errorf(`error message %q names an organization or a workspace — PULSE-69's rule forbids that word here`, errMsg)
	}

	if ts, err := db.IsUserTombstoned(context.Background(), userID); err != nil || ts {
		t.Fatalf("the account was tombstoned despite a rejected body (ts=%v err=%v)", ts, err)
	}
}

// ---------------------------------------------------------------------------
// PULSE-91 review finding: a person who solely owns TWO teams. Both tests
// seed the SAME owner into two sole-owned teams, ordered by creation time —
// ListSoleOwnerTeams' own ORDER BY — so "first"/"second" below is exactly
// what deleteAgreedSoleOwnedTeams' loop sees.
// ---------------------------------------------------------------------------

// seedTwoSoleOwnedTeams seeds owner as the sole owner of two teams, teamA
// created before teamB, so ListSoleOwnerTeams (ORDER BY created_at) returns
// them in that order deterministically — never relying on two dbtesting.SeedOrg
// calls happening to land microseconds apart.
func seedTwoSoleOwnedTeams(t *testing.T, db *database.Client, owner string) (teamA, teamB string) {
	t.Helper()
	mk := func(createdAt string) string {
		id := uuid.New().String()
		if _, err := db.DB().Exec(`
			INSERT INTO organizations (id, name, slug, created_at, updated_at)
			VALUES ($1, 'Test Org', $2, $3::timestamptz, $3::timestamptz)`,
			id, id, createdAt); err != nil {
			t.Fatalf("seed org: %v", err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, id) })
		return id
	}
	teamA = mk("2026-01-01T00:00:00Z")
	teamB = mk("2026-01-02T00:00:00Z")
	dbtesting.SeedOrgMemberAs(t, db, teamA, owner, "owner")
	dbtesting.SeedOrgMemberAs(t, db, teamB, owner, "owner")
	return teamA, teamB
}

// Both teams agreed to: both are destroyed through DeleteTeamCascade, in
// creation order, BEFORE the person is erased.
func TestUserEraseWithAgreementForTwoSoleOwnedTeamsDeletesBothInOrder(t *testing.T) {
	db := dbtesting.OpenDB(t)

	owner := uuid.New().String()
	teamA, teamB := seedTwoSoleOwnedTeams(t, db, owner)
	dbtesting.SeedSite(t, db, teamA)
	dbtesting.SeedSite(t, db, teamB)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":["`+teamA+`","`+teamB+`"]}`)
	if code != http.StatusOK {
		t.Fatalf("agreed erase of two sole-owned teams = %d, want 200 (%v)", code, body)
	}

	deleted, ok := body["organizations_deleted"].([]any)
	if !ok || len(deleted) != 2 {
		t.Fatalf("organizations_deleted = %v, want exactly 2 entries", body["organizations_deleted"])
	}
	first, _ := deleted[0].(map[string]any)
	second, _ := deleted[1].(map[string]any)
	if first["id"] != teamA || second["id"] != teamB {
		t.Fatalf("organizations_deleted order = [%v, %v], want [%s, %s] (creation order)",
			first["id"], second["id"], teamA, teamB)
	}

	for _, org := range []string{teamA, teamB} {
		// PULSE-94 Phase 7: gone outright, never tombstoned.
		if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, org); n != 0 {
			t.Errorf("team %s: %d rows survive its own cascade, want 0", org, n)
		}
	}

	tombstonedUser, err := db.IsUserTombstoned(context.Background(), owner)
	if err != nil || !tombstonedUser {
		t.Fatalf("the person was not erased once both agreed teams were destroyed: %v %v", tombstonedUser, err)
	}
}

// The SECOND team's cascade fails (a Mollie cancel error injected on ITS
// subscription only). The erase must stop right there: only the first team
// is destroyed, organizations_deleted names only it, and the person is left
// completely untouched — no tombstone row, and the second team's own
// membership rows still stand.
func TestUserEraseWithAgreementForTwoSoleOwnedTeamsStopsAtTheSecondsFailure(t *testing.T) {
	db := dbtesting.OpenDB(t)

	owner := uuid.New().String()
	teamA, teamB := seedTwoSoleOwnedTeams(t, db, owner)
	// Only teamB carries a live Mollie subscription, so the injected failure
	// is attributable to the SECOND team specifically, not "any team with
	// billing" — teamA has no billing row at all and sails through that step.
	if _, err := db.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, billing_country, created_at, updated_at)
		VALUES ($1, 'cst_team_b', 'sub_team_b', 'solo', 'month', 100000, 'active', 'BE', NOW(), NOW())`, teamB); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, teamB)
		_, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, owner)
	})

	billing.SetMollieClientForTest(&mockMollie{
		cancelSubscription: func(_ context.Context, _, subscriptionID string) error {
			if subscriptionID == "sub_team_b" {
				return errors.New("mollie 500: try again")
			}
			return nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	code, body := callEraseWithBody(t, db, owner, `{"confirmed_organization_ids":["`+teamA+`","`+teamB+`"]}`)
	if code != http.StatusBadGateway {
		t.Fatalf("erase with the SECOND team's cascade failing = %d, want 502 (%v)", code, body)
	}
	if body["error"] != "workspace_delete_failed" {
		t.Errorf(`error = %v, want "workspace_delete_failed"`, body["error"])
	}
	if body["organization_id"] != teamB {
		t.Errorf("organization_id = %v, want the SECOND team %q", body["organization_id"], teamB)
	}

	deleted, _ := body["organizations_deleted"].([]any)
	if len(deleted) != 1 {
		t.Fatalf("organizations_deleted = %v, want exactly the FIRST team, not the second", body["organizations_deleted"])
	}
	entry, _ := deleted[0].(map[string]any)
	if entry["id"] != teamA {
		t.Errorf("organizations_deleted[0].id = %v, want the first team %q", entry["id"], teamA)
	}

	if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, teamA); n != 0 {
		t.Errorf("the FIRST team survived despite being destroyed before the failure (rows=%d)", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organizations WHERE id = $1`, teamB); n == 0 {
		t.Error("the SECOND team was destroyed despite its own cascade failing")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`, teamB); n == 0 {
		t.Error("the SECOND team's membership rows were destroyed despite its own cascade failing")
	}

	tombstonedUser, err := db.IsUserTombstoned(context.Background(), owner)
	if err != nil || tombstonedUser {
		t.Fatalf("the person was erased despite the SECOND team's cascade failing: %v %v", tombstonedUser, err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM deleted_users WHERE user_id = $1`, owner); n != 0 {
		t.Errorf("a deleted_users tombstone exists despite the person NOT being erased (rows=%d)", n)
	}
}
