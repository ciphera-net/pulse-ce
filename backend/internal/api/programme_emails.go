//go:build !community

package api

// The open-source and startup programme emails to the APPLICANT, through Dittofeed (14-11-2026, ruling: every
// Pulse email goes through it). Three moments send one: the application arrived ("received"), an operator decided it
// ("decision": approved with a single-use claim link, or denied), and an operator re-sent the approval with a fresh
// link ("resend"). Each is ONE routed send (database.SendProgrammeEmail) under the fixed user
// database.SystemProgrammeUserID, because an applicant usually has no workspace yet and Dittofeed's users are
// workspaces. The notice to Ciphera's own inbox (notifyOpenSourceApplication) is internal mail and stays direct.
//
// 🔑 The routed request holds the application id and the moment, nothing else: no address (read from the row when
// the email goes out) and no claim token. The row keeps only a token's hash, so a raw token can exist only at minting;
// sendProgrammeEmail therefore mints it when the email goes out, on both paths.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/relay"
)

const (
	programmeStageReceived = "received"
	programmeStageDecision = "decision"
	programmeStageResend   = "resend"
)

// routedProgrammeEmail is what a routed programme email stores (dittofeed_messages.request).
type routedProgrammeEmail struct {
	ApplicationID string `json:"application_id"`
	Stage         string `json:"stage"`
}

// programmeStore reads an application and attaches its claim token (*database.Client).
type programmeStore interface {
	GetOpenSourceApplication(ctx context.Context, id string) (database.OpenSourceApplication, error)
	SetOpenSourceClaimToken(ctx context.Context, id, tokenHash string, expiresAt time.Time) error
	ResetOpenSourceClaimToken(ctx context.Context, id, tokenHash string, expiresAt time.Time) (database.OpenSourceApplication, error)
}

// programmeMailer sends one template email with a Reply-To (*relay.Client).
type programmeMailer interface {
	Enabled() bool
	SendWithReplyTo(ctx context.Context, email, replyTo, template string, data map[string]interface{}) error
}

