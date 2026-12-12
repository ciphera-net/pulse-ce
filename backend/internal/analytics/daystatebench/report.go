package daystatebench

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// FixtureReport is the realized shape of a built fixture (BuildStateFixture) -- what actually
// landed, as opposed to FixtureParams' targets, since several columns are random draws.
type FixtureReport struct {
	Params FixtureParams
	Days   []DayReport
}

// DayReport is one day's realized row counts, measured directly from the ds_* tables after
// insert (never trusted from the generator's own targets).
type DayReport struct {
	Day             string
	Visits          uint64
	Pageviews       uint64
	DimRows         uint64 // total (value,parent) rows across all ds_dim dims this day
	PathRows        uint64 // total path rows across all three kinds this day
	CampaignRows    uint64
	GoalRows        uint64
	DistinctVkeys   uint64 // uniqExact over tmp_visits.vkey, re-measured post-insert from ds_total
	TotalStateBytes uint64 // sum(bytes_on_disk) across all ds_* parts attributable to this day's generation
}

func measureDayReport(ctx context.Context, conn *sql.Conn, day string) (DayReport, error) {
	var dr DayReport
	dr.Day = day

	row := conn.QueryRowContext(ctx, "SELECT count() FROM tmp_visits")
	if err := row.Scan(&dr.Visits); err != nil {
		return dr, fmt.Errorf("count tmp_visits: %w", err)
	}
	row = conn.QueryRowContext(ctx, "SELECT count() FROM tmp_pageviews")
	if err := row.Scan(&dr.Pageviews); err != nil {
		return dr, fmt.Errorf("count tmp_pageviews: %w", err)
	}
	row = conn.QueryRowContext(ctx, "SELECT uniqExact(vkey) FROM tmp_visits")
	if err := row.Scan(&dr.DistinctVkeys); err != nil {
		return dr, fmt.Errorf("uniqExact(vkey): %w", err)
	}
	return dr, nil
}

// StateStorageByTable queries system.parts for db's ds_* tables and returns bytes-on-disk and
// row counts per table, summed across all parts (active only). Used for the §4.1/§3 "storage per
// day" figure: callers divide by the number of days the fixture built.
func StateStorageByTable(ctx context.Context, conn *sql.Conn, db string) (map[string]TableStorage, error) {
	if err := validIdent(db); err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT table, sum(bytes_on_disk) AS bytes, sum(rows) AS rows, count() AS parts
		FROM system.parts
		WHERE database = {db:String} AND active
		GROUP BY table
		ORDER BY table`, clickhouse.Named("db", db))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TableStorage{}
	for rows.Next() {
		var t TableStorage
		var name string
		if err := rows.Scan(&name, &t.Bytes, &t.Rows, &t.Parts); err != nil {
			return nil, err
		}
		out[name] = t
	}
	return out, rows.Err()
}

// TableStorage is one ds_* table's current on-disk footprint (active parts only).
type TableStorage struct {
	Bytes uint64
	Rows  uint64
	Parts uint64
}
