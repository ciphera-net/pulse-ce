//go:build !community

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// The claim leg of the Open Source programme (design doc §4c): the approval
// email carries a single-use token; presenting it here, AUTHENTICATED and
// with billing.manage on the workspace, attaches the organisation to the
// application and grants the plan. The operator's approve click is the last
// human act in the whole flow.

type ClaimOpenSourceRequest struct {
	Token string `json:"token" binding:"required"`
}

// ossClaimGrantYears: a claim grants one year; renewal is a human touchpoint
// on purpose (the programme wants a yearly "is the project still alive and
// happy" contact, and grant expiry is metric-only — see §2.6).
const ossClaimGrantYears = 1

func ClaimOpenSourceApplicationHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req ClaimOpenSourceRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		token := strings.TrimSpace(req.Token)
		// 32 bytes hex = 64 chars; anything else is not a token we minted.
		if len(token) != 64 {
			c.JSON(http.StatusNotFound, gin.H{"error": "This claim link isn't valid. Check the email for the full link, or reply to it for help."})
			return
		}

		orgID := c.GetString("organizationID")
		if orgID == "" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Finish setting up Pulse first, then open this link again."})
			return
		}

		// A workspace with a REAL paid subscription must not have its plan
		// silently replaced by a €0 grant via a link click. That collision is
		// rare and human-shaped; it gets a human.
		billing, err := db.GetOrganizationBilling(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("claim: billing lookup failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong — try again, or reply to the approval email."})
			return
		}
		if billing != nil && billing.BillingSubscriptionID != "" {
			c.JSON(http.StatusConflict, gin.H{"error": "There is already a paid subscription. Reply to the approval email and we will switch it over by hand."})
			return
		}

		sum := sha256.Sum256([]byte(token))
		app, err := db.ClaimOpenSourceApplication(c.Request.Context(), hex.EncodeToString(sum[:]), orgID)
		switch {
		case errors.Is(err, database.ErrClaimNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "This claim link isn't valid. Check the email for the full link, or reply to it for help."})
			return
		case errors.Is(err, database.ErrClaimAlreadyUsed):
			c.JSON(http.StatusConflict, gin.H{"error": "This link was already used. If that wasn't you, reply to the approval email."})
			return
		case errors.Is(err, database.ErrClaimExpired):
			c.JSON(http.StatusGone, gin.H{"error": "This link has expired. Reply to the approval email and we'll send a fresh one."})
			return
		case err != nil:
			slog.Error("claim: burn failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong — try again, or reply to the approval email."})
			return
		}

		// The token is burnt; now the grant. A failure here is loud — the
		// claim row already names the org, so an operator can finish by hand
		// and the applicant is told to reply rather than to retry a link that
		// can no longer work.
		// 🔑 The plan is chosen by the APPLICATION's kind, not hardcoded: the same
		// claim link serves both programmes, and planForKind is the one place
		// that maps a programme to its grant-only plan id.
		planID := planForKind(app.Kind)
		expiry := billingstate.ChargeDateFromTime(time.Now().AddDate(ossClaimGrantYears, 0, 0))
		if err := db.AdminGrantPlan(c.Request.Context(), orgID, planID, "monthly", 100000, expiry); err != nil {
			slog.Error("claim: token burnt but the grant FAILED — finish by hand from the application row",
				"error", err, "orgID", orgID, "application_id", app.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "The claim registered but the plan didn't attach. Reply to the approval email and we'll finish it by hand."})
			return
		}

		// Now that an organisation exists, the org-scoped audit row the decide
		// flow couldn't write (no org then) gets its counterpart here.
		userID := c.GetString("userID")
		var actor *string
		if userID != "" {
			actor = &userID
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgID, actor, nil,
			"oss_application_claimed", "opensource_application", map[string]interface{}{
				"application_id": app.ID,
				"project_name":   app.ProjectName,
				"plan_id":        planID,
				"kind":           app.Kind,
				"pageview_limit": 100000,
			}); err != nil {
			slog.Error("audit log write failed", "error", err,
				"action", "oss_application_claimed", "application_id", app.ID)
		}

		slog.Info("programme plan claimed", "application_id", app.ID, "orgID", orgID, "plan_id", planID)
		c.JSON(http.StatusOK, gin.H{
			"status":  "claimed",
			"plan_id": planID,
			"kind":    app.Kind,
			"project": app.ProjectName,
		})
	}
}
