package api

import (
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Per-user UI state that must outlive a browser (migration 180): the recovery
// prompt's dismissal, and how this person wants times and colours drawn.
// localStorage would answer for one browser profile rather than for a person:
// a second computer never has it, and clearing site data wipes it.
//
// The product tour's stamp (`tour_completed_at`) left this API when the tour
// was removed (04-12-2026). A tab loaded before that may still send it until it
// reloads: the binder ignores a field it does not know, so such a write is a
// 200 that changes nothing.

// mePreferencesRequest is the PUT body. Pointers, so an omitted field is
// distinguishable from one that was sent — and only fields that were sent are
// merged (the writer's COALESCE, see database.UpsertUserPreferences).
//
// ⚠️ A pointer cannot distinguish "omitted" from an explicit JSON null, and
// this endpoint deliberately treats both as "leave it alone". That is correct
// for stamps nothing ever clears; a future feature that must clear one needs
// its own route rather than a null that means two things.
type mePreferencesRequest struct {
	RecoveryPromptDismissedAt *time.Time `json:"recovery_prompt_dismissed_at"`
	// TimeDisplay is validated against database.TimeDisplayModes before the
	// write (migration 188): a value outside the set is a 400 naming the field,
	// never a constraint violation surfacing as a 500.
	TimeDisplay *string `json:"time_display"`
	// Theme is validated against database.Themes the same way (migration 190).
	Theme *string `json:"theme"`
}

// GetMyPreferencesHandler answers the caller's stamps.
//
// 🔴 A user with no row gets 200 and an all-null body, never a 404. The client
// has three states to tell apart — done, not yet, not loaded — and it can only
// resolve the third for itself. Answering a fresh account with a 404 would make
// it look identical to a broken endpoint, and the safe reading of "broken" is
// "show no prompt", which would silently retire the recovery prompt.
func GetMyPreferencesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		prefs, err := db.GetUserPreferences(c.Request.Context(), userID)
		if err != nil {
			// No silent failure: an unreadable preference is not the same as an
			// unset one, and answering 200-with-nulls here would show a prompt to
			// somebody who has already dismissed it.
			log.Printf("GetMyPreferences: read failed for %s: %v", userID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read preferences"})
			return
		}
		c.JSON(http.StatusOK, prefs)
	}
}

// UpdateMyPreferencesHandler merges the stamps in the body and answers with the
// stored truth, so the client never has to assume its write landed as sent.
func UpdateMyPreferencesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		var req mePreferencesRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
			return
		}
		if req.TimeDisplay != nil && !database.TimeDisplayModes[*req.TimeDisplay] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "time_display must be one of site, local, utc"})
			return
		}
		if req.Theme != nil && !database.Themes[*req.Theme] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "theme must be one of dark, light, system"})
			return
		}
		prefs, err := db.UpsertUserPreferences(c.Request.Context(), userID, database.UserPreferences{
			RecoveryPromptDismissedAt: req.RecoveryPromptDismissedAt,
			TimeDisplay:               req.TimeDisplay,
			Theme:                     req.Theme,
		})
		if err != nil {
			log.Printf("UpdateMyPreferences: write failed for %s: %v", userID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save preferences"})
			return
		}
		c.JSON(http.StatusOK, prefs)
	}
}
