//go:build !community

package api

// Unit tests (no database) for the programme emails' one send function and their routed sender
// (programme_emails.go). The handlers' routed paths against Postgres are programme_emails_routed_test.go.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/relay"
)

type fakeProgrammeStore struct {
	app       database.OpenSourceApplication
	getErr    error
	setErr    error
	resetErr  error
	setHash   string
	resetHash string
	sets      int
	resets    int
}

func (f *fakeProgrammeStore) GetOpenSourceApplication(_ context.Context, id string) (database.OpenSourceApplication, error) {
	if f.getErr != nil {
		return database.OpenSourceApplication{}, f.getErr
	}
	return f.app, nil
}

func (f *fakeProgrammeStore) SetOpenSourceClaimToken(_ context.Context, _ string, hash string, _ time.Time) error {
	f.sets++
	f.setHash = hash
	return f.setErr
}

func (f *fakeProgrammeStore) ResetOpenSourceClaimToken(_ context.Context, _ string, hash string, _ time.Time) (database.OpenSourceApplication, error) {
	f.resets++
	if f.resetErr != nil {
		return database.OpenSourceApplication{}, f.resetErr
	}
	f.resetHash = hash
	return f.app, nil
}

type sentMail struct {
	to, replyTo, template string
	data                  map[string]interface{}
}

type fakeProgrammeMailer struct {
	disabled bool
	err      error
	sent     []sentMail
}

func (f *fakeProgrammeMailer) Enabled() bool { return !f.disabled }

func (f *fakeProgrammeMailer) SendWithReplyTo(_ context.Context, email, replyTo, template string, data map[string]interface{}) error {
	f.sent = append(f.sent, sentMail{email, replyTo, template, data})
	return f.err
}

const testFrontend = "https://pulse.ciphera.net/"
const testInbox = "hello@ciphera.net"

func programmeApp(status, kind string) database.OpenSourceApplication {
	note := "Lovely project."
	return database.OpenSourceApplication{ID: "app-1", Kind: kind, ContactEmail: "ada@example.com\r\nBcc: x@y.z",
		Status: status, DecisionNote: &note}
}

// claimToken reads the raw token out of a mail's claim_url, and checks the link's path for the programme.
func claimToken(t *testing.T, m sentMail, wantPath string) string {
	t.Helper()
	raw, _ := m.data["claim_url"].(string)
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		t.Fatalf("claim_url %q does not parse", raw)
	}
	if u.Path != wantPath {
		t.Errorf("claim_url path %q, want %q", u.Path, wantPath)
	}
	return u.Query().Get("token")
}

