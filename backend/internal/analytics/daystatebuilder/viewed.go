package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// RecordSiteView upserts site_id's last_viewed_at to at (migration 226's
// daystate_site_views). The dashboard read path calls this once per served dashboard
// request — "recently viewed" stays generic by construction (design doc §4.1: "never a
// site list") because the scheduler only ever asks "which rows are newer than cutoff",
// never "is site X on some hardcoded list". A later call simply advances the one row;
// nothing here accumulates history, because the open-day tier only ever needs "how
// recently was this looked at", never "how many times" or "when, historically".
//
// ⚠️ Nothing in this build calls this yet. The dashboard read path
// (internal/api/dashboard_engine*.go, chdash) is a different lane's scope — see this
// package's own doc comment and notes_for_next. Until something calls it,
// RecentlyViewedSiteIDs always returns empty and DAYSTATE_OPEN_DAY has no sites to act
// on; that is a missing CALLER, not a bug in this function or in the scheduler that
// reads it, and is tested as such (see viewed_test.go's
// TestRecentlyViewedSiteIDsEmptyWithNoViews).
func RecordSiteView(ctx context.Context, db *sql.DB, siteID string, at time.Time) error {
	if siteID == "" {
		return fmt.Errorf("daystatebuilder: RecordSiteView: empty site id")
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO daystate_site_views (site_id, last_viewed_at)
		VALUES ($1, $2)
		ON CONFLICT (site_id) DO UPDATE SET last_viewed_at = EXCLUDED.last_viewed_at
		WHERE EXCLUDED.last_viewed_at > daystate_site_views.last_viewed_at`,
		siteID, at.UTC())
	if err != nil {
		return fmt.Errorf("daystatebuilder: record site view: %w", err)
	}
	return nil
}

// RecentlyViewedSiteIDs returns every site_id viewed at or after cutoff, newest first —
// the open-day tier's candidate source. Ordering matters only for a caller that wants to
// cap how many it acts on per tick; the scheduler does not cap today (see scheduler.go),
// but a future one easily could by taking a prefix of this slice without re-querying.
func RecentlyViewedSiteIDs(ctx context.Context, db *sql.DB, cutoff time.Time) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT site_id FROM daystate_site_views
		WHERE last_viewed_at >= $1
		ORDER BY last_viewed_at DESC`, cutoff.UTC())
	if err != nil {
		return nil, fmt.Errorf("daystatebuilder: recently viewed site ids: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("daystatebuilder: recently viewed site ids: scan: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
