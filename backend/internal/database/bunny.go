package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// * BunnyConnection represents a BunnyCDN pull zone connection for a site
type BunnyConnection struct {
	ID                  string     `json:"id"`
	SiteID              string     `json:"site_id"`
	OrgID               string     `json:"org_id"`
	PullZoneID          int64      `json:"pull_zone_id"`
	PullZoneName        string     `json:"pull_zone_name"`
	EncryptedAPIKey     []byte     `json:"-"`
	Status              string     `json:"status"`
	ErrorMessage        *string    `json:"error_message"`
	LastSyncedAt        *time.Time `json:"last_synced_at"`
	FullSyncRequestedAt *time.Time `json:"full_sync_requested_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
}

// * BunnyDailyRow represents a single day's CDN statistics
type BunnyDailyRow struct {
	Date               string  `json:"date"`
	BandwidthUsed      int64   `json:"bandwidth_used"`
	BandwidthCached    int64   `json:"bandwidth_cached"`
	RequestsServed     int64   `json:"requests_served"`
	RequestsCached     int64   `json:"requests_cached"`
	Error3xx           int64   `json:"error_3xx"`
	Error4xx           int64   `json:"error_4xx"`
	Error5xx           int64   `json:"error_5xx"`
	OriginResponseTime float64 `json:"origin_response_time_avg"`
}

// * BunnyOverview holds aggregated totals for current and previous period comparison.
// * TotalErrors counts 4xx + 5xx only — 3xx are redirects, not errors; they are
// * reported separately so the status-mix band can state the full composition.
type BunnyOverview struct {
	TotalBandwidth           int64   `json:"total_bandwidth"`
	TotalBandwidthCached     int64   `json:"total_bandwidth_cached"`
	TotalRequests            int64   `json:"total_requests"`
	CacheHitRate             float64 `json:"cache_hit_rate"`
	AvgOriginResponse        float64 `json:"avg_origin_response"`
	TotalErrors              int64   `json:"total_errors"`
	Total3xx                 int64   `json:"total_3xx"`
	PrevTotalBandwidth       int64   `json:"prev_total_bandwidth"`
	PrevTotalBandwidthCached int64   `json:"prev_total_bandwidth_cached"`
	PrevTotalRequests        int64   `json:"prev_total_requests"`
	PrevCacheHitRate         float64 `json:"prev_cache_hit_rate"`
	PrevAvgOriginResponse    float64 `json:"prev_avg_origin_response"`
	PrevTotalErrors          int64   `json:"prev_total_errors"`
}

// * GetBunnyConnection returns a BunnyCDN connection for the given site
func (c *Client) GetBunnyConnection(ctx context.Context, siteID string) (*BunnyConnection, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT id, site_id, org_id, pull_zone_id, pull_zone_name,
			encrypted_api_key, status, error_message, last_synced_at, full_sync_requested_at, created_at
		FROM bunny_connections
		WHERE site_id = $1
	`
	var conn BunnyConnection
	err := c.getDB().QueryRowContext(ctx, query, siteID).Scan(
		&conn.ID, &conn.SiteID, &conn.OrgID, &conn.PullZoneID, &conn.PullZoneName,
		&conn.EncryptedAPIKey, &conn.Status, &conn.ErrorMessage, &conn.LastSyncedAt, &conn.FullSyncRequestedAt, &conn.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get bunny connection: %w", err)
	}
	return &conn, nil
}

// * CreateBunnyConnection inserts a new BunnyCDN connection
func (c *Client) CreateBunnyConnection(ctx context.Context, conn *BunnyConnection) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	conn.ID = uuid.New().String()
	query := `
		INSERT INTO bunny_connections (id, site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING created_at
	`
	err := c.getDB().QueryRowContext(ctx, query,
		conn.ID, conn.SiteID, conn.OrgID, conn.PullZoneID, conn.PullZoneName, conn.EncryptedAPIKey, conn.Status,
	).Scan(&conn.CreatedAt)
	if err != nil {
		return fmt.Errorf("create bunny connection: %w", err)
	}
	return nil
}

