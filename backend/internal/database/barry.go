package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// * Barry, the AI analyst (PUL-78): the memories a team keeps for a site, each person's questions and answers, and
// * each team's monthly question count. Tables in migration 267, which says what each keeps and for how long; the
// * memories switch in 271.
// *
// * 🔑 A NOTE IS A MEMORY. Customers see "Memories" since 14-11-2026 (rulings: Analyst saves them by itself once
// * someone has turned them on). The table and the Go names kept "note", the routes say memories.

// BarryNote is something a team told Barry about a site: a memory. The author is not exposed: it belongs to the team.
type BarryNote struct {
	ID        string    `json:"id"`
	SiteID    string    `json:"site_id"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BarryTurn is one question to Barry and how it ended. UserID and Tokens never leave the server.
type BarryTurn struct {
	ID             string          `json:"id"`
	ConversationID string          `json:"conversation_id"`
	SiteID         string          `json:"site_id"`
	UserID         string          `json:"-"`
	Question       string          `json:"question"`
	Answer         *string         `json:"answer"`
	Outcome        string          `json:"outcome"`
	Steps          json.RawMessage `json:"steps"`
	// FollowUps are the questions offered under the answer (round 7), nil when there are none.
	FollowUps []string `json:"follow_ups,omitempty"`
	// AskedByAnalyst is true on the first turn of a chat opened from a finding (migration 273): a copy of the
	// finding's question and answer. The page draws that question as a heading, never as the person's question.
	AskedByAnalyst bool      `json:"asked_by_analyst,omitempty"`
	Tokens         int       `json:"-"`
	CreatedAt      time.Time `json:"created_at"`
}

// ErrBarryNotesFull is returned by CreateBarryNote when the site already has the most notes allowed.
var ErrBarryNotesFull = errors.New("barry: this site has the most notes allowed")

// BarryNotes returns a site's notes, oldest first.
func (c *Client) BarryNotes(ctx context.Context, siteID string) ([]*BarryNote, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, site_id, body, created_at, updated_at
		FROM barry_notes
		WHERE site_id = $1
		ORDER BY created_at ASC
		LIMIT 200`, siteID)
	if err != nil {
		return nil, fmt.Errorf("barry notes: %w", err)
	}
	defer rows.Close()
	var notes []*BarryNote
	for rows.Next() {
		var n BarryNote
		if err := rows.Scan(&n.ID, &n.SiteID, &n.Body, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, fmt.Errorf("barry notes: %w", err)
		}
		notes = append(notes, &n)
	}
	return notes, rows.Err()
}

// CreateBarryNote adds a note unless the site already has maxNotes, which returns ErrBarryNotesFull. The count and
// the insert are one statement; two notes added at the same instant may both land, which a cap on a list a person
// reads can live with.
func (c *Client) CreateBarryNote(ctx context.Context, siteID, createdBy, body string, maxNotes int) (*BarryNote, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var n BarryNote
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO barry_notes (site_id, created_by, body)
		SELECT $1, $2, $3
		WHERE (SELECT count(*) FROM barry_notes WHERE site_id = $1) < $4
		RETURNING id, site_id, body, created_at, updated_at`,
		siteID, createdBy, body, maxNotes).Scan(&n.ID, &n.SiteID, &n.Body, &n.CreatedAt, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBarryNotesFull
	}
	if err != nil {
		return nil, fmt.Errorf("create barry note: %w", err)
	}
	return &n, nil
}

// UpdateBarryNote rewrites a note of the site; sql.ErrNoRows when the site has no such note.
func (c *Client) UpdateBarryNote(ctx context.Context, siteID, noteID, body string) (*BarryNote, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var n BarryNote
	err := c.getDB().QueryRowContext(ctx, `
		UPDATE barry_notes SET body = $3, updated_at = now()
		WHERE site_id = $1 AND id = $2
		RETURNING id, site_id, body, created_at, updated_at`,
		siteID, noteID, body).Scan(&n.ID, &n.SiteID, &n.Body, &n.CreatedAt, &n.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// DeleteBarryNote deletes a note of the site and says whether there was one.
func (c *Client) DeleteBarryNote(ctx context.Context, siteID, noteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM barry_notes WHERE site_id = $1 AND id = $2`, siteID, noteID)
	if err != nil {
		return false, fmt.Errorf("delete barry note: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// BarryMemorySetting is a site's memories switch (migration 271). Enabled is nil while nobody has decided;
// OfferSnoozedUntil is set while a Not now holds the first ask back.
type BarryMemorySetting struct {
	Enabled           *bool      `json:"enabled"`
	OfferSnoozedUntil *time.Time `json:"offer_snoozed_until"`
}

// BarryMemorySettings returns a site's memories switch; a site with no row has the zero value (undecided).
func (c *Client) BarryMemorySettings(ctx context.Context, siteID string) (BarryMemorySetting, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var s BarryMemorySetting
	var enabled sql.NullBool
	var snoozed sql.NullTime
	err := c.getDB().QueryRowContext(ctx, `
		SELECT enabled, offer_snoozed_until FROM barry_memory_settings WHERE site_id = $1`, siteID).Scan(&enabled, &snoozed)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("barry memory settings: %w", err)
	}
	if enabled.Valid {
		s.Enabled = &enabled.Bool
	}
	if snoozed.Valid {
		s.OfferSnoozedUntil = &snoozed.Time
	}
	return s, nil
}

// SetBarryMemoriesEnabled turns a site's memories on or off and clears any Not now: a decision ends the ask.
func (c *Client) SetBarryMemoriesEnabled(ctx context.Context, siteID string, enabled bool) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO barry_memory_settings (site_id, enabled, offer_snoozed_until, updated_at)
		VALUES ($1, $2, NULL, now())
		ON CONFLICT (site_id) DO UPDATE SET enabled = EXCLUDED.enabled, offer_snoozed_until = NULL, updated_at = now()`,
		siteID, enabled); err != nil {
		return fmt.Errorf("set barry memories: %w", err)
	}
	return nil
}

// SnoozeBarryMemoryOffer holds the first ask back until `until` (a Not now). It changes nothing once the site has
// decided either way, so a Not now from an old page can never undo a switch someone set since.
func (c *Client) SnoozeBarryMemoryOffer(ctx context.Context, siteID string, until time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO barry_memory_settings (site_id, offer_snoozed_until, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (site_id) DO UPDATE SET offer_snoozed_until = EXCLUDED.offer_snoozed_until, updated_at = now()
		WHERE barry_memory_settings.enabled IS NULL`,
		siteID, until); err != nil {
		return fmt.Errorf("snooze barry memory offer: %w", err)
	}
	return nil
}

