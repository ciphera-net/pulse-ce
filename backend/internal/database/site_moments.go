package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The best-day and visitor-milestone emails' ledger (internal/jobs/site_moments_job.go, migration 283).

// SiteMoments is one site's ledger row. RecordDay and BestDaySentOn are nil until they exist (no sentinel dates).
type SiteMoments struct {
	SiteID         string
	FirstDay       time.Time // civil dates at UTC midnight
	CheckedThrough time.Time
	DaysWithVisits int
	RecordVisitors int64
	RecordDay      *time.Time
	VisitorsTotal  int64
	HighestMark    int64
	BestDaySentOn  *time.Time
}

func civilDayPtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	d := civilDay(t.Time)
	return &d
}

func dayParam(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format("2006-01-02")
}

// ListSiteMoments returns every site's ledger row, by site id: one read per pass (a row per site that ever had a
// closed day with visits read, so the table stays as small as the site list).
func (c *Client) ListSiteMoments(ctx context.Context) (map[string]SiteMoments, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT site_id, first_day, checked_through, days_with_visits, record_visitors, record_day, visitors_total,
		       highest_mark, best_day_sent_on
		FROM site_moments
	`)
	if err != nil {
		return nil, fmt.Errorf("list site moments: %w", err)
	}
	defer rows.Close()
	out := map[string]SiteMoments{}
	for rows.Next() {
		var m SiteMoments
		var recordDay, sentOn sql.NullTime
		if err := rows.Scan(&m.SiteID, &m.FirstDay, &m.CheckedThrough, &m.DaysWithVisits, &m.RecordVisitors, &recordDay,
			&m.VisitorsTotal, &m.HighestMark, &sentOn); err != nil {
			return nil, fmt.Errorf("list site moments: scan: %w", err)
		}
		m.FirstDay, m.CheckedThrough = civilDay(m.FirstDay), civilDay(m.CheckedThrough)
		m.RecordDay, m.BestDaySentOn = civilDayPtr(recordDay), civilDayPtr(sentOn)
		out[m.SiteID] = m
	}
	return out, rows.Err()
}

// SaveSiteMoments writes a site's ledger row after a pass. 🔑 Only forward: checked_through never moves back (a slower
// replica's older pass cannot rewind it), highest_mark is the GREATEST of the stored and the new (a total that fell
// after the retention purge never lowers it), and the first day and the last best-day send are kept once set.
func (c *Client) SaveSiteMoments(ctx context.Context, m SiteMoments, now time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO site_moments (site_id, first_day, checked_through, days_with_visits, record_visitors, record_day,
		                          visitors_total, highest_mark, best_day_sent_on, updated_at)
		VALUES ($1, $2::date, $3::date, $4, $5, $6::date, $7, $8, $9::date, $10)
		ON CONFLICT (site_id) DO UPDATE SET
		    checked_through  = EXCLUDED.checked_through,
		    days_with_visits = EXCLUDED.days_with_visits,
		    record_visitors  = EXCLUDED.record_visitors,
		    record_day       = EXCLUDED.record_day,
		    visitors_total   = EXCLUDED.visitors_total,
		    highest_mark     = GREATEST(site_moments.highest_mark, EXCLUDED.highest_mark),
		    best_day_sent_on = COALESCE(EXCLUDED.best_day_sent_on, site_moments.best_day_sent_on),
		    updated_at       = EXCLUDED.updated_at
		WHERE site_moments.checked_through <= EXCLUDED.checked_through
	`, m.SiteID, m.FirstDay.Format("2006-01-02"), m.CheckedThrough.Format("2006-01-02"), m.DaysWithVisits,
		m.RecordVisitors, dayParam(m.RecordDay), m.VisitorsTotal, m.HighestMark, dayParam(m.BestDaySentOn), now)
	if err != nil {
		return fmt.Errorf("save site moments: %w", err)
	}
	return nil
}
