//go:build !community

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
)

// The Open Source programme's operator surface, reached ONLY under
// /internal/admin behind INTERNAL_SECRET — the estate's single admin surface
// since P3 (27-08-2026) — and driven by Warden.
//
// Contract: an internal note §4a.

// AllowedOSSApplicationStatus is every status the list filter accepts; it is
// the same closed set the table's CHECK enumerates.
var AllowedOSSApplicationStatus = []string{"pending", "approved", "denied"}

// AllowedOSSApplicationDecision is what a decide may write. "pending" is
// absent on purpose: a decision is terminal, and un-deciding an application by
// posting the initial state would erase the decider and the instant that the
// table's own constraint says must travel with a non-pending status.
var AllowedOSSApplicationDecision = []string{"approved", "denied"}

const (
	// ossApplicationListLimit caps the operator queue. Fixed rather than a
	// caller parameter: this is a work queue, not a paginated report, and a
	// knob here would be a knob nobody turns and everybody has to reason about.
	ossApplicationListLimit = 200

	// MaxOSSDecisionNoteLen matches the decision_note CHECK in migration 175.
	// Same number as the description cap, named separately because they are two
	// columns and a future change to one must not silently move the other.
	MaxOSSDecisionNoteLen = 4000

	// ossClaimTokenTTL is the claim link's validity window. One constant for
	// both mints (approve and resend) — the approval email promises "30 days"
	// in prose, and two literals would let the promise and the predicate drift.
	ossClaimTokenTTL = 30 * 24 * time.Hour
)

// AdminListOpenSourceApplicationsHandler lists applications.
//
// GET /internal/admin/opensource-applications?status=pending|approved|denied
// → {"applications": [...]} newest first, at most 200. No status returns
// EVERYTHING — that is the contract Warden's single-fetch queue is built on
// (it slices tabs and counts client-side from one read).
//
// 🔴 The absent param used to default to "pending" here, which silently
// disagreed with that contract: once every application was decided, Warden
// rendered "no applications yet" over a table with rows in it. An explicit
// value is still allowlisted — a typo'd filter must 400, never widen.
func AdminListOpenSourceApplicationsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		status := strings.TrimSpace(c.Query("status"))
		if status != "" {
			if _, ok := AllowlistString(status, "status", AllowedOSSApplicationStatus); !ok {
				BadRequest(c, "status must be one of: "+strings.Join(AllowedOSSApplicationStatus, ", "))
				return
			}
		}

		apps, err := db.ListOpenSourceApplications(c.Request.Context(), status, ossApplicationListLimit)
		if err != nil {
			slog.Error("failed to list opensource applications", "error", err, "status", status)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list applications"})
			return
		}

		// The data layer returns a non-nil empty slice, so an empty queue is
		// [] and not null. A client that has to special-case null renders
		// "failed to load" for "nothing to do", which are not the same screen.
		c.JSON(http.StatusOK, gin.H{"applications": apps})
	}
}

// DecideOSSApplicationRequest is the decide body.
type DecideOSSApplicationRequest struct {
	Decision string `json:"decision" binding:"required"`
	Note     string `json:"note"`
	// OrganizationID attaches the applicant's workspace when the operator
	// knows it. Usually empty: an anonymous application has no organisation,
	// approve does not auto-grant, and the org arrives later — if at all.
	OrganizationID string `json:"organization_id"`
}