// InsertBarryTurn records a question and how it ended.
func (c *Client) InsertBarryTurn(ctx context.Context, t *BarryTurn) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	steps := t.Steps
	if len(steps) == 0 {
		steps = json.RawMessage("[]")
	}
	// * No follow-ups is NULL, never '[]': the column says "none were written" one way only. An untyped nil, because
	// * lib/pq sends a nil []byte as an empty string, which is not JSON (caught by TestBarryTurnsKeepTheirFollowUps).
	var followUps any
	if len(t.FollowUps) > 0 {
		b, err := json.Marshal(t.FollowUps)
		if err != nil {
			return fmt.Errorf("insert barry turn: %w", err)
		}
		followUps = b
	}
	// * A turn named before it is kept keeps that id (round 8: a stream sends it in `start`, so a page whose stream
	// * broke reads the turn by it); the table's default names the rest. Untyped nil again, for NULL.
	var id any
	if t.ID != "" {
		id = t.ID
	}
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO barry_turns (id, conversation_id, site_id, user_id, question, answer, outcome, steps, follow_ups, tokens, asked_by_analyst)
		VALUES (COALESCE($1::uuid, gen_random_uuid()), $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, created_at`,
		id, t.ConversationID, t.SiteID, t.UserID, t.Question, t.Answer, t.Outcome, []byte(steps), followUps, t.Tokens, t.AskedByAnalyst).
		Scan(&t.ID, &t.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert barry turn: %w", err)
	}
	return nil
}

// BarryTurns returns a person's turns about one site since a moment, newest first, at most limit. Only ever the
// person's own: user_id is part of every read.
func (c *Client) BarryTurns(ctx context.Context, userID, siteID string, since time.Time, limit int) ([]*BarryTurn, error) {
	return c.barryTurns(ctx, `
		SELECT id, conversation_id, site_id, question, answer, outcome, steps, follow_ups, asked_by_analyst, created_at
		FROM barry_turns
		WHERE user_id = $1 AND site_id = $2 AND created_at >= $3
		ORDER BY created_at DESC
		LIMIT $4`, userID, siteID, since, limit)
}

// BarryConversation returns the turns of one of a person's conversations about a site, oldest first: the context
// a follow-up question is asked in.
func (c *Client) BarryConversation(ctx context.Context, userID, siteID, conversationID string, since time.Time, limit int) ([]*BarryTurn, error) {
	return c.barryTurns(ctx, `
		SELECT id, conversation_id, site_id, question, answer, outcome, steps, follow_ups, asked_by_analyst, created_at
		FROM (
			SELECT * FROM barry_turns
			WHERE user_id = $1 AND site_id = $2 AND conversation_id = $3 AND created_at >= $4
			ORDER BY created_at DESC
			LIMIT $5
		) last
		ORDER BY created_at ASC`, userID, siteID, conversationID, since, limit)
}

// BarryTurn returns one of a person's turns about a site, or nil when there is none: not kept yet, another person's,
// another site's, or older than since. Only ever the person's own: user_id is part of the read.
func (c *Client) BarryTurn(ctx context.Context, userID, siteID, turnID string, since time.Time) (*BarryTurn, error) {
	turns, err := c.barryTurns(ctx, `
		SELECT id, conversation_id, site_id, question, answer, outcome, steps, follow_ups, asked_by_analyst, created_at
		FROM barry_turns
		WHERE id = $1 AND user_id = $2 AND site_id = $3 AND created_at >= $4`, turnID, userID, siteID, since)
	if err != nil || len(turns) == 0 {
		return nil, err
	}
	return turns[0], nil
}

func (c *Client) barryTurns(ctx context.Context, query string, args ...any) ([]*BarryTurn, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("barry turns: %w", err)
	}
	defer rows.Close()
	var turns []*BarryTurn
	for rows.Next() {
		var t BarryTurn
		var steps, followUps []byte
		if err := rows.Scan(&t.ID, &t.ConversationID, &t.SiteID, &t.Question, &t.Answer, &t.Outcome, &steps, &followUps, &t.AskedByAnalyst, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("barry turns: %w", err)
		}
		t.Steps = json.RawMessage(steps)
		if followUps != nil {
			if err := json.Unmarshal(followUps, &t.FollowUps); err != nil {
				return nil, fmt.Errorf("barry turns: follow-ups: %w", err)
			}
		}
		turns = append(turns, &t)
	}
	return turns, rows.Err()
}

// DeleteBarryConversation deletes one of a person's conversations about a site and returns how many turns went.
func (c *Client) DeleteBarryConversation(ctx context.Context, userID, siteID, conversationID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx,
		`DELETE FROM barry_turns WHERE user_id = $1 AND site_id = $2 AND conversation_id = $3`, userID, siteID, conversationID)
	if err != nil {
		return 0, fmt.Errorf("delete barry conversation: %w", err)
	}
	return res.RowsAffected()
}

// DeleteBarryTurnsByUserID deletes everything a person asked Barry, on every site: the "delete all my history"
// action and the account-erase step (there is no users table to cascade from).
func (c *Client) DeleteBarryTurnsByUserID(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx, "DELETE FROM barry_turns WHERE user_id = $1", userID, "delete barry turns")
}

// EraseBarryNoteAuthors forgets who wrote a person's notes; the notes stay with their team.
func (c *Client) EraseBarryNoteAuthors(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx, "UPDATE barry_notes SET created_by = NULL WHERE created_by = $1", userID, "erase barry note authors")
}

// PurgeBarryTurnsBefore deletes up to batch turns asked before cutoff and returns how many went.
func (c *Client) PurgeBarryTurnsBefore(ctx context.Context, cutoff time.Time, batch int) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		DELETE FROM barry_turns
		WHERE id IN (SELECT id FROM barry_turns WHERE created_at < $1 ORDER BY created_at LIMIT $2)`, cutoff, batch)
	if err != nil {
		return 0, fmt.Errorf("purge barry turns: %w", err)
	}
	return res.RowsAffected()
}

