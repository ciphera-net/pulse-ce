package pagerules

import (
	"context"
	"database/sql"
	"log/slog"
	"time"
)

type Reprocessor struct {
	db *sql.DB
}

func NewReprocessor(db *sql.DB) *Reprocessor {
	return &Reprocessor{db: db}
}

// RetentionCutoff resolves a site's data_retention_months (database.Site.DataRetentionMonths'
// own contract: "0 = keep forever") into a lower bound for a query against events.timestamp.
//
// 0 (or anything <= 0 — the column has no legitimate negative value, but this stays defensive
// rather than trusting the caller) returns the ZERO time.Time rather than time.Now(), which used
// to collapse "keep forever" to "since right now" and made the hourly reprocess and the
// page_daily rebuild both silently no-ops for exactly the sites that opted into unlimited
// retention. The zero value compares less than every real event timestamp, so a caller can use it
// directly as a `timestamp >= $cutoff` predicate with no special-casing — but see Trigger, which
// canNOT hand a zero cutoff to a day-by-day loop (it would iterate from year 1).
func RetentionCutoff(retentionMonths int) time.Time {
	if retentionMonths <= 0 {
		return time.Time{}
	}
	return time.Now().AddDate(0, -retentionMonths, 0)
}

// Run rewrites every event in a site's retention window under the CURRENT rules — including
// learned dynamic parents (PULSE-128, design §3.1). The per-row decision is Reapply, the function
// the ClickHouse rewrite (internal/eventstore, after the ingest cut) calls too: ApplyRules' order
// (manual rules -> shape AutoGroup -> learned parents) over the row's pre-grouping path, except that
// a manual exclude preserves whatever raw_path an already-stored row carries.
//
// This is the Postgres system of record's path (INGEST_TARGET=postgres): pulse-cdc carries every
// UPDATE below to pulse.events. internal/reprocess.Trigger never calls it once ClickHouse is the
// system of record.
func (r *Reprocessor) Run(ctx context.Context, siteID string, rules []Rule, autoGroup bool, learned []LearnedDynamicParent, retentionMonths int) {
	slog.Info("page rules reprocessing started", "siteID", siteID, "ruleCount", len(rules), "autoGroup", autoGroup)
	start := time.Now()

	// * retentionMonths == 0 means "keep forever" (database.Site.DataRetentionMonths), so
	// * RetentionCutoff returns the zero time.Time here — a single WHERE predicate handles an
	// * unbounded lower bound fine; it's only a day-by-day LOOP (see reprocess.Trigger's
	// * page_daily rebuild) that a zero cutoff would make catastrophic.
	cutoff := RetentionCutoff(retentionMonths)
	batchSize := 1000
	totalUpdated := 0

	for {
		if ctx.Err() != nil {
			slog.Warn("page rules reprocessing cancelled", "siteID", siteID)
			return
		}

		rows, err := r.db.QueryContext(ctx, `
		-- cerberus-visibility-exempt: WRITER. Page-rule reprocessing rewrites path/raw_path across the
		-- whole retention window, so it must see every row it owns. It must NOT touch
		-- cerberus_verdict_id — that is TestPageRulesReprocessCannotChangeConvictionState.
			SELECT id, path, raw_path, timestamp
			FROM events
			WHERE site_id = $1 AND timestamp >= $2
			ORDER BY timestamp
			LIMIT $3 OFFSET $4
		`, siteID, cutoff, batchSize, totalUpdated)
		if err != nil {
			slog.Error("page rules reprocessing query failed", "error", err, "siteID", siteID)
			return
		}

		type eventRow struct {
			id        string
			path      string
			rawPath   *string
			timestamp time.Time
		}
		var batch []eventRow
		for rows.Next() {
			var e eventRow
			if err := rows.Scan(&e.id, &e.path, &e.rawPath, &e.timestamp); err != nil {
				slog.Error("page rules reprocessing scan failed", "error", err)
				rows.Close()
				return
			}
			batch = append(batch, e)
		}
		rows.Close()

		if len(batch) == 0 {
			break
		}

		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			slog.Error("page rules reprocessing tx failed", "error", err, "siteID", siteID)
			return
		}

		stmt, err := tx.PrepareContext(ctx, `
			UPDATE events SET path = $1, raw_path = $2, excluded = $3
			WHERE id = $4 AND timestamp = $5
		`)
		if err != nil {
			tx.Rollback()
			slog.Error("page rules reprocessing prepare failed", "error", err)
			return
		}

		for _, e := range batch {
			// * One pipeline for both rewrite paths (Reapply): the ClickHouse rewrite after the
			// * ingest cut (internal/eventstore) calls the same function, so they cannot drift.
			stored, raw, excluded := Reapply(rules, autoGroup, learned, e.path, e.rawPath)
			stmt.ExecContext(ctx, stored, raw, excluded, e.id, e.timestamp)
		}

		stmt.Close()
		if err := tx.Commit(); err != nil {
			slog.Error("page rules reprocessing commit failed", "error", err, "siteID", siteID)
			return
		}

		totalUpdated += len(batch)
		time.Sleep(50 * time.Millisecond)
	}

	slog.Info("page rules reprocessing complete",
		"siteID", siteID,
		"eventsProcessed", totalUpdated,
		"duration", time.Since(start),
	)
}