func hashOf(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// 🔴 Each moment sends its own email from the row as it is when the email goes out: the fixed-text confirmation, the
// approval with a link whose token hashes to what the row stored, the denial with no link, and the resend with a NEW
// token. The address loses its CR/LF on the way to the header.
//
// MUST FAIL ON: a link whose token is not the one the row holds, a token minted for a denial, a claim path for the
// wrong programme, a resend that reuses the decision's mint-once call, user text in the confirmation, or a header
// injection reaching the relay.
func TestSendProgrammeEmailEachMoment(t *testing.T) {
	ctx := context.Background()

	t.Run("received", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("pending", "startups")}, &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageReceived); err != nil {
			t.Fatal(err)
		}
		if len(mail.sent) != 1 || mail.sent[0].template != receivedTemplateForKind("startups") ||
			mail.sent[0].to != "ada@example.comBcc: x@y.z" || mail.sent[0].replyTo != testInbox {
			t.Fatalf("sent %+v", mail.sent)
		}
		if len(mail.sent[0].data) != 1 || mail.sent[0].data["pulse_url"] != "https://pulse.ciphera.net" {
			t.Errorf("the confirmation carries %v, want only the fixed pulse_url", mail.sent[0].data)
		}
		if store.sets+store.resets != 0 {
			t.Error("a confirmation minted a claim token")
		}
	})

	t.Run("approved", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("approved", "opensource")}, &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageDecision); err != nil {
			t.Fatal(err)
		}
		if store.sets != 1 || store.resets != 0 || len(mail.sent) != 1 || mail.sent[0].template != approvedTemplateForKind("opensource") {
			t.Fatalf("sets %d resets %d sent %+v", store.sets, store.resets, mail.sent)
		}
		if raw := claimToken(t, mail.sent[0], "/open-source/claim"); hashOf(raw) != store.setHash {
			t.Errorf("the mailed token does not hash to the stored one")
		}
		if mail.sent[0].data["decision_note"] != "Lovely project." {
			t.Errorf("decision_note = %v", mail.sent[0].data["decision_note"])
		}
	})

	t.Run("approved, the mint fails: the reply flow", func(t *testing.T) {
		store := &fakeProgrammeStore{app: programmeApp("approved", "opensource"), setErr: errors.New("no eligible row")}
		mail := &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageDecision); err != nil {
			t.Fatal(err)
		}
		if _, has := mail.sent[0].data["claim_url"]; has || mail.sent[0].template != approvedTemplateForKind("opensource") {
			t.Errorf("a failed mint sent %+v, want the approval without a link", mail.sent[0])
		}
	})

	t.Run("denied", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("denied", "startups")}, &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageDecision); err != nil {
			t.Fatal(err)
		}
		if store.sets != 0 || mail.sent[0].template != deniedTemplateForKind("startups") {
			t.Errorf("a denial: sets %d template %q", store.sets, mail.sent[0].template)
		}
		if _, has := mail.sent[0].data["claim_url"]; has {
			t.Error("a denial carries a claim link")
		}
	})

	t.Run("pending is no decision", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("pending", "opensource")}, &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageDecision); err == nil || len(mail.sent) != 0 {
			t.Errorf("a pending application: err %v, sent %d; want an error and nothing sent", err, len(mail.sent))
		}
	})

	t.Run("resend", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("approved", "startups")}, &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageResend); err != nil {
			t.Fatal(err)
		}
		if store.resets != 1 || store.sets != 0 {
			t.Fatalf("a resend: resets %d sets %d, want the reset (the mint-once call would refuse)", store.resets, store.sets)
		}
		if raw := claimToken(t, mail.sent[0], "/startups/claim"); hashOf(raw) != store.resetHash {
			t.Errorf("the resent token does not hash to the reset one")
		}
	})

	t.Run("resend of a claimed application", func(t *testing.T) {
		store := &fakeProgrammeStore{app: programmeApp("approved", "opensource"), resetErr: database.ErrClaimAlreadyUsed}
		mail := &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageResend); !errors.Is(err, database.ErrClaimAlreadyUsed) || len(mail.sent) != 0 {
			t.Errorf("err %v sent %d, want ErrClaimAlreadyUsed and nothing sent", err, len(mail.sent))
		}
	})

	t.Run("the relay refuses", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("denied", "opensource")}, &fakeProgrammeMailer{err: errors.New("503")}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageDecision); !errors.Is(err, errProgrammeMailFailed) {
			t.Errorf("err %v, want errProgrammeMailFailed", err)
		}
	})

	t.Run("no relay: the approval's token is still minted", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("approved", "opensource")}, &fakeProgrammeMailer{disabled: true}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", programmeStageDecision); err != nil || store.sets != 1 || len(mail.sent) != 0 {
			t.Errorf("err %v sets %d sent %d, want nil, a minted token and no mail", err, store.sets, len(mail.sent))
		}
	})

	t.Run("an unknown moment", func(t *testing.T) {
		store, mail := &fakeProgrammeStore{app: programmeApp("approved", "opensource")}, &fakeProgrammeMailer{}
		if err := sendProgrammeEmail(ctx, store, mail, testFrontend, testInbox, "app-1", "reminder"); err == nil || len(mail.sent) != 0 {
			t.Errorf("err %v sent %d", err, len(mail.sent))
		}
	})
}

