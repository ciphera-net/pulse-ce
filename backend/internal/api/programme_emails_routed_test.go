//go:build !community

package api

// The programme emails through Dittofeed (14-11-2026, ruling): with the route on, a decision, a resend and a
// submission store ONE routed send each and email nobody; handed back, the sender mints (or replaces) the claim token
// and emails the applicant. The operator's notice of a new application stays a direct send to Ciphera's own inbox.
//
// Integration; self-skips without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/programme-email-routing.txt.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// programmeRelayStub records every send, as the opensource tests' stubs do, and returns a client for it.
func programmeRelayStub(t *testing.T) (*relay.Client, *[]map[string]interface{}) {
	t.Helper()
	calls := &[]map[string]interface{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		*calls = append(*calls, payload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return relay.New(srv.URL, "test-key", nil), calls
}

// programmeRoutingOn routes the programme emails for one test, as production does since wave 5 is on, with the sender
// mailing through rc; it removes the route and the messages the test stored afterwards.
func programmeRoutingOn(t *testing.T, db *database.Client, rc *relay.Client, cfg *config.Config) {
	t.Helper()
	db.SetDittofeedRouter(routeBroadcasts{})
	db.SetRoutedSender(database.SendProgrammeEmail, RoutedProgrammeEmailSender(db, rc, cfg.FrontendURL, cfg.ContactRecipient))
	started := time.Now().Add(-time.Minute)
	t.Cleanup(func() {
		db.SetRoutedSender(database.SendProgrammeEmail, nil)
		db.SetDittofeedRouter(nil)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE user_id = $1 AND created_at >= $2`,
			database.SystemProgrammeUserID, started)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_messages WHERE org_id = $1 AND created_at >= $2`,
			database.SystemProgrammeUserID, started)
	})
}

// storedProgrammeEmails reads the routed programme emails stored for one application and moment.
func storedProgrammeEmails(t *testing.T, db *database.Client, appID, stage string) []*database.DittofeedMessage {
	t.Helper()
	rows, err := db.DB().Query(`SELECT message_id FROM dittofeed_messages
		WHERE type_key = $1 AND org_id = $2 AND request ->> 'application_id' = $3 AND request ->> 'stage' = $4`,
		string(database.SendProgrammeEmail), database.SystemProgrammeUserID, appID, stage)
	if err != nil {
		t.Fatalf("stored programme emails: %v", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	var out []*database.DittofeedMessage
	for _, id := range ids {
		m, err := db.GetDittofeedMessage(context.Background(), id)
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		out = append(out, m)
	}
	return out
}

// handBack does what the message path does with a routed message: claim it, then produce it (its sender sends).
func handBack(t *testing.T, db *database.Client, m *database.DittofeedMessage) {
	t.Helper()
	ctx := context.Background()
	if claimed, err := db.ClaimDittofeedMessage(ctx, m.MessageID, database.DittofeedMessageProduced, time.Now()); err != nil || !claimed {
		t.Fatalf("claim %s: %v %v", m.MessageID, claimed, err)
	}
	if err := db.ProduceRoutedMessage(ctx, m); err != nil {
		t.Fatalf("produce %s: %v", m.MessageID, err)
	}
}

func programmeAdminRouter(cfg *config.Config, db *database.Client, rc *relay.Client) *gin.Engine {
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	ga.POST("/opensource-applications/:id/decide", AdminDecideOpenSourceApplicationHandler(db, rc, cfg))
	ga.POST("/opensource-applications/:id/resend-claim", AdminResendOpenSourceClaimLinkHandler(db, rc, cfg))
	return r
}

// 🔴 Routed, an approval emails nobody and mints nothing until it is handed back; then the applicant gets the
// approval with a link whose token is the one the row now holds.
//
// MUST FAIL ON: an email or a token before the hand-back, a token stored in the routed request, or a mailed link that
// is not the row's capability.
func TestProgrammeEmails_RoutedApprovalMintsTheLinkWhenHandedBack(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
		FrontendURL: "https://pulse.ciphera.net"}
	rc, calls := programmeRelayStub(t)
	programmeRoutingOn(t, db, rc, cfg)
	r := programmeAdminRouter(cfg, db, rc)
	id := seedOSSApplication(t, db, "Routed Approval (test fixture)")

	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved", "note": "Welcome."}); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	if n := len(applicantMails(*calls, "ada@example.com")); n != 0 {
		t.Fatalf("%d applicant emails before the hand-back, want 0", n)
	}
	if h := readOSSClaimHash(t, db, id); h != nil {
		t.Fatal("a claim token was minted before the email went out")
	}
	stored := storedProgrammeEmails(t, db, id, programmeStageDecision)
	if len(stored) != 1 {
		t.Fatalf("stored decision emails: %d, want 1", len(stored))
	}
	var req map[string]any
	if err := json.Unmarshal(stored[0].Request, &req); err != nil || len(req) != 2 {
		t.Errorf("the routed request is %s (%v): want only the application id and the moment", stored[0].Request, err)
	}

	handBack(t, db, stored[0])
	mails := applicantMails(*calls, "ada@example.com")
	if len(mails) != 1 || mails[0]["template"] != "pulse_opensource_approved" {
		t.Fatalf("after the hand-back: %v, want one pulse_opensource_approved", mails)
	}
	hash := readOSSClaimHash(t, db, id)
	if hash == nil || sha256Hex(mailToken(t, mails[0])) != *hash {
		t.Errorf("the mailed link is not the row's capability (row %v)", hash)
	}
	if note, _ := mailData(t, mails[0])["decision_note"].(string); note != "Welcome." {
		t.Errorf("decision_note = %q", note)
	}
}

// 🔴 Routed, a resend changes nothing until it is handed back; then the token is replaced, the old link dies and the
// mail carries the new one. A claimed application is still refused before anything is stored.
//
// MUST FAIL ON: a token replaced before the email goes out, a stored resend for a claimed application, or an old link
// that still works after the resend went out.
func TestProgrammeEmails_RoutedResendReplacesTheLinkWhenHandedBack(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, ContactRecipient: "hello@ciphera.net",
		FrontendURL: "https://pulse.ciphera.net"}
	rc, calls := programmeRelayStub(t)
	r := programmeAdminRouter(cfg, db, rc)
	id := seedOSSApplication(t, db, "Routed Resend (test fixture)")
	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })

	// * Approved on the direct path (no route yet): the first link is minted and mailed in the request.
	if w := postOSSDecide(t, r, id, uuid.NewString(), map[string]any{"decision": "approved", "organization_id": org}); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	oldHash := readOSSClaimHash(t, db, id)
	if oldHash == nil || len(applicantMails(*calls, "ada@example.com")) != 1 {
		t.Fatal("the direct approval must mint and mail the first link")
	}

	programmeRoutingOn(t, db, rc, cfg)
	if w := postOSSResend(t, r, id, uuid.NewString()); w.Code != http.StatusOK {
		t.Fatalf("resend: %d %s", w.Code, w.Body.String())
	}
	if h := readOSSClaimHash(t, db, id); h == nil || *h != *oldHash {
		t.Fatal("the token changed before the resend's email went out")
	}
	stored := storedProgrammeEmails(t, db, id, programmeStageResend)
	if len(stored) != 1 {
		t.Fatalf("stored resends: %d, want 1", len(stored))
	}

	handBack(t, db, stored[0])
	newHash := readOSSClaimHash(t, db, id)
	mails := applicantMails(*calls, "ada@example.com")
	if newHash == nil || *newHash == *oldHash || len(mails) != 2 || sha256Hex(mailToken(t, mails[1])) != *newHash {
		t.Fatalf("after the hand-back: hash %v (old %v), %d mails; want a new token, mailed", newHash, *oldHash, len(mails))
	}
	if _, err := db.ClaimOpenSourceApplication(context.Background(), *oldHash, org); !errors.Is(err, database.ErrClaimNotFound) {
		t.Fatalf("THE OLD LINK STILL WORKS (or died wrong): %v", err)
	}

	// * Claimed now: a resend is refused before anything is stored.
	if _, err := db.ClaimOpenSourceApplication(context.Background(), *newHash, org); err != nil {
		t.Fatalf("claim with the new link: %v", err)
	}
	if w := postOSSResend(t, r, id, uuid.NewString()); w.Code != http.StatusConflict {
		t.Errorf("a resend after the claim answered %d, want 409", w.Code)
	}
	if n := len(storedProgrammeEmails(t, db, id, programmeStageResend)); n != 1 {
		t.Errorf("stored resends: %d, want still 1", n)
	}
}

