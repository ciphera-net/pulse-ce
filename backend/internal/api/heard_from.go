package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// "How did you hear about Pulse?" (rulings R166 to R169, 08-12-2026; an internal note
// section 4b). The person who signs up and makes the team answers once, right after sign-up; the first click is final,
// invited people are not asked, and the answer is the team's (organizations.heard_from, migration 317). Three parts:
//
//   - POST /api/v1/organizations/:id/heard-from records it (HeardFromHandler);
//   - GET /api/v1/me says whether the dashboard should ask, per team (teams[].heard_from_asked, heardFromAsked);
//   - GET /internal/admin/heard-from/weekly counts it for Warden (admin_heard_from.go, Cloud only).
//
// The answer never leaves Pulse's database, and the words under "Other" are never sent back by any route.

// Customer-facing sentences of the write. No container word (TestNoOrganizationOrWorkspaceWordingOutsideAllowlist).
const (
	heardFromChooseMessage   = "Choose one of the answers."
	heardFromWordsMessage    = "Words can only go with the answer Other."
	heardFromTooLongMessage  = "Use 200 characters or fewer."
	heardFromAnsweredMessage = "This question was already answered."
)

// heardFromStore is what HeardFromHandler reads and writes. Narrow so the handler is tested without Postgres;
// *database.Client satisfies it.
type heardFromStore interface {
	orgMemberRoleReader
	RecordHeardFrom(ctx context.Context, orgID, answer string, other *string) (found bool, err error)
}

// heardFromRequest is the body of POST /api/v1/organizations/:id/heard-from: {"answer": "<value>", "other": "<words>"}.
type heardFromRequest struct {
	Answer string  `json:"answer"`
	Other  *string `json:"other"`
}

// heardFromWords is the words under "Other" as they are stored: line breaks and tabs become spaces, every control,
// invisible and bidirectional-formatting character is removed (textclean.Clean, which also drops '<' and '>' and
// makes the text valid UTF-8), and the ends are trimmed. "" is no words.
func heardFromWords(s string) string {
	return textclean.Clean(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, s))
}

// checkHeardFrom validates a request: the answer is one of database.HeardFromAnswers (not_asked is the migration's,
// never a person's), and words, once cleaned (heardFromWords), go only with other and hold at most
// database.HeardFromOtherMaxChars characters, counted as characters, not bytes. Words that clean to nothing are no
// words, whatever the answer. It returns what to store, or the sentence of a 400.
func checkHeardFrom(req heardFromRequest) (answer string, other *string, problem string) {
	if !slices.Contains(database.HeardFromAnswers(), req.Answer) {
		return "", nil, heardFromChooseMessage
	}
	if req.Other != nil {
		if words := heardFromWords(*req.Other); words != "" {
			other = &words
		}
	}
	if other != nil && req.Answer != database.HeardFromOther {
		return "", nil, heardFromWordsMessage
	}
	if other != nil && utf8.RuneCountInString(*other) > database.HeardFromOtherMaxChars {
		return "", nil, heardFromTooLongMessage
	}
	return req.Answer, other, ""
}

// HeardFromHandler is POST /api/v1/organizations/:id/heard-from: the team's owner records how the team heard about
// Pulse. Owner only, the check complete-setup makes: 404 to a non-member (never revealing whether the team exists),
// 403 to every other role, both before the body is read. Written once: a team whose question already has an outcome
// (an answer, a skip, or a team older than the question) answers 409 and keeps the first. "skipped" is an answer, so a
// skip is never asked again. A body checkHeardFrom refuses is a 400. Success is 204 with no body; GET /api/v1/me then
// reads teams[].heard_from_asked true for the team. No audit row, as for complete-setup, and the words are never
// logged.
func HeardFromHandler(db heardFromStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		role, ok := requireOrgMembership(c, db, orgID, userID)
		if !ok {
			return
		}
		if role != "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can do this."})
			return
		}
		var req heardFromRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, heardFromChooseMessage)
			return
		}
		answer, other, problem := checkHeardFrom(req)
		if problem != "" {
			BadRequest(c, problem)
			return
		}
		found, err := db.RecordHeardFrom(c.Request.Context(), orgID, answer, other)
		switch {
		case errors.Is(err, database.ErrHeardFromAlreadyRecorded):
			c.JSON(http.StatusConflict, gin.H{"error": heardFromAnsweredMessage})
			return
		case err != nil:
			slog.Error("heard from: the write failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		case !found:
			// The team was deleted between the membership read and the write.
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}
		c.Status(http.StatusNoContent)
	}
}

// heardFromAsked is /me's teams[].heard_from_asked: false only where the dashboard asks "How did you hear about Pulse?"
// now, which is in Cloud, of the team's owner, while the team's question is open (database.UserTeam.HeardFromOpen;
// migration 317 closed it for every team older than the question). True for everyone else: an admin or a member is
// never asked, since the answer is the team's and its owner gives it, and the Community Edition never asks, since the
// answers exist for Ciphera's weekly numbers on Warden, which only Cloud has.
func heardFromAsked(cloud bool, role string, open bool) bool {
	return !(cloud && role == "owner" && open)
}
