//go:build !community

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Tests for the Open Source programme's operator surface.
//
// The router mirrors main.go: auth lives on the GROUP, so a test that mounted
// the handlers bare would be testing a route shape production does not have.
// The relay stub records every send so the decision-email tests can assert on
// what actually left, and answers relayStatus so the failure path is testable.
func ossAdminRouterWithRelay(t *testing.T, db *database.Client, cfg *config.Config, relayStatus int) (*gin.Engine, *[]map[string]interface{}) {
	t.Helper()
	relayCalls := &[]map[string]interface{}{}
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		*relayCalls = append(*relayCalls, payload)
		w.WriteHeader(relayStatus)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(relaySrv.Close)

	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	relayClient := relay.New(relaySrv.URL, "test-key", nil)
	ga.GET("/opensource-applications", AdminListOpenSourceApplicationsHandler(db))
	ga.POST("/opensource-applications/:id/decide",
		AdminDecideOpenSourceApplicationHandler(db, relayClient, cfg))
	ga.POST("/opensource-applications/:id/resend-claim",
		AdminResendOpenSourceClaimLinkHandler(db, relayClient, cfg))
	return r, relayCalls
}

func ossAdminRouter(t *testing.T, db *database.Client, cfg *config.Config) *gin.Engine {
	t.Helper()
	r, _ := ossAdminRouterWithRelay(t, db, cfg, http.StatusOK)
	return r
}

// seedOSSApplication inserts one pending application and registers its cleanup.
func seedOSSApplication(t *testing.T, db *database.Client, projectName string) string {
	t.Helper()
	id, err := db.CreateOpenSourceApplication(context.Background(), database.NewOpenSourceApplication{
		ProjectName:  projectName,
		ProjectURL:   "https://github.com/example/" + uuid.NewString(),
		ContactEmail: "ada@example.com",
		Description:  "A seeded fixture for the operator surface tests.",
	})
	if err != nil {
		t.Fatalf("seed opensource application: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM opensource_applications WHERE id = $1`, id) })
	return id
}

func postOSSDecide(t *testing.T, r *gin.Engine, id, operator string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	buf, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost,
		"/internal/admin/opensource-applications/"+id+"/decide", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	if operator != "" {
		req.Header.Set(OperatorIDHeader, operator)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// readOSSStatus reads the stored status directly, because that — not the
// response code — is what these tests are actually about.
func readOSSStatus(t *testing.T, db *database.Client, id string) (status string, decidedBy *string) {
	t.Helper()
	app, err := db.GetOpenSourceApplication(context.Background(), id)
	if err != nil {
		t.Fatalf("read application %s: %v", id, err)
	}
	return app.Status, app.DecidedBy
}

func TestOpenSourceApplicationAdmin_RequiresTheInternalSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := ossAdminRouter(t, database.NewTestClient(), cfg)

	req := httptest.NewRequest(http.MethodGet, "/internal/admin/opensource-applications", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("an unauthenticated call to the operator surface must be 401, got %d", w.Code)
	}
}

// 🔴 ASSERTS ON THE ROW, NOT ON THE STATUS CODE. adminActor writes its 400 with
// BadRequest, which commits the header — so a mutant with `if !ok { return }`
// deleted still answers 400 while deciding the application anyway. The only
// question that separates them is whether the decision landed.
func TestOpenSourceApplicationAdmin_DecideDoesNotMutateWithoutAnOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "No Operator (test fixture)")

	w := postOSSDecide(t, r, id, "", map[string]any{"decision": "approved"})

	if w.Code != http.StatusBadRequest {
		t.Errorf("a missing %s must answer 400, got %d", OperatorIDHeader, w.Code)
	}
	status, decidedBy := readOSSStatus(t, db, id)
	if status != "pending" || decidedBy != nil {
		t.Fatalf("THE APPLICATION WAS DECIDED ANYWAY: status=%q decided_by=%v", status, decidedBy)
	}
}

func TestOpenSourceApplicationAdmin_DecideDoesNotMutateForANonUUIDOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "Malformed Operator (test fixture)")

	// decided_by is a UUID column, so a non-UUID would fail the write AFTER the
	// decision had already been taken. Refusing up front is the difference
	// between "nothing happened" and "it happened and nobody knows who did it".
	w := postOSSDecide(t, r, id, "not-a-uuid", map[string]any{"decision": "approved"})

	if w.Code != http.StatusBadRequest {
		t.Errorf("a malformed operator id must answer 400, got %d", w.Code)
	}
	if status, _ := readOSSStatus(t, db, id); status != "pending" {
		t.Fatalf("THE APPLICATION WAS DECIDED ANYWAY: status=%q", status)
	}
}

