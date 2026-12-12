package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The inactive-workspace rule's ledger (migration 270; package inactivedeletion). An episode is one workspace the rule
// began to act on: its warnings, its deletion, then each member's confirmation and Ciphera ID erase. Every write here
// is idempotent, so a pass that is repeated (two replicas, a retry after a failure) changes nothing the first did.

// InactivityEpisode is one row of inactive_workspace_episodes. DeletionOn, LastActiveOn and LastDataOn are UTC days at
// midnight.
type InactivityEpisode struct {
	ID              string
	OrganizationID  string
	QuietSince      time.Time
	DeletionOn      time.Time
	LastActiveOn    time.Time
	LastDataOn      *time.Time
	OpenedAt        time.Time
	FirstWarningAt  *time.Time
	SecondWarningAt *time.Time
	DeletedAt       *time.Time
}

// InactivityMember is one row of inactive_workspace_members.
type InactivityMember struct {
	UserID         string
	ToldAccountToo bool
	AtDeletion     bool
	AccountToo     bool
	ConfirmedAt    *time.Time
	IDOutcome      string
	IDDoneAt       *time.Time
}

// InactivityWorkspaceMember is one member of a workspace as the rule reads it before a warning or the deletion: who,
// and in how many OTHER workspaces they are.
type InactivityWorkspaceMember struct {
	UserID          string
	OtherWorkspaces int
}

// InactivityDecision is what the deletion decided for one member: whether their Ciphera ID account goes too, and when
// it does not, why (an id_outcome: kept_told, kept_member, kept_active, kept_owner, not_found).
type InactivityDecision struct {
	UserID     string
	AccountToo bool
	KeptReason string
}

// Episode close reasons (inactive_workspace_episodes.close_reason).
const (
	InactivityClosedActiveAgain   = "active_again"
	InactivityClosedPaying        = "paying"
	InactivityClosedDemo          = "demo"
	InactivityClosedWorkspaceGone = "workspace_gone"
	InactivityClosedCompleted     = "completed"
)

const inactivityEpisodeColumns = `id, organization_id, quiet_since, deletion_on, last_active_on, last_data_on, opened_at,
	first_warning_at, second_warning_at, deleted_at`

func scanInactivityEpisode(row interface{ Scan(...any) error }) (InactivityEpisode, error) {
	var e InactivityEpisode
	var lastData, first, second, deleted sql.NullTime
	if err := row.Scan(&e.ID, &e.OrganizationID, &e.QuietSince, &e.DeletionOn, &e.LastActiveOn, &lastData, &e.OpenedAt,
		&first, &second, &deleted); err != nil {
		return e, err
	}
	e.DeletionOn = e.DeletionOn.UTC()
	e.LastActiveOn = e.LastActiveOn.UTC()
	if lastData.Valid {
		t := lastData.Time.UTC()
		e.LastDataOn = &t
	}
	e.FirstWarningAt = nullTimePtr(first)
	e.SecondWarningAt = nullTimePtr(second)
	e.DeletedAt = nullTimePtr(deleted)
	return e, nil
}