// 🔴 Routed, a submission still notifies Ciphera's inbox at once (internal mail, direct) and waits to confirm to the
// applicant until the hand-back, which sends the fixed-text confirmation.
//
// MUST FAIL ON: the operator's notice held back, the applicant confirmed before the hand-back, or a confirmation that
// carries a field the form collected.
func TestProgrammeEmails_RoutedConfirmationWaitsForTheHandBack(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	rc, calls := programmeRelayStub(t)
	captchaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"valid": true, "risk_score": 90})
	}))
	t.Cleanup(captchaSrv.Close)
	cfg := &config.Config{ContactRecipient: "hello@ciphera.net", FrontendURL: "https://pulse.ciphera.net"}
	programmeRoutingOn(t, db, rc, cfg)
	r := gin.New()
	public := NewPublicShareGroup(r, (*redis.Client)(nil), cfg, "/api/v1/public")
	public.POST("/opensource-applications", TieredRateLimitMiddleware((*redis.Client)(nil), cfg, "expensive"),
		OpenSourceApplicationHandler(db, rc, cfg, client.New(captchaSrv.URL)))

	project := "Routed Confirmation (test fixture) " + uuid.NewString()[:8]
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM opensource_applications WHERE project_name = $1`, project) })
	email := "routed-" + uuid.NewString()[:8] + "@example.com"
	body, _ := json.Marshal(map[string]any{"project_name": project, "project_url": "https://github.com/example/" + uuid.NewString()[:8],
		"contact_email": email, "description": "A test fixture for the routed confirmation, about forty users.", "captcha_token": "tok"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/public/opensource-applications", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	if n := len(applicantMails(*calls, "hello@ciphera.net")); n != 1 {
		t.Errorf("Ciphera's inbox got %d notices, want 1 at once", n)
	}
	if n := len(applicantMails(*calls, email)); n != 0 {
		t.Fatalf("the applicant got %d emails before the hand-back, want 0", n)
	}
	stored := storedProgrammeEmails(t, db, created.ID, programmeStageReceived)
	if len(stored) != 1 {
		t.Fatalf("stored confirmations: %d, want 1", len(stored))
	}
	handBack(t, db, stored[0])
	mails := applicantMails(*calls, email)
	if len(mails) != 1 || mails[0]["template"] != "pulse_opensource_received" {
		t.Fatalf("after the hand-back: %v, want one pulse_opensource_received", mails)
	}
	if d := mailData(t, mails[0]); len(d) != 1 || d["pulse_url"] != "https://pulse.ciphera.net" {
		t.Errorf("the confirmation carries %v, want only pulse_url", d)
	}
}