// The complement: a guard that refused everything would satisfy both tests
// above. With a well-formed operator the decision must actually land, carry its
// attribution, and — when an organisation is named — write the audit row.
func TestOpenSourceApplicationAdmin_DecideRecordsTheDecisionAndAudits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "Approved (test fixture)")

	org := dbtesting.SeedOrg(t, db)
	operator := uuid.NewString()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })

	w := postOSSDecide(t, r, id, operator, map[string]any{
		"decision":        "approved",
		"note":            "OSI licence, 400 monthly users.",
		"organization_id": org,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("a valid decide must be allowed through: got %d — %s", w.Code, w.Body.String())
	}

	app, err := db.GetOpenSourceApplication(context.Background(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if app.Status != "approved" {
		t.Errorf("status = %q, want approved", app.Status)
	}
	if app.DecidedBy == nil || *app.DecidedBy != operator {
		t.Errorf("decided_by = %v, want the relayed operator %s", app.DecidedBy, operator)
	}
	if app.DecidedAt == nil {
		t.Error("decided_at must be stamped with the decision")
	}
	if app.DecisionNote == nil || *app.DecisionNote != "OSI licence, 400 monthly users." {
		t.Errorf("decision_note = %v", app.DecisionNote)
	}
	if app.OrganizationID == nil || *app.OrganizationID != org {
		t.Errorf("organization_id = %v, want %s", app.OrganizationID, org)
	}

	var actor string
	if err := db.DB().QueryRow(
		`SELECT actor_id FROM org_audit_log
		  WHERE org_id = $1 AND action = 'oss_application_decided'
		    AND payload->>'application_id' = $2`, org, id).Scan(&actor); err != nil {
		t.Fatalf("expected an oss_application_decided audit row for org %s: %v", org, err)
	}
	if actor != operator {
		t.Errorf("audit actor_id = %q, want the relayed operator %q", actor, operator)
	}
}

// 🔴 A DOUBLE-CLICK MUST NOT FLIP A DECISION. The second call is refused with
// 409 and — the part that matters — the stored decision and its attribution are
// the FIRST operator's, unchanged.
func TestOpenSourceApplicationAdmin_DecidingTwiceIsRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "Decided Twice (test fixture)")

	first := uuid.NewString()
	second := uuid.NewString()

	if w := postOSSDecide(t, r, id, first, map[string]any{"decision": "approved"}); w.Code != http.StatusOK {
		t.Fatalf("the first decision must succeed: %d — %s", w.Code, w.Body.String())
	}

	w := postOSSDecide(t, r, id, second, map[string]any{"decision": "denied"})
	if w.Code != http.StatusConflict {
		t.Errorf("deciding an already-decided application must be 409, got %d", w.Code)
	}

	app, err := db.GetOpenSourceApplication(context.Background(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if app.Status != "approved" {
		t.Fatalf("THE DECISION WAS FLIPPED: status = %q, want the first decision \"approved\"", app.Status)
	}
	if app.DecidedBy == nil || *app.DecidedBy != first {
		t.Fatalf("THE ATTRIBUTION WAS OVERWRITTEN: decided_by = %v, want the first operator %s", app.DecidedBy, first)
	}
}

func TestOpenSourceApplicationAdmin_DecideRejectsAnUnknownDecision(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "Bad Decision Word (test fixture)")

	// "pending" is deliberately not a decision — un-deciding would strip the
	// decider and the instant the table's own constraint keeps together.
	for _, decision := range []string{"pending", "maybe", ""} {
		w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": decision})
		if w.Code != http.StatusBadRequest {
			t.Errorf("decision %q must be refused with 400, got %d", decision, w.Code)
		}
	}
	if status, _ := readOSSStatus(t, db, id); status != "pending" {
		t.Fatalf("an unknown decision changed the row: status = %q", status)
	}
}

func TestOpenSourceApplicationAdmin_DecideOnAnUnknownIDIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})

	// 404, not 409: "no such application" is somebody holding a stale id, while
	// "already decided" is the system working. Collapsing them would let a
	// broken lookup read as a business rule.
	w := postOSSDecide(t, r, uuid.NewString(), uuid.NewString(), map[string]any{"decision": "approved"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("an unknown application id must be 404, got %d — %s", w.Code, w.Body.String())
	}
}

