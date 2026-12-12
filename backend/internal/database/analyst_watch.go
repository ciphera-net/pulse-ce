package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The Analyst watcher's tables (migration 272; design an internal note §10.2).
// The judgement is internal/analystwatch; these functions only store what it decided. Weeks are site-local Mondays,
// YYYY-MM-DD.

// AnalystWatchVerdict is one site's stored verdict for one week. Usual, Change and Z are nil when the week was not
// judged that far.
type AnalystWatchVerdict struct {
	SiteID    string
	Week      string
	Judged    bool
	Reason    *string
	Visitors  int
	Usual     *float64
	Change    *float64
	Z         *float64
	Direction string // steady | fall | rise
	JudgedAt  time.Time
}

// AnalystWatchEpisode is one change the watcher opened.
type AnalystWatchEpisode struct {
	ID           string
	SiteID       string
	Direction    string // fall | rise
	OpenedWeek   string
	ClosedWeek   *string
	ClosedReason *string // steady | reversed | fleet_hold
	OpenedAt     time.Time
}

// AnalystWatchStep is what one stored week does to the site's open episode (analystwatch.Advance decides it).
type AnalystWatchStep int

const (
	// AnalystWatchKeep leaves the open episode, or its absence, as it is.
	AnalystWatchKeep AnalystWatchStep = iota
	// AnalystWatchClose closes the open episode at the week: a judged steady week.
	AnalystWatchClose
	// AnalystWatchOpen opens an episode in a direction at the week, closing an open one the other way first.
	AnalystWatchOpen
)

const episodeColumns = `id, site_id, direction, to_char(opened_week, 'YYYY-MM-DD'), to_char(closed_week, 'YYYY-MM-DD'), closed_reason, opened_at`

func scanEpisode(row interface{ Scan(...any) error }) (AnalystWatchEpisode, error) {
	var e AnalystWatchEpisode
	var closed, reason sql.NullString
	if err := row.Scan(&e.ID, &e.SiteID, &e.Direction, &e.OpenedWeek, &closed, &reason, &e.OpenedAt); err != nil {
		return AnalystWatchEpisode{}, err
	}
	if closed.Valid {
		e.ClosedWeek = &closed.String
	}
	if reason.Valid {
		e.ClosedReason = &reason.String
	}
	return e, nil
}

// HasAnalystWatchVerdict reports whether the site's week already has a stored verdict.
func (c *Client) HasAnalystWatchVerdict(ctx context.Context, siteID, week string) (bool, error) {
	var ok bool
	err := c.DB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM analyst_watch_verdicts WHERE site_id = $1 AND week = $2::date)`, siteID, week).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("analyst watch verdict for %s %s: %w", siteID, week, err)
	}
	return ok, nil
}

// OpenAnalystWatchEpisode returns the site's open episode, or nil.
func (c *Client) OpenAnalystWatchEpisode(ctx context.Context, siteID string) (*AnalystWatchEpisode, error) {
	e, err := scanEpisode(c.DB().QueryRowContext(ctx,
		`SELECT `+episodeColumns+` FROM analyst_watch_episodes WHERE site_id = $1 AND closed_week IS NULL`, siteID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open analyst watch episode for %s: %w", siteID, err)
	}
	return &e, nil
}

// RecordAnalystWatchWeek stores the site's verdict for v.Week and applies its episode step, in one transaction, so a
// week is judged and stepped exactly once even when a pass dies between the two. It returns recorded false, and
// changes nothing, when the week already has a verdict. With AnalystWatchOpen it returns the episode it opened.
func (c *Client) RecordAnalystWatchWeek(ctx context.Context, v AnalystWatchVerdict, step AnalystWatchStep, direction string) (recorded bool, opened *AnalystWatchEpisode, err error) {
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, nil, fmt.Errorf("analyst watch week: begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO analyst_watch_verdicts (site_id, week, judged, reason, visitors, usual, change, z, direction)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (site_id, week) DO NOTHING`,
		v.SiteID, v.Week, v.Judged, v.Reason, v.Visitors, v.Usual, v.Change, v.Z, v.Direction)
	if err != nil {
		return false, nil, fmt.Errorf("analyst watch verdict for %s %s: %w", v.SiteID, v.Week, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil, tx.Commit()
	}
	switch step {
	case AnalystWatchClose:
		if _, err = tx.ExecContext(ctx, `
			UPDATE analyst_watch_episodes SET closed_week = $2::date, closed_reason = 'steady', updated_at = now()
			 WHERE site_id = $1 AND closed_week IS NULL`, v.SiteID, v.Week); err != nil {
			return false, nil, fmt.Errorf("close analyst watch episode for %s: %w", v.SiteID, err)
		}
	case AnalystWatchOpen:
		if direction != "fall" && direction != "rise" {
			return false, nil, fmt.Errorf("analyst watch episode for %s: direction %q", v.SiteID, direction)
		}
		if _, err = tx.ExecContext(ctx, `
			UPDATE analyst_watch_episodes SET closed_week = $2::date, closed_reason = 'reversed', updated_at = now()
			 WHERE site_id = $1 AND closed_week IS NULL`, v.SiteID, v.Week); err != nil {
			return false, nil, fmt.Errorf("close the reversed analyst watch episode for %s: %w", v.SiteID, err)
		}
		e, scanErr := scanEpisode(tx.QueryRowContext(ctx, `
			INSERT INTO analyst_watch_episodes (site_id, direction, opened_week) VALUES ($1, $2, $3::date)
			RETURNING `+episodeColumns, v.SiteID, direction, v.Week))
		if scanErr != nil {
			return false, nil, fmt.Errorf("open analyst watch episode for %s: %w", v.SiteID, scanErr)
		}
		opened = &e
	}
	if err = tx.Commit(); err != nil {
		return false, nil, fmt.Errorf("analyst watch week: commit: %w", err)
	}
	return true, opened, nil
}

