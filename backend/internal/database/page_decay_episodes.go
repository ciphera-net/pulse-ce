package database

import (
	"context"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * The page-decay ledger. Migration 187; design
// * an internal note §10.
// *
// * 🔴 DEDUP IS PER PAGE, THE NOTIFICATION IS PER SITE, and both halves live
// * here: OpenPageDecayEpisode is called once per decayed page and reports
// * whether the episode is NEW, and internal/pagedecaywatch collects the new
// * ones into ONE event per site. Five decayed pages on one site is one piece
// * of news — the backtest measured exactly that case.

// * PageDecayEpisode is one open or closed run of days in which a page was
// * judged decayed.
type PageDecayEpisode struct {
	ID     string
	SiteID string
	Path   string
	// FirstDay is the first CLOSED site-local day the page was judged decayed,
	// "YYYY-MM-DD". It MUST NOT MOVE once written: it is the day component of
	// the dedup key, and a moving one mints a new key every pass.
	FirstDay string
	// Recent and Baseline are MEDIANS of daily pageviews over the 14-day and
	// preceding 90-day windows — the SAME statistic on both sides. See the
	// migration for what the alternative cost.
	Recent   float64
	Baseline float64
	OpenedAt time.Time
	EndedAt  *time.Time
}

// * OpenPageDecayEpisode records that a page is decayed and has been since
// * firstDay, returning the episode as it now stands and whether this pass is
// * the one that OPENED it.
// *
// * 🔴 THE `isNew` RETURN IS THE ANNOUNCE-ONCE GUARANTEE, and it is computed in
// * the database rather than by a read-then-write in Go. `xmax = 0` is true
// * exactly for a row this statement INSERTED and false for one it UPDATED, so
// * two replicas racing the same pass cannot both conclude "new" — which a
// * separate SELECT followed by an INSERT absolutely can, and the traffic
// * watcher's own passes showed both replicas running (the distributed lock
// * serialises passes, it does not elect a leader).
// *
// * recent/baseline ARE refreshed while an episode stays open: the latest
// * figures are the truer description of it. The card is produced once, from
// * the state at that moment.
func (c *Client) OpenPageDecayEpisode(ctx context.Context, siteID, path, firstDay string, recent, baseline float64) (PageDecayEpisode, bool, error) {
	var ep PageDecayEpisode
	var isNew bool
	err := c.DB().QueryRowContext(ctx, `
		INSERT INTO site_page_decay_episodes (site_id, path, first_day, recent, baseline)
		VALUES ($1, $2, $3::date, $4, $5)
		ON CONFLICT (site_id, path) WHERE ended_at IS NULL
		DO UPDATE SET recent = EXCLUDED.recent,
		              baseline = EXCLUDED.baseline,
		              updated_at = NOW()
		RETURNING id, site_id, path, to_char(first_day,'YYYY-MM-DD'), recent, baseline,
		          opened_at, ended_at, (xmax = 0) AS is_new`,
		siteID, path, firstDay, recent, baseline,
	).Scan(&ep.ID, &ep.SiteID, &ep.Path, &ep.FirstDay, &ep.Recent, &ep.Baseline,
		&ep.OpenedAt, &ep.EndedAt, &isNew)
	if err != nil {
		return PageDecayEpisode{}, false, fmt.Errorf("open page decay episode for %s %s: %w", siteID, path, err)
	}
	return ep, isNew, nil
}

// * ClosePageDecayEpisodesExcept ends every open episode for a site whose path
// * is NOT in `keep`.
// *
// * 🔑 THIS IS THE RECOVERY PATH, and it is the only one. A page that is no
// * longer judged decayed — because it recovered, or because it fell below the
// * floors, or because its site can no longer be judged at all — must lose its
// * open episode, or its dedup key outlives the condition it describes and a
// * genuine LATER decline on the same page is silently deduped away.
// *
// * ⚠️ `keep` may be empty, and that is a meaningful call rather than a no-op:
// * it means "nothing on this site is decayed now", and every open episode must
// * close. A guard that skipped an empty list would leave a whole site's keys
// * alive forever.
func (c *Client) ClosePageDecayEpisodesExcept(ctx context.Context, siteID string, keep []string) (int, error) {
	// ANY($2) with an empty array is correctly false for every row, so no
	// special case is needed — but the parameter must still be a real array
	// rather than nil, which is why the caller's slice is normalised here.
	if keep == nil {
		keep = []string{}
	}
	res, err := c.DB().ExecContext(ctx, `
		UPDATE site_page_decay_episodes SET ended_at = NOW(), updated_at = NOW()
		 WHERE site_id = $1 AND ended_at IS NULL AND NOT (path = ANY($2))`,
		siteID, pq.Array(keep))
	if err != nil {
		return 0, fmt.Errorf("close page decay episodes for %s: %w", siteID, err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// * CountOpenPageDecayEpisodes is for tests and operator queries: how many
// * pages a site currently has open.
func (c *Client) CountOpenPageDecayEpisodes(ctx context.Context, siteID string) (int, error) {
	var n int
	err := c.DB().QueryRowContext(ctx,
		`SELECT count(*) FROM site_page_decay_episodes WHERE site_id = $1 AND ended_at IS NULL`,
		siteID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count open page decay episodes for %s: %w", siteID, err)
	}
	return n, nil
}