// BarryMonthStart is the first day of t's calendar month in UTC: the period the allowance counts.
func BarryMonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// ReserveBarryQuestion counts one question against a team's month, unless the team has already asked limit. ok is
// false at the limit, and used is the count either way. One statement: two questions at the same instant can never
// both take the last one.
func (c *Client) ReserveBarryQuestion(ctx context.Context, orgID string, monthStart time.Time, limit int) (used int, ok bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if limit <= 0 {
		used, err = c.BarryQuestionsUsed(ctx, orgID, monthStart)
		return used, false, err
	}
	err = c.getDB().QueryRowContext(ctx, `
		INSERT INTO barry_usage (organization_id, month_start, questions) VALUES ($1, $2, 1)
		ON CONFLICT (organization_id, month_start)
		DO UPDATE SET questions = barry_usage.questions + 1 WHERE barry_usage.questions < $3
		RETURNING questions`, orgID, monthStart, limit).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		used, err = c.BarryQuestionsUsed(ctx, orgID, monthStart)
		return used, false, err
	}
	if err != nil {
		return 0, false, fmt.Errorf("reserve barry question: %w", err)
	}
	return used, true, nil
}

// ReleaseBarryQuestion gives back a question that failed on our side (the model unreachable, an error), so a
// team never pays its allowance for our outage.
func (c *Client) ReleaseBarryQuestion(ctx context.Context, orgID string, monthStart time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE barry_usage SET questions = questions - 1
		WHERE organization_id = $1 AND month_start = $2 AND questions > 0`, orgID, monthStart)
	if err != nil {
		return fmt.Errorf("release barry question: %w", err)
	}
	return nil
}

// BarryQuestionsUsed is how many questions a team has asked in the month.
func (c *Client) BarryQuestionsUsed(ctx context.Context, orgID string, monthStart time.Time) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var used int
	err := c.getDB().QueryRowContext(ctx,
		`SELECT questions FROM barry_usage WHERE organization_id = $1 AND month_start = $2`, orgID, monthStart).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("barry questions used: %w", err)
	}
	return used, nil
}