// An anonymous application has no organisation, and org_audit_log.org_id is NOT
// NULL — so there is nothing to scope an audit row to. The decision must still
// land, and no organisation may be invented to make the audit write succeed.
func TestOpenSourceApplicationAdmin_DecideWithNoOrganisationStillDecides(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "Anonymous Applicant (test fixture)")

	w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "denied"})
	if w.Code != http.StatusOK {
		t.Fatalf("an application with no organisation must still be decidable: %d — %s", w.Code, w.Body.String())
	}

	app, err := db.GetOpenSourceApplication(context.Background(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if app.Status != "denied" || app.DecidedAt == nil {
		t.Errorf("the decision did not land: %+v", app)
	}
	if app.OrganizationID != nil {
		t.Errorf("no organisation may be invented: organization_id = %v", *app.OrganizationID)
	}

	var n int
	if err := db.DB().QueryRow(
		`SELECT COUNT(*) FROM org_audit_log
		  WHERE action = 'oss_application_decided' AND payload->>'application_id' = $1`, id).Scan(&n); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if n != 0 {
		t.Fatalf("an org-scoped audit row was written for an application with no organisation: %d rows", n)
	}
}

// 🔴 THE UNFILTERED READ MUST RETURN EVERYTHING, DECIDED ROWS INCLUDED.
// Warden fetches once with no filter and slices tabs/counts client-side. This
// test used to pin the opposite ("the default listing must be the pending
// queue") — and that default made the whole operator surface read "no
// applications yet" the moment the last pending application was decided,
// while approved rows sat in the table (found live on the first real grant,
// 02-09-2026). A regression here empties Warden's Approved and Denied tabs
// forever, silently.
func TestOpenSourceApplicationAdmin_ListDefaultsToEverything(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})

	older := seedOSSApplication(t, db, "List Older (test fixture)")
	newer := seedOSSApplication(t, db, "List Newer (test fixture)")
	// created_at defaults to NOW() and both rows land in the same transaction
	// window, so the ordering is pinned explicitly rather than left to clock
	// resolution — a flake here would read as a broken ORDER BY.
	if _, err := db.DB().Exec(
		`UPDATE opensource_applications SET created_at = NOW() - interval '1 hour' WHERE id = $1`, older); err != nil {
		t.Fatalf("age the older row: %v", err)
	}

	decided := seedOSSApplication(t, db, "List Decided (test fixture)")
	if w := postOSSDecide(t, r, decided, uuid.NewString(), map[string]any{"decision": "denied"}); w.Code != http.StatusOK {
		t.Fatalf("seed a decided row: %d", w.Code)
	}

	everything := listOSSApplications(t, r, "")
	posOlder, posNewer := indexOfApplication(everything, older), indexOfApplication(everything, newer)
	if posOlder < 0 || posNewer < 0 {
		t.Fatalf("the unfiltered listing is missing pending rows: %v", everything)
	}
	if posNewer > posOlder {
		t.Errorf("applications must be newest first: newer at %d, older at %d", posNewer, posOlder)
	}
	if indexOfApplication(everything, decided) < 0 {
		t.Fatal("A DECIDED APPLICATION VANISHED FROM THE UNFILTERED READ — this is the " +
			"exact defect that blanked Warden's queue on 02-09-2026")
	}

	// An explicit filter still narrows — widening a typo'd filter would be the
	// opposite bug.
	denied := listOSSApplications(t, r, "denied")
	if indexOfApplication(denied, decided) < 0 {
		t.Error("status=denied must return the decided application")
	}
	if indexOfApplication(denied, newer) >= 0 {
		t.Error("status=denied must not return pending applications")
	}

	req := httptest.NewRequest(http.MethodGet, "/internal/admin/opensource-applications?status=whatever", nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("an unknown status filter must be refused with 400, got %d", w.Code)
	}
}

