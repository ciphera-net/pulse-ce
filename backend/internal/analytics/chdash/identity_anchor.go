package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// identityAnchorSQL is database.GetIdentityAnchor's ClickHouse twin (Phase 4 step 5,
// an internal note §4.3, §4A.12): the same columns of the same
// row under the same guards — the request's site, the lookup window, the per-row mark (and, like the
// Postgres arm, NOT the held set: see database.GetIdentityAnchor) — read FINAL so a conviction, a
// deletion or a site move that has a newer row version not yet merged is honoured.
//
// v7 is true for a UUIDv7 id: the range [from, until) is the id's own instant ± the mint slack, so
// the read is a primary-key range on (site_id, timestamp, id). Measured on production 11-10-2026,
// busiest site (7.35 M row versions in 32 days), read only: 11 ms, 12 k rows, 2.3 MB.
//
// v7 false is the TRANSITIONAL v4 lookup (ids minted before 10-10-2026 20:47 UTC, inheritable until
// 11-11-2026 20:47 UTC — delete this branch and its statement then). With no instant in the id, the
// row is first located WITHOUT FINAL by `PREWHERE id` over the site's 32 days (reading the id column
// only; a candidate from an old version can only widen the set, the outer FINAL decides), and the
// outer read is then pruned by the primary key to those instants. Same measurement: 0.12–0.27 s,
// 7.3 M rows, 120 MB with a cold query-condition cache — against 1.2–3.8 s and 1.41 GB for the same
// 32-day range read FINAL directly. A bloom-filter skip index on id was not added: it is a schema
// change and a materialisation on the CDC-fed table for a branch that expires on 11-11-2026.
func identityAnchorSQL(v7 bool) string {
	rangePredicate := `timestamp >= {from:DateTime64(6)} AND timestamp < {until:DateTime64(6)}`
	if !v7 {
		rangePredicate += `
   AND timestamp IN (SELECT timestamp FROM pulse.events PREWHERE id = {id:UUID}
                      WHERE site_id = {site_id:UUID} AND timestamp >= {from:DateTime64(6)} AND timestamp < {until:DateTime64(6)})`
	}
	return `-- holds-visibility-exempt: INGEST. The identity anchor refuses a marked row; a held session's later rows inherit nothing new.
SELECT toString(site_id), session_id, visitor_id, event_name, timestamp, browser, os
  FROM pulse.events FINAL
 WHERE site_id = {site_id:UUID} AND id = {id:UUID} AND _deleted = 0 AND cerberus_verdict_id IS NULL
   AND ` + rangePredicate + `
 LIMIT 1
SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// IdentityAnchorCH reads the anchor l names from pulse.events, or (nil, nil) when no inheritable
// row is there (see database.GetIdentityAnchor for the guards).
//
// 🔴 FRESHNESS. ClickHouse lags ingest: an event reaches pulse.events only after the event buffer's
// flush (1 s ticker) and pulse-cdc (pulse_cdc_lag_seconds, production 7 days to 11-10-2026: p99
// 2.2 s, p99.9 9.7 s, max 64 s; 30 days: max 354 s). It does NOT wait for the watermark: the ingest
// request must not stall on it, and the 2-minute Redis cache (internal/identityanchor) answers every
// anchor younger than that before this is reached. An anchor older than the cache but not yet in
// ClickHouse (only possible while pulse-cdc lags more than two minutes) is therefore a MISS: the
// request keeps its own derived identity (outcome not_found, as for any missing row), never an error
// and never a failed request. When a v7 anchor misses and the watermark has not yet reached the
// instant in its id — so its row cannot have been applied yet — the miss is also counted on
// pulse_identity_anchor_not_visible_total, which is what says whether CDC lag cost any anchors.
func (c *Client) IdentityAnchorCH(ctx context.Context, l database.IdentityAnchorLookup) (a *database.IdentityAnchor, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := identityAnchorSQL(l.V7())
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	var row database.IdentityAnchor
	var visitorID, browser, os sql.NullString
	scanErr := c.db.QueryRowContext(settingsCtx, query,
		clickhouse.Named("site_id", l.SiteID),
		clickhouse.Named("id", l.ID),
		clickhouse.Named("from", l.From.UTC()),
		clickhouse.Named("until", l.Until.UTC()),
	).Scan(&row.SiteID, &row.SessionID, &visitorID, &row.EventName, &row.Timestamp, &browser, &os)
	if errors.Is(scanErr, sql.ErrNoRows) {
		if l.V7() && !analytics.IsShadowRead(ctx) {
			c.countAnchorNotVisible(ctx, l.MintedAt)
		}
		return nil, nil
	}
	if scanErr != nil {
		err = fmt.Errorf("chdash: identity anchor: %w", scanErr)
		return nil, err
	}
	row.VisitorID = nullStringPtr(visitorID)
	row.Browser = nullStringPtr(browser)
	row.OS = nullStringPtr(os)
	row.Timestamp = row.Timestamp.UTC()
	return &row, nil
}

// countAnchorNotVisible counts a v7 miss whose instant the CDC watermark has not reached. The
// watermark is the commit instant of the newest transaction pulse-cdc has applied, and the event's
// own commit is no earlier than its id's instant, so "watermark before the instant" proves the row
// could not be in ClickHouse yet. (A watermark past the instant does not prove the row was applied —
// the flush commits up to a second later — so that narrow case is counted as a plain miss.)
func (c *Client) countAnchorNotVisible(ctx context.Context, minted time.Time) {
	reached, err := c.watermarkReached(ctx, minted)
	if err != nil {
		slog.Warn("chdash: identity anchor: could not read the watermark to classify a miss", "error", err)
		return
	}
	if !reached {
		metrics.IdentityAnchorNotVisible.Inc()
	}
}

// watermarkReached reports whether the CDC watermark is at or past at, from the memo when it is
// fresh enough to say so (WaitForWatermarkExact's own rule) and otherwise from one read. Unlike
// WaitForWatermarkExact it never waits and does not count on pulse_chdash_watermark_wait_total,
// which measures the dashboard reads' waits.
func (c *Client) watermarkReached(ctx context.Context, at time.Time) (bool, error) {
	if c.watermarkCovers(at) {
		return true, nil
	}
	read := c.watermarkFunc
	if read == nil {
		read = c.IngestWatermark
	}
	issuedAt := time.Now()
	wm, err := read(ctx)
	if err != nil {
		return false, err
	}
	c.observeWatermark(wm, issuedAt)
	return !wm.Before(at), nil
}

// IdentityAnchorCHArm binds IdentityAnchorCH to a per-attempt timeout for internal/database's
// anchor lookup (database.SetIdentityAnchorCHArm), which cannot import this package. cmd/server
// passes database.FastQueryTimeout: the Postgres lookup's own budget, on the ingest request path.
func (c *Client) IdentityAnchorCHArm(timeout time.Duration) database.IdentityAnchorCHArm {
	return func(ctx context.Context, l database.IdentityAnchorLookup) (*database.IdentityAnchor, error) {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.IdentityAnchorCH(attemptCtx, l)
	}
}

func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}
