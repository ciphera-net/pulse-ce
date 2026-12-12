package daystatebench

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// RawDayBuildResult is one run of the REAL production single-day derivation
// (database.TodaySinglePassClickHouseSetupSQL + TodaySinglePassClickHouseSQL, the exact code
// path chdash.Client.GetDashboardCH runs) against the raw-row fixture -- the "per-day build time
// from raw rows at ~440k rows/day" the Phase 0 gate asks for, re-measured on this host rather
// than only cited from §1.2's production figures.
type RawDayBuildResult struct {
	MaxThreads    int
	StageMS       []float64 // one per TodaySinglePassClickHouseSetupSQL statement, wall-clock
	FinalQueryMS  float64
	TotalMS       float64
	FinalRowCount int
	Exception     string
}

// RunRawDayBuild runs the setup sequence then the final query, on ONE pinned connection (temp
// tables are connection-scoped -- same discipline chdash.Client.GetDashboardCH follows, see its
// own doc comment), under max_threads=maxThreads, and drops the temp tables afterward
// (database.TodaySinglePassClickHouseDropSQL) so a second call on the same connection starts
// clean.
func RunRawDayBuild(ctx context.Context, conn *sql.Conn, siteID string, day time.Time, tz string, maxThreads int) (*RawDayBuildResult, error) {
	for _, stmt := range database.TodaySinglePassClickHouseDropSQL {
		_, _ = conn.ExecContext(ctx, stmt)
	}

	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	start := day
	end := day.AddDate(0, 0, 1).Add(-time.Microsecond)

	in := database.TodaySinglePassInput{
		SiteID:       siteID,
		StartDate:    start,
		EndDate:      end,
		Timezone:     tz,
		Loc:          loc,
		SeriesEnd:    end,
		Interval:     "day",
		Limit:        250,
		CountryLimit: 250,
		GoalsLimit:   100,
	}
	params := database.TodaySinglePassClickHouseParams(in)
	args := make([]any, 0, len(params))
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}

	settings := clickhouse.Settings{"max_threads": maxThreads}
	qCtx := clickhouse.Context(ctx, clickhouse.WithSettings(settings))

	res := &RawDayBuildResult{MaxThreads: maxThreads, StageMS: make([]float64, 0, len(database.TodaySinglePassClickHouseSetupSQL()))}
	totalStart := time.Now()

	for i, stmt := range database.TodaySinglePassClickHouseSetupSQL() {
		st := time.Now()
		if _, err := conn.ExecContext(qCtx, stmt, args...); err != nil {
			res.Exception = fmt.Sprintf("setup stage %d: %v", i, err)
			res.TotalMS = float64(time.Since(totalStart).Microseconds()) / 1000.0
			return res, nil //nolint:nilerr -- a server exception is a measurement outcome
		}
		res.StageMS = append(res.StageMS, float64(time.Since(st).Microseconds())/1000.0)
	}

	fst := time.Now()
	rows, err := conn.QueryContext(qCtx, database.TodaySinglePassClickHouseSQL, args...)
	if err != nil {
		res.Exception = fmt.Sprintf("final query: %v", err)
		res.TotalMS = float64(time.Since(totalStart).Microseconds()) / 1000.0
		return res, nil //nolint:nilerr
	}
	n := 0
	for rows.Next() {
		n++
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	res.FinalQueryMS = float64(time.Since(fst).Microseconds()) / 1000.0
	res.FinalRowCount = n
	if rowsErr != nil {
		res.Exception = rowsErr.Error()
	}
	res.TotalMS = float64(time.Since(totalStart).Microseconds()) / 1000.0

	for _, stmt := range database.TodaySinglePassClickHouseDropSQL {
		_, _ = conn.ExecContext(context.Background(), stmt)
	}
	return res, nil
}
