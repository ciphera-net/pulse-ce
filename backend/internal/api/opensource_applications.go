//go:build !community

package api

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
)

// The Open Source programme's public intake.
// Contract: an internal note §4a.
//
// This route lives on the ANONYMOUS group built by NewPublicShareGroup, so it
// inherits the group's public-surface marker and general rate limit, and it
// carries the "expensive" tier on top of that. It is not a share read — the
// group is a caller class, not a topic — and it is deliberately NOT registered
// through RegisterPublicShareRoutes, whose four-entry list is a closed privacy
// decision about what a share link may READ.
//
// Everything here is written by a stranger. The gates, in order: captcha (the
// same contract PublicSiteAuthHandler uses), field validation, then one INSERT.
// The notification email is best-effort AFTER the insert — see below.
//
// ⚠️ CORS. This route is NOT in IngestPaths, so it gets the allowlist branch of
// CORSMiddleware rather than the permissive one — correct, since it is not a
// tracking beacon. It works from the Pulse frontend because that origin is
// FRONTEND_URL. If /open-source ever moves to the marketing site, that origin
// has to join CORS_ORIGIN or every browser submission fails preflight, with
// nothing in this handler's logs to say why.
const (
	MaxOSSProjectNameLen  = 200
	MaxOSSProjectURLLen   = 500
	MaxOSSContactEmailLen = 320
	MaxOSSDescriptionLen  = 4000

	// MinOSSDescriptionLen keeps "hi" out of the queue without pretending to
	// judge the content. An operator reads every row; the floor only has to
	// stop the accidental empty submit.
	MinOSSDescriptionLen = 20

	// ossCaptchaAction scopes the captcha token to this form.
	//
	// ⚠️ THE FRONTEND MUST SOLVE WITH THIS EXACT STRING. captcha-backend binds
	// the token to the action supplied at solve time and enforces the binding on
	// validate (the same hardening that gave PublicSiteAuthHandler its
	// "pulse_public_site"), so a mismatch is an unconditional 401 that looks
	// like a broken captcha rather than a wiring error.
	ossCaptchaAction = "pulse_opensource_application"
)

// AllowedApplicationKind is every programme the shared intake accepts; the
// same closed set migration 179's CHECK enumerates. An absent kind is mapped
// to "opensource" by the handler so the form that predates the column keeps
// working unchanged.
var AllowedApplicationKind = []string{"opensource", "startups", "nonprofit"}

// OpenSourceApplicationRequest is the POST /api/v1/public/opensource-applications body.
//
// NO HONEYPOT FIELD, and that is a decision rather than an oversight. The
// contract calls one optional; the obvious name for it — the one the Pulse
// contact form uses — is "website", and this form already has project_url,
// which IS the applicant's website. A hidden trap field sitting next to a real
// field that means the same word is how a legitimate submission gets silently
// dropped a year from now by somebody who wires the visible field to the wrong
// key. The captcha and the expensive-tier limit are the gates here.
type OpenSourceApplicationRequest struct {
	// Kind selects the programme: "opensource" (default), "startups" or "nonprofit". All
	// post to this one handler and land in the same review queue.
	Kind         string `json:"kind"`
	ProjectName  string `json:"project_name"`
	ProjectURL   string `json:"project_url"`
	ContactEmail string `json:"contact_email"`
	Description  string `json:"description"`

	// Captcha — token preferred (Validate), id+solution fallback (Verify).
	CaptchaToken    string `json:"captcha_token"`
	CaptchaID       string `json:"captcha_id"`
	CaptchaSolution string `json:"captcha_solution"`
}

