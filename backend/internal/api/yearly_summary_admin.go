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

func yearlySummaryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, jobs.ErrYearlySummaryNoSites):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrYearlySummaryNotMember):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrYearlySummaryQuiet), errors.Is(err, jobs.ErrYearlySummaryDecemberOnly):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, jobs.ErrYearlySummaryHeld):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		slog.Error("yearly summary: internal route failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the year could not be read"})
	}
}

// AdminYearlySummaryPreviewHandler answers GET /internal/admin/yearly-summary/preview?organization_id=<uuid>
// [&year=<YYYY or YYYY-01-01>]: what the workspace's year would send, read now, without claiming or sending anything
// (the payload, or null for a quiet or december_only year; its slot, when it is due, whether the beta is on for it).
// Read-only.
func AdminYearlySummaryPreviewHandler(job *jobs.YearlySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := strings.TrimSpace(c.Query("organization_id"))
		if _, err := uuid.Parse(orgID); err != nil {
			BadRequest(c, "organization_id must be a UUID")
			return
		}
		year, err := parseYear(c.Query("year"))
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.Preview(c.Request.Context(), orgID, year)
		if err != nil {
			yearlySummaryError(c, err)
			return
		}
		c.JSON(http.StatusOK, pv)
	}
}

type yearlySummaryTestSendRequest struct {
	OrganizationID string `json:"organization_id"`
	UserID         string `json:"user_id"`
	Year           string `json:"year"`
}

// AdminYearlySummaryTestSendHandler answers POST /internal/admin/yearly-summary/test-send {organization_id, user_id,
// year?}: the workspace's year sent now to ONE of its members, through the same type, payload and path as the summary
// on 1 January (jobs.YearlySummaryJob.SendTest). ⚠️ X-Operator-Id is REQUIRED, as on every write here, and the
// recipient must be a member of the workspace: a test never carries one workspace's numbers to anybody outside it.
func AdminYearlySummaryTestSendHandler(job *jobs.YearlySummaryJob) gin.HandlerFunc {
	return func(c *gin.Context) {
		operator, ok := adminActor(c)
		if !ok {
			return
		}
		var req yearlySummaryTestSendRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "body must be {organization_id, user_id, year?}")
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
		year, err := parseYear(req.Year)
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pv, err := job.SendTest(c.Request.Context(), req.OrganizationID, req.UserID, year)
		if err != nil {
			yearlySummaryError(c, err)
			return
		}
		slog.Info("yearly summary: test sent", "operator", operator, "orgID", req.OrganizationID, "userID", req.UserID,
			"year", pv.Year[:4], "sites", len(pv.Payload.Sites))
		c.JSON(http.StatusAccepted, gin.H{"sent": true, "year": pv.Year, "sites": len(pv.Payload.Sites), "more_sites": pv.Payload.MoreSites})
	}
}

// parseYear reads an optional `year` (the year's first day, YYYY-01-01 as the job names it; a bare YYYY is accepted
// too); zero means the last whole year.
func parseYear(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if len(raw) == 4 {
		raw += "-01-01"
	}
	d, err := parseCivilDay(raw)
	if err != nil || d.Month() != time.January || d.Day() != 1 {
		return time.Time{}, errors.New("year must be a year or its first day, YYYY or YYYY-01-01")
	}
	return d, nil
}
