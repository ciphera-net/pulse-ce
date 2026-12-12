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

func dailySummaryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, jobs.ErrDailySummaryNoSites):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrDailySummaryNotMember):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrDailySummaryQuiet):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrDailySummaryHeld):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		slog.Error("daily summary: internal route failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the day could not be read"})
	}
}

// AdminDailySummaryPreviewHandler answers GET /internal/admin/daily-summary/preview?organization_id=<uuid>[&day=
// <YYYY-MM-DD>]: what the workspace's day would send, read now, without claiming or sending anything (the payload, or
// null for a quiet day; its slot, when it is due, whether the beta is on for it). Read-only.
func AdminDailySummaryPreviewHandler(job *jobs.DailySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := strings.TrimSpace(c.Query("organization_id"))
		if _, err := uuid.Parse(orgID); err != nil {
			BadRequest(c, "organization_id must be a UUID")
			return
		}
		day, err := parseSummaryDay(c.Query("day"))
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.Preview(c.Request.Context(), orgID, day)
		if err != nil {
			dailySummaryError(c, err)
			return
		}
		c.JSON(http.StatusOK, pv)
	}
}

type dailySummaryTestSendRequest struct {
	OrganizationID string `json:"organization_id"`
	UserID         string `json:"user_id"`
	Day            string `json:"day"`
}

// AdminDailySummaryTestSendHandler answers POST /internal/admin/daily-summary/test-send {organization_id, user_id,
// day?}: the workspace's day sent now to ONE of its members, through the same type, payload and path as the morning
// email (jobs.DailySummaryJob.SendTest). ⚠️ X-Operator-Id is REQUIRED, as on every write here, and the recipient must be
// a member of the workspace: a test never carries one workspace's numbers to anybody outside it.
func AdminDailySummaryTestSendHandler(job *jobs.DailySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		operator, ok := adminActor(c)
		if !ok {
			return
		}
		var req dailySummaryTestSendRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "body must be {organization_id, user_id, day?}")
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
		day, err := parseSummaryDay(req.Day)
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.SendTest(c.Request.Context(), req.OrganizationID, req.UserID, day)
		if err != nil {
			dailySummaryError(c, err)
			return
		}
		slog.Info("daily summary: test sent", "operator", operator, "orgID", req.OrganizationID, "userID", req.UserID,
			"day", pv.Day, "sites", len(pv.Payload.Sites))
		c.JSON(http.StatusAccepted, gin.H{"sent": true, "day": pv.Day, "sites": len(pv.Payload.Sites), "more_sites": pv.Payload.MoreSites})
	}
}

// parseSummaryDay reads an optional day=YYYY-MM-DD: zero when absent (the day the most recent slot summarises).
func parseSummaryDay(raw string) (time.Time, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return time.Time{}, nil
	}
	d, err := parseCivilDay(raw)
	if err != nil {
		return time.Time{}, errors.New("day must be YYYY-MM-DD")
	}
	return d, nil
}
