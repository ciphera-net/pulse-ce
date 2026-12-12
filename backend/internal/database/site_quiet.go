package database

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"
)

// A site's quiet threshold: how long it may go without an event before it counts as quiet, for install_status
// "stalled", the "went quiet" email (internal/installsilent) and the operator's dark-sites alert (internal/installhealth)
// alike. Timing round 16 (ruled 12-11-2026; plan an internal note, "Timing
// round 16"; data in an internal note): it follows the site's own rhythm, because one number
// cannot fit both a store with events every hour and a blog with three visits a week. Measured on 90 days of
// production: busy sites never went a day without an event, small ones went 1 to 5 days quiet and came back on their
// own; a flat 48 hours alarmed 21 times on spells that ended on their own, this rule 3 times, each on a spell far beyond
// that site's month. Before 12-11-2026 it was 14 days for every site.
const (
	// QuietAfterMinHours is the least any site waits: for a site with events every hour, a day without one is a break.
	QuietAfterMinHours = 24
	// QuietAfterMaxHours is the most a site waits, and the wait of a site with no measured threshold (NULL: a site the
	// notifier has not measured yet, or no ClickHouse reader, as on staging and in local development).
	QuietAfterMaxHours = 7 * 24
	// quietRhythmWindow is how far back from its last active hour a site's quiet spells are read.
	quietRhythmWindow = 30 * 24 * time.Hour
	// quietRhythmYoungSite: a site whose first event is less than this before its last active hour has too little
	// history for a rhythm, and waits QuietAfterMaxHours.
	quietRhythmYoungSite = 7 * 24 * time.Hour
	// QuietRhythmLookback is the span of hours a measurement reads: the window before a last active hour as old as the
	// longest wait. A site quiet for longer than that is quiet whatever its threshold.
	QuietRhythmLookback = quietRhythmWindow + QuietAfterMaxHours*time.Hour
)

// QuietAfterHours is how many hours without an event make a site quiet, from its own rhythm: twice its longest quiet
// spell (the hours with no event between two hours with one) that began in the 30 days before its last active hour, at
// least QuietAfterMinHours and at most QuietAfterMaxHours. activeHours are the starts of the hours that had an event,
// in any order; firstEventAt is the site's first event ever (sites.first_event_at). A site whose first event is less
// than 7 days before its last active hour waits the most: its quiet spells say nothing yet.
func QuietAfterHours(firstEventAt time.Time, activeHours []time.Time) int {
	if len(activeHours) == 0 {
		return QuietAfterMaxHours
	}
	hours := append([]time.Time(nil), activeHours...)
	sort.Slice(hours, func(i, j int) bool { return hours[i].Before(hours[j]) })
	last := hours[len(hours)-1]
	if last.Sub(firstEventAt) < quietRhythmYoungSite {
		return QuietAfterMaxHours
	}
	from := last.Add(-quietRhythmWindow)
	longest := 0
	for i := 1; i < len(hours); i++ {
		if hours[i-1].Before(from) {
			continue
		}
		if spell := int(hours[i].Sub(hours[i-1])/time.Hour) - 1; spell > longest {
			longest = spell
		}
	}
	return min(max(2*longest, QuietAfterMinHours), QuietAfterMaxHours)
}

// QuietAfter is how long this site may go without an event before it counts as quiet: its measured threshold, or the
// longest wait while none is measured.
func (s *Site) QuietAfter() time.Duration {
	return QuietAfterFor(s.QuietAfterHours)
}

// QuietAfterFor is QuietAfter from the column alone (sites.quiet_after_hours, nil while unmeasured), for a reader that
// has the column without the whole Site.
func QuietAfterFor(quietAfterHours *int) time.Duration {
	if quietAfterHours == nil {
		return QuietAfterMaxHours * time.Hour
	}
	return time.Duration(*quietAfterHours) * time.Hour
}

// QuietRhythmSite is a site whose quiet threshold is measured.
type QuietRhythmSite struct {
	ID           string
	FirstEventAt time.Time
}

// ListQuietRhythmSites returns the sites whose quiet threshold is measured: live, not the demo, with an event ever. It
// is the set ListStalledSites reads.
func (c *Client) ListQuietRhythmSites(ctx context.Context) ([]QuietRhythmSite, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, first_event_at
		FROM sites
		WHERE deleted_at IS NULL
		  AND NOT is_demo
		  AND first_event_at IS NOT NULL
		ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("list quiet rhythm sites: %w", err)
	}
	defer rows.Close()

	var out []QuietRhythmSite
	for rows.Next() {
		var s QuietRhythmSite
		if err := rows.Scan(&s.ID, &s.FirstEventAt); err != nil {
			return nil, fmt.Errorf("list quiet rhythm sites: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetSiteQuietAfter stores measured thresholds (site id to hours) and returns how many sites' threshold changed: a row
// whose value is already the measured one is not written. The table's CHECK refuses a value outside
// QuietAfterMinHours..QuietAfterMaxHours, which fails the whole statement.
func (c *Client) SetSiteQuietAfter(ctx context.Context, hours map[string]int) (int, error) {
	if len(hours) == 0 {
		return 0, nil
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	ids := make([]string, 0, len(hours))
	values := make([]int64, 0, len(hours))
	for id, h := range hours {
		ids = append(ids, id)
		values = append(values, int64(h))
	}
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE sites s
		SET quiet_after_hours = v.hours
		FROM unnest($1::uuid[], $2::integer[]) AS v(id, hours)
		WHERE s.id = v.id
		  AND s.deleted_at IS NULL
		  AND s.quiet_after_hours IS DISTINCT FROM v.hours
	`, pq.Array(ids), pq.Array(values))
	if err != nil {
		return 0, fmt.Errorf("set site quiet thresholds: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("set site quiet thresholds: rows affected: %w", err)
	}
	return int(n), nil
}

// SiteActiveHoursClickHouseSQL selects, for each listed site, the starts of the hours in [from, to) that had an event,
// sorted: what QuietAfterHours reads. Any stored event counts (a test, a bot, an excluded page): the question is
// whether the script sends, not what a dashboard shows. No FINAL: presence is all it reads, and an hour counted from a
// version a later one tombstoned is still an hour the script sent something.
// 🔴 The id's alias is `site`, never `site_id`: ClickHouse applies a SELECT alias in WHERE too, so `toString(site_id)
// AS site_id` turned the filter into a String compared with UUIDs, which matched nothing and raised no error (measured
// on production 12-11-2026: 0 rows for 19 sites holding 33,724 events in the span).
func SiteActiveHoursClickHouseSQL() string {
	return `
	SELECT toString(site_id) AS site, arraySort(groupUniqArray(toStartOfHour(timestamp))) AS hours
	FROM pulse.events
	WHERE site_id IN {site_ids:Array(UUID)}
	  AND _deleted = 0
	  AND timestamp >= {from:DateTime64(6)}
	  AND timestamp < {to:DateTime64(6)}
	GROUP BY site_id
`
}
