package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * InstallSilenceEpisode is one silence of a site's tracking script
// * (migration 183). StartedAt is the last event BEFORE the silence — the
// * instant it began — and never moves; EndedAt is the first event after it,
// * NULL while the site is still quiet. See the migration for why a table.
type InstallSilenceEpisode struct {
	ID        string
	SiteID    string
	StartedAt time.Time
	OpenedAt  time.Time
	EndedAt   *time.Time
}

// * OpenInstallSilenceEpisode records that siteID has been silent since
// * startedAt (its last_event_at). Idempotent under the partial unique index:
// * a site with an open episode gets that episode back unchanged — started_at
// * is the dedup key's episode component, so it must not move on a repeat pass.
func (c *Client) OpenInstallSilenceEpisode(ctx context.Context, siteID string, startedAt time.Time) (InstallSilenceEpisode, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var e InstallSilenceEpisode
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO site_install_episodes (site_id, started_at)
		VALUES ($1, $2)
		ON CONFLICT (site_id) WHERE ended_at IS NULL DO UPDATE SET updated_at = NOW()
		RETURNING id, site_id, started_at, opened_at, ended_at
	`, siteID, startedAt).Scan(&e.ID, &e.SiteID, &e.StartedAt, &e.OpenedAt, &e.EndedAt)
	if err != nil {
		return InstallSilenceEpisode{}, fmt.Errorf("open install silence episode: %w", err)
	}
	return e, nil
}

// * RecoveredInstallSilence is an open episode whose site has received an
// * event since the episode began — the script is back.
type RecoveredInstallSilence struct {
	Episode     InstallSilenceEpisode
	Domain      string
	LastEventAt time.Time
}

// * ListRecoveredInstallSilences returns every open episode whose site's
// * last_event_at is later than the episode's started_at. That comparison is
// * the whole recovery test — it needs no threshold and cannot be fooled by a
// * clock, because both instants are event timestamps the ingest path wrote.
// * The demo site's episodes are never listed. ListStalledSites never opens one for it, so there is
// * nothing to recover; a row that reached the table another way must still not mail its team's one
// * real member that the script is back.
func (c *Client) ListRecoveredInstallSilences(ctx context.Context) ([]RecoveredInstallSilence, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT e.id, e.site_id, e.started_at, e.opened_at, s.domain, s.last_event_at
		FROM site_install_episodes e
		JOIN sites s ON s.id = e.site_id
		WHERE e.ended_at IS NULL
		  AND s.deleted_at IS NULL
		  AND NOT s.is_demo
		  AND s.last_event_at IS NOT NULL
		  AND s.last_event_at > e.started_at
		ORDER BY e.started_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list recovered install silences: %w", err)
	}
	defer rows.Close()

	var out []RecoveredInstallSilence
	for rows.Next() {
		var r RecoveredInstallSilence
		if err := rows.Scan(&r.Episode.ID, &r.Episode.SiteID, &r.Episode.StartedAt, &r.Episode.OpenedAt, &r.Domain, &r.LastEventAt); err != nil {
			return nil, fmt.Errorf("list recovered install silences: scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// * CloseInstallSilenceEpisode ends the open episode at endedAt. Returns
// * nil, nil when nothing was open — a repeat pass after a close is not an
// * error, and neither is a site that recovered before the ledger existed.
func (c *Client) CloseInstallSilenceEpisode(ctx context.Context, siteID string, endedAt time.Time) (*InstallSilenceEpisode, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var e InstallSilenceEpisode
	err := c.getDB().QueryRowContext(ctx, `
		UPDATE site_install_episodes
		   SET ended_at = $2, updated_at = NOW()
		 WHERE site_id = $1 AND ended_at IS NULL
		RETURNING id, site_id, started_at, opened_at, ended_at
	`, siteID, endedAt).Scan(&e.ID, &e.SiteID, &e.StartedAt, &e.OpenedAt, &e.EndedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("close install silence episode: %w", err)
	}
	return &e, nil
}