func listOSSApplications(t *testing.T, r *gin.Engine, status string) []database.OpenSourceApplication {
	t.Helper()
	path := "/internal/admin/opensource-applications"
	if status != "" {
		path += "?status=" + status
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list %q: %d — %s", status, w.Code, w.Body.String())
	}
	// The key must be present and an array even when empty — a client that has
	// to special-case null renders "failed to load" for "nothing to do".
	if !bytes.Contains(w.Body.Bytes(), []byte(`"applications":[`)) {
		t.Fatalf("the listing must carry an applications ARRAY, got %s", w.Body.String())
	}
	var resp struct {
		Applications []database.OpenSourceApplication `json:"applications"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	return resp.Applications
}

func indexOfApplication(apps []database.OpenSourceApplication, id string) int {
	for i, a := range apps {
		if a.ID == id {
			return i
		}
	}
	return -1
}

// applicantMails filters the recorded relay sends down to the ones addressed
// to the given mailbox — the decision emails go to the applicant, and nothing
// else on this surface may.
func applicantMails(calls []map[string]interface{}, to string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, c := range calls {
		if c["email"] == to {
			out = append(out, c)
		}
	}
	return out
}

func TestOpenSourceApplicationAdmin_ApprovalEmailsTheApplicant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, calls := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusOK)
	id := seedOSSApplication(t, db, "Approval Email (test fixture)")

	w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{
		"decision": "approved",
		"note":     "Welcome aboard - lovely project.",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("decide failed: %d — %s", w.Code, w.Body.String())
	}

	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 1 {
		t.Fatalf("want exactly 1 decision email to the applicant, got %d (all calls: %d)", len(mails), len(*calls))
	}
	// The decision travels as a TEMPLATE send since the all-mail change
	// (02-09-2026): iris's pulse_opensource_approved owns subject and copy,
	// so the wire pin is the template name + the data that reaches it.
	if mails[0]["template"] != "pulse_opensource_approved" {
		t.Errorf("template = %v, want pulse_opensource_approved", mails[0]["template"])
	}
	if note, _ := mailData(t, mails[0])["decision_note"].(string); note != "Welcome aboard - lovely project." {
		t.Errorf("decision_note = %q — the reviewer's note must reach the applicant", note)
	}
	if mails[0]["reply_to"] != "hello@ciphera.net" {
		t.Errorf("reply_to = %v, want the operator inbox", mails[0]["reply_to"])
	}
}

func TestOpenSourceApplicationAdmin_DenialEmailsTheApplicantOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, calls := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusOK)
	id := seedOSSApplication(t, db, "Denial Email (test fixture)")

	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "denied"}); w.Code != http.StatusOK {
		t.Fatalf("decide failed: %d", w.Code)
	}
	// The 409 path must not mail the applicant a second, contradictory outcome.
	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved"}); w.Code != http.StatusConflict {
		t.Fatalf("double decide must 409, got %d", w.Code)
	}

	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 1 {
		t.Fatalf("want exactly 1 decision email after decide+409, got %d", len(mails))
	}
	if mails[0]["template"] != "pulse_opensource_denied" {
		t.Errorf("template = %v — a denial must not read as an approval", mails[0]["template"])
	}
}

func postOSSResend(t *testing.T, r *gin.Engine, id, operator string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/internal/admin/opensource-applications/"+id+"/resend-claim", nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	if operator != "" {
		req.Header.Set(OperatorIDHeader, operator)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// readOSSClaimHash reads the stored token hash directly — the tests below are
// about whether the capability changed, and only the row can say.
func readOSSClaimHash(t *testing.T, db *database.Client, id string) *string {
	t.Helper()
	var hash *string
	if err := db.DB().QueryRow(
		`SELECT claim_token_hash FROM opensource_applications WHERE id = $1`, id).Scan(&hash); err != nil {
		t.Fatalf("read claim_token_hash for %s: %v", id, err)
	}
	return hash
}

// mailData pulls the template data map out of a recorded send — the values
// iris renders. Fails loudly on a raw send: since the all-mail change every
// programme mail is a template send.
func mailData(t *testing.T, mail map[string]interface{}) map[string]interface{} {
	t.Helper()
	data, _ := mail["data"].(map[string]interface{})
	if data == nil {
		t.Fatalf("send carried no template data (raw send?): %v", mail)
	}
	return data
}

// mailToken pulls the raw claim token out of a recorded approval email, so the
// tests can prove the mail and the row describe the SAME capability. The link
// travels as data["claim_url"] since the all-mail change.
func mailToken(t *testing.T, mail map[string]interface{}) string {
	t.Helper()
	link, _ := mailData(t, mail)["claim_url"].(string)
	i := strings.Index(link, "token=")
	if i < 0 {
		t.Fatalf("no claim link in the email data: %q", link)
	}
	return link[i+len("token="):]
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// 🔴 THE OLD LINK MUST DIE THE INSTANT THE NEW ONE EXISTS. A resend that adds
// a second live capability would let a forwarded old mail and the new mail
// each grant a plan. The test claims with the pre-resend hash and must be told
// the token does not exist.
func TestOpenSourceApplicationAdmin_ResendReplacesTheTokenAndEmails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, calls := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusOK)
	id := seedOSSApplication(t, db, "Resend Replaces (test fixture)")

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })

	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{
		"decision": "approved", "organization_id": org,
	}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d — %s", w.Code, w.Body.String())
	}
	oldHash := readOSSClaimHash(t, db, id)
	if oldHash == nil {
		t.Fatal("approval must have minted a token")
	}

	operator := uuid.NewString()
	if w := postOSSResend(t, r, id, operator); w.Code != http.StatusOK {
		t.Fatalf("resend failed: %d — %s", w.Code, w.Body.String())
	}

	newHash := readOSSClaimHash(t, db, id)
	if newHash == nil || *newHash == *oldHash {
		t.Fatalf("the token must be REPLACED: old=%v new=%v", oldHash, newHash)
	}

	// The resent email carries the NEW capability, not a re-render of the old.
	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 2 {
		t.Fatalf("want the approval email plus one resend, got %d", len(mails))
	}
	if got := sha256Hex(mailToken(t, mails[1])); got != *newHash {
		t.Errorf("the resent email's token does not hash to the stored row: %q != %q", got, *newHash)
	}

	// The old capability is dead: claiming with the pre-resend hash finds nothing.
	if _, err := db.ClaimOpenSourceApplication(context.Background(), *oldHash, org); !errors.Is(err, database.ErrClaimNotFound) {
		t.Fatalf("THE OLD LINK STILL WORKS (or died wrong): err = %v, want ErrClaimNotFound", err)
	}
	// And the new one is live.
	if _, err := db.ClaimOpenSourceApplication(context.Background(), *newHash, org); err != nil {
		t.Fatalf("the new link must be claimable: %v", err)
	}

	var actor string
	if err := db.DB().QueryRow(
		`SELECT actor_id FROM org_audit_log
		  WHERE org_id = $1 AND action = 'oss_application_link_resent'
		    AND payload->>'application_id' = $2`, org, id).Scan(&actor); err != nil {
		t.Fatalf("expected an oss_application_link_resent audit row for org %s: %v", org, err)
	}
	if actor != operator {
		t.Errorf("audit actor_id = %q, want the relayed operator %q", actor, operator)
	}
}

// Once a workspace holds the grant, no fresh capability may be minted — a
// resend on a claimed application could hand the plan to a second org.
func TestOpenSourceApplicationAdmin_ResendRefusesAClaimedApplication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, calls := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusOK)
	id := seedOSSApplication(t, db, "Resend After Claim (test fixture)")
	org := dbtesting.SeedOrg(t, db)

	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved"}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d", w.Code)
	}
	hash := readOSSClaimHash(t, db, id)
	if _, err := db.ClaimOpenSourceApplication(context.Background(), *hash, org); err != nil {
		t.Fatalf("claim: %v", err)
	}
	mailsBefore := len(applicantMails(*calls, "ada@example.com"))

	w := postOSSResend(t, r, id, uuid.NewString())
	if w.Code != http.StatusConflict {
		t.Errorf("resend on a claimed application must be 409, got %d — %s", w.Code, w.Body.String())
	}
	if after := readOSSClaimHash(t, db, id); after == nil || *after != *hash {
		t.Fatalf("A NEW CAPABILITY WAS MINTED ON A CLAIMED APPLICATION: %v -> %v", hash, after)
	}
	if got := len(applicantMails(*calls, "ada@example.com")); got != mailsBefore {
		t.Errorf("a refused resend must send nothing: %d -> %d mails", mailsBefore, got)
	}
}

func TestOpenSourceApplicationAdmin_ResendRefusesPendingAndUnknown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, calls := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusOK)
	id := seedOSSApplication(t, db, "Resend While Pending (test fixture)")

	// A pending application has nothing to claim yet — 409, and no token may
	// appear on the row (that would let a later approve skip its own mint).
	w := postOSSResend(t, r, id, uuid.NewString())
	if w.Code != http.StatusConflict {
		t.Errorf("resend on a pending application must be 409, got %d — %s", w.Code, w.Body.String())
	}
	if hash := readOSSClaimHash(t, db, id); hash != nil {
		t.Fatalf("A TOKEN WAS MINTED ON A PENDING APPLICATION: %q", *hash)
	}
	if got := len(applicantMails(*calls, "ada@example.com")); got != 0 {
		t.Errorf("a refused resend must send nothing, got %d mails", got)
	}

	// 404, not 409: a stale id is not a business rule (ErrApplicationNotFound's
	// contract, same as decide).
	if w := postOSSResend(t, r, uuid.NewString(), uuid.NewString()); w.Code != http.StatusNotFound {
		t.Errorf("resend on an unknown id must be 404, got %d", w.Code)
	}
}

// Same mutant as the decide guard: BadRequest commits the 400 before the
// handler returns, so only the ROW can tell whether the guard actually gated.
func TestOpenSourceApplicationAdmin_ResendDoesNotMutateWithoutAnOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, calls := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusOK)
	id := seedOSSApplication(t, db, "Resend No Operator (test fixture)")

	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved"}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d", w.Code)
	}
	hash := readOSSClaimHash(t, db, id)
	mailsBefore := len(applicantMails(*calls, "ada@example.com"))

	w := postOSSResend(t, r, id, "")
	if w.Code != http.StatusBadRequest {
		t.Errorf("a missing %s must answer 400, got %d", OperatorIDHeader, w.Code)
	}
	if after := readOSSClaimHash(t, db, id); after == nil || *after != *hash {
		t.Fatalf("THE TOKEN WAS RE-MINTED WITHOUT AN OPERATOR: %v -> %v", hash, after)
	}
	if got := len(applicantMails(*calls, "ada@example.com")); got != mailsBefore {
		t.Errorf("an unattributed resend must send nothing: %d -> %d mails", mailsBefore, got)
	}
}

// The operator queue can only render claim state if the wire carries it — and
// the wire must NEVER carry the hash, which exists only to be compared against.
func TestOpenSourceApplicationAdmin_ListSerialisesClaimStateAndNeverTheHash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r := ossAdminRouter(t, db, &config.Config{InternalSecretWarden: testInternalSecret})
	id := seedOSSApplication(t, db, "Claim State On The Wire (test fixture)")
	org := dbtesting.SeedOrg(t, db)

	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved"}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d", w.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/internal/admin/opensource-applications?status=approved", nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d — %s", w.Code, w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte("claim_token_hash")) {
		t.Fatal("THE TOKEN HASH IS ON THE WIRE")
	}
	approved := listOSSApplications(t, r, "approved")
	i := indexOfApplication(approved, id)
	if i < 0 {
		t.Fatalf("approved listing is missing the seeded row")
	}
	if approved[i].ClaimExpiresAt == nil {
		t.Error("an approved application must serialise claim_expires_at")
	}
	if approved[i].ClaimedAt != nil {
		t.Error("an unclaimed application must serialise claimed_at as null")
	}

	hash := readOSSClaimHash(t, db, id)
	if _, err := db.ClaimOpenSourceApplication(context.Background(), *hash, org); err != nil {
		t.Fatalf("claim: %v", err)
	}
	approved = listOSSApplications(t, r, "approved")
	i = indexOfApplication(approved, id)
	if i < 0 || approved[i].ClaimedAt == nil {
		t.Fatal("a claimed application must serialise claimed_at")
	}
	if approved[i].OrganizationID == nil || *approved[i].OrganizationID != org {
		t.Errorf("the claimed workspace must be on the wire: %v", approved[i].OrganizationID)
	}
}

// A dead mail path must cost the applicant nothing: the decision stands and
// the request succeeds — the row is the record, the email is a courtesy.
func TestOpenSourceApplicationAdmin_DecisionSurvivesARelayFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	r, _ := ossAdminRouterWithRelay(t, db, &config.Config{
		InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
	}, http.StatusInternalServerError)
	id := seedOSSApplication(t, db, "Relay Down (test fixture)")

	w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved"})
	if w.Code != http.StatusOK {
		t.Fatalf("a relay failure must not fail the decision: got %d", w.Code)
	}
	if status, _ := readOSSStatus(t, db, id); status != "approved" {
		t.Fatalf("decision must stand despite the mail failure: %q", status)
	}
}

// A startups decision goes out on the startups templates — exact siblings of
// the open-source ones in iris — never on the open-source pair, which would
// tell the applicant they applied for a programme they did not apply for.
func TestOpenSourceApplicationAdmin_StartupsDecisionUsesTheStartupsTemplates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := config2()
	r, calls := ossAdminRouterWithRelay(t, db, &cfg, http.StatusOK)

	seed := func(name string) string {
		id, err := db.CreateOpenSourceApplication(context.Background(), database.NewOpenSourceApplication{
			Kind: "startups", ProjectName: name,
			ProjectURL: "https://example.com/" + uuid.NewString(), ContactEmail: "ada@example.com",
			Description: "A seeded startups fixture.",
		})
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM opensource_applications WHERE id = $1`, id) })
		return id
	}

	approved := seed("Startups Approve (test fixture)")
	if w := postOSSDecide(t, r, approved, uuid.NewString(), map[string]any{"decision": "approved", "note": "Welcome."}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d — %s", w.Code, w.Body.String())
	}
	denied := seed("Startups Deny (test fixture)")
	if w := postOSSDecide(t, r, denied, uuid.NewString(), map[string]any{"decision": "denied"}); w.Code != http.StatusOK {
		t.Fatalf("deny failed: %d — %s", w.Code, w.Body.String())
	}

	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 2 {
		t.Fatalf("want 2 decision mails, got %d", len(mails))
	}
	if mails[0]["template"] != "pulse_startups_approved" {
		t.Errorf("approval template = %v, want pulse_startups_approved", mails[0]["template"])
	}
	if mails[1]["template"] != "pulse_startups_denied" {
		t.Errorf("denial template = %v, want pulse_startups_denied", mails[1]["template"])
	}
	d := mailData(t, mails[0])
	if link, _ := d["claim_url"].(string); !strings.Contains(link, "/startups/claim?token=") {
		t.Errorf("a startups approval must link /startups/claim, got %v", d["claim_url"])
	}
	if d["decision_note"] != "Welcome." || d["programme"] != "startups" {
		t.Errorf("approval data = %v", d)
	}
}