// looksLikeEmailAddress is deliberately loose.
//
// The strict-regex version of this check (the one the contact form carries)
// rejects real addresses — quoted local parts, new TLDs, plus-addressing in
// shapes the pattern did not anticipate — and every rejection is a maintainer
// who could not apply and had no way to know why. The address is not a
// credential here: it is a reply-to on one email to an inbox a person reads. So
// the rule is the contract's rule — it must contain '@', with something either
// side of it — plus a refusal of whitespace and CR/LF, which is not pedantry
// but header-injection defence, since this value becomes a Reply-To.
func looksLikeEmailAddress(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	at := strings.LastIndexByte(s, '@')
	return at > 0 && at < len(s)-1
}

// looksLikeProjectURL accepts what a maintainer actually types when asked where
// their project lives: a full http(s) URL, or a bare repository path such as
// "owner/repo" or "github.com/owner/repo".
//
// It does NOT try to decide whether the host exists, resolves, or is a forge —
// that is a judgement for the operator reading the application, and a checker
// that guessed at it would reject self-hosted Forgejo and sourcehut projects,
// which are exactly the population this programme is for.
func looksLikeProjectURL(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		u, err := url.Parse(s)
		return err == nil && u.Host != ""
	}
	// Any other scheme is refused: mailto:, javascript: and friends have no
	// business in a field an operator will click. A colon anywhere in a
	// schemeless value is enough to say so.
	if strings.Contains(s, ":") {
		return false
	}
	// A bare path needs a separator with something on both sides.
	slash := strings.IndexByte(s, '/')
	return slash > 0 && slash < len(s)-1
}

// OpenSourceApplicationHandler accepts an anonymous application to the Open
// Source plan programme.
//
// POST /api/v1/public/opensource-applications → 201 {"id": "<uuid>"}
func OpenSourceApplicationHandler(
	db *database.Client, relayClient *relay.Client, cfg *config.Config, captchaClient *client.Client,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req OpenSourceApplicationRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		// * Captcha first, before any field is examined and long before
		// * anything is written — the same order and the same two-mode contract
		// * as PublicSiteAuthHandler. An unsolved form must cost a stranger the
		// * captcha, not a validation oracle over our field rules.
		// *
		// * IP binding stays DISABLED (empty string) for the reason the contact
		// * handler records: behind the Bunny edge, c.ClientIP() disagrees with
		// * the address the captcha service hashed at solve time, and enabling
		// * it 401s every legitimate submission.
		captchaValid := false
		if req.CaptchaToken != "" {
			result, err := captchaClient.Validate(req.CaptchaToken, ossCaptchaAction, "", "")
			captchaValid = err == nil && result != nil && result.Valid
		} else if req.CaptchaID != "" && req.CaptchaSolution != "" {
			_, err := captchaClient.Verify(req.CaptchaID, req.CaptchaSolution, ossCaptchaAction)
			captchaValid = err == nil
		}
		if !captchaValid {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Captcha required"})
			return
		}

		kind := strings.TrimSpace(req.Kind)
		if kind == "" {
			kind = "opensource"
		}
		if _, ok := AllowlistString(kind, "kind", AllowedApplicationKind); !ok {
			BadRequest(c, "kind must be one of: "+strings.Join(AllowedApplicationKind, ", "))
			return
		}

		projectName := strings.TrimSpace(req.ProjectName)
		projectURL := strings.TrimSpace(req.ProjectURL)
		contactEmail := strings.TrimSpace(req.ContactEmail)
		description := strings.TrimSpace(req.Description)

		// * Each 400 names its own field. A generic "invalid submission" would
		// * make the applicant guess which of four things we disliked, and this
		// * form is the front door of a programme whose whole point is goodwill.
		switch {
		case projectName == "":
			BadRequest(c, "project_name is required")
			return
		case len(projectName) > MaxOSSProjectNameLen:
			BadRequest(c, "project_name must be at most 200 characters")
			return
		case projectURL == "":
			BadRequest(c, "project_url is required")
			return
		case len(projectURL) > MaxOSSProjectURLLen:
			BadRequest(c, "project_url must be at most 500 characters")
			return
		case !looksLikeProjectURL(projectURL):
			BadRequest(c, "project_url must be a link (https://…) or a repository path (owner/repo)")
			return
		case contactEmail == "":
			BadRequest(c, "contact_email is required")
			return
		case len(contactEmail) > MaxOSSContactEmailLen:
			BadRequest(c, "contact_email must be at most 320 characters")
			return
		case !looksLikeEmailAddress(contactEmail):
			BadRequest(c, "contact_email must be an email address")
			return
		case len(description) < MinOSSDescriptionLen:
			BadRequest(c, "description must be at least 20 characters")
			return
		case len(description) > MaxOSSDescriptionLen:
			BadRequest(c, "description must be at most 4000 characters")
			return
		}

		id, err := db.CreateOpenSourceApplication(c.Request.Context(), database.NewOpenSourceApplication{
			Kind:         kind,
			ProjectName:  projectName,
			ProjectURL:   projectURL,
			ContactEmail: contactEmail,
			Description:  description,
		})
		if err != nil {
			slog.Error("failed to store opensource application", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store application"})
			return
		}

		// 🔴 THE ROW IS THE RECORD; THE EMAIL IS A NUDGE. The notification is
		// sent AFTER the insert and its failure is logged, never surfaced: an
		// applicant who has been accepted must not be told to try again because
		// our own mail path was down, and a retry would then write a second row
		// for the same project. Warden's Applications page reads the table, so
		// nothing is lost when the mail fails — only the prompt to go and look.
		notifyOpenSourceApplication(c, relayClient, cfg, id, kind, projectName, projectURL, contactEmail, description)
		confirmOpenSourceApplication(c, db, relayClient, cfg, id, kind, contactEmail)

		c.JSON(http.StatusCreated, gin.H{"id": id})
	}
}

