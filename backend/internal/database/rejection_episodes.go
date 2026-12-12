package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * SiteRejectionEpisode is one run of alarming ingest rejections for a site
// * (migration 184).
// *
// * ⚠️ StartedAt is when a pass FIRST OBSERVED the condition, not when the
// * rejections began. A rolling seven-day window has no stable "began" instant —
// * the earliest alarming day inside it moves as the window rolls — so keying on
// * one would mint a fresh dedup key every day. Immutable for the life of the
// * episode, which is the only property the dedup key needs. Never render it as
// * "rejecting since".
type SiteRejectionEpisode struct {
	ID        string
	SiteID    string
	StartedAt time.Time
	EndedAt   *time.Time
	Causes    []string
}

// * SiteWithRejections is a candidate found by the fleet-narrowing query.
type SiteWithRejections struct {
	ID       string
	Domain   string
	Timezone string
}

// * ListSitesWithRecentAlarmingDrops narrows the fleet to sites worth a precise
// * per-site check. It is a SUPERSET by construction and that is deliberate.
// *
// * 🔑 THE WINDOW HERE IS DELIBERATELY WIDER AND CRUDER THAN THE ANSWER. The
// * customer-facing window is the site's last SEVEN LOCAL CALENDAR DAYS, which
// * can only be cut per site (GetSiteIngestDrops does it, in the site's own
// * timezone). Running that per site across the whole fleet every tick is N
// * queries to answer "probably nothing". So this asks one cheap question over
// * a rolling 8x24h UTC window — wide enough to contain any site's seven local
// * days whatever its offset — and the caller then runs the PRECISE query on the
// * handful that come back.
// *
// * A superset can only add candidates the precise check then rejects. It can
// * never hide one, which is the property that matters: the two surfaces must
// * agree, and they agree because the precise call is the SAME function the
// * customer endpoint uses.
// *
// * ⚠️ `reasons` must come from ingestdrops.AlarmingReasonSlugs(), never from a
// * literal here — a fourth alarming reason added there and not here would make
// * this query silently blind to it.
func (c *Client) ListSitesWithRecentAlarmingDrops(ctx context.Context, reasons []string) ([]SiteWithRejections, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT DISTINCT s.id, s.domain, s.timezone
		  FROM site_ingest_drops d
		  JOIN sites s ON s.id = d.site_id
		 WHERE s.deleted_at IS NULL
		   AND d.reason = ANY($1)
		   AND d.drops > 0
		   AND d.bucket_hour >= NOW() - INTERVAL '8 days'
		 ORDER BY s.id
	`, pq.Array(reasons))
	if err != nil {
		return nil, fmt.Errorf("list sites with recent alarming drops: %w", err)
	}
	defer rows.Close()

	out := []SiteWithRejections{}
	for rows.Next() {
		var s SiteWithRejections
		if err := rows.Scan(&s.ID, &s.Domain, &s.Timezone); err != nil {
			return nil, fmt.Errorf("list sites with recent alarming drops: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// * OpenRejectionEpisode records that a site is in a run of alarming
// * rejections. Idempotent under the partial unique index: a site with an open
// * episode gets that episode back UNCHANGED, causes included — started_at is
// * the dedup key's episode component and the causes are what the card said, so
// * neither may move on a repeat pass.
func (c *Client) OpenRejectionEpisode(ctx context.Context, siteID string, causes []string) (SiteRejectionEpisode, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var e SiteRejectionEpisode
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO site_rejection_episodes (site_id, causes)
		VALUES ($1, $2)
		ON CONFLICT (site_id) WHERE ended_at IS NULL DO UPDATE SET updated_at = NOW()
		RETURNING id, site_id, started_at, ended_at, causes
	`, siteID, pq.Array(causes)).Scan(&e.ID, &e.SiteID, &e.StartedAt, &e.EndedAt, pq.Array(&e.Causes))
	if err != nil {
		return SiteRejectionEpisode{}, fmt.Errorf("open rejection episode: %w", err)
	}
	return e, nil
}

// * ListOpenRejectionEpisodes returns every open episode with its site, so a
// * pass can re-check each precisely and close the ones that have cleared.
// *
// * 🔑 LEVEL-TRIGGERED, like ReconcileUptimeIncidents. The close is driven by
// * re-reading the world, not by remembering a transition — a pass that dies
// * between opening and closing leaves a row that the NEXT pass still resolves.
func (c *Client) ListOpenRejectionEpisodes(ctx context.Context) ([]struct {
	Episode SiteRejectionEpisode
	Site    SiteWithRejections
}, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT e.id, e.site_id, e.started_at, e.ended_at, e.causes, s.domain, s.timezone
		  FROM site_rejection_episodes e
		  JOIN sites s ON s.id = e.site_id
		 WHERE e.ended_at IS NULL AND s.deleted_at IS NULL
		 ORDER BY e.started_at
	`)
	if err != nil {
		return nil, fmt.Errorf("list open rejection episodes: %w", err)
	}
	defer rows.Close()

	type pair = struct {
		Episode SiteRejectionEpisode
		Site    SiteWithRejections
	}
	out := []pair{}
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.Episode.ID, &p.Episode.SiteID, &p.Episode.StartedAt,
			&p.Episode.EndedAt, pq.Array(&p.Episode.Causes), &p.Site.Domain, &p.Site.Timezone); err != nil {
			return nil, fmt.Errorf("list open rejection episodes: scan: %w", err)
		}
		p.Site.ID = p.Episode.SiteID
		out = append(out, p)
	}
	return out, rows.Err()
}

// * CloseRejectionEpisode ends a site's open episode. Returns (nil, nil) when
// * there was nothing open — a concurrent pass having closed it first is not an
// * error, it is two replicas doing the same correct thing.
func (c *Client) CloseRejectionEpisode(ctx context.Context, siteID string) (*SiteRejectionEpisode, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var e SiteRejectionEpisode
	err := c.getDB().QueryRowContext(ctx, `
		UPDATE site_rejection_episodes
		   SET ended_at = NOW(), updated_at = NOW()
		 WHERE site_id = $1 AND ended_at IS NULL
		RETURNING id, site_id, started_at, ended_at, causes
	`, siteID).Scan(&e.ID, &e.SiteID, &e.StartedAt, &e.EndedAt, pq.Array(&e.Causes))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("close rejection episode: %w", err)
	}
	return &e, nil
}
