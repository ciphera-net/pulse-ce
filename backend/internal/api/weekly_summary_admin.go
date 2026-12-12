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

func weeklySummaryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, jobs.ErrWeeklySummaryNoSites):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrWeeklySummaryNotMember):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrWeeklySummaryQuiet):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrWeeklySummaryHeld):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		slog.Error("weekly summary: internal route failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the week could not be read"})
	}
}

// AdminWeeklySummaryPreviewHandler answers GET /internal/admin/weekly-summary/preview?organization_id=<uuid>
// [&week=<Monday>]: what the workspace's week would send, read now, without claiming or sending anything (the
// payload, or null for a quiet week; its slot, when it is due, whether the beta is on for it). Read-only.
func AdminWeeklySummaryPreviewHandler(job *jobs.WeeklySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := strings.TrimSpace(c.Query("organization_id"))
		if _, err := uuid.Parse(orgID); err != nil {
			BadRequest(c, "organization_id must be a UUID")
			return
		}
		week, err := parseWeek(c.Query("week"))
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.Preview(c.Request.Context(), orgID, week)
		if err != nil {
			weeklySummaryError(c, err)
			return
		}
		c.JSON(http.StatusOK, pv)
	}
}

type weeklySummaryTestSendRequest struct {
	OrganizationID string `json:"organization_id"`
	UserID         string `json:"user_id"`
	Week           string `json:"week"`
}

// AdminWeeklySummaryTestSendHandler answers POST /internal/admin/weekly-summary/test-send {organization_id, user_id,
// week?}: the workspace's week sent now to ONE of its members, through the same type, payload and path as the Monday
// email (jobs.WeeklySummaryJob.SendTest). ⚠️ X-Operator-Id is REQUIRED, as on every write here, and the recipient
// must be a member of the workspace: a test never carries one workspace's numbers to anybody outside it.
func AdminWeeklySummaryTestSendHandler(job *jobs.WeeklySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		operator, ok := adminActor(c)
		if !ok {
			return
		}
		var req weeklySummaryTestSendRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "body must be {organization_id, user_id, week?}")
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
		week, err := parseWeek(req.Week)
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.SendTest(c.Request.Context(), req.OrganizationID, req.UserID, week)
		if err != nil {
			weeklySummaryError(c, err)
			return
		}
		slog.Info("weekly summary: test sent", "operator", operator, "orgID", req.OrganizationID, "userID", req.UserID,
			"week", pv.Week, "sites", len(pv.Payload.Sites))
		c.JSON(http.StatusAccepted, gin.H{"sent": true, "week": pv.Week, "sites": len(pv.Payload.Sites), "more_sites": pv.Payload.MoreSites})
	}
}

// parseWeek reads an optional `week` (the Monday, YYYY-MM-DD); zero means the last whole week.
func parseWeek(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	d, err := parseCivilDay(raw)
	if err != nil || d.Weekday() != time.Monday {
		return time.Time{}, errors.New("week must be a Monday, YYYY-MM-DD")
	}
	return d, nil
}