// * ConnectBunnyConnection stores the site's bunny.net connection: the first one, or "Connect again" over the one it
// * has (integration_connect.go). One transaction, which locks the existing row; what it does depends on the pull zone
// * that row names, and it returns that outcome and the zone (0 when there was no connection):
// *
// *   - No connection (ConnectNew): bunny_data rows of the site are deleted first, as this connect always did (nothing
// *     records which zone rows without a connection came from), then the connection is inserted. Its first pass is the
// *     full backfill, because last_synced_at is NULL.
// *   - The same pull zone (ConnectAgain): the API key, the zone's name (it can have been renamed) and org_id are
// *     replaced, the parked state is cleared (status 'active', no error_message, failure_kind or parked_at), and a
// *     full sync is requested, as Search Console's connect again does. The request makes the connection due at once
// *     however recently it last synced (ListBunnyConnectionsDueSync), so the sweep the connect triggers
// *     (bunny.Syncer.TriggerSync) runs it now, with the new key. Its window is the whole backfill depth: the days the
// *     connection spent parked, which an ordinary pass's gap heal (computeSyncWindow) would also fetch, and any day
// *     behind the last pass that an earlier partial pass left out, which it would not (a pass with row errors still
// *     moves last_synced_at). Every bunny_data row is kept, and so are last_synced_at, first_synced_at and
// *     created_at: the "data is in Pulse" email, keyed on created_at, is not sent a second time. A pass still running
// *     when this commits cannot clear the request (UpdateBunnyConnectionSynced clears only the request that pass
// *     read).
// *   - A different pull zone (ConnectSwitched): bunny_data has no zone column, so the old zone's rows cannot be told
// *     from the new zone's, and keeping them would mix two zones on one chart. The syncer never stores a day the new
// *     zone did not serve (Bunny zero-fills those, and a zero-filled bucket is absence), and it fetches at most a year
// *     back, so every idle day and every day past the backfill would keep showing the old zone's numbers. The rows are
// *     deleted, and the connection starts over as a new one: last_synced_at and first_synced_at NULL, created_at now,
// *     and a full-sync request, which a pass of the old zone still running cannot clear (UpdateBunnyConnectionSynced
// *     clears only the request that pass read), so the new zone's backfill runs even if that pass finishes after this.
// *
// * conn.ID, conn.CreatedAt and conn.Status are set from the stored row; conn.Status is not read.
func (c *Client) ConnectBunnyConnection(ctx context.Context, conn *BunnyConnection) (ConnectOutcome, int64, error) {
	if conn == nil {
		return "", 0, errors.New("connect bunny connection: no connection")
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return "", 0, fmt.Errorf("connect bunny connection: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * FOR UPDATE: a second connect for the same site waits here, then reads what this one stored.
	var previousZoneID int64
	err = tx.QueryRowContext(ctx,
		`SELECT pull_zone_id FROM bunny_connections WHERE site_id = $1 FOR UPDATE`, conn.SiteID,
	).Scan(&previousZoneID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("connect bunny connection: read the existing connection: %w", err)
	}
	outcome := connectOutcome(err == nil, previousZoneID == conn.PullZoneID)

	if outcome != ConnectAgain {
		if _, err := tx.ExecContext(ctx, `DELETE FROM bunny_data WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", 0, fmt.Errorf("connect bunny connection: delete the site's rows: %w", err)
		}
	}

	switch outcome {
	case ConnectNew:
		conn.ID = uuid.New().String()
		err = tx.QueryRowContext(ctx, `
			INSERT INTO bunny_connections (id, site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
			VALUES ($1, $2, $3, $4, $5, $6, 'active')
			RETURNING created_at`,
			conn.ID, conn.SiteID, conn.OrgID, conn.PullZoneID, conn.PullZoneName, conn.EncryptedAPIKey,
		).Scan(&conn.CreatedAt)
	case ConnectAgain:
		err = tx.QueryRowContext(ctx, `
			UPDATE bunny_connections
			   SET org_id = $2, pull_zone_name = $3, encrypted_api_key = $4,
			       status = 'active', error_message = NULL, failure_kind = NULL, parked_at = NULL,
			       full_sync_requested_at = NOW()
			 WHERE site_id = $1
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.PullZoneName, conn.EncryptedAPIKey,
		).Scan(&conn.ID, &conn.CreatedAt)
	case ConnectSwitched:
		err = tx.QueryRowContext(ctx, `
			UPDATE bunny_connections
			   SET org_id = $2, pull_zone_id = $3, pull_zone_name = $4, encrypted_api_key = $5,
			       status = 'active', error_message = NULL, failure_kind = NULL, parked_at = NULL,
			       last_synced_at = NULL, first_synced_at = NULL, full_sync_requested_at = NOW(), created_at = NOW()
			 WHERE site_id = $1
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.PullZoneID, conn.PullZoneName, conn.EncryptedAPIKey,
		).Scan(&conn.ID, &conn.CreatedAt)
	}
	if err != nil {
		return "", 0, fmt.Errorf("connect bunny connection: store (%s): %w", outcome, err)
	}
	if err := tx.Commit(); err != nil {
		return "", 0, fmt.Errorf("connect bunny connection: commit: %w", err)
	}
	conn.Status = "active"
	return outcome, previousZoneID, nil
}

// * DeleteBunnyConnection removes a BunnyCDN connection and purges all associated data
func (c *Client) DeleteBunnyConnection(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete bunny connection begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM bunny_data WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete bunny data: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bunny_connections WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete bunny connection: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete bunny connection commit: %w", err)
	}
	return nil
}

// MarkBunnyConnectionParked parks a connection in 'error', which removes it from the due list until a reconnect,
// and records when (parked_at) and why: keyRejected for bunny.net refusing the key (failure_kind 'auth'), else
// 'other' (an unreadable stored key). The integration email states both.
func (c *Client) MarkBunnyConnectionParked(ctx context.Context, siteID, errorMsg string, keyRejected bool) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		UPDATE bunny_connections
		SET status = 'error', error_message = $2, parked_at = NOW(),
		    failure_kind = CASE WHEN $3 THEN 'auth' ELSE 'other' END
		WHERE site_id = $1`, siteID, errorMsg, keyRejected)
	if err != nil {
		return fmt.Errorf("mark bunny connection parked: %w", err)
	}
	return nil
}

// * UpdateBunnyConnectionStatus updates the status and error message of a BunnyCDN connection
func (c *Client) UpdateBunnyConnectionStatus(ctx context.Context, siteID, status string, errorMsg *string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE bunny_connections SET status = $2, error_message = $3 WHERE site_id = $1`
	_, err := c.getDB().ExecContext(ctx, query, siteID, status, errorMsg)
	if err != nil {
		return fmt.Errorf("update bunny connection status: %w", err)
	}
	return nil
}

// * UpdateBunnyConnectionSynced marks a BunnyCDN connection as successfully
// * synced. clearFullSyncBefore carries the full_sync_requested_at value the
// * syncer READ at pass start: the flag is cleared only if it still matches,
// * so a request arriving mid-sync survives to trigger the next pass (the
// * UpdateGSCConnectionSynced pattern).
func (c *Client) UpdateBunnyConnectionSynced(ctx context.Context, siteID string, clearFullSyncBefore *time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE bunny_connections
		SET last_synced_at = NOW(), status = 'active', error_message = NULL, failure_kind = NULL, parked_at = NULL,
			-- The first completed pass (every chunk fetched) is the import the "data is in Pulse" email reports.
			first_synced_at = COALESCE(first_synced_at, NOW()),
			-- When clearFullSyncBefore is nil, $2 is SQL NULL and the equality
			-- evaluates to NULL (not TRUE) — the CASE falls through to ELSE and
			-- the column is left untouched. Only an exact match clears it.
			full_sync_requested_at = CASE
				WHEN full_sync_requested_at = $2 THEN NULL
				ELSE full_sync_requested_at
			END
		WHERE site_id = $1
	`
	_, err := c.getDB().ExecContext(ctx, query, siteID, clearFullSyncBefore)
	if err != nil {
		return fmt.Errorf("update bunny connection synced: %w", err)
	}
	return nil
}

// * ListBunnyConnectionsDueSync returns BunnyCDN connections that need syncing
// * (not in error state, and either never synced or last synced more than 3 hours ago)
func (c *Client) ListBunnyConnectionsDueSync(ctx context.Context) ([]*BunnyConnection, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * A pending full-sync request (migration 137's error-history re-sync,
	// * or the operator recipe: UPDATE bunny_connections SET
	// * full_sync_requested_at = NOW() WHERE site_id = …) makes a connection
	// * due immediately — INCLUDING one parked in status='error'. The flag is
	// * the recovery path for parked connections; ANDing it under
	// * status != 'error' would make the recipe a silent no-op exactly when
	// * it is needed (the GSC due-list shape).
	//
	// * 🔴 The demo site's connection is never due. The demo site is synthetic: the generator writes its CDN
	// * rows, its connection holds no real API key and its .example domain resolves nowhere, so a real pass
	// * would fail and raise an ops alert. The flag above makes even a parked connection due, so the
	// * connection's own state cannot be what keeps it out (design §5b E8,
	// * an internal note).
	// * ⚠️ The WHERE is two top-level OR arms, so the whole condition is parenthesised before the fence is
	// * ANDed: appended bare, AND binds to the LAST arm only and the demo site leaks through the first.
	// * NOT EXISTS rather than a JOIN: the selected column list is unqualified and a JOIN would make it
	// * ambiguous.
	query := `
		SELECT id, site_id, org_id, pull_zone_id, pull_zone_name,
			encrypted_api_key, status, error_message, last_synced_at, full_sync_requested_at, created_at
		FROM bunny_connections
		WHERE (
			(status != 'error'
			 AND (last_synced_at IS NULL OR last_synced_at < NOW() - INTERVAL '3 hours'))
			OR full_sync_requested_at IS NOT NULL
		)
		AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = bunny_connections.site_id AND s.is_demo)
		ORDER BY last_synced_at ASC NULLS FIRST
	`
	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list bunny connections due sync: %w", err)
	}
	defer rows.Close()

	var connections []*BunnyConnection
	for rows.Next() {
		var conn BunnyConnection
		if err := rows.Scan(
			&conn.ID, &conn.SiteID, &conn.OrgID, &conn.PullZoneID, &conn.PullZoneName,
			&conn.EncryptedAPIKey, &conn.Status, &conn.ErrorMessage, &conn.LastSyncedAt, &conn.FullSyncRequestedAt, &conn.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("list bunny connections due sync scan: %w", err)
		}
		connections = append(connections, &conn)
	}
	return connections, rows.Err()
}

// * UpsertBunnyData inserts or updates a BunnyCDN data row
func (c *Client) UpsertBunnyData(ctx context.Context, siteID string, date time.Time, bwUsed, bwCached, reqServed, reqCached, err3xx, err4xx, err5xx int64, originRT float64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	stmt := `
		INSERT INTO bunny_data (site_id, date, bandwidth_used, bandwidth_cached, requests_served, requests_cached, error_3xx, error_4xx, error_5xx, origin_response_time_avg)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (site_id, date)
		DO UPDATE SET bandwidth_used = $3, bandwidth_cached = $4, requests_served = $5, requests_cached = $6, error_3xx = $7, error_4xx = $8, error_5xx = $9, origin_response_time_avg = $10
	`
	_, err := c.getDB().ExecContext(ctx, stmt, siteID, date, bwUsed, bwCached, reqServed, reqCached, err3xx, err4xx, err5xx, originRT)
	if err != nil {
		return fmt.Errorf("upsert bunny data: %w", err)
	}
	return nil
}

// * GetBunnyOverview returns aggregated BunnyCDN totals for current and previous period
func (c *Client) GetBunnyOverview(ctx context.Context, siteID string, startDate, endDate, prevStartDate, prevEndDate time.Time) (*BunnyOverview, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN bandwidth_used END), 0) AS total_bandwidth,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN bandwidth_cached END), 0) AS total_bandwidth_cached,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN requests_served END), 0) AS total_requests,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN requests_served END), 0) > 0
				THEN SUM(CASE WHEN date >= $2 AND date <= $3 THEN requests_cached END)::float /
					 SUM(CASE WHEN date >= $2 AND date <= $3 THEN requests_served END)::float * 100
				ELSE 0 END AS cache_hit_rate,
			-- Only measured days: 0 means "no origin pulls that day" (Bunny
			-- zero-fills idle days), which is absence, not a 0ms measurement.
			COALESCE(AVG(CASE WHEN date >= $2 AND date <= $3 AND origin_response_time_avg > 0 THEN origin_response_time_avg END), 0) AS avg_origin_response,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN error_4xx + error_5xx END), 0) AS total_errors,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN error_3xx END), 0) AS total_3xx,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN bandwidth_used END), 0) AS prev_total_bandwidth,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN bandwidth_cached END), 0) AS prev_total_bandwidth_cached,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN requests_served END), 0) AS prev_total_requests,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN requests_served END), 0) > 0
				THEN SUM(CASE WHEN date >= $4 AND date <= $5 THEN requests_cached END)::float /
					 SUM(CASE WHEN date >= $4 AND date <= $5 THEN requests_served END)::float * 100
				ELSE 0 END AS prev_cache_hit_rate,
			COALESCE(AVG(CASE WHEN date >= $4 AND date <= $5 AND origin_response_time_avg > 0 THEN origin_response_time_avg END), 0) AS prev_avg_origin_response,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN error_4xx + error_5xx END), 0) AS prev_total_errors
		FROM bunny_data
		WHERE site_id = $1 AND date >= $4 AND date <= $3
	`
	var o BunnyOverview
	err := c.getDB().QueryRowContext(ctx, query, siteID, startDate, endDate, prevStartDate, prevEndDate).Scan(
		&o.TotalBandwidth, &o.TotalBandwidthCached, &o.TotalRequests, &o.CacheHitRate, &o.AvgOriginResponse, &o.TotalErrors, &o.Total3xx,
		&o.PrevTotalBandwidth, &o.PrevTotalBandwidthCached, &o.PrevTotalRequests, &o.PrevCacheHitRate, &o.PrevAvgOriginResponse, &o.PrevTotalErrors,
	)
	if err != nil {
		return nil, fmt.Errorf("get bunny overview: %w", err)
	}
	return &o, nil
}

// * GetBunnyDailyStats returns daily CDN statistics for the given date range
func (c *Client) GetBunnyDailyStats(ctx context.Context, siteID string, startDate, endDate time.Time) ([]BunnyDailyRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT date::text, bandwidth_used, bandwidth_cached, requests_served, requests_cached,
			error_3xx, error_4xx, error_5xx, origin_response_time_avg
		FROM bunny_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		ORDER BY date ASC
	`, siteID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get bunny daily stats: %w", err)
	}
	defer rows.Close()

	var results []BunnyDailyRow
	for rows.Next() {
		var r BunnyDailyRow
		if err := rows.Scan(&r.Date, &r.BandwidthUsed, &r.BandwidthCached, &r.RequestsServed, &r.RequestsCached,
			&r.Error3xx, &r.Error4xx, &r.Error5xx, &r.OriginResponseTime); err != nil {
			return nil, fmt.Errorf("get bunny daily stats scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// * PurgeBunnyDataBefore deletes BunnyCDN data rows older than the given time
func (c *Client) PurgeBunnyDataBefore(ctx context.Context, siteID string, before time.Time) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM bunny_data WHERE site_id = $1 AND date < $2`, siteID, before); err != nil {
		return fmt.Errorf("purge bunny data: %w", err)
	}
	return nil
}

// * CreateBunnyConnectionSynced inserts the demo site's CDN connection in ONE statement, in its final state: status
// * 'active', created_at and last_synced_at as given, an EMPTY API key, no pending full sync. CreateBunnyConnection
// * cannot: it stamps created_at NOW(), leaves last_synced_at NULL (due for the syncer) and fails on a second call
// * (census pg-surfaces T7). A repeat for the same site changes nothing (ON CONFLICT DO NOTHING). It refuses a site that
// * is not the demo site (an empty key on an ordinary site would be parked in 'error' by its syncer, with an ops
// * alert). conn.EncryptedAPIKey, Status, ErrorMessage and FullSyncRequestedAt are not read from conn; conn.ID is set to
// * the deterministic id.
func (c *Client) CreateBunnyConnectionSynced(ctx context.Context, conn *BunnyConnection, createdAt, syncedAt time.Time) error {
	if conn == nil {
		return errors.New("create bunny connection synced: no connection")
	}
	if err := checkSyncedConnection("bunny", conn.OrgID, createdAt, syncedAt); err != nil {
		return err
	}
	if err := c.requireDemoSite(ctx, conn.SiteID); err != nil {
		return fmt.Errorf("create bunny connection synced: %w", err)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	conn.ID = syncedConnectionID("bunny", conn.SiteID)
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO bunny_connections (id, site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status,
			last_synced_at, first_synced_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $7, $8)
		ON CONFLICT (site_id) DO NOTHING
	`, conn.ID, conn.SiteID, conn.OrgID, conn.PullZoneID, conn.PullZoneName, []byte{}, syncedAt, createdAt)
	if err != nil {
		return fmt.Errorf("create bunny connection synced: %w", err)
	}
	return nil
}