// 🔴 Handed back, the routed sender sends the stored moment for the stored application; a resend whose application
// was claimed meanwhile has nothing to send (no error, nothing mailed); a broken request never reaches the relay.
//
// MUST FAIL ON: a stored request read wrong (another moment sent), a claimed resend counted as a failure, or a decode
// failure swallowed.
func TestRoutedProgrammeEmailSender(t *testing.T) {
	ctx := context.Background()
	msg := func(stage string) *database.DittofeedMessage {
		raw, _ := json.Marshal(routedProgrammeEmail{ApplicationID: "app-1", Stage: stage})
		return &database.DittofeedMessage{MessageID: programmeMessageID("app-1", stage, ""), Request: raw}
	}
	store, mail := &fakeProgrammeStore{app: programmeApp("denied", "opensource")}, &fakeProgrammeMailer{}
	if err := RoutedProgrammeEmailSender(store, mail, testFrontend, testInbox)(ctx, msg(programmeStageDecision)); err != nil {
		t.Fatal(err)
	}
	if len(mail.sent) != 1 || mail.sent[0].template != deniedTemplateForKind("opensource") {
		t.Fatalf("sent %+v, want the denial", mail.sent)
	}

	claimed := &fakeProgrammeStore{app: programmeApp("approved", "opensource"), resetErr: database.ErrClaimAlreadyUsed}
	mail = &fakeProgrammeMailer{}
	if err := RoutedProgrammeEmailSender(claimed, mail, testFrontend, testInbox)(ctx, msg(programmeStageResend)); err != nil || len(mail.sent) != 0 {
		t.Errorf("a claimed resend answered %v with %d mails, want nil and none", err, len(mail.sent))
	}

	mail = &fakeProgrammeMailer{}
	if err := RoutedProgrammeEmailSender(store, mail, testFrontend, testInbox)(ctx,
		&database.DittofeedMessage{MessageID: "programme_application_email:bad", Request: json.RawMessage(`{"stage":`)}); err == nil || len(mail.sent) != 0 {
		t.Errorf("a broken request answered %v with %d mails", err, len(mail.sent))
	}
	if id := programmeMessageID("app-1", programmeStageResend, "u"); !strings.HasPrefix(id, "programme_application_email:app-1:resend:") {
		t.Errorf("message id %q", id)
	}
}

// TestEveryApplicationKindHasItsOwnProgramme walks AllowedApplicationKind and requires, for each kind, its own
// template at each of the four stages, its own plan, label and claim path. A kind added to the allowlist without its
// arms falls through to open source and collides with another kind here, so it fails instead of mailing the wrong
// programme's copy or granting the wrong plan.
func TestEveryApplicationKindHasItsOwnProgramme(t *testing.T) {
	stages := map[string]func(string) string{
		"application": applicationTemplateForKind,
		"received":    receivedTemplateForKind,
		"approved":    approvedTemplateForKind,
		"denied":      deniedTemplateForKind,
		"plan":        planForKind,
		"label":       programmeLabel,
		"claim path":  claimPathForKind,
	}
	for stage, fn := range stages {
		seen := map[string]string{}
		for _, kind := range AllowedApplicationKind {
			got := fn(kind)
			if got == "" {
				t.Errorf("%s for kind %q is empty", stage, kind)
			}
			if other, dup := seen[got]; dup {
				t.Errorf("%s for kind %q and %q are both %q: a kind is falling through to another programme", stage, kind, other, got)
			}
			seen[got] = kind
		}
	}
	for _, kind := range AllowedApplicationKind {
		if _, ok := AllowlistString(planForKind(kind), "plan_id", AllowedBillingPlanID); !ok {
			t.Errorf("the plan %q for kind %q is not an allowed billing plan id", planForKind(kind), kind)
		}
	}
}

// The nonprofit programme's exact names, shared with iris and the website.
func TestNonprofitProgrammeNames(t *testing.T) {
	if applicationTemplateForKind("nonprofit") != relay.TemplateNonprofitApplication ||
		receivedTemplateForKind("nonprofit") != "pulse_nonprofit_received" ||
		approvedTemplateForKind("nonprofit") != "pulse_nonprofit_approved" ||
		deniedTemplateForKind("nonprofit") != "pulse_nonprofit_denied" ||
		relay.TemplateNonprofitApplication != "pulse_nonprofit_application" {
		t.Error("nonprofit templates are not pulse_nonprofit_{application,received,approved,denied}")
	}
	if planForKind("nonprofit") != "nonprofit" || programmeLabel("nonprofit") != "Nonprofit" ||
		claimPathForKind("nonprofit") != "/nonprofits/claim" {
		t.Error("nonprofit plan, label or claim path is wrong")
	}
	// Rows written before kinds existed keep open source.
	if planForKind("") != "opensource" || programmeLabel("") != "Open Source" || claimPathForKind("") != "/open-source/claim" {
		t.Error("an empty kind must stay open source")
	}
}