// A nonprofit decision goes out on the nonprofit templates, exact siblings of
// the open-source ones in iris, never on the open-source pair, which would
// tell the applicant they applied for a programme they did not apply for.
func TestOpenSourceApplicationAdmin_NonprofitDecisionUsesTheNonprofitTemplates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := config2()
	r, calls := ossAdminRouterWithRelay(t, db, &cfg, http.StatusOK)

	seed := func(name string) string {
		id, err := db.CreateOpenSourceApplication(context.Background(), database.NewOpenSourceApplication{
			Kind: "nonprofit", ProjectName: name,
			ProjectURL: "https://example.com/" + uuid.NewString(), ContactEmail: "ada@example.com",
			Description: "A seeded nonprofit fixture.",
		})
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM opensource_applications WHERE id = $1`, id) })
		return id
	}

	approved := seed("Nonprofit Approve (test fixture)")
	if w := postOSSDecide(t, r, approved, uuid.NewString(), map[string]any{"decision": "approved", "note": "Welcome."}); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d — %s", w.Code, w.Body.String())
	}
	denied := seed("Nonprofit Deny (test fixture)")
	if w := postOSSDecide(t, r, denied, uuid.NewString(), map[string]any{"decision": "denied"}); w.Code != http.StatusOK {
		t.Fatalf("deny failed: %d — %s", w.Code, w.Body.String())
	}

	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 2 {
		t.Fatalf("want 2 decision mails, got %d", len(mails))
	}
	if mails[0]["template"] != "pulse_nonprofit_approved" {
		t.Errorf("approval template = %v, want pulse_nonprofit_approved", mails[0]["template"])
	}
	if mails[1]["template"] != "pulse_nonprofit_denied" {
		t.Errorf("denial template = %v, want pulse_nonprofit_denied", mails[1]["template"])
	}
	d := mailData(t, mails[0])
	if link, _ := d["claim_url"].(string); !strings.Contains(link, "/nonprofits/claim?token=") {
		t.Errorf("a nonprofit approval must link /nonprofits/claim, got %v", d["claim_url"])
	}
	if d["decision_note"] != "Welcome." || d["programme"] != "nonprofit" {
		t.Errorf("approval data = %v", d)
	}
}
