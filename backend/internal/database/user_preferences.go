package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// UserPreferences is per-user UI state that must outlive a browser.
//
// Every stamp is a nullable pointer, not a zero time: nil means "not yet",
// which is a different fact from "at the zero instant" and a different fact
// again from "not loaded" (which only the caller can know). Migration 180
// records why all three have to stay distinguishable.
type UserPreferences struct {
	RecoveryPromptDismissedAt *time.Time `json:"recovery_prompt_dismissed_at"`
	// TimeDisplay is how this person wants instants rendered (migration 188):
	// "site" (each website's own timezone, the default), "local" (the browser's
	// zone at render time) or "utc". A MODE, never a stored IANA zone. On a
	// read it is always one of the three; as an upsert INPUT a nil pointer
	// means "leave it alone", the same contract as the stamps above.
	TimeDisplay *string `json:"time_display"`
	// Theme is the colour theme this person chose (migration 190): "dark" (the
	// default), "light", or "system" (follow the device's OS setting, resolved in
	// CSS per device and never stored as the resolved value). Same contract as
	// TimeDisplay: always set on a read; a nil upsert input leaves it alone.
	Theme     *string    `json:"theme"`
	UpdatedAt *time.Time `json:"updated_at"`
}

// TimeDisplayModes is the closed set the column's CHECK constraint admits. The
// handler validates against it BEFORE the write so a bad value is a 400 with
// the field named, not a constraint-violation 500.
var TimeDisplayModes = map[string]bool{"site": true, "local": true, "utc": true}

// DefaultTimeDisplay is what a fresh account gets and what an absent row
// answers: instants in each website's own timezone, in step with its daily
// bars.
const DefaultTimeDisplay = "site"

// Themes is the closed set migration 190's CHECK constraint admits, validated
// in the handler before the write for the same reason as TimeDisplayModes.
var Themes = map[string]bool{"dark": true, "light": true, "system": true}

// DefaultTheme is what a fresh account gets and what an absent row answers:
// dark stays the default for everyone (design D2).
const DefaultTheme = "dark"

// GetUserPreferences reads a user's stamps.
//
// 🔴 A missing row is NOT an error and NOT a 404 — it is an all-nil answer,
// because "this person has no stamps yet" and "this person has no row yet" are
// the same fact and the client must not have to tell them apart. The only state
// the client resolves for itself is "the request has not landed", and folding a
// 404 into that would make a brand-new account indistinguishable from a broken
// endpoint.
func (c *Client) GetUserPreferences(ctx context.Context, userID string) (*UserPreferences, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	var p UserPreferences
	var mode, theme string
	err := c.getDB().QueryRowContext(ctx, `
		SELECT recovery_prompt_dismissed_at, time_display, theme, updated_at
		FROM user_preferences
		WHERE user_id = $1
	`, userID).Scan(&p.RecoveryPromptDismissedAt, &mode, &theme, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		// No row: no stamps yet, and the DEFAULT display mode and theme — real
		// answers, not unknowns, so they are reported rather than left nil.
		def, defTheme := DefaultTimeDisplay, DefaultTheme
		return &UserPreferences{TimeDisplay: &def, Theme: &defTheme}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get user preferences: %w", err)
	}
	p.TimeDisplay = &mode
	p.Theme = &theme
	return &p, nil
}

// UpsertUserPreferences merges stamps into a user's row, creating it if absent.
//
// 🔴 THE MERGE IS COALESCE, AND IT IS STATIC SQL ON PURPOSE. A nil argument
// leaves the stored value alone; it can never clear one. Two reasons:
//
//   - These are one-way stamps. Nothing in the product un-dismisses the
//     recovery prompt, so no caller ever needs to write a NULL.
//   - The alternative — assembling a column list per request — is the one piece
//     of this change that could silently clobber a field it was never asked to
//     touch. A fixed statement cannot, and a fixed statement is testable by
//     reading it.
//
// If a future feature genuinely needs to clear a stamp, it needs an explicit
// method, not a nil that means two things.
func (c *Client) UpsertUserPreferences(ctx context.Context, userID string, in UserPreferences) (*UserPreferences, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	var p UserPreferences
	var mode, theme string
	// time_display and theme: a nil input leaves the stored value alone, like the stamps.
	// On INSERT the column is NOT NULL, so nil becomes the default there; on
	// UPDATE the raw parameter ($3, $4) is used rather than EXCLUDED.<column>,
	// because EXCLUDED would carry the INSERT's fallback ('site', 'dark') and
	// clobber a stored 'utc' or 'light' on a write that never mentioned the field.
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO user_preferences (user_id, recovery_prompt_dismissed_at, time_display, theme, updated_at)
		VALUES ($1, $2, COALESCE($3, 'site'), COALESCE($4, 'dark'), NOW())
		ON CONFLICT (user_id) DO UPDATE SET
			recovery_prompt_dismissed_at = COALESCE(EXCLUDED.recovery_prompt_dismissed_at, user_preferences.recovery_prompt_dismissed_at),
			time_display                 = COALESCE($3, user_preferences.time_display),
			theme                        = COALESCE($4, user_preferences.theme),
			updated_at                   = NOW()
		RETURNING recovery_prompt_dismissed_at, time_display, theme, updated_at
	`, userID, in.RecoveryPromptDismissedAt, in.TimeDisplay, in.Theme).
		Scan(&p.RecoveryPromptDismissedAt, &mode, &theme, &p.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("upsert user preferences: %w", err)
	}
	p.TimeDisplay = &mode
	p.Theme = &theme
	return &p, nil
}

// GetWhatsNewSeen reads the slugs of the changelog posts this person had in front of them when they last opened
// What's new (migration 265).
//
// 🔑 opened is false when they never opened it (no row, or the column is NULL), which is a different fact from an
// empty set: the handler shows a person with no record only the last 14 days as new, and someone who opened the
// panel while the feed was empty everything after that.
func (c *Client) GetWhatsNewSeen(ctx context.Context, userID string) (slugs []string, opened bool, err error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	var seen pq.StringArray
	var isNull bool
	err = c.getDB().QueryRowContext(ctx, `
		SELECT whats_new_seen, whats_new_seen IS NULL
		FROM user_preferences
		WHERE user_id = $1
	`, userID).Scan(&seen, &isNull)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get whats new seen: %w", err)
	}
	if isNull {
		return nil, false, nil
	}
	return []string(seen), true, nil
}

// SetWhatsNewSeen records slugs as the posts this person has now seen, replacing the set before it (never
// appending: the set follows the feed, which keeps its newest 20 posts). It creates the row when absent; the
// other columns then take their defaults, exactly as a first PUT /me/preferences would leave them.
func (c *Client) SetWhatsNewSeen(ctx context.Context, userID string, slugs []string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	if slugs == nil {
		// An empty set is a fact ("opened while the feed was empty"); a nil slice would store NULL ("never opened").
		slugs = []string{}
	}
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO user_preferences (user_id, whats_new_seen, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (user_id) DO UPDATE SET
			whats_new_seen = EXCLUDED.whats_new_seen,
			updated_at     = NOW()
	`, userID, pq.Array(slugs)); err != nil {
		return fmt.Errorf("set whats new seen: %w", err)
	}
	return nil
}

// DeleteUserPreferencesByUserID removes a user's row. Part of the GDPR erasure
// cascade — nothing else would ever delete it, since there is no FK to cascade
// from (pulse has no users table).
func (c *Client) DeleteUserPreferencesByUserID(ctx context.Context, userID string) (int64, error) {
	return c.execCount(ctx, "DELETE FROM user_preferences WHERE user_id = $1", userID, "delete user preferences")
}
