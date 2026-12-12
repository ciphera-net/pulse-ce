//go:build !community

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Tests for the claim leg (§4c). The router injects the authed context the way
// the billing tests do; permission enforcement itself belongs to the
// middleware's own tests.
func ossClaimRouter(db *database.Client, orgID, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/billing/claim-opensource", func(c *gin.Context) {
		if orgID != "" {
			c.Set("organizationID", orgID)
		}
		c.Set("userID", userID)
	}, ClaimOpenSourceApplicationHandler(db))
	return r
}

func postClaim(t *testing.T, r *gin.Engine, token string) *httptest.ResponseRecorder {
	t.Helper()
	buf, _ := json.Marshal(map[string]string{"token": token})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/billing/claim-opensource", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// approveWithToken drives the REAL decide flow so the token in the email and
// the hash in the row come from the production mint path, not a test re-build.
func approveWithToken(t *testing.T, db *database.Client) (appID, rawToken string) {
	t.Helper()
	return approveWithTokenOfKind(t, db, "opensource")
}

// approveWithTokenOfKind seeds an application of the given programme and
// walks it through approval, returning the mailed claim token. The default
// helper above stays open-source so every existing claim test is untouched.
func approveWithTokenOfKind(t *testing.T, db *database.Client, kind string) (appID, rawToken string) {
	t.Helper()
	id, err := db.CreateOpenSourceApplication(context.Background(), database.NewOpenSourceApplication{
		Kind:         kind,
		ProjectName:  "Claim Flow " + uuid.NewString(),
		ProjectURL:   "https://github.com/example/" + uuid.NewString(),
		ContactEmail: "ada@example.com",
		Description:  "A seeded fixture for the claim flow tests.",
	})
	if err != nil {
		t.Fatalf("seed application: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM opensource_applications WHERE id = $1`, id) })
	appID = id
	cfg := config2()
	r, calls := ossAdminRouterWithRelay(t, db, &cfg, http.StatusOK)
	if w := postOSSDecide(t, r, appID, uuid.NewString(), map[string]any{"decision": "approved"}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d — %s", w.Code, w.Body.String())
	}
	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 1 {
		t.Fatalf("want 1 decision mail, got %d", len(mails))
	}
	// Both programmes are template sends; the link travels as data.
	link, _ := mailData(t, mails[0])["claim_url"].(string)
	// The route is the programme's own: /startups/claim for startups. A
	// startups approval pointing at /open-source/claim is the bug this pins.
	want := claimPathForKind(kind) + "?token="
	idx := strings.Index(link, want)
	if idx < 0 {
		t.Fatalf("approval email for kind %q carries no %s link: %q", kind, want, link)
	}
	rawToken = link[idx+len(want):][:64]

	// The row must hold the HASH, never the raw token.
	var stored string
	if err := db.DB().QueryRow(
		`SELECT claim_token_hash FROM opensource_applications WHERE id = $1`, appID).Scan(&stored); err != nil {
		t.Fatalf("read claim hash: %v", err)
	}
	if stored == rawToken {
		t.Fatal("THE RAW TOKEN IS IN THE DATABASE")
	}
	sum := sha256.Sum256([]byte(rawToken))
	if stored != hex.EncodeToString(sum[:]) {
		t.Fatalf("stored hash does not match the mailed token")
	}
	return appID, rawToken
}

// config2 exists because the admin router helper wants a *config.Config with
// both secrets set; naming it keeps the call sites short.
func config2() config.Config {
	return config.Config{InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net", FrontendURL: "https://pulse.ciphera.net"}
}

func cleanupOrgBilling(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID) })
}

func TestOpenSourceClaim_GrantsThePlanExactlyOnce(t *testing.T) {
	db := dbtesting.OpenDB(t)
	appID, token := approveWithToken(t, db)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrgBilling(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	r := ossClaimRouter(db, org, uuid.NewString())

	if w := postClaim(t, r, token); w.Code != http.StatusOK {
		t.Fatalf("claim failed: %d — %s", w.Code, w.Body.String())
	}

	var planID string
	var limit int64
	if err := db.DB().QueryRow(
		`SELECT plan_id, pageview_limit FROM organization_billing WHERE organization_id = $1`, org).
		Scan(&planID, &limit); err != nil {
		t.Fatalf("read billing: %v", err)
	}
	if planID != "opensource" || limit != 100000 {
		t.Fatalf("granted %q/%d, want opensource/100000", planID, limit)
	}
	app, err := db.GetOpenSourceApplication(context.Background(), appID)
	if err != nil {
		t.Fatalf("read application: %v", err)
	}
	if app.OrganizationID == nil || *app.OrganizationID != org {
		t.Fatalf("application not attached to the claiming org: %v", app.OrganizationID)
	}

	// Single use: the same link again is refused and changes nothing.
	if w := postClaim(t, r, token); w.Code != http.StatusConflict {
		t.Fatalf("second claim must 409, got %d", w.Code)
	}
}

func TestOpenSourceClaim_RefusesAnUnknownAndAnExpiredToken(t *testing.T) {
	db := dbtesting.OpenDB(t)
	appID, token := approveWithToken(t, db)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrgBilling(t, db, org)
	r := ossClaimRouter(db, org, uuid.NewString())

	if w := postClaim(t, r, strings.Repeat("ab", 32)); w.Code != http.StatusNotFound {
		t.Fatalf("unknown token must 404, got %d", w.Code)
	}

	if _, err := db.DB().Exec(
		`UPDATE opensource_applications SET claim_expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, appID); err != nil {
		t.Fatalf("expire token: %v", err)
	}
	if w := postClaim(t, r, token); w.Code != http.StatusGone {
		t.Fatalf("expired token must 410, got %d", w.Code)
	}
	if status, _ := readOSSStatus(t, db, appID); status != "approved" {
		t.Fatalf("expiry handling must not touch the decision: %q", status)
	}
	var planID *string
	_ = db.DB().QueryRow(`SELECT plan_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&planID)
	if planID != nil && *planID == "opensource" {
		t.Fatal("AN EXPIRED TOKEN GRANTED THE PLAN")
	}
}

// A workspace paying real money must never have its plan replaced by a link
// click — that collision goes to a human, and the token survives for them.
func TestOpenSourceClaim_RefusesAPaidWorkspaceAndKeepsTheToken(t *testing.T) {
	db := dbtesting.OpenDB(t)
	_, token := approveWithToken(t, db)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrgBilling(t, db, org)
	if _, err := db.DB().Exec(`
		INSERT INTO organization_billing (organization_id, plan_id, billing_interval, pageview_limit, subscription_status, billing_subscription_id)
		VALUES ($1, 'team', 'monthly', 500000, 'active', 'sub_real_money')`, org); err != nil {
		t.Fatalf("seed paid billing: %v", err)
	}
	r := ossClaimRouter(db, org, uuid.NewString())

	if w := postClaim(t, r, token); w.Code != http.StatusConflict {
		t.Fatalf("paid workspace must be refused with 409, got %d", w.Code)
	}
	var planID string
	if err := db.DB().QueryRow(`SELECT plan_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&planID); err != nil {
		t.Fatalf("read billing: %v", err)
	}
	if planID != "team" {
		t.Fatalf("THE PAID PLAN WAS REPLACED: %q", planID)
	}
	// The refusal must not burn the token: the human path still needs it.
	var claimed *time.Time
	if err := db.DB().QueryRow(`SELECT claimed_at FROM opensource_applications WHERE claim_token_hash = $1`,
		func() string { s := sha256.Sum256([]byte(token)); return hex.EncodeToString(s[:]) }()).Scan(&claimed); err != nil {
		t.Fatalf("read claim state: %v", err)
	}
	if claimed != nil {
		t.Fatal("THE REFUSAL BURNT THE TOKEN")
	}
}

// 🔑 The claim grants the plan of the APPLICATION's kind. A startups approval
// must land the startups plan, never open source: the plan id is what the
// billing page labels, and a startup shown as "Open Source" is a false claim
// about the customer. Pinned against the hardcoded "opensource" this handler
// shipped with.
func TestOpenSourceClaim_StartupsGrantsTheStartupsPlan(t *testing.T) {
	db := dbtesting.OpenDB(t)
	appID, token := approveWithTokenOfKind(t, db, "startups")
	org := dbtesting.SeedOrg(t, db)
	cleanupOrgBilling(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	r := ossClaimRouter(db, org, uuid.NewString())

	w := postClaim(t, r, token)
	if w.Code != http.StatusOK {
		t.Fatalf("claim failed: %d — %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_id":"startups"`) {
		t.Errorf("response must name the granted plan: %s", w.Body.String())
	}
	var planID string
	if err := db.DB().QueryRow(
		`SELECT plan_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&planID); err != nil {
		t.Fatalf("read billing: %v", err)
	}
	if planID != "startups" {
		t.Fatalf("granted %q, want startups", planID)
	}
	app, err := db.GetOpenSourceApplication(context.Background(), appID)
	if err != nil {
		t.Fatalf("read application: %v", err)
	}
	if app.Kind != "startups" || app.OrganizationID == nil || *app.OrganizationID != org {
		t.Fatalf("application not attached as a startups grant: kind=%q org=%v", app.Kind, app.OrganizationID)
	}
}

// The nonprofit claim grants the nonprofit plan, never open source.
func TestOpenSourceClaim_NonprofitGrantsTheNonprofitPlan(t *testing.T) {
	db := dbtesting.OpenDB(t)
	appID, token := approveWithTokenOfKind(t, db, "nonprofit")
	org := dbtesting.SeedOrg(t, db)
	cleanupOrgBilling(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	r := ossClaimRouter(db, org, uuid.NewString())

	w := postClaim(t, r, token)
	if w.Code != http.StatusOK {
		t.Fatalf("claim failed: %d — %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_id":"nonprofit"`) {
		t.Errorf("response must name the granted plan: %s", w.Body.String())
	}
	var planID string
	if err := db.DB().QueryRow(
		`SELECT plan_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&planID); err != nil {
		t.Fatalf("read billing: %v", err)
	}
	if planID != "nonprofit" {
		t.Fatalf("granted %q, want nonprofit", planID)
	}
	app, err := db.GetOpenSourceApplication(context.Background(), appID)
	if err != nil {
		t.Fatalf("read application: %v", err)
	}
	if app.Kind != "nonprofit" || app.OrganizationID == nil || *app.OrganizationID != org {
		t.Fatalf("application not attached as a nonprofit grant: kind=%q org=%v", app.Kind, app.OrganizationID)
	}
}