// AdminDecideOpenSourceApplicationHandler records a terminal decision.
//
// POST /internal/admin/opensource-applications/:id/decide
//
// ⚠️ X-Operator-Id is REQUIRED and resolved BEFORE the mutation, for the reason
// GrantPlanHandler resolves it first: the audit write below is best-effort by
// design, so resolving afterwards would let an unattributable call decide an
// application and leave no record of who did it. The test asserts on the ROW,
// not on the status code — a mutant with the guard deleted still answers 400,
// because BadRequest has already committed the header by then.
func AdminDecideOpenSourceApplicationHandler(
	db *database.Client, relayClient *relay.Client, cfg *config.Config,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		var req DecideOSSApplicationRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		actorID, ok := adminActor(c)
		if !ok {
			return
		}

		if _, ok := AllowlistString(req.Decision, "decision", AllowedOSSApplicationDecision); !ok {
			BadRequest(c, "decision must be one of: "+strings.Join(AllowedOSSApplicationDecision, ", "))
			return
		}

		note := strings.TrimSpace(req.Note)
		if len(note) > MaxOSSDecisionNoteLen {
			BadRequest(c, "note must be at most 4000 characters")
			return
		}
		// Nullable, not "" — an absent note and an empty one are the same fact
		// here, and the column says so with NULL rather than with a sentinel.
		var notePtr *string
		if note != "" {
			notePtr = &note
		}

		var orgPtr *string
		if orgID := strings.TrimSpace(req.OrganizationID); orgID != "" {
			if _, err := uuid.Parse(orgID); err != nil {
				BadRequest(c, "organization_id must be a valid UUID")
				return
			}
			orgPtr = &orgID
		}

		app, err := db.DecideOpenSourceApplication(c.Request.Context(), id, req.Decision, notePtr, orgPtr, actorID)
		switch {
		case errors.Is(err, database.ErrApplicationNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Application not found"})
			return
		case errors.Is(err, database.ErrApplicationAlreadyDecided):
			// 409, not 200-and-overwrite. A double-click, a retried request or
			// a second operator must never silently replace a decision and its
			// attribution; the caller is told the state it lost to.
			c.JSON(http.StatusConflict, gin.H{"error": "Application has already been decided"})
			return
		case err != nil:
			slog.Error("failed to decide opensource application", "error", err, "applicationID", id)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to decide application"})
			return
		}

		// 🔴 org_audit_log IS ORG-SCOPED, AND AN ANONYMOUS APPLICATION HAS NO
		// ORG. org_id is NOT NULL there, so the row can only be written once a
		// workspace is attached — either in this request or by an earlier one.
		// The alternative would be inventing an org id to satisfy the column,
		// which puts a fabricated organisation in the estate's audit log to
		// make a write succeed. Warden's own log is the authoritative operator
		// record of this action in either case (it carries actor_type, step-up
		// state and the attempted/terminal pair that this log cannot), so the
		// no-org case logs the omission rather than faking it.
		if app.OrganizationID != nil {
			payload := map[string]interface{}{
				"application_id": app.ID,
				"decision":       app.Status,
				"project_name":   app.ProjectName,
				"project_url":    app.ProjectURL,
			}
			if app.DecisionNote != nil {
				payload["note"] = *app.DecisionNote
			}
			if err := db.InsertAuditLog(c.Request.Context(), *app.OrganizationID, &actorID, nil,
				"oss_application_decided", "opensource_application", payload); err != nil {
				slog.Error("audit log write failed", "error", err,
					"action", "oss_application_decided", "applicationID", app.ID)
			}
		} else {
			slog.Info("opensource application decided with no organisation attached; no org_audit_log row written",
				"applicationID", app.ID, "decision", app.Status, "actorID", actorID)
		}

		// The applicant hears the outcome from us directly (ruling
		// 02-09-2026). Safe to automate precisely because it is human-gated:
		// this line is only reachable after an operator's step-up-verified
		// decision, so the form cannot be pumped to make us send it.
		//
		// An approval also mints the CLAIM TOKEN (§4c): the link in the mail
		// is the whole rest of the process — clicking it while signed in
		// attaches the applicant's workspace and grants the plan, no operator
		// involved past this point. The raw token exists only where it is
		// minted and in the mail; the row keeps its hash.
		//
		// Through Dittofeed since 14-11-2026 (programme_emails.go): the email,
		// and so the token, is made when the journey hands it back, or now
		// when the send does not move.
		if _, err := deliverProgrammeEmail(c.Request.Context(), db, relayClient, cfg, app.ID,
			programmeStageDecision, programmeMessageID(app.ID, programmeStageDecision, "")); err != nil {
			slog.Error("opensource decision email failed",
				"error", err, "application_id", app.ID, "decision", app.Status)
		}

		c.JSON(http.StatusOK, gin.H{"application": app})
	}
}

