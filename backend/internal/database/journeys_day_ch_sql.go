package database

import "github.com/ciphera/pulse-backend/internal/analytics/chevents"

// JourneyDayCHSQL is JourneyDayRowsSQL on the ClickHouse mirror (PULSE-305): the same columns,
// rows and order. Visibility is the mirror's usual pair — `_deleted = 0` under FINAL (a row
// deleted in Postgres) plus the same `excluded = false AND cerberus_verdict_id IS NULL`. The
// tie-break is toString(id), not id: Postgres orders a uuid by its bytes, which is the order of
// its canonical lowercase text, while ClickHouse's own UUID comparison is not byte order.
// A row's versions share its timestamp and so its partition
// (toYYYYMM(timestamp)), which is what makes do_not_merge_across_partitions_select_final exact.
//
// Phase 4 step 4: m is where duration comes from (chevents.Source; callers pass chevents.Current()).
// Columns is the former text.
func JourneyDayCHSQL(m chevents.Mode) string {
	return `
	SELECT session_id, path, referrer, country, device_type, timestamp, duration
	FROM ` + chevents.Source(m, "", visitDayScope) + `
	WHERE site_id = {site_id:UUID} AND _deleted = 0
	  AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite) + ` AND event_name = 'pageview'
	  AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)}
	ORDER BY session_id, timestamp, toString(id)
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}