// AnalystWatchVerdictsForWeek returns every stored verdict of a week, for the fleet check.
func (c *Client) AnalystWatchVerdictsForWeek(ctx context.Context, week string) ([]AnalystWatchVerdict, error) {
	rows, err := c.DB().QueryContext(ctx, `
		SELECT site_id, to_char(week, 'YYYY-MM-DD'), judged, reason, visitors, usual, change, z, direction, judged_at
		  FROM analyst_watch_verdicts WHERE week = $1::date ORDER BY site_id`, week)
	if err != nil {
		return nil, fmt.Errorf("analyst watch verdicts for %s: %w", week, err)
	}
	defer rows.Close()
	var out []AnalystWatchVerdict
	for rows.Next() {
		var v AnalystWatchVerdict
		var reason sql.NullString
		var usual, change, z sql.NullFloat64
		if err := rows.Scan(&v.SiteID, &v.Week, &v.Judged, &reason, &v.Visitors, &usual, &change, &z, &v.Direction, &v.JudgedAt); err != nil {
			return nil, fmt.Errorf("analyst watch verdicts for %s: %w", week, err)
		}
		if reason.Valid {
			v.Reason = &reason.String
		}
		if usual.Valid {
			v.Usual = &usual.Float64
		}
		if change.Valid {
			v.Change = &change.Float64
		}
		if z.Valid {
			v.Z = &z.Float64
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// LatestAnalystWatchReset returns the latest reset week on or before upTo, of either cause, or "" when there is none.
func (c *Client) LatestAnalystWatchReset(ctx context.Context, upTo string) (string, error) {
	var w sql.NullString
	err := c.DB().QueryRowContext(ctx,
		`SELECT to_char(max(week), 'YYYY-MM-DD') FROM analyst_watch_resets WHERE week <= $1::date`, upTo).Scan(&w)
	if err != nil {
		return "", fmt.Errorf("latest analyst watch reset up to %s: %w", upTo, err)
	}
	return w.String, nil
}

// HoldAnalystWatchFleet records a fleet hold of a week and closes every episode opened in it as fleet_hold (at the
// following Monday), in one transaction. Such an episode is never told. It returns false when the week was already
// held.
func (c *Client) HoldAnalystWatchFleet(ctx context.Context, week, note string) (held bool, err error) {
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("analyst watch fleet hold: begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO analyst_watch_resets (week, cause, note) VALUES ($1::date, 'fleet_hold', $2)
		ON CONFLICT (week, cause) DO NOTHING`, week, note)
	if err != nil {
		return false, fmt.Errorf("analyst watch fleet hold of %s: %w", week, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, `
		UPDATE analyst_watch_episodes
		   SET closed_week = opened_week + 7, closed_reason = 'fleet_hold', updated_at = now()
		 WHERE opened_week = $1::date AND closed_week IS NULL`, week); err != nil {
		return false, fmt.Errorf("analyst watch fleet hold of %s: closing its episodes: %w", week, err)
	}
	// * The week's explanations leave the list and the API (design §12). One already in an early summary cannot be
	// * unsent, which is why an operator's reset day is the first guard.
	if _, err = tx.ExecContext(ctx, `
		UPDATE analyst_watch_findings SET withheld_at = now(), updated_at = now()
		 WHERE week = $1::date AND withheld_at IS NULL`, week); err != nil {
		return false, fmt.Errorf("analyst watch fleet hold of %s: withholding its findings: %w", week, err)
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("analyst watch fleet hold: commit: %w", err)
	}
	return true, nil
}

// LatestAnalystWatchSiteHold returns the latest instant on or before upTo at which the site's collection or the way
// its days are cut changed, or the zero time when there was none: a timezone change (its days re-bucket), a Do Not
// Track / Global Privacy Control change, a change to what the script counts (each an audited action whose payload
// names the site), or an analytics reset (its event_deletions record). The watcher judges no week whose baseline
// reaches the site-local week holding it. Imports need no hold: they never write native day-state.
func (c *Client) LatestAnalystWatchSiteHold(ctx context.Context, siteID string, upTo time.Time) (time.Time, error) {
	var at sql.NullTime
	err := c.DB().QueryRowContext(ctx, `
		SELECT max(at) FROM (
			SELECT occurred_at AS at FROM org_audit_log
			 WHERE action IN ('site_timezone_changed', 'site_privacy_signals_changed', 'site_script_features_changed')
			   AND payload->>'site_id' = $1 AND occurred_at <= $2
			UNION ALL
			SELECT recorded_at FROM event_deletions
			 WHERE reason = 'site_reset' AND site_id::text = $1 AND recorded_at <= $2
		) holds`, siteID, upTo).Scan(&at)
	if err != nil {
		return time.Time{}, fmt.Errorf("analyst watch site hold for %s: %w", siteID, err)
	}
	if !at.Valid {
		return time.Time{}, nil
	}
	return at.Time, nil
}
