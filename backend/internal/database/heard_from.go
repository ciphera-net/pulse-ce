package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// How a team heard about Pulse (migration 317, rulings R166 to R169; an internal note
// section 4b). The team's owner answers once, right after sign-up; the answer is the team's and lives on its row in
// organizations: heard_from (the outcome), heard_from_other (the words under "Other") and heard_from_at (when). NULL is
// a question still open. The answer never leaves Pulse's database: nothing here is sent to another service.

// The outcomes organizations.heard_from may hold (its CHECK, migration 317).
const (
	HeardFromGoogleSearch = "google_search"
	HeardFromGoogleAd     = "google_ad"
	HeardFromX            = "x"
	HeardFromLinkedIn     = "linkedin"
	HeardFromFriend       = "friend"
	HeardFromDirectory    = "directory"
	HeardFromAIAssistant  = "ai_assistant"
	HeardFromOther        = "other"
	// HeardFromSkipped is the owner's "Skip": an answer like the others, so a skipped question is never asked again.
	HeardFromSkipped = "skipped"
	// HeardFromNotAsked marks a team created before the question existed (migration 317's backfill). Only the migration
	// writes it; the API refuses it as an answer.
	HeardFromNotAsked = "not_asked"
)

// HeardFromOtherMaxChars is the most characters (not bytes) the words under "Other" may hold, the text box's own limit
// and the column's CHECK.
const HeardFromOtherMaxChars = 200

// HeardFromAnswers returns every answer a team's owner may send, in the order the question lists them, skipped last.
func HeardFromAnswers() []string {
	return []string{
		HeardFromGoogleSearch, HeardFromGoogleAd, HeardFromX, HeardFromLinkedIn, HeardFromFriend, HeardFromDirectory,
		HeardFromAIAssistant, HeardFromOther, HeardFromSkipped,
	}
}

// HeardFromOutcomes returns every value organizations.heard_from may hold, exactly its CHECK: the answers, then
// not_asked.
func HeardFromOutcomes() []string {
	return append(HeardFromAnswers(), HeardFromNotAsked)
}

// ErrHeardFromAlreadyRecorded is RecordHeardFrom's answer for a team whose question already has an outcome: an answer, a
// skip, or not_asked. The first outcome stands.
var ErrHeardFromAlreadyRecorded = errors.New("the team's answer is already recorded")

// recordHeardFromSQL writes the team's outcome only while its question is open (heard_from_at IS NULL), and says in the
// same statement whether the team exists and whether this call wrote it. Every part reads one snapshot; a concurrent
// write that commits first makes the UPDATE re-read the row (its WHERE no longer holds) and write nothing, so of two
// answers sent at once exactly one is kept.
const recordHeardFromSQL = `
	WITH team AS (
		SELECT 1 FROM organizations WHERE id = $1
	), recorded AS (
		UPDATE organizations
		   SET heard_from = $2, heard_from_other = $3, heard_from_at = NOW()
		 WHERE id = $1 AND heard_from_at IS NULL
		RETURNING 1
	)
	SELECT EXISTS (SELECT 1 FROM team), EXISTS (SELECT 1 FROM recorded)`

// RecordHeardFrom records the team's answer (POST /api/v1/organizations/:id/heard-from): answer is one of
// HeardFromAnswers, other the words under "Other" (nil for none). The caller has checked the caller's role and the
// answer; the column's CHECKs refuse anything else. found is false when there is no such team. A team whose question
// already has an outcome is ErrHeardFromAlreadyRecorded, with found true, and keeps it.
func (c *Client) RecordHeardFrom(ctx context.Context, orgID, answer string, other *string) (found bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var words sql.NullString
	if other != nil {
		words = sql.NullString{String: *other, Valid: true}
	}
	var recorded bool
	if err := c.getDB().QueryRowContext(ctx, recordHeardFromSQL, orgID, answer, words).Scan(&found, &recorded); err != nil {
		return false, fmt.Errorf("record heard from: %w", err)
	}
	if found && !recorded {
		return true, ErrHeardFromAlreadyRecorded
	}
	return found, nil
}
