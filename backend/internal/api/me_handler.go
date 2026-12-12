package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/gin-gonic/gin"
)

// meTeamResponse is one row of GET /api/v1/me's teams[] (PULSE-89, §7 Phase 2
// item 7). Name and slug are nullable (see database.UserTeam's own comment);
// everything else always has a value for a real membership row.
type meTeamResponse struct {
	ID                    string     `json:"id"`
	Name                  *string    `json:"name"`
	Slug                  *string    `json:"slug"`
	Role                  string     `json:"role"`
	OnboardingCompletedAt *time.Time `json:"onboarding_completed_at"`
	// SetupCompletedAt is when the team passed the setup's plan step (ruling R146; POST
	// /api/v1/organizations/:id/complete-setup, or a confirmed first payment): null until then. The key is
	// ALWAYS sent, never omitted: the dashboard reads an absent key as a server that does not record the step.
	SetupCompletedAt *time.Time `json:"setup_completed_at"`
	// HeardFromAsked is false only when the dashboard should ask this person "How did you hear about Pulse?" for this
	// team now (rulings R166 to R169; heardFromAsked): the team's owner, in Cloud, while the team's question is open.
	// Answering or skipping (POST /api/v1/organizations/:id/heard-from) makes it true for good. ALWAYS sent.
	HeardFromAsked bool       `json:"heard_from_asked"`
	LastActiveAt   *time.Time `json:"last_active_at"`
	JoinedAt       time.Time  `json:"joined_at"`
	// Features lists every feature flag that is ON for this person in this team (OPS-27), so the
	// dashboard learns its betas from the response it already loads and never talks to Unleash.
	// ALWAYS an array: a team with no beta gets `[]`. Hiding a screen is the frontend's half;
	// a beta route is closed on the server too (RequireFeature), because this list is advice.
	Features []string `json:"features"`
}

// meBetaResponse is one row of GET /api/v1/me's betas[]: a beta in Pulse's
// list (internal/features/betas.json), by its Unleash flag and its name.
type meBetaResponse struct {
	Flag string `json:"flag"`
	Name string `json:"name"`
}

// meResponse is GET /api/v1/me's whole body. Teams is ALWAYS an array, never
// null — a person in no team gets `"teams":[]`, not an absent key — because
// the frontend's team switcher renders this list directly and a null there
// is a crash, not an empty state.
type meResponse struct {
	UserID        string           `json:"user_id"`
	Teams         []meTeamResponse `json:"teams"`
	DefaultTeamID *string          `json:"default_team_id"`
	// Betas is every beta in Pulse's list, in the list's order (ruling R2,
	// 30-11-2026): the dashboard's Beta tab names the betas from it. It is
	// the same for every caller and says nothing about any team; whether a
	// team HAS a beta on is that team's `features`. ALWAYS an array.
	Betas []meBetaResponse `json:"betas"`
}

// meBetas is Pulse's list of betas as /me sends it: every one, in order.
func meBetas() []meBetaResponse { return meBetasFrom(features.Betas()) }

// meBetasFrom is list as /me sends it, an array even when the list is empty (a week with no beta).
func meBetasFrom(list []features.Beta) []meBetaResponse {
	out := make([]meBetaResponse, 0, len(list))
	for _, b := range list {
		out = append(out, meBetaResponse{Flag: b.Flag, Name: b.Name})
	}
	return out
}

// MeHandler answers GET /api/v1/me: every LIVE team the caller belongs to,
// and which one opens by default (PULSE-89, §7 Phase 2 item 7).
//
// 🔑 IT IGNORES X-Pulse-Team ENTIRELY. That header names the team a REQUEST
// acts on — ResolveTeam's job, and this route mounts neither ResolveTeam nor
// RequireTeam (§12's 27-09-2026 build spec: "none on /api/v1/me or
// notifications — user-scoped"). This handler answers a different question,
// "which teams exist for me to switch between", which is true of the person,
// not of any one request's active team.
func MeHandler(db *database.Client, flags features.Flags) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}

		teams, err := db.ListUserTeams(c.Request.Context(), userID)
		if err != nil {
			slog.Error("me: list teams failed", "user_id", userID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read your teams"})
			return
		}

		out := make([]meTeamResponse, 0, len(teams))
		for _, t := range teams {
			out = append(out, meTeamResponse{
				ID:                    t.OrganizationID,
				Name:                  t.Name,
				Slug:                  t.Slug,
				Role:                  t.Role,
				OnboardingCompletedAt: t.OnboardingCompletedAt,
				SetupCompletedAt:      t.SetupCompletedAt,
				HeardFromAsked:        heardFromAsked(edition.IsCloud(), t.Role, t.HeardFromOpen),
				LastActiveAt:          t.LastActiveAt,
				JoinedAt:              t.JoinedAt,
				Features:              flags.EnabledFor(features.Subject{UserID: userID, OrganizationID: t.OrganizationID}),
			})
		}

		c.JSON(http.StatusOK, meResponse{
			UserID:        userID,
			Teams:         out,
			DefaultTeamID: DefaultTeamID(teams),
			Betas:         meBetas(),
		})
	}
}