// notifyOpenSourceApplication sends the operator notification through the same
// Relay path the Pulse contact form uses (a template /v1/send — the
// pulse_opensource_application shell template since the 02-09-2026 all-mail
// ruling), to the same configured inbox (CONTACT_RECIPIENT, which already
// defaults to hello@ciphera.net). No new secret, no new configuration.
//
// Reply-To is the applicant, so answering the notification in the inbox drafts
// a reply to them rather than to the noreply envelope address — the behaviour
// the contact form was given for exactly this reason.
func notifyOpenSourceApplication(
	c *gin.Context, relayClient *relay.Client, cfg *config.Config,
	id, kind, projectName, projectURL, contactEmail, description string,
) {
	if !relayClient.Enabled() {
		slog.Warn("opensource application stored but relay is not configured; no notification sent",
			"application_id", id)
		return
	}

	// CR/LF out of the value that reaches the Reply-To header. Everything else
	// travels as template DATA — iris html-escapes it and the subject line is
	// sanitised server-side, so header injection has no surface left here.
	safeEmail := stripHeaderChars(contactEmail)

	if err := relayClient.SendWithReplyTo(
		c.Request.Context(), cfg.ContactRecipient, safeEmail,
		applicationTemplateForKind(kind), map[string]interface{}{
			"project_name":   projectName,
			"project_url":    projectURL,
			"contact_email":  contactEmail,
			"description":    description,
			"application_id": id,
			// Carried for the operator template and for anything that reads
			// the send log: which programme wrote in, and which plan an
			// approval grants. Warden's queue shows the kind too.
			"programme":     kind,
			"plan_to_grant": planForKind(kind),
		},
	); err != nil {
		slog.Error("opensource application notification email failed",
			"error", err, "application_id", id)
	}
}