// newOpenSourceClaimToken makes a claim capability: 32 random bytes, hex on the wire, SHA-256 (hex) in the row.
func newOpenSourceClaimToken() (raw, hash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	raw = hex.EncodeToString(buf)
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

func openSourceClaimURL(frontendURL, kind, raw string) string {
	return strings.TrimRight(frontendURL, "/") + claimPathForKind(kind) + "?token=" + raw
}

// sendProgrammeEmail sends one programme email to the applicant, from the application as it is when the email goes
// out. The direct path and RoutedProgrammeEmailSender both call it, so the two cannot differ.
//
//   - received: the fixed-text confirmation (no field the form collected reaches it).
//   - decision: approved mints the claim token (SetOpenSourceClaimToken, once per application) and links it; a failed
//     mint falls back to the reply flow, as before. Denied carries no link.
//   - resend: ResetOpenSourceClaimToken replaces the token (the previous link dies in the same UPDATE) and the
//     approval goes out with the new one. Its refusals (not found, claimed, not approved) come back as they are.
//
// A failed send comes back as an error; the callers on the direct path log it, as every send on this flow is
// best-effort (the row is the record).
func sendProgrammeEmail(ctx context.Context, store programmeStore, mailer programmeMailer, frontendURL, contactRecipient, appID, stage string) error {
	var app database.OpenSourceApplication
	claimURL := ""
	switch stage {
	case programmeStageReceived:
		got, err := store.GetOpenSourceApplication(ctx, appID)
		if err != nil {
			return err
		}
		if !mailer.Enabled() {
			return nil
		}
		// The body stays FIXED TEXT by construction (confirmOpenSourceApplication, property 1): the template
		// interpolates nothing but this button URL.
		if err := mailer.SendWithReplyTo(ctx, stripHeaderChars(got.ContactEmail), contactRecipient,
			receivedTemplateForKind(got.Kind), map[string]interface{}{"pulse_url": "https://pulse.ciphera.net"}); err != nil {
			return fmt.Errorf("opensource applicant confirmation email: %w", err)
		}
		slog.Info("opensource applicant confirmation sent", "application_id", appID)
		return nil
	case programmeStageDecision:
		got, err := store.GetOpenSourceApplication(ctx, appID)
		if err != nil {
			return err
		}
		app = got
		switch app.Status {
		case "approved":
			// The CLAIM TOKEN (§4c): the link is the whole rest of the process. Its raw form exists only here and in
			// the mail; the row keeps the hash.
			raw, hash, err := newOpenSourceClaimToken()
			if err == nil {
				err = store.SetOpenSourceClaimToken(ctx, app.ID, hash, time.Now().Add(ossClaimTokenTTL))
			}
			if err != nil {
				slog.Error("opensource claim token mint failed; approval email falls back to the reply flow",
					"error", err, "application_id", app.ID)
			} else {
				claimURL = openSourceClaimURL(frontendURL, app.Kind, raw)
			}
		case "denied":
		default:
			return fmt.Errorf("opensource decision email %s: the application is %q, not decided", app.ID, app.Status)
		}
	case programmeStageResend:
		raw, hash, err := newOpenSourceClaimToken()
		if err != nil {
			return fmt.Errorf("opensource claim token re-mint: %w", err)
		}
		got, err := store.ResetOpenSourceClaimToken(ctx, appID, hash, time.Now().Add(ossClaimTokenTTL))
		if err != nil {
			return err
		}
		app, claimURL = got, openSourceClaimURL(frontendURL, got.Kind, raw)
	default:
		return fmt.Errorf("programme email for %s: unknown stage %q", appID, stage)
	}
	if !mailer.Enabled() {
		return nil
	}
	return emailOpenSourceDecision(ctx, mailer, contactRecipient, app, claimURL)
}

// RoutedProgrammeEmailSender is the routed sender for a programme email, registered at boot: the email the handler
// asked for, sent when Dittofeed (or the safety net) hands it back. Never retried: the delivery claim runs it at most
// once. A resend whose application was claimed (or is no longer approved) in the meantime has nothing to send.
func RoutedProgrammeEmailSender(store programmeStore, mailer programmeMailer, frontendURL, contactRecipient string) database.RoutedSender {
	return func(ctx context.Context, m *database.DittofeedMessage) error {
		var r routedProgrammeEmail
		if err := json.Unmarshal(m.Request, &r); err != nil {
			return fmt.Errorf("routed programme email %s: decode request: %w", m.MessageID, err)
		}
		err := sendProgrammeEmail(ctx, store, mailer, frontendURL, contactRecipient, r.ApplicationID, r.Stage)
		if errors.Is(err, database.ErrClaimAlreadyUsed) || errors.Is(err, database.ErrApplicationNotApproved) {
			slog.Info("routed programme email: nothing to send", "message_id", m.MessageID,
				"application_id", r.ApplicationID, "stage", r.Stage, "reason", err)
			return nil
		}
		if err != nil {
			slog.Error("routed programme email failed; not retried", "message_id", m.MessageID,
				"application_id", r.ApplicationID, "stage", r.Stage, "error", err)
			return fmt.Errorf("routed programme email %s: %w", m.MessageID, err)
		}
		return nil
	}
}

// deliverProgrammeEmail routes a programme email through Dittofeed, or sends it now when it does not move (no
// Dittofeed, its wave not released, the bypass, no sender, a store that failed: database.RouteSend). It answers
// whether it was routed, and on the direct path what sendProgrammeEmail answered.
func deliverProgrammeEmail(ctx context.Context, db *database.Client, relayClient *relay.Client, cfg *config.Config, appID, stage, messageID string) (bool, error) {
	if req, err := json.Marshal(routedProgrammeEmail{ApplicationID: appID, Stage: stage}); err == nil &&
		!db.RouteSend(ctx, database.SendProgrammeEmail, database.SystemProgrammeUserID, messageID, req) {
		slog.Info("programme email: routed through Dittofeed", "message_id", messageID, "application_id", appID, "stage", stage)
		return true, nil
	}
	return false, sendProgrammeEmail(ctx, db, relayClient, cfg.FrontendURL, cfg.ContactRecipient, appID, stage)
}

// programmeMessageID is a programme email's message id: one per application and moment, and one per resend.
func programmeMessageID(appID, stage, suffix string) string {
	id := string(database.SendProgrammeEmail) + ":" + appID + ":" + stage
	if suffix != "" {
		id += ":" + suffix
	}
	return id
}