// ListOpenInactivityEpisodes returns every episode not yet closed, the deleted ones included (their members may still
// be owed a confirmation or an erase).
func (c *Client) ListOpenInactivityEpisodes(ctx context.Context) ([]InactivityEpisode, error) {
	rows, err := c.getDB().QueryContext(ctx, `SELECT `+inactivityEpisodeColumns+`
		  FROM inactive_workspace_episodes
		 WHERE closed_at IS NULL
		 ORDER BY opened_at`)
	if err != nil {
		return nil, fmt.Errorf("list open inactivity episodes: %w", err)
	}
	defer rows.Close()
	var out []InactivityEpisode
	for rows.Next() {
		e, err := scanInactivityEpisode(rows)
		if err != nil {
			return nil, fmt.Errorf("scan inactivity episode: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// OpenInactivityEpisode opens the workspace's episode, or returns the one already open (a concurrent pass, a retry):
// created says which. The open episode's dates are never moved by a second call.
func (c *Client) OpenInactivityEpisode(ctx context.Context, e InactivityEpisode) (InactivityEpisode, bool, error) {
	var lastData any
	if e.LastDataOn != nil {
		lastData = *e.LastDataOn
	}
	row := c.getDB().QueryRowContext(ctx, `
		INSERT INTO inactive_workspace_episodes (organization_id, quiet_since, deletion_on, last_active_on, last_data_on)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (organization_id) WHERE closed_at IS NULL DO NOTHING
		RETURNING `+inactivityEpisodeColumns,
		e.OrganizationID, e.QuietSince, e.DeletionOn, e.LastActiveOn, lastData)
	opened, err := scanInactivityEpisode(row)
	if err == nil {
		return opened, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return InactivityEpisode{}, false, fmt.Errorf("open inactivity episode: %w", err)
	}
	existing, err := scanInactivityEpisode(c.getDB().QueryRowContext(ctx, `SELECT `+inactivityEpisodeColumns+`
		  FROM inactive_workspace_episodes WHERE organization_id = $1 AND closed_at IS NULL`, e.OrganizationID))
	if err != nil {
		return InactivityEpisode{}, false, fmt.Errorf("read the open inactivity episode: %w", err)
	}
	return existing, false, nil
}

// CloseInactivityEpisode closes an open episode with reason. closed is false when it was already closed.
func (c *Client) CloseInactivityEpisode(ctx context.Context, id, reason string) (bool, error) {
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE inactive_workspace_episodes
		   SET closed_at = NOW(), close_reason = $2, updated_at = NOW()
		 WHERE id = $1 AND closed_at IS NULL`, id, reason)
	if err != nil {
		return false, fmt.Errorf("close inactivity episode: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListInactivityWorkspaceMembers lists a workspace's members and how many other workspaces each belongs to.
func (c *Client) ListInactivityWorkspaceMembers(ctx context.Context, orgID string) ([]InactivityWorkspaceMember, error) {
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.user_id::text,
		       (SELECT count(*) FROM organization_members o
		         WHERE o.user_id = m.user_id AND o.organization_id <> m.organization_id)
		  FROM organization_members m
		 WHERE m.organization_id = $1
		 ORDER BY m.user_id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list inactivity members: %w", err)
	}
	defer rows.Close()
	var out []InactivityWorkspaceMember
	for rows.Next() {
		var m InactivityWorkspaceMember
		if err := rows.Scan(&m.UserID, &m.OtherWorkspaces); err != nil {
			return nil, fmt.Errorf("scan inactivity member: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RecordInactivityWarning records a warning sent at `at`: what it told each member (told[userID] = their Ciphera ID
// account goes too) and the episode's warning time. The second warning also stores the deletion day it announced,
// which may be later than the first's (never earlier: the caller only moves it forward). One transaction.
func (c *Client) RecordInactivityWarning(ctx context.Context, episodeID string, second bool, at, deletionOn time.Time, told map[string]bool) error {
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record inactivity warning: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for userID, accountToo := range told {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO inactive_workspace_members (episode_id, user_id, told_account_too)
			VALUES ($1, $2, $3)
			ON CONFLICT (episode_id, user_id) DO UPDATE SET told_account_too = EXCLUDED.told_account_too, updated_at = NOW()`,
			episodeID, userID, accountToo); err != nil {
			return fmt.Errorf("record inactivity warning: member: %w", err)
		}
	}
	q := `UPDATE inactive_workspace_episodes SET first_warning_at = COALESCE(first_warning_at, $2), updated_at = NOW()
	       WHERE id = $1`
	args := []any{episodeID, at}
	if second {
		q = `UPDATE inactive_workspace_episodes
		        SET second_warning_at = COALESCE(second_warning_at, $2), deletion_on = GREATEST(deletion_on, $3::date),
		            updated_at = NOW()
		      WHERE id = $1 AND first_warning_at IS NOT NULL`
		args = append(args, deletionOn)
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("record inactivity warning: episode: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("record inactivity warning: episode %s not updated (a second warning needs the first)", episodeID)
	}
	return tx.Commit()
}

// RecordInactivityDecisions writes what the deletion decided, BEFORE the workspace is deleted (its member list goes
// with it): each current member is marked at_deletion with their account_too, a member whose account stays gets their
// id_outcome at once, and anyone a warning concerned who is no longer a member is marked not at_deletion. Rerunnable
// until MarkInactivityDeleted: a deletion that failed is decided again on the next pass.
func (c *Client) RecordInactivityDecisions(ctx context.Context, episodeID string, decisions []InactivityDecision, at time.Time) error {
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record inactivity decisions: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var deleted sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM inactive_workspace_episodes WHERE id = $1 FOR UPDATE`,
		episodeID).Scan(&deleted); err != nil {
		return fmt.Errorf("record inactivity decisions: episode: %w", err)
	}
	if deleted.Valid {
		return fmt.Errorf("record inactivity decisions: episode %s is already deleted; its decisions are final", episodeID)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE inactive_workspace_members
		   SET at_deletion = FALSE, account_too = FALSE, id_outcome = NULL, id_done_at = NULL, updated_at = NOW()
		 WHERE episode_id = $1`, episodeID); err != nil {
		return fmt.Errorf("record inactivity decisions: reset: %w", err)
	}
	for _, d := range decisions {
		var outcome, done any
		if !d.AccountToo {
			outcome, done = d.KeptReason, at
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO inactive_workspace_members (episode_id, user_id, at_deletion, account_too, id_outcome, id_done_at)
			VALUES ($1, $2, TRUE, $3, $4, $5)
			ON CONFLICT (episode_id, user_id) DO UPDATE
			   SET at_deletion = TRUE, account_too = EXCLUDED.account_too, id_outcome = EXCLUDED.id_outcome,
			       id_done_at = EXCLUDED.id_done_at, updated_at = NOW()`,
			episodeID, d.UserID, d.AccountToo, outcome, done); err != nil {
			return fmt.Errorf("record inactivity decisions: member: %w", err)
		}
	}
	return tx.Commit()
}

// MarkInactivityDeleted records that the workspace was deleted at `at` (the first time only).
func (c *Client) MarkInactivityDeleted(ctx context.Context, episodeID string, at time.Time) error {
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE inactive_workspace_episodes SET deleted_at = COALESCE(deleted_at, $2), updated_at = NOW()
		 WHERE id = $1`, episodeID, at); err != nil {
		return fmt.Errorf("mark inactivity deleted: %w", err)
	}
	return nil
}

// ListInactivityMembers returns the members an episode concerned.
func (c *Client) ListInactivityMembers(ctx context.Context, episodeID string) ([]InactivityMember, error) {
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT user_id::text, told_account_too, at_deletion, account_too, confirmed_at, coalesce(id_outcome, ''), id_done_at
		  FROM inactive_workspace_members
		 WHERE episode_id = $1
		 ORDER BY user_id`, episodeID)
	if err != nil {
		return nil, fmt.Errorf("list inactivity members: %w", err)
	}
	defer rows.Close()
	var out []InactivityMember
	for rows.Next() {
		var m InactivityMember
		var confirmed, done sql.NullTime
		if err := rows.Scan(&m.UserID, &m.ToldAccountToo, &m.AtDeletion, &m.AccountToo, &confirmed, &m.IDOutcome, &done); err != nil {
			return nil, fmt.Errorf("scan inactivity member: %w", err)
		}
		m.ConfirmedAt = nullTimePtr(confirmed)
		m.IDDoneAt = nullTimePtr(done)
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkInactivityConfirmed records that a member's confirmation was produced (the first time only).
func (c *Client) MarkInactivityConfirmed(ctx context.Context, episodeID, userID string, at time.Time) error {
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE inactive_workspace_members SET confirmed_at = COALESCE(confirmed_at, $3), updated_at = NOW()
		 WHERE episode_id = $1 AND user_id = $2`, episodeID, userID, at); err != nil {
		return fmt.Errorf("mark inactivity confirmed: %w", err)
	}
	return nil
}

// SetInactivityIDOutcome records ciphera-id's settled answer about a member's account (the first one only).
func (c *Client) SetInactivityIDOutcome(ctx context.Context, episodeID, userID, outcome string, at time.Time) error {
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE inactive_workspace_members SET id_outcome = $3, id_done_at = $4, updated_at = NOW()
		 WHERE episode_id = $1 AND user_id = $2 AND id_done_at IS NULL`, episodeID, userID, outcome, at); err != nil {
		return fmt.Errorf("set inactivity id outcome: %w", err)
	}
	return nil
}

// HasInactivityWarning reports whether the workspace has an open episode whose first warning was sent: the lifecycle
// "dormant" email stands down for it (the warning says more).
func (c *Client) HasInactivityWarning(ctx context.Context, orgID string) (bool, error) {
	var warned bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM inactive_workspace_episodes
		                WHERE organization_id = $1 AND closed_at IS NULL AND first_warning_at IS NOT NULL)`,
		orgID).Scan(&warned)
	if err != nil {
		return false, fmt.Errorf("has inactivity warning: %w", err)
	}
	return warned, nil
}