// confirmOpenSourceApplication tells the APPLICANT their application arrived
// (ruling 02-09-2026: the applicant hears from us at submission and at
// decision). Two properties are load-bearing and pinned by tests:
//
//  1. THE BODY IS FIXED TEXT — no field the form collected appears in it. The
//     form is anonymous, so any user-supplied text in this mail would make the
//     captcha a paid ticket to send attacker-authored content to an arbitrary
//     address under our domain. A confirmation that carries nothing of theirs
//     is worthless to a spammer.
//  2. AT MOST ONE PER ADDRESS PER DAY, decided by the table itself (the row
//     count for this address), so repeat submissions cannot be pumped into a
//     mail stream at a victim.
//
// Best-effort like every send on this path: the row is the record.
func confirmOpenSourceApplication(
	c *gin.Context, db *database.Client, relayClient *relay.Client, cfg *config.Config,
	id, kind, contactEmail string,
) {
	if !relayClient.Enabled() {
		return
	}
	n, err := db.CountOpenSourceApplicationsByEmailSince(
		c.Request.Context(), contactEmail, time.Now().Add(-24*time.Hour))
	if err != nil {
		slog.Error("opensource confirmation dedup count failed; skipping confirmation",
			"error", err, "application_id", id)
		return
	}
	if n > 1 {
		slog.Info("opensource confirmation suppressed (address already confirmed today)",
			"application_id", id)
		return
	}

	// The body stays FIXED TEXT by construction: pulse_opensource_received
	// interpolates nothing but the producer-set button URL, so property 1
	// above survives the move onto the shell — no field the form collected
	// can reach the rendered mail. Through Dittofeed since 14-11-2026
	// (programme_emails.go, sendProgrammeEmail builds it); the dedup above
	// decides first whether there is an email at all.
	if _, err := deliverProgrammeEmail(c.Request.Context(), db, relayClient, cfg, id,
		programmeStageReceived, programmeMessageID(id, programmeStageReceived, "")); err != nil {
		slog.Error("opensource applicant confirmation email failed",
			"error", err, "application_id", id)
	}
}

// programmeLabel is the human name of a programme, for the raw-send stopgap
// mails and any prose. One function, so the programmes cannot drift into
// calling themselves different things in different emails. Every kind has its
// own arm; open source is the default only for rows written before kinds
// existed.
func programmeLabel(kind string) string {
	switch kind {
	case "startups":
		return "Startups"
	case "nonprofit":
		return "Nonprofit"
	default:
		return "Open Source"
	}
}

// planForKind is the grant-only plan id an approved application of this kind
// leads to. The mapping lives in ONE place so the operator notification, the
// decision email and the claim handler cannot disagree about which plan a
// programme grants. (internal/retention's applicationPlanRunsSQL repeats it in
// SQL: change both together.)
func planForKind(kind string) string {
	switch kind {
	case "startups":
		return "startups"
	case "nonprofit":
		return "nonprofit"
	default:
		return "opensource"
	}
}

// The four programme templates, selected by kind. iris carries an exact
// sibling set per programme (pulse_startups_*, pulse_nonprofit_*) with the same
// data keys as the open-source set, so the caller changes only the name.
func applicationTemplateForKind(kind string) string {
	switch kind {
	case "startups":
		return relay.TemplateStartupsApplication
	case "nonprofit":
		return relay.TemplateNonprofitApplication
	default:
		return relay.TemplateOpensourceApplication
	}
}

func receivedTemplateForKind(kind string) string {
	switch kind {
	case "startups":
		return relay.TemplateStartupsReceived
	case "nonprofit":
		return relay.TemplateNonprofitReceived
	default:
		return relay.TemplateOpensourceReceived
	}
}

func approvedTemplateForKind(kind string) string {
	switch kind {
	case "startups":
		return relay.TemplateStartupsApproved
	case "nonprofit":
		return relay.TemplateNonprofitApproved
	default:
		return relay.TemplateOpensourceApproved
	}
}

func deniedTemplateForKind(kind string) string {
	switch kind {
	case "startups":
		return relay.TemplateStartupsDenied
	case "nonprofit":
		return relay.TemplateNonprofitDenied
	default:
		return relay.TemplateOpensourceDenied
	}
}
