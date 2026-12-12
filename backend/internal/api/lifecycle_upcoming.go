//go:build !community

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/jobs"
)

// LifecycleUpcomingSource is the schedule the handler answers from (jobs.LifecycleUpcoming).
type LifecycleUpcomingSource interface {
	Upcoming(ctx context.Context, days int, org string) (*jobs.LifecycleUpcomingResult, error)
}

// AdminLifecycleUpcomingHandler answers GET /internal/admin/lifecycle/upcoming[?days=<1..31>][&org=<uuid>]: the
// lifecycle emails that go out next, per workspace, soonest first, with when, what the time is counted from, how well
// it is known and which kill switches or floors would stop it now (plan
// an internal note, "The upcoming-mails view"). Warden is the only caller.
//
// Read-only, and operator-only like everything under /internal/admin: it carries workspace ids and names and email
// types, never a person, an address or a site's domain. days defaults to 7 (the answer's window_days says what was
// used); org keeps one workspace's rows, and a workspace with none answers an empty list, not a 404.
func AdminLifecycleUpcomingHandler(src LifecycleUpcomingSource) gin.HandlerFunc {
	return func(c *gin.Context) {
		days, ok := ParseLimit(c, "days", jobs.UpcomingDefaultDays, 1, jobs.UpcomingMaxDays)
		if !ok {
			return
		}
		org := ""
		if raw := strings.TrimSpace(c.Query("org")); raw != "" {
			id, err := uuid.Parse(raw)
			if err != nil {
				BadRequest(c, "org must be a UUID")
				return
			}
			// * The canonical lowercase form: workspace ids are compared as text, and uuid.Parse also accepts
			// * upper-case, braced and urn forms.
			org = id.String()
		}

		res, err := src.Upcoming(c.Request.Context(), days, org)
		switch {
		case errors.Is(err, jobs.ErrUpcomingWindow):
			BadRequest(c, err.Error())
		case err != nil:
			slog.Error("lifecycle upcoming: could not read the schedule", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the upcoming emails could not be read"})
		default:
			c.JSON(http.StatusOK, res)
		}
	}
}
