//go:build !community

package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/jobs"
)

func monthlySummaryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, jobs.ErrMonthlySummaryNoSites):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrMonthlySummaryNotMember):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrMonthlySummaryQuiet):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrMonthlySummaryHeld):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		slog.Error("monthly summary: internal route failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the month could not be read"})
	}
}

// AdminMonthlySummaryPreviewHandler answers GET /internal/admin/monthly-summary/preview?organization_id=<uuid>
// [&month=<first day>]: what the workspace's month would send, read now, without claiming or sending anything (the
// payload, or null for a quiet month; its slot, when it is due, whether the beta is on for it). Read-only.
func AdminMonthlySummaryPreviewHandler(job *jobs.MonthlySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := strings.TrimSpace(c.Query("organization_id"))
		if _, err := uuid.Parse(orgID); err != nil {
			BadRequest(c, "organization_id must be a UUID")
			return
		}
		month, err := parseMonth(c.Query("month"))
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.Preview(c.Request.Context(), orgID, month)
		if err != nil {
			monthlySummaryError(c, err)
			return
		}
		c.JSON(http.StatusOK, pv)
	}
}

type monthlySummaryTestSendRequest struct {
	OrganizationID string `json:"organization_id"`
	UserID         string `json:"user_id"`
	Month          string `json:"month"`
}

// AdminMonthlySummaryTestSendHandler answers POST /internal/admin/monthly-summary/test-send {organization_id, user_id,
// month?}: the workspace's month sent now to ONE of its members, through the same type, payload and path as the
// summary on the 1st (jobs.MonthlySummaryJob.SendTest). ⚠️ X-Operator-Id is REQUIRED, as on every write here, and the
// recipient must be a member of the workspace: a test never carries one workspace's numbers to anybody outside it.
func AdminMonthlySummaryTestSendHandler(job *jobs.MonthlySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		operator, ok := adminActor(c)
		if !ok {
			return
		}
		var req monthlySummaryTestSendRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "body must be {organization_id, user_id, month?}")
			return
		}
		if _, err := uuid.Parse(req.OrganizationID); err != nil {
			BadRequest(c, "organization_id must be a UUID")
			return
		}
		if _, err := uuid.Parse(req.UserID); err != nil {
			BadRequest(c, "user_id must be a UUID")
			return
		}
		month, err := parseMonth(req.Month)
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.SendTest(c.Request.Context(), req.OrganizationID, req.UserID, month)
		if err != nil {
			monthlySummaryError(c, err)
			return
		}
		slog.Info("monthly summary: test sent", "operator", operator, "orgID", req.OrganizationID, "userID", req.UserID,
			"month", pv.Month[:7], "sites", len(pv.Payload.Sites))
		c.JSON(http.StatusAccepted, gin.H{"sent": true, "month": pv.Month, "sites": len(pv.Payload.Sites), "more_sites": pv.Payload.MoreSites})
	}
}

// parseMonth reads an optional `month` (the month's first day, YYYY-MM-DD); zero means the last whole month.
func parseMonth(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	d, err := parseCivilDay(raw)
	if err != nil || d.Day() != 1 {
		return time.Time{}, errors.New("month must be the first day of a month, YYYY-MM-DD")
	}
	return d, nil
}
