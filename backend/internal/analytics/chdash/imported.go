package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── Imported history on ClickHouse: the dashboard user's reads (PUL-17, Phase 2) ──────────────
//
// Design: an internal note §4.2–§4.4 and its
// as-built section. The copy is written by internal/analytics/chimport as pulse-backend's writer;
// everything here reads it as pulse_dashboard, which holds SELECT ON pulse_imported.* for exactly
// this (and the operator login pulse_reader does not: chimport's package comment on why).

// importedGenerationTimeout bounds the generation lookup: one primary-key read of a small
// ReplacingMergeTree table, on the request path.
const importedGenerationTimeout = 3 * time.Second

// importedGenerationSQL resolves the ready generation of exactly one (import, bound, version)
// triple — never "the newest ready generation of the import": a copy of any other triple holds rows
// the request's scope does not describe (a bound since moved, a version since bumped by a write to
// an exposed row, migration 229).
const importedGenerationSQL = `SELECT toString(gen) FROM pulse_imported.generations FINAL
	WHERE import_id = {imp_id:UUID} AND through = {imp_key_through:Date32} AND version = {imp_key_version:Int64}
		AND state = 'ready'
	ORDER BY copied_at DESC
	LIMIT 1`

// ImportedGeneration returns the ready generation whose triple is key, and false when there is none
// — the request then has no ClickHouse answer for its imported days, counted (mirror_not_ready):
// Postgres serves it before the ingest cut, and after it the request fails, temporarily
// (database.ErrImportedHistoryNotReady). An error is a failed lookup (mirror_error), never "not ready".
func (c *Client) ImportedGeneration(ctx context.Context, key database.ImportMirrorKey) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, importedGenerationTimeout)
	defer cancel()
	var gen string
	err := c.db.QueryRowContext(withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads), importedGenerationSQL,
		clickhouse.Named("imp_id", key.ImportID), clickhouse.Named("imp_key_through", key.Through),
		clickhouse.Named("imp_key_version", key.Version)).Scan(&gen)
	c.recordQueryAvailability(ignoreNoRows(err))
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("chdash: imported generation: %w", err)
	}
	return gen, true, nil
}

func ignoreNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// importedNamedParams are a merge's parameters plus the site, for the statements outside the
// dashboard build (the buckets).
func importedNamedParams(siteID string, m *database.ImportedMerge) []any {
	args := []any{clickhouse.Named("site_id", siteID)}
	for k, v := range database.ImportedCHParams(m) {
		args = append(args, clickhouse.Named(k, v))
	}
	return args
}

// importedBuckets reads the merge's imported headline buckets at interval (day, week or month)
// from its generation (database.ImportedBucketsCHSQL).
func (c *Client) importedBuckets(ctx context.Context, siteID string, m *database.ImportedMerge, interval string) ([]database.ImportedBucket, error) {
	q, err := database.ImportedBucketsCHSQL(interval)
	if err != nil {
		return nil, err
	}
	// * clickhouse-go sends a context deadline as max_execution_time (remaining + 5 s), checked
	// * against pulse_dashboard's profile ceiling before the query runs: clamp it, as every other
	// * statement this client sends is (the per-day-state callers pass the request context raw).
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	rows, err := c.db.QueryContext(withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads), q, importedNamedParams(siteID, m)...)
	if err != nil {
		return nil, fmt.Errorf("chdash: imported %s buckets: %w", interval, err)
	}
	defer rows.Close()
	var out []database.ImportedBucket
	for rows.Next() {
		var day string
		var pv, vs, vis int64
		if err := rows.Scan(&day, &pv, &vs, &vis); err != nil {
			return nil, fmt.Errorf("chdash: imported %s buckets: scan: %w", interval, err)
		}
		out = append(out, database.ImportedBucket{Day: day, Pageviews: int(pv), Visits: int(vs), Visitors: int(vis)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chdash: imported %s buckets: %w", interval, err)
	}
	return out, nil
}

// applyImported finishes a build that merged imported history in SQL (in.Imported): the headline
// and the day, week and month series merge in Go with the Postgres leaves' own functions
// (database.ApplyImportedHeadlineAndSeries), and the language groups are withheld when the language
// card merges — GetLanguageGroupStats' own rule (nil, so the frontend shows the flat card, which
// does merge the import). A build with no merge is returned untouched.
func (c *Client) applyImported(ctx context.Context, dash *database.TodayDashboard, in database.TodaySinglePassInput) error {
	m := in.Imported
	if m == nil || dash == nil {
		return nil
	}
	months, err := c.importedBuckets(ctx, in.SiteID, m, "month")
	if err != nil {
		return err
	}
	var days, weeks, monthSeries []database.ImportedBucket
	if dash.SeriesDay != nil || in.Interval == "day" {
		if days, err = c.importedBuckets(ctx, in.SiteID, m, "day"); err != nil {
			return err
		}
	}
	if dash.SeriesWeek != nil || in.Interval == "week" {
		if weeks, err = c.importedBuckets(ctx, in.SiteID, m, "week"); err != nil {
			return err
		}
	}
	if dash.SeriesMonth != nil || in.Interval == "month" {
		monthSeries = months
	}
	database.ApplyImportedHeadlineAndSeries(dash, in.Interval, months, days, weeks, monthSeries)
	if m.Has("language") {
		dash.LanguageGroups = nil
	}
	return nil
}

// ErrImportedMergeShape refuses a build asked to merge imported history in a shape no merge
// exists for — filtered, or carrying the minute series. The callers' eligibility never asks for
// one (a filter leaves the imported days out; a live or minute window is never whole days), so
// reaching this is a programming error, surfaced rather than served without the import.
var ErrImportedMergeShape = errors.New("chdash: an imported-history merge was asked of a filtered or minute-series build")

// mergeFor is m when family merges, else nil: a card whose family merges nothing runs its native
// statement, byte for byte.
func mergeFor(m *database.ImportedMerge, family string) *database.ImportedMerge {
	if m.Has(family) {
		return m
	}
	return nil
}

// importedMergeParams are a merge's named parameters for a per-day-state statement (whose
// {site_id:UUID} and {hide_unknown:UInt8} the caller already binds).
func importedMergeParams(m *database.ImportedMerge) []any {
	var args []any
	for k, v := range database.ImportedCHParams(m) {
		args = append(args, clickhouse.Named(k, v))
	}
	return args
}

// applyImportedSeries merges a single series read (day, week or month; never hour) with the
// request's imported buckets of that grain: the series twin of applyImported, for the /daily
// route's narrow reads.
func (c *Client) applyImportedSeries(ctx context.Context, series []*database.DailyStat, in database.TodaySinglePassInput, interval string) error {
	if in.Imported == nil || (interval != "day" && interval != "week" && interval != "month") {
		return nil
	}
	buckets, err := c.importedBuckets(ctx, in.SiteID, in.Imported, interval)
	if err != nil {
		return err
	}
	database.MergeImportedSeries(series, buckets)
	return nil
}
