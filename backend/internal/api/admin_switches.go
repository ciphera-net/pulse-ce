//go:build !community

package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
)

// SwitchesTeamSource is what the switches view reads from Postgres: database.Client in production.
type SwitchesTeamSource interface {
	ListTeamBetaRows(ctx context.Context) ([]database.TeamBetaRow, error)
}

// AdminSwitchesHandler answers GET /internal/admin/switches: every kill switch and every beta, for Warden's Switches
// and betas page (30-11-2026). Each switch is engaged or released as the code it guards reads it (Disabled with its own
// fail mode), or unknown while the rules have not loaded, so a switch is never shown as released on a guess. Each
// carries its fail mode and the registry's sentence saying what engaging it stops. Each beta in Pulse's list
// (features/betas.json) carries its state and how many teams have it on, as the SDK answers for them, and every flag
// Unleash opens to the teams with beta features on that the list does not name is listed too (features.ReadSwitches).
//
// 🔴 It reads through view, the replica's AdminView: a second Unleash client with metrics off, never the Flags that
// requests and jobs ask, so the page's thousands of evaluations count as no use in Unleash (lastSeenAt decides whether
// a flag no code reads may be archived; features/admin_view.go).
//
// The teams come from Postgres in one read, ids and beta-features switches only, and each beta is evaluated for each
// team in memory. If that read fails, the answer still carries every switch and every beta's state that does not need
// the teams, with the team counts null, and the failure is logged: the page's first job is to say whether a switch is
// engaged, which needs no database.
//
// Read-only, and operator-only like everything under /internal/admin: flag names, sentences, beta names and counts,
// nothing about a customer. A switch is turned on or off, and a beta released, in Unleash, behind Teleport and its MFA;
// nothing here can change one, and nothing is recorded, as for the team list.
func AdminSwitchesHandler(view features.AdminView, src SwitchesTeamSource) gin.HandlerFunc {
	return func(c *gin.Context) {
		var teams *features.Teams
		rows, err := src.ListTeamBetaRows(c.Request.Context())
		if err != nil {
			slog.Error("switches: could not read the teams the betas are counted over; answering without team counts", "error", err)
		} else {
			teams = &features.Teams{List: make([]features.Team, 0, len(rows))}
			for _, r := range rows {
				teams.List = append(teams.List, features.Team{ID: r.ID, BetaFeatures: r.BetaFeatures})
			}
		}
		c.JSON(http.StatusOK, features.ReadSwitches(view, features.Betas(), teams, time.Now()))
	}
}