// emailOpenSourceDecision tells the applicant the outcome, including the
// operator's note when one was written (operator-authored text — the one kind
// that is safe to forward from this flow). Best-effort: the decision row and
// Warden's audit trail are the record; a failed send is logged, never
// surfaced, and the operator's inbox thread (via the submission notification's
// Reply-To) remains the manual fallback.
// AdminResendOpenSourceClaimLinkHandler re-mints the claim token on an
// approved, still-unclaimed application and re-sends the approval email with
// the fresh link. The old link dies in the same UPDATE that mints the new one.
//
// POST /internal/admin/opensource-applications/:id/resend-claim
//
// ⚠️ X-Operator-Id is REQUIRED and resolved BEFORE the mutation, exactly as
// the decide handler does and for the same reason: the audit write below is
// best-effort, so resolving afterwards would let an unattributable call mint
// a plan-granting capability and leave no record of who asked for it.
//
// Unlike decide, this is not once-only — an operator may resend as often as
// the applicant loses the mail — but each resend invalidates every link
// before it, so at most one live capability exists at any instant.
func AdminResendOpenSourceClaimLinkHandler(
	db *database.Client, relayClient *relay.Client, cfg *config.Config,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		actorID, ok := adminActor(c)
		if !ok {
			return
		}

		// Decided BEFORE anything is routed (14-11-2026): a routed resend
		// replaces the token only when its email goes out, so the refusals
		// ResetOpenSourceClaimToken gives are asked of the row here first.
		app, err := db.GetOpenSourceApplication(c.Request.Context(), id)
		switch {
		case errors.Is(err, database.ErrApplicationNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Application not found"})
			return
		case err != nil:
			slog.Error("failed to read opensource application for a resend", "error", err, "applicationID", id)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resend the claim link"})
			return
		case app.ClaimedAt != nil:
			// The claim leg finished: a workspace holds the grant. Minting a
			// fresh capability now could hand the plan to a second org, so the
			// refusal is absolute, not advisory.
			c.JSON(http.StatusConflict, gin.H{"error": "Application has already been claimed"})
			return
		case app.Status != "approved":
			c.JSON(http.StatusConflict, gin.H{"error": "Only an approved application has a claim link to resend"})
			return
		}

		// Same org-scoped constraint as decide: an unclaimed application
		// usually has no organisation yet (it attaches at claim time), so the
		// pulse-side row exists only when an operator attached one at decide
		// time. Warden's own audit log is the authoritative operator record.
		if app.OrganizationID != nil {
			payload := map[string]interface{}{
				"application_id": app.ID,
				"project_name":   app.ProjectName,
				"project_url":    app.ProjectURL,
			}
			if err := db.InsertAuditLog(c.Request.Context(), *app.OrganizationID, &actorID, nil,
				"oss_application_link_resent", "opensource_application", payload); err != nil {
				slog.Error("audit log write failed", "error", err,
					"action", "oss_application_link_resent", "applicationID", app.ID)
			}
		}

		// The token is replaced (the old link dies) and the approval sent
		// when the email goes out: here when the send does not move, else
		// when Dittofeed hands it back. Every resend is its own message.
		routed, err := deliverProgrammeEmail(c.Request.Context(), db, relayClient, cfg, app.ID,
			programmeStageResend, programmeMessageID(app.ID, programmeStageResend, uuid.NewString()))
		switch {
		case err == nil, errors.Is(err, errProgrammeMailFailed):
			if err != nil {
				// Best-effort like every send on this flow: the new link is
				// in the row, and a second resend mints another.
				slog.Error("opensource claim link email failed", "error", err, "applicationID", app.ID)
			}
		case errors.Is(err, database.ErrApplicationNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Application not found"})
			return
		case errors.Is(err, database.ErrClaimAlreadyUsed):
			c.JSON(http.StatusConflict, gin.H{"error": "Application has already been claimed"})
			return
		case errors.Is(err, database.ErrApplicationNotApproved):
			c.JSON(http.StatusConflict, gin.H{"error": "Only an approved application has a claim link to resend"})
			return
		default:
			slog.Error("failed to reset opensource claim token", "error", err, "applicationID", id)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resend the claim link"})
			return
		}
		slog.Info("opensource claim link resent",
			"applicationID", app.ID, "actorID", actorID, "routed", routed)
		if fresh, err := db.GetOpenSourceApplication(c.Request.Context(), id); err == nil {
			app = fresh
		}

		c.JSON(http.StatusOK, gin.H{"application": app})
	}
}

func emailOpenSourceDecision(
	ctx context.Context, mailer programmeMailer, contactRecipient string, app database.OpenSourceApplication,
	claimURL string,
) error {
	// The shell templates carry the copy now (iris pulse_opensource_approved /
	// _denied, 02-09-2026 all-mail ruling). The approval template renders both
	// shapes from the data: a claim_url makes the button the single-use grant;
	// without one it walks the reply-based manual flow. The reviewer note is
	// optional in either mail and iris html-escapes it.
	// The programme picks the template pair (iris pulse_startups_* and pulse_nonprofit_* are exact
	// siblings of pulse_opensource_* with the same data keys); the data is the
	// same either way.
	template := deniedTemplateForKind(app.Kind)
	data := map[string]interface{}{"programme": app.Kind}
	if app.Status == "approved" {
		template = approvedTemplateForKind(app.Kind)
		if claimURL != "" {
			data["claim_url"] = claimURL
		}
	}
	if app.DecisionNote != nil && strings.TrimSpace(*app.DecisionNote) != "" {
		data["decision_note"] = *app.DecisionNote
	}

	if err := mailer.SendWithReplyTo(ctx, stripHeaderChars(app.ContactEmail), contactRecipient, template, data); err != nil {
		return fmt.Errorf("opensource decision email (%s): %w: %w", app.Status, errProgrammeMailFailed, err)
	}
	slog.Info("opensource decision email sent", "application_id", app.ID, "decision", app.Status)
	return nil
}

// errProgrammeMailFailed marks a programme email the relay did not take, apart from a refusal of the row (a claim
// already used, an application not approved), so a caller can treat the send as best-effort and the refusal as one.
var errProgrammeMailFailed = errors.New("programme email not sent")

// claimPathForKind is the frontend route the approval email links to. Both
// routes present the same token to the same endpoint; they differ only in
// the words on the page, and those words must match the programme — a
// startup handed /open-source/claim reads the wrong plan before it has
// clicked anything.
func claimPathForKind(kind string) string {
	switch kind {
	case "startups":
		return "/startups/claim"
	case "nonprofit":
		return "/nonprofits/claim"
	default:
		return "/open-source/claim"
	}
}
