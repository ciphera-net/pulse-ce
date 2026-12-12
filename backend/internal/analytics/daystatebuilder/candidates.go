package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// DayStatus is one (site, day)'s staleness inputs, already resolved from ClickHouse —
// staleness.go's IsStale decides what to DO with it; this file only reads.
type DayStatus struct {
	Day      time.Time
	Settling bool
	Meta     MetaSnapshot
	// MarkerLSN is max(ds_dirty.lsn) across every 15-minute bucket inside this
	// site-local day — 0 when no marker has ever touched it.
	MarkerLSN uint64
}

// FetchDayStatuses resolves ds_meta (both tiers, whichever each day belongs to) and
// ds_dirty's per-day max(lsn) for siteID over days (each a site-local midnight in loc),
// in at most 3 round trips regardless of len(days): one ds_meta_settling lookup, one
// ds_meta lookup, one ds_dirty aggregate. Days with no row in either tier come back with
// Meta.Exists=false (StaleReasonNoMeta — never built).
func FetchDayStatuses(ctx context.Context, db *sql.DB, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
	if len(days) == 0 {
		return nil, nil
	}

	byKey := make(map[string]*DayStatus, len(days))
	var dayStrs []string
	for _, d := range days {
		key := d.Format("2006-01-02")
		byKey[key] = &DayStatus{Day: d, Settling: daystate.IsSettling(d, loc, now)}
		dayStrs = append(dayStrs, key)
	}

	for _, tier := range []daystate.Tier{daystate.Settled, daystate.Settling} {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`
			SELECT day, built_lsn, tz, def_hash, built_at, generation
			FROM %s FINAL
			WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}`,
			daystate.TableName("ds_meta", tier)),
			chdriver.Named("site_id", siteID),
			chdriver.Named("days", dayStrs))
		if err != nil {
			return nil, fmt.Errorf("daystatebuilder: fetch ds_meta (%s): %w", tier, err)
		}
		for rows.Next() {
			var day time.Time
			var m MetaSnapshot
			if err := rows.Scan(&day, &m.BuiltLSN, &m.TZ, &m.DefHash, &m.BuiltAt, &m.Generation); err != nil {
				rows.Close()
				return nil, fmt.Errorf("daystatebuilder: scan ds_meta (%s): %w", tier, err)
			}
			key := day.Format("2006-01-02")
			// A day can have a row in both tiers (a settling day rebuilt after the settling horizon
			// lands in the settled tier while its older settling row waits for the settling GC):
			// the newest generation is the current one, whichever tier it is in (PULSE-296).
			if st, ok := byKey[key]; ok && (!st.Meta.Exists || m.Generation > st.Meta.Generation) {
				m.Exists = true
				st.Meta = m
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("daystatebuilder: ds_meta rows (%s): %w", tier, err)
		}
		rows.Close()
	}

	rangeStart, _ := localDayBounds(days[0], loc)
	for _, d := range days[1:] {
		s, _ := localDayBounds(d, loc)
		if s.Before(rangeStart) {
			rangeStart = s
		}
	}
	rangeEnd := rangeStart
	for _, d := range days {
		_, e := localDayBounds(d, loc)
		if e.After(rangeEnd) {
			rangeEnd = e
		}
	}

	// toDate(bucket, {tz:String}) resolves ds_dirty's UTC buckets directly into the
	// SITE's own local calendar day — the one timezone-aware step in this query, doing
	// in ClickHouse exactly what daystate.dayBounds does in Go, so a marker is credited
	// to the day whose local midnight it actually falls inside, DST included.
	markerRows, err := db.QueryContext(ctx, `
		SELECT toDate(bucket, {tz:String}) AS local_day, max(lsn)
		FROM ds_dirty
		WHERE site_id = {site_id:UUID} AND bucket >= {range_start:DateTime('UTC')} AND bucket < {range_end:DateTime('UTC')}
		GROUP BY local_day`,
		chdriver.Named("site_id", siteID),
		chdriver.Named("tz", loc.String()),
		chdriver.Named("range_start", rangeStart.UTC()),
		chdriver.Named("range_end", rangeEnd.UTC()),
	)
	if err != nil {
		return nil, fmt.Errorf("daystatebuilder: fetch ds_dirty: %w", err)
	}
	defer markerRows.Close()
	for markerRows.Next() {
		var day time.Time
		var lsn uint64
		if err := markerRows.Scan(&day, &lsn); err != nil {
			return nil, fmt.Errorf("daystatebuilder: scan ds_dirty: %w", err)
		}
		key := day.Format("2006-01-02")
		if st, ok := byKey[key]; ok {
			st.MarkerLSN = lsn
		}
	}
	if err := markerRows.Err(); err != nil {
		return nil, fmt.Errorf("daystatebuilder: ds_dirty rows: %w", err)
	}

	out := make([]DayStatus, 0, len(days))
	for _, d := range days {
		out = append(out, *byKey[d.Format("2006-01-02")])
	}
	return out, nil
}

// localDayBounds is build.go's dayBounds, reproduced here rather than imported — it is
// an unexported helper of package daystate, and the two-line AddDate computation is
// cheaper to duplicate once, with a comment pointing at the original, than to export a
// trivial function solely so a different package can call it (the same tradeoff
// daystate/schema.go's own doc comment makes about NOT importing internal/cdc's
// splitSQLStatements).
func localDayBounds(day time.Time, loc *time.Location) (start, end time.Time) {
	start = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	end = start.AddDate(0, 0, 1)
	return start, end
}
