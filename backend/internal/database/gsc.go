package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// * GSCConnection represents a Google Search Console connection for a site
type GSCConnection struct {
	ID                  string     `json:"id"`
	SiteID              string     `json:"site_id"`
	OrgID               string     `json:"org_id"`
	GoogleEmail         string     `json:"google_email"`
	GSCProperty         string     `json:"gsc_property"`
	EncryptedTokens     []byte     `json:"-"`
	Status              string     `json:"status"`
	ErrorMessage        *string    `json:"error_message"`
	RetryCount          int        `json:"retry_count"`
	LastAttemptAt       *time.Time `json:"last_attempt_at"`
	LastSyncedAt        *time.Time `json:"last_synced_at"`
	CreatedAt           time.Time  `json:"created_at"`
	FullSyncRequestedAt *time.Time `json:"full_sync_requested_at,omitempty"`
	// * Set only after a COMPLETE daily backfill pass (see migration 132) —
	// * gates both the syncer's widening and the gsc_daily read preference.
	GSCDailyBackfilledAt *time.Time `json:"gsc_daily_backfilled_at,omitempty"`
	// * The oldest day from which the finer tables (migration 294, gsc_totals and gsc_rows) are complete; the sync
	// * fills them newest first, as many months as a pass has time for. NULL: nothing filled yet.
	GSCFineFilledFrom *time.Time `json:"gsc_fine_filled_from,omitempty"`
	// * Whether GSCFineFilledFrom reaches the start of the plan's window (migration 296). While false the connection
	// * is due at every pass of the sync, at most once in 30 minutes (ListGSCConnectionsDueSync).
	GSCFineComplete bool `json:"gsc_fine_complete"`
	// * The UTC day of the last completed daily index check (migration 295, gsc_index_checks). NULL: never.
	GSCIndexCheckedOn *time.Time `json:"gsc_index_checked_on,omitempty"`
	// * The first day of the window the last complete full sync fetched (migration 297). A pass syncs in full when the
	// * plan's window reaches further back, whatever changed the plan. NULL: no full sync recorded.
	GSCWindowFrom *time.Time `json:"gsc_window_from,omitempty"`
	// * Who authorised the OAuth (migration 168), stamped from the state JWT at
	// * connect time. 🔴 NULL on every pre-28-08-2026 row FOREVER — there is no
	// * backfill source. Erasing this user severs the whole connection (the
	// * refresh token belongs to the same Google account as the address); the
	// * site's aggregates are org data and survive.
	ConnectedByUserID *string `json:"connected_by_user_id,omitempty"`
}

// * GSCDataRow represents an aggregated row of GSC data (query or page)
type GSCDataRow struct {
	Query       string  `json:"query"`
	Page        string  `json:"page"`
	Impressions int     `json:"impressions"`
	Clicks      int     `json:"clicks"`
	CTR         float64 `json:"ctr"`
	Position    float64 `json:"position"`
}

// * GSCCountryRow represents an aggregated row of GSC country data
type GSCCountryRow struct {
	Country     string  `json:"country"`
	Clicks      int     `json:"clicks"`
	Impressions int     `json:"impressions"`
	CTR         float64 `json:"ctr"`
	Position    float64 `json:"position"`
}

// * GSCDeviceRow represents an aggregated row of GSC device data
type GSCDeviceRow struct {
	Device      string  `json:"device"`
	Clicks      int     `json:"clicks"`
	Impressions int     `json:"impressions"`
	CTR         float64 `json:"ctr"`
	Position    float64 `json:"position"`
}

// * GSCOpportunityRow represents a search just off the first page and the clicks it could gain.
type GSCOpportunityRow struct {
	Query       string  `json:"query"`
	Clicks      int     `json:"clicks"`
	Impressions int     `json:"impressions"`
	Position    float64 `json:"position"`
	// CouldGain is the clicks the search would get at the click rate this site gets in the top three places, less the
	// clicks it gets now, never below 0 (03-12-2026). Null when the site has too few impressions in the top three
	// places in the range to measure that rate (minTopRateImpressions).
	CouldGain *int `json:"could_gain"`
	// PotentialClicks is the figure before Could gain: 8.5% of impressions, whatever the position or the clicks. Kept
	// only for the dashboard build that still reads it; remove once the build that reads could_gain is live.
	PotentialClicks int `json:"potential_clicks"`
}

// * GSCOpportunities is a page of the opportunities, with the rate their Could gain is measured against.
type GSCOpportunities struct {
	Rows  []GSCOpportunityRow
	Total int
	// TopClickRate is the site's click rate in the top three places in the range (clicks over impressions of the
	// rows at a position under 3.5); nil when those rows hold fewer than minTopRateImpressions impressions.
	TopClickRate *float64
}

// * minTopRateImpressions is the fewest impressions in the top three places that measure a site's click rate there.
// * Below it the rate is a few searches' luck (one click in three impressions would promise a third of every
// * opportunity's impressions), so Could gain is withheld rather than guessed.
const minTopRateImpressions = 100

// * GSCOverview holds aggregated totals for current and previous period comparison
type GSCOverview struct {
	TotalClicks      int     `json:"total_clicks"`
	TotalImpressions int     `json:"total_impressions"`
	AvgCTR           float64 `json:"avg_ctr"`
	AvgPosition      float64 `json:"avg_position"`
	PrevClicks       int     `json:"prev_clicks"`
	PrevImpressions  int     `json:"prev_impressions"`
	PrevAvgCTR       float64 `json:"prev_avg_ctr"`
	PrevAvgPosition  float64 `json:"prev_avg_position"`
	// * Through is the last day the figures count (YYYY-MM-DD): the range's end, or the last day Google has
	// * reported when that is earlier. Set by the handler; the period before has the same number of days.
	Through string `json:"through,omitempty"`
}

// * gscConnectionColumns is the shared column list for all GSCConnection queries.
const gscConnectionColumns = `id, site_id, org_id, google_email, gsc_property,
	encrypted_tokens, status, error_message, retry_count, last_attempt_at, last_synced_at, created_at,
	full_sync_requested_at, gsc_daily_backfilled_at, connected_by_user_id, gsc_fine_filled_from, gsc_index_checked_on,
	gsc_fine_complete, gsc_window_from`

// * scanGSCConnection scans a row into a GSCConnection struct.
func scanGSCConnection(scanner interface{ Scan(dest ...any) error }) (*GSCConnection, error) {
	var conn GSCConnection
	err := scanner.Scan(
		&conn.ID, &conn.SiteID, &conn.OrgID, &conn.GoogleEmail, &conn.GSCProperty,
		&conn.EncryptedTokens, &conn.Status, &conn.ErrorMessage,
		&conn.RetryCount, &conn.LastAttemptAt, &conn.LastSyncedAt, &conn.CreatedAt,
		&conn.FullSyncRequestedAt, &conn.GSCDailyBackfilledAt, &conn.ConnectedByUserID, &conn.GSCFineFilledFrom, &conn.GSCIndexCheckedOn,
		&conn.GSCFineComplete, &conn.GSCWindowFrom,
	)
	return &conn, err
}

// * GetGSCConnection returns a GSC connection for the given site
func (c *Client) GetGSCConnection(ctx context.Context, siteID string) (*GSCConnection, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT ` + gscConnectionColumns + ` FROM gsc_connections WHERE site_id = $1`
	conn, err := scanGSCConnection(c.getDB().QueryRowContext(ctx, query, siteID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get gsc connection: %w", err)
	}
	return conn, nil
}

// * CreateGSCConnection inserts a new GSC connection
func (c *Client) CreateGSCConnection(ctx context.Context, conn *GSCConnection) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	conn.ID = uuid.New().String()
	query := `
		INSERT INTO gsc_connections (id, site_id, org_id, google_email, gsc_property, encrypted_tokens, status, connected_by_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING created_at
	`
	err := c.getDB().QueryRowContext(ctx, query,
		conn.ID, conn.SiteID, conn.OrgID, conn.GoogleEmail, conn.GSCProperty, conn.EncryptedTokens, conn.Status,
		conn.ConnectedByUserID,
	).Scan(&conn.CreatedAt)
	if err != nil {
		return fmt.Errorf("create gsc connection: %w", err)
	}
	return nil
}

// * ConnectGSCConnection stores the site's Search Console connection after a Google sign-in: the first one, or "Connect
// * again" over the one it has (integration_connect.go). One transaction, which locks the existing row; what it does
// * depends on the property that row names, and it returns that outcome and the property ("" when there was none):
// *
// *   - No connection (ConnectNew): the site's gsc_data, gsc_countries, gsc_devices and gsc_daily rows are deleted
// *     first, as this connect always did (DeleteGSCConnectionsByConnector severs a connection and keeps its rows, and
// *     nothing records which property they came from), then the connection is inserted.
// *   - The same property (ConnectAgain): the tokens, google_email, connected_by_user_id (who signed in this time) and
// *     org_id are replaced, the error state is cleared (status 'active', no error_message or failure_kind,
// *     retry_count 0), so ListGSCConnectionsDueSync lists it again, and a full sync is requested. Every stored row is
// *     kept, and so are created_at (the "data is in Pulse" email is keyed on it and is not sent a second time),
// *     last_synced_at and the daily watermark, whose backfill was of this same property. The full sync is what
// *     brings back the days the connection was stopped, because an ordinary pass re-fetches only a trailing 7 days
// *     (gsc/syncer.go syncConnection); it upserts this property's numbers over rows of the same property.
// *   - A different property (ConnectSwitched): the rows are keyed by site and date, not by property, so they cannot
// *     stay. A domain property and a URL-prefix property count different traffic, rows older than the new backfill
// *     would go on showing the old property, and gsc_data rows of queries the new property does not have would add
// *     to its totals. The rows are deleted as a Search Console reset deletes them (ResetSiteData), and the connection
// *     starts over as a new one: gsc_daily_backfilled_at NULL (gscDailySourceReady then reads the legacy aggregation
// *     over the emptied tables until the new backfill stamps it), the finer tables' filled day NULL and their
// *     completeness false (gsc_fine_filled_from, gsc_fine_complete), last_synced_at and last_attempt_at NULL,
// *     created_at now, and a full-sync request. A pass of the old property still running cannot clear that request
// *     (UpdateGSCConnectionSynced) or stamp the watermark (SetGSCDailyBackfilled): both compare the request it read.
// *
// * conn.ID, conn.CreatedAt and conn.Status are set from the stored row; conn.Status is not read.
// *
// * 🔴 host is the site's address the property was MATCHED to (gsc.FindMatchingProperty), read before the sign-in's
// * calls to Google. The connection is stored only while the site still has that address, in the same transaction
// * (whileSiteHasAddress), and ErrSiteAddressChanged answers otherwise, with nothing written (R92, 12-12-2026). A site's
// * address can be changed until its first visit, and the calls to Google take seconds: written under the site's id
// * alone, a property matched to the old address landed on the site at its new one. Held this way the two are one
// * after the other: the connect first, and the change then refuses a site with a connection attached; or the change
// * first, and the connect finds another address and writes nothing.
func (c *Client) ConnectGSCConnection(ctx context.Context, host string, conn *GSCConnection) (ConnectOutcome, string, error) {
	if conn == nil {
		return "", "", errors.New("connect gsc connection: no connection")
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	var (
		outcome          ConnectOutcome
		previousProperty string
	)
	// * The site's row first (a key-share lock, with the matched address in its condition), then the connection's:
	// * the order of locks every writer beside a site keeps (ChangeSiteAddress says why).
	err := c.whileSiteHasAddress(ctx, conn.SiteID, host, func(tx *sql.Tx) error {
		var err error
		outcome, previousProperty, err = connectGSCConnectionTx(ctx, tx, conn)
		return err
	})
	if err != nil {
		return "", "", err
	}
	conn.Status = "active"
	return outcome, previousProperty, nil
}

// connectGSCConnectionTx is ConnectGSCConnection's work, in tx.
func connectGSCConnectionTx(ctx context.Context, tx *sql.Tx, conn *GSCConnection) (ConnectOutcome, string, error) {
	// * FOR UPDATE: a second connect for the same site waits here, then reads what this one stored.
	var previousProperty string
	err := tx.QueryRowContext(ctx,
		`SELECT gsc_property FROM gsc_connections WHERE site_id = $1 FOR UPDATE`, conn.SiteID,
	).Scan(&previousProperty)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("connect gsc connection: read the existing connection: %w", err)
	}
	outcome := connectOutcome(err == nil, previousProperty == conn.GSCProperty)

	if outcome != ConnectAgain {
		// * One literal statement per table, as in ResetSiteData and DeleteGSCConnection.
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_data WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_data: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_countries WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_countries: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_devices WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_devices: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_daily WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_daily: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_totals WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_totals: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_rows WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_rows: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_index_checks WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect gsc connection: delete gsc_index_checks: %w", err)
		}
	}

	switch outcome {
	case ConnectNew:
		conn.ID = uuid.New().String()
		err = tx.QueryRowContext(ctx, `
			INSERT INTO gsc_connections (id, site_id, org_id, google_email, gsc_property, encrypted_tokens, status, connected_by_user_id)
			VALUES ($1, $2, $3, $4, $5, $6, 'active', $7)
			RETURNING created_at`,
			conn.ID, conn.SiteID, conn.OrgID, conn.GoogleEmail, conn.GSCProperty, conn.EncryptedTokens, conn.ConnectedByUserID,
		).Scan(&conn.CreatedAt)
	case ConnectAgain:
		err = tx.QueryRowContext(ctx, `
			UPDATE gsc_connections
			   SET org_id = $2, google_email = $3, encrypted_tokens = $4, connected_by_user_id = $5,
			       status = 'active', error_message = NULL, retry_count = 0, failure_kind = NULL,
			       full_sync_requested_at = NOW()
			 WHERE site_id = $1
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.GoogleEmail, conn.EncryptedTokens, conn.ConnectedByUserID,
		).Scan(&conn.ID, &conn.CreatedAt)
	case ConnectSwitched:
		err = tx.QueryRowContext(ctx, `
			UPDATE gsc_connections
			   SET org_id = $2, google_email = $3, gsc_property = $4, encrypted_tokens = $5, connected_by_user_id = $6,
			       status = 'active', error_message = NULL, retry_count = 0, failure_kind = NULL,
			       last_attempt_at = NULL, last_synced_at = NULL, gsc_daily_backfilled_at = NULL, gsc_fine_filled_from = NULL, gsc_fine_complete = false, gsc_index_checked_on = NULL,
			       gsc_window_from = NULL, full_sync_requested_at = NOW(), created_at = NOW()
			 WHERE site_id = $1
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.GoogleEmail, conn.GSCProperty, conn.EncryptedTokens, conn.ConnectedByUserID,
		).Scan(&conn.ID, &conn.CreatedAt)
	}
	if err != nil {
		return "", "", fmt.Errorf("connect gsc connection: store (%s): %w", outcome, err)
	}
	return outcome, previousProperty, nil
}

// * CountGSCGrantHolders is how many Search Console connections on OTHER sites — any organization — still hold
// * tokens of the Google account googleEmail. Google keeps one grant per account per OAuth client and a
// * refresh-token revoke revokes that whole grant, so a disconnect may revoke only when this is 0: on 28-09-2026
// * one site's disconnect killed two other sites' connections (PUL-27). The GA4 import's
// * CountDataImportCredentialHolders is the same reference count. An empty account is an error, never 0.
func (c *Client) CountGSCGrantHolders(ctx context.Context, googleEmail, excludeSiteID string) (int, error) {
	if googleEmail == "" {
		return 0, errors.New("count gsc grant holders: an empty account")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var n int
	err := c.getDB().QueryRowContext(ctx, `
		SELECT count(*) FROM gsc_connections
		 WHERE lower(google_email) = lower($1) AND site_id <> $2 AND length(encrypted_tokens) > 0`,
		googleEmail, excludeSiteID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count gsc grant holders: %w", err)
	}
	return n, nil
}

// * DeleteGSCConnection removes a GSC connection and purges all associated data
func (c *Client) DeleteGSCConnection(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete gsc connection begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_data WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc data: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_countries WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc countries: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_devices WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc devices: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_daily WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc daily: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_totals WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc totals: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_rows WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_index_checks WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc index checks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_connections WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete gsc connection: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete gsc connection commit: %w", err)
	}
	return nil
}

// * UpdateGSCConnectionStatus updates the status and error message of a GSC connection.
// * Also records the attempt timestamp. For error status, increments retry_count and records the
// * failure as 'other' (MarkGSCConnectionAuthFailed is the error path for a refused credential).
func (c *Client) UpdateGSCConnectionStatus(ctx context.Context, siteID, status string, errorMsg *string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE gsc_connections
		SET status = $2, error_message = $3, last_attempt_at = NOW(),
			retry_count = CASE WHEN $2 = 'error' THEN retry_count + 1 ELSE retry_count END,
			failure_kind = CASE WHEN $2 = 'error' THEN 'other' ELSE failure_kind END
		WHERE site_id = $1
	`
	_, err := c.getDB().ExecContext(ctx, query, siteID, status, errorMsg)
	if err != nil {
		return fmt.Errorf("update gsc connection status: %w", err)
	}
	return nil
}

// MarkGSCConnectionAuthFailed is UpdateGSCConnectionStatus's error path for a failure Google answered by refusing the
// credentials (the token refresh failed): one retry counted, as for any failure, and failure_kind 'auth', so a stop
// after the last retry is told as access removed in the Google account rather than as Pulse failing to reach Google.
func (c *Client) MarkGSCConnectionAuthFailed(ctx context.Context, siteID, errorMsg string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		UPDATE gsc_connections
		SET status = 'error', error_message = $2, last_attempt_at = NOW(), retry_count = retry_count + 1,
		    failure_kind = 'auth'
		WHERE site_id = $1`, siteID, errorMsg)
	if err != nil {
		return fmt.Errorf("mark gsc connection auth failed: %w", err)
	}
	return nil
}

// * UpdateGSCConnectionTokens updates only the encrypted OAuth tokens
func (c *Client) UpdateGSCConnectionTokens(ctx context.Context, siteID string, encryptedTokens []byte) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE gsc_connections SET encrypted_tokens = $2 WHERE site_id = $1`
	_, err := c.getDB().ExecContext(ctx, query, siteID, encryptedTokens)
	if err != nil {
		return fmt.Errorf("update gsc connection tokens: %w", err)
	}
	return nil
}

// * MarkGSCConnectionsForFullSync sets full_sync_requested_at on all non-error connections for the org,
// * except the demo site's. Returns the list of affected site IDs.
func (c *Client) MarkGSCConnectionsForFullSync(ctx context.Context, orgID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * 🔴 The demo site is never marked and its id is never returned. The caller (triggerGSCFullResync)
	// * hands every returned id to the syncer's TriggerSync, which syncs that site against Google at once,
	// * outside the due lists. The demo site is synthetic: the generator writes its Search Console rows, its
	// * connection holds no real credential and its .example domain resolves nowhere, so that pass would
	// * fail and park the connection in 'error' (design §5b E8,
	// * an internal note).
	query := `
		UPDATE gsc_connections
		SET full_sync_requested_at = NOW()
		WHERE org_id = $1 AND status != 'error'
		  AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = gsc_connections.site_id AND s.is_demo)
		RETURNING site_id
	`
	rows, err := c.getDB().QueryContext(ctx, query, orgID)
	if err != nil {
		return nil, fmt.Errorf("mark gsc connections for full sync: %w", err)
	}
	defer rows.Close()

	var siteIDs []string
	for rows.Next() {
		var siteID string
		if err := rows.Scan(&siteID); err != nil {
			return nil, fmt.Errorf("mark gsc connections for full sync scan: %w", err)
		}
		siteIDs = append(siteIDs, siteID)
	}
	return siteIDs, rows.Err()
}

// SetGSCWindowFrom records the first day of the window a complete full sync fetched (migration 297): a later pass syncs
// in full again only when the plan's window reaches further back than this day.
func (c *Client) SetGSCWindowFrom(ctx context.Context, siteID string, from time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `UPDATE gsc_connections SET gsc_window_from = $2::date WHERE site_id = $1`,
		siteID, from.UTC().Format("2006-01-02")); err != nil {
		return fmt.Errorf("set gsc window from: %w", err)
	}
	return nil
}

// * UpdateGSCConnectionSynced marks a connection as successfully synced and resets retry state.
// * When clearFullSyncBefore is non-nil, it clears full_sync_requested_at only if it matches
// * that exact timestamp (prevents race conditions with concurrent plan upgrades).
func (c *Client) UpdateGSCConnectionSynced(ctx context.Context, siteID string, clearFullSyncBefore *time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE gsc_connections
		SET last_synced_at = NOW(), last_attempt_at = NOW(), status = 'active',
			error_message = NULL, retry_count = 0, failure_kind = NULL,
			-- When clearFullSyncBefore is nil, the driver sends SQL NULL for $2.
			-- In SQL, "full_sync_requested_at = NULL" evaluates to NULL (not TRUE),
			-- so the CASE falls through to ELSE, leaving the column unchanged.
			-- This is intentional — only clear the timestamp when it matches exactly.
			full_sync_requested_at = CASE
				WHEN full_sync_requested_at = $2 THEN NULL
				ELSE full_sync_requested_at
			END
		WHERE site_id = $1
	`
	_, err := c.getDB().ExecContext(ctx, query, siteID, clearFullSyncBefore)
	if err != nil {
		return fmt.Errorf("update gsc connection synced: %w", err)
	}
	return nil
}

// * ListGSCConnectionsDueSync returns connections that need syncing.
// * Includes healthy connections due for regular sync AND error connections
// * eligible for retry (retry_count < 5, with exponential backoff: 1h, 2h, 4h, 8h, 16h).
// * Never-synced connections in error state get a shorter 10-minute retry window.
func (c *Client) ListGSCConnectionsDueSync(ctx context.Context) ([]*GSCConnection, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * 🔴 The demo site's connection is never due. The demo site is synthetic: the generator writes its
	// * Search Console rows, its connection holds no real credential and its .example domain resolves
	// * nowhere, so a real pass would fail, park the connection in 'error' (a public "Sync failed" line)
	// * and raise an ops alert (design §5b E8, an internal note).
	// * ⚠️ The WHERE is four top-level OR arms, so the whole condition is parenthesised before the fence
	// * is ANDed: appended bare, AND binds to the LAST arm only and the demo site leaks through the other
	// * three. NOT EXISTS rather than a JOIN: the selected column list is unqualified and a JOIN would make
	// * it ambiguous.
	query := `
		SELECT ` + gscConnectionColumns + `
		FROM gsc_connections
		WHERE (
			-- Healthy connections due for regular sync
			(status NOT IN ('error')
			 AND (last_synced_at IS NULL OR last_synced_at < NOW() - INTERVAL '24 hours'))
			OR
			-- Error connections eligible for retry with exponential backoff
			(status = 'error'
			 AND retry_count < 5
			 AND (
				-- Never-synced: retry after 10 minutes
				(last_synced_at IS NULL AND last_attempt_at < NOW() - INTERVAL '10 minutes')
				OR
				-- Previously synced: exponential backoff (1h * 2^(retry_count-1))
				(last_synced_at IS NOT NULL AND last_attempt_at < NOW() - (INTERVAL '1 hour' * POWER(2, LEAST(retry_count - 1, 4))))
			 ))
			OR
			-- Force full sync requested (a plan upgrade, a reset, or an operator setting it by hand). A connection in
			-- error gets ONE attempt per request: when the request is newer than its last attempt. After that, the arm
			-- above retries it with its cap and backoff, and that retry is the full sync, since the request stays on
			-- the row until a sync succeeds. Until 03-12-2026 this arm retried an error connection every round with
			-- neither, its retry count climbing past the cap and its failure alert firing each time (S-B8).
			(full_sync_requested_at IS NOT NULL AND status != 'syncing'
			 AND (status != 'error' OR last_attempt_at IS NULL OR full_sync_requested_at > last_attempt_at))
			OR
			-- The finer tables (migration 294) do not reach back to the start of the plan's window yet (migration 296):
			-- due at every pass, at most once in 30 minutes, until they do. Each pass fills as many older months as it
			-- has time for (gsc.fineBackfillBudget), so a first fill of every connection at once spreads over a few
			-- passes instead of one a day. 30 minutes, not more: a deploy's first pass (2 minutes after the pods start)
			-- must find the connections the pass before it tried, or they wait for the next 6-hour tick.
			(status NOT IN ('error', 'syncing') AND NOT gsc_fine_complete
			 AND (last_attempt_at IS NULL OR last_attempt_at < NOW() - INTERVAL '30 minutes'))
		)
		AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = gsc_connections.site_id AND s.is_demo)
		ORDER BY last_synced_at ASC NULLS FIRST
	`
	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list gsc connections due sync: %w", err)
	}
	defer rows.Close()

	var connections []*GSCConnection
	for rows.Next() {
		conn, scanErr := scanGSCConnection(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("list gsc connections due sync scan: %w", scanErr)
		}
		connections = append(connections, conn)
	}
	return connections, rows.Err()
}

// * ListGSCConnectionsInError returns all connections in error state with retry_count < MaxRetries.
// * Used on startup to force-retry errors regardless of backoff timers.
func (c *Client) ListGSCConnectionsInError(ctx context.Context) ([]*GSCConnection, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * 🔴 The demo site's connection is never listed: this startup pass force-retries every connection in
	// * error regardless of backoff, and the demo site is synthetic (the generator writes its Search
	// * Console rows, its .example domain resolves nowhere), so a retry against Google could only fail
	// * again (design §5b E8, an internal note).
	query := `
		SELECT ` + gscConnectionColumns + `
		FROM gsc_connections
		WHERE status = 'error' AND retry_count < 5
		  AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = gsc_connections.site_id AND s.is_demo)
		ORDER BY last_attempt_at ASC
	`
	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list gsc connections in error: %w", err)
	}
	defer rows.Close()

	var connections []*GSCConnection
	for rows.Next() {
		conn, scanErr := scanGSCConnection(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("list gsc connections in error scan: %w", scanErr)
		}
		connections = append(connections, conn)
	}
	return connections, rows.Err()
}

// * UpsertGSCData inserts or updates a GSC data row
func (c *Client) UpsertGSCData(ctx context.Context, siteID string, date time.Time, query string, page string, impressions, clicks int, ctr, position float64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	stmt := `
		INSERT INTO gsc_data (site_id, date, query, page, impressions, clicks, ctr, position)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (site_id, date, query, page)
		DO UPDATE SET impressions = $5, clicks = $6, ctr = $7, position = $8
	`
	_, err := c.getDB().ExecContext(ctx, stmt, siteID, date, query, page, impressions, clicks, ctr, position)
	if err != nil {
		return fmt.Errorf("upsert gsc data: %w", err)
	}
	return nil
}

// * GetGSCTopQueries returns top queries aggregated by clicks with pagination
func (c *Client) GetGSCTopQueries(ctx context.Context, siteID string, startDate, endDate time.Time, limit, offset int) ([]GSCDataRow, int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * Count distinct queries first
	var total int
	countQuery := `
		SELECT COUNT(DISTINCT query)
		FROM gsc_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3
	`
	if err := c.getDB().QueryRowContext(ctx, countQuery, siteID, startDate, endDate).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("get gsc top queries count: %w", err)
	}

	dataQuery := `
		SELECT query, '' AS page,
			SUM(impressions)::int AS impressions,
			SUM(clicks)::int AS clicks,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END AS ctr,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
		FROM gsc_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		GROUP BY query
		ORDER BY clicks DESC, impressions DESC, query ASC
		LIMIT $4 OFFSET $5
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, startDate, endDate, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("get gsc top queries: %w", err)
	}
	defer rows.Close()

	var results []GSCDataRow
	for rows.Next() {
		var r GSCDataRow
		if err := rows.Scan(&r.Query, &r.Page, &r.Impressions, &r.Clicks, &r.CTR, &r.Position); err != nil {
			return nil, 0, fmt.Errorf("get gsc top queries scan: %w", err)
		}
		results = append(results, r)
	}
	return results, total, rows.Err()
}

// * GetGSCTopPages returns top pages aggregated by clicks with pagination
func (c *Client) GetGSCTopPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit, offset int) ([]GSCDataRow, int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * Count distinct pages first
	var total int
	countQuery := `
		SELECT COUNT(DISTINCT page)
		FROM gsc_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3
	`
	if err := c.getDB().QueryRowContext(ctx, countQuery, siteID, startDate, endDate).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("get gsc top pages count: %w", err)
	}

	dataQuery := `
		SELECT '' AS query, page,
			SUM(impressions)::int AS impressions,
			SUM(clicks)::int AS clicks,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END AS ctr,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
		FROM gsc_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		GROUP BY page
		ORDER BY clicks DESC, impressions DESC, page ASC
		LIMIT $4 OFFSET $5
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, startDate, endDate, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("get gsc top pages: %w", err)
	}
	defer rows.Close()

	var results []GSCDataRow
	for rows.Next() {
		var r GSCDataRow
		if err := rows.Scan(&r.Query, &r.Page, &r.Impressions, &r.Clicks, &r.CTR, &r.Position); err != nil {
			return nil, 0, fmt.Errorf("get gsc top pages scan: %w", err)
		}
		results = append(results, r)
	}
	return results, total, rows.Err()
}

// * GetGSCQueryPages returns pages that rank for a specific query
func (c *Client) GetGSCQueryPages(ctx context.Context, siteID, queryFilter string, startDate, endDate time.Time) ([]GSCDataRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	dataQuery := `
		SELECT query, page,
			SUM(impressions)::int AS impressions,
			SUM(clicks)::int AS clicks,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END AS ctr,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
		FROM gsc_data
		WHERE site_id = $1 AND query = $2 AND date >= $3 AND date <= $4
		GROUP BY query, page
		ORDER BY clicks DESC, impressions DESC, page ASC
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, queryFilter, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get gsc query pages: %w", err)
	}
	defer rows.Close()

	var results []GSCDataRow
	for rows.Next() {
		var r GSCDataRow
		if err := rows.Scan(&r.Query, &r.Page, &r.Impressions, &r.Clicks, &r.CTR, &r.Position); err != nil {
			return nil, fmt.Errorf("get gsc query pages scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// * GetGSCPageQueries returns queries driving traffic to a specific page
func (c *Client) GetGSCPageQueries(ctx context.Context, siteID, page string, startDate, endDate time.Time) ([]GSCDataRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	dataQuery := `
		SELECT query, page,
			SUM(impressions)::int AS impressions,
			SUM(clicks)::int AS clicks,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END AS ctr,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
		FROM gsc_data
		WHERE site_id = $1 AND page = $2 AND date >= $3 AND date <= $4
		GROUP BY query, page
		ORDER BY clicks DESC, impressions DESC, query ASC
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, page, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get gsc page queries: %w", err)
	}
	defer rows.Close()

	var results []GSCDataRow
	for rows.Next() {
		var r GSCDataRow
		if err := rows.Scan(&r.Query, &r.Page, &r.Impressions, &r.Clicks, &r.CTR, &r.Position); err != nil {
			return nil, fmt.Errorf("get gsc page queries scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// * gscDailySourceReady reports whether gsc_daily is the authoritative source
// * for this site: true once a daily backfill pass has COMPLETED (watermark on
// * the connection). Row presence is deliberately not the test — a partial
// * backfill must never shadow the complete legacy aggregation, and a property
// * with genuinely no history must not fall back to it.
func (c *Client) gscDailySourceReady(ctx context.Context, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var ready bool
	err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM gsc_connections WHERE site_id = $1 AND gsc_daily_backfilled_at IS NOT NULL)`,
		siteID,
	).Scan(&ready)
	if err != nil {
		return false, fmt.Errorf("gsc daily source ready: %w", err)
	}
	return ready, nil
}

// * LastReportedSearchDay is the last day an engine has reported for a site, at UTC midnight like every Search range:
// * Google's in the table the Search page's figures read (gsc_daily once its backfill is stamped, else gsc_data), Bing's
// * in bing_daily. ok is false when nothing is stored. Google reports about two days late, so a range that ends today
// * holds days with no rows yet, while the period before it is complete (03-12-2026, S-F9 in
// * an internal note): the overview compares only the reported days.
func (c *Client) LastReportedSearchDay(ctx context.Context, siteID string, surface Surface) (time.Time, bool, error) {
	table := ""
	switch surface {
	case SurfaceSearch:
		ready, err := c.gscDailySourceReady(ctx, siteID)
		if err != nil {
			return time.Time{}, false, err
		}
		table = "gsc_data"
		if ready {
			table = "gsc_daily"
		}
	case SurfaceSearchBing:
		table = "bing_daily"
	default:
		return time.Time{}, false, fmt.Errorf("last reported search day: %q is not a search surface", surface)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var last sql.NullString
	// The table name is one of three constants above, never a request value.
	if err := c.getDB().QueryRowContext(ctx, `SELECT to_char(max(date), 'YYYY-MM-DD') FROM `+table+` WHERE site_id = $1`, siteID).Scan(&last); err != nil {
		return time.Time{}, false, fmt.Errorf("last reported search day: %w", err)
	}
	if !last.Valid {
		return time.Time{}, false, nil
	}
	day, err := time.Parse("2006-01-02", last.String)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("last reported search day: %w", err)
	}
	return day, true, nil
}

// * SetGSCDailyBackfilled stamps the daily-backfill watermark for a site.
// * Callers must only invoke it after a pass with zero errors — the syncer
// * gates on this, and the read paths trust it as proof of coverage.
// *
// * servedFullSyncAt is the full_sync_requested_at value the sync run read with
// * the connection (nil when none was pending): the request that run serves.
// * The stamp lands only while that is STILL the value on the row, and it
// * reports whether it landed.
// *
// * 🔴 Why: a sync run is a series of autocommitted upserts with no
// * coordination with a site reset (PULSE-324). A Search Console reset deletes
// * gsc_daily, clears this watermark and sets full_sync_requested_at. A first
// * backfill already in flight would otherwise stamp the watermark AFTER the
// * reset cleared it, over a gsc_daily holding only the rows written after the
// * delete — and gscDailySourceReady would serve that as complete. When the
// * request on the row is no longer the one the run read, a reset or a plan
// * upgrade landed after the read; the stamp waits, the pending request keeps
// * the connection due, and the next pass (watermark still NULL) re-runs the
// * whole backfill and stamps it.
// *
// * ⚠️ Equality, not "requested no later than the run started". The reset
// * writes NOW(), which is its transaction's START: a reset that began before
// * the run read the connection but committed after it carries an EARLIER
// * timestamp than the run, while its delete happened in the middle of the
// * run. Only the value the run read tells the two apart, which is the same
// * compare-and-clear UpdateGSCConnectionSynced uses on this column. If a
// * concurrent pass serving the same request cleared it first, the stamp also
// * waits; that pass stamped the watermark itself if its own backfill was clean.
func (c *Client) SetGSCDailyBackfilled(ctx context.Context, siteID string, servedFullSyncAt *time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		UPDATE gsc_connections SET gsc_daily_backfilled_at = NOW()
		 WHERE site_id = $1
		   AND full_sync_requested_at IS NOT DISTINCT FROM $2`,
		siteID, servedFullSyncAt,
	)
	if err != nil {
		return false, fmt.Errorf("set gsc daily backfilled: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set gsc daily backfilled: rows affected: %w", err)
	}
	return n > 0, nil
}

// * GetGSCOverview returns aggregated totals for current and previous period.
// * Once the site's daily backfill has completed, gsc_daily is the source
// * (full totals including anonymized queries, impression-weighted position);
// * until then, the query-dimensioned legacy aggregation. One gate for both
// * this and GetGSCDailyTotals, so the KPI band and the chart can never read
// * different tables for the same period.
func (c *Client) GetGSCOverview(ctx context.Context, siteID string, startDate, endDate, prevStartDate, prevEndDate time.Time) (*GSCOverview, error) {
	ready, err := c.gscDailySourceReady(ctx, siteID)
	if err != nil {
		return nil, err
	}
	if ready {
		return c.getGSCOverviewFromDaily(ctx, siteID, startDate, endDate, prevStartDate, prevEndDate)
	}
	return c.getGSCOverviewLegacy(ctx, siteID, startDate, endDate, prevStartDate, prevEndDate)
}

// * getGSCOverviewFromDaily aggregates gsc_daily rows. Position is weighted by
// * impressions (matching how Google itself averages position across days).
func (c *Client) getGSCOverviewFromDaily(ctx context.Context, siteID string, startDate, endDate, prevStartDate, prevEndDate time.Time) (*GSCOverview, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN clicks END), 0)::int AS total_clicks,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END), 0)::int AS total_impressions,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END), 0) > 0
				THEN SUM(CASE WHEN date >= $2 AND date <= $3 THEN clicks END)::float /
					 SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END)::float
				ELSE 0 END AS avg_ctr,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END), 0) > 0
				THEN SUM(CASE WHEN date >= $2 AND date <= $3 THEN position * impressions END) /
					 SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END)::float
				ELSE COALESCE(AVG(CASE WHEN date >= $2 AND date <= $3 THEN position END), 0) END AS avg_position,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN clicks END), 0)::int AS prev_clicks,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END), 0)::int AS prev_impressions,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END), 0) > 0
				THEN SUM(CASE WHEN date >= $4 AND date <= $5 THEN clicks END)::float /
					 SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END)::float
				ELSE 0 END AS prev_avg_ctr,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END), 0) > 0
				THEN SUM(CASE WHEN date >= $4 AND date <= $5 THEN position * impressions END) /
					 SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END)::float
				ELSE COALESCE(AVG(CASE WHEN date >= $4 AND date <= $5 THEN position END), 0) END AS prev_avg_position
		FROM gsc_daily
		WHERE site_id = $1 AND date >= $4 AND date <= $3
	`
	var o GSCOverview
	err := c.getDB().QueryRowContext(ctx, query, siteID, startDate, endDate, prevStartDate, prevEndDate).Scan(
		&o.TotalClicks, &o.TotalImpressions, &o.AvgCTR, &o.AvgPosition,
		&o.PrevClicks, &o.PrevImpressions, &o.PrevAvgCTR, &o.PrevAvgPosition,
	)
	if err != nil {
		return nil, fmt.Errorf("get gsc overview from daily: %w", err)
	}
	return &o, nil
}

// * getGSCOverviewLegacy aggregates the query-dimensioned gsc_data table.
func (c *Client) getGSCOverviewLegacy(ctx context.Context, siteID string, startDate, endDate, prevStartDate, prevEndDate time.Time) (*GSCOverview, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN clicks END), 0)::int AS total_clicks,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END), 0)::int AS total_impressions,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END), 0) > 0
				THEN SUM(CASE WHEN date >= $2 AND date <= $3 THEN clicks END)::float /
					 SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END)::float
				ELSE 0 END AS avg_ctr,
			COALESCE(SUM(CASE WHEN date >= $2 AND date <= $3 THEN position * impressions END) /
				 NULLIF(SUM(CASE WHEN date >= $2 AND date <= $3 THEN impressions END), 0),
				 AVG(CASE WHEN date >= $2 AND date <= $3 THEN position END), 0) AS avg_position,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN clicks END), 0)::int AS prev_clicks,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END), 0)::int AS prev_impressions,
			CASE WHEN COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END), 0) > 0
				THEN SUM(CASE WHEN date >= $4 AND date <= $5 THEN clicks END)::float /
					 SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END)::float
				ELSE 0 END AS prev_avg_ctr,
			COALESCE(SUM(CASE WHEN date >= $4 AND date <= $5 THEN position * impressions END) /
				 NULLIF(SUM(CASE WHEN date >= $4 AND date <= $5 THEN impressions END), 0),
				 AVG(CASE WHEN date >= $4 AND date <= $5 THEN position END), 0) AS prev_avg_position
		FROM gsc_data
		WHERE site_id = $1 AND date >= $4 AND date <= $3
	`
	var o GSCOverview
	err := c.getDB().QueryRowContext(ctx, query, siteID, startDate, endDate, prevStartDate, prevEndDate).Scan(
		&o.TotalClicks, &o.TotalImpressions, &o.AvgCTR, &o.AvgPosition,
		&o.PrevClicks, &o.PrevImpressions, &o.PrevAvgCTR, &o.PrevAvgPosition,
	)
	if err != nil {
		return nil, fmt.Errorf("get gsc overview: %w", err)
	}
	return &o, nil
}

// * GSCDailyTotal represents a single day's site-level totals. Position is a
// * pointer because it only exists in gsc_daily rows — legacy-fallback rows
// * (aggregated from query-dimensioned data) cannot know it and serialize null,
// * which clients must treat as "no position series", never as 0.
type GSCDailyTotal struct {
	Date        string   `json:"date"`
	Clicks      int      `json:"clicks"`
	Impressions int      `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position"`
}

// * GSCNewQueries holds queries that appeared in the current period but not the previous one
type GSCNewQueries struct {
	Count   int      `json:"count"`
	Queries []string `json:"queries"`
}

// * GetGSCDailyTotals returns the per-day series for the given date range.
// * Same source gate as GetGSCOverview: once the site's daily backfill has
// * completed, gsc_daily is authoritative (full totals + daily position, and
// * an empty range is a true zero); until then, the legacy aggregation of the
// * query-dimensioned gsc_data table (undercounted, position unknown).
func (c *Client) GetGSCDailyTotals(ctx context.Context, siteID string, startDate, endDate time.Time) ([]GSCDailyTotal, error) {
	ready, err := c.gscDailySourceReady(ctx, siteID)
	if err != nil {
		return nil, err
	}
	if !ready {
		return c.getGSCDailyTotalsLegacy(ctx, siteID, startDate, endDate)
	}

	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT date::text, clicks, impressions, ctr, position
		FROM gsc_daily
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		ORDER BY date ASC
	`, siteID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get gsc daily totals: %w", err)
	}
	defer rows.Close()

	results := []GSCDailyTotal{}
	for rows.Next() {
		var r GSCDailyTotal
		var position float64
		if err := rows.Scan(&r.Date, &r.Clicks, &r.Impressions, &r.CTR, &position); err != nil {
			return nil, err
		}
		r.Position = &position
		results = append(results, r)
	}
	return results, rows.Err()
}

// * getGSCDailyTotalsLegacy aggregates gsc_data per day. Position stays nil:
// * an unweighted average over surviving query rows is not the metric Google
// * reports, so we withhold it rather than plot a wrong series.
func (c *Client) getGSCDailyTotalsLegacy(ctx context.Context, siteID string, startDate, endDate time.Time) ([]GSCDailyTotal, error) {
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT date::text, COALESCE(SUM(clicks), 0)::int, COALESCE(SUM(impressions), 0)::int,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END
		FROM gsc_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		GROUP BY date
		ORDER BY date ASC
	`, siteID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get gsc daily totals legacy: %w", err)
	}
	defer rows.Close()

	results := []GSCDailyTotal{}
	for rows.Next() {
		var r GSCDailyTotal
		if err := rows.Scan(&r.Date, &r.Clicks, &r.Impressions, &r.CTR); err != nil {
			return nil, err
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// * UpsertGSCDaily inserts or updates a site-level daily totals row
func (c *Client) UpsertGSCDaily(ctx context.Context, siteID string, date time.Time, clicks, impressions int, ctr, position float64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	stmt := `
		INSERT INTO gsc_daily (site_id, date, clicks, impressions, ctr, position)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (site_id, date)
		DO UPDATE SET clicks = $3, impressions = $4, ctr = $5, position = $6
	`
	_, err := c.getDB().ExecContext(ctx, stmt, siteID, date, clicks, impressions, ctr, position)
	if err != nil {
		return fmt.Errorf("upsert gsc daily: %w", err)
	}
	return nil
}

// * GetGSCNewQueries returns queries that appear in the current period but not in the previous period
func (c *Client) GetGSCNewQueries(ctx context.Context, siteID string, currentStart, currentEnd, prevStart, prevEnd time.Time) (*GSCNewQueries, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * Count is computed over the full set; the query list stays capped at 100
	// * as a display sample. Deriving the count from the capped list silently
	// * pinned it at 100.
	rows, err := c.getDB().QueryContext(ctx, `
		WITH new_queries AS (
			SELECT query, SUM(impressions) AS impressions
			FROM gsc_data
			WHERE site_id = $1 AND date >= $2 AND date <= $3
			  AND query NOT IN (
			    SELECT DISTINCT query FROM gsc_data
			    WHERE site_id = $1 AND date >= $4 AND date <= $5
			  )
			GROUP BY query
		)
		SELECT (SELECT COUNT(*) FROM new_queries)::int, query
		FROM new_queries
		ORDER BY impressions DESC, query ASC
		LIMIT 100
	`, siteID, currentStart, currentEnd, prevStart, prevEnd)
	if err != nil {
		return nil, fmt.Errorf("get gsc new queries: %w", err)
	}
	defer rows.Close()

	var count int
	// * Initialized non-nil so an empty result serializes as [] rather than
	// * null — sibling list endpoints already guarantee this shape.
	queries := []string{}
	for rows.Next() {
		var q string
		if err := rows.Scan(&count, &q); err != nil {
			return nil, err
		}
		queries = append(queries, q)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &GSCNewQueries{Count: count, Queries: queries}, nil
}

// * UpsertGSCCountry inserts or updates a GSC country data row
func (c *Client) UpsertGSCCountry(ctx context.Context, siteID string, date time.Time, country string, clicks, impressions int, ctr, position float64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	stmt := `
		INSERT INTO gsc_countries (site_id, date, country, clicks, impressions, ctr, position)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (site_id, date, country)
		DO UPDATE SET clicks = $4, impressions = $5, ctr = $6, position = $7
	`
	_, err := c.getDB().ExecContext(ctx, stmt, siteID, date, country, clicks, impressions, ctr, position)
	if err != nil {
		return fmt.Errorf("upsert gsc country: %w", err)
	}
	return nil
}

// * UpsertGSCDevice inserts or updates a GSC device data row
func (c *Client) UpsertGSCDevice(ctx context.Context, siteID string, date time.Time, device string, clicks, impressions int, ctr, position float64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	stmt := `
		INSERT INTO gsc_devices (site_id, date, device, clicks, impressions, ctr, position)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (site_id, date, device)
		DO UPDATE SET clicks = $4, impressions = $5, ctr = $6, position = $7
	`
	_, err := c.getDB().ExecContext(ctx, stmt, siteID, date, device, clicks, impressions, ctr, position)
	if err != nil {
		return fmt.Errorf("upsert gsc device: %w", err)
	}
	return nil
}

// * GetGSCTopCountries returns top countries aggregated by clicks with pagination
func (c *Client) GetGSCTopCountries(ctx context.Context, siteID string, startDate, endDate time.Time, limit, offset int) ([]GSCCountryRow, int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * Count distinct countries first
	var total int
	countQuery := `
		SELECT COUNT(DISTINCT country)
		FROM gsc_countries
		WHERE site_id = $1 AND date >= $2 AND date <= $3
	`
	if err := c.getDB().QueryRowContext(ctx, countQuery, siteID, startDate, endDate).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("get gsc top countries count: %w", err)
	}

	dataQuery := `
		SELECT country,
			SUM(clicks)::int AS clicks,
			SUM(impressions)::int AS impressions,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END AS ctr,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
		FROM gsc_countries
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		GROUP BY country
		ORDER BY clicks DESC, impressions DESC, country ASC
		LIMIT $4 OFFSET $5
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, startDate, endDate, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("get gsc top countries: %w", err)
	}
	defer rows.Close()

	var results []GSCCountryRow
	for rows.Next() {
		var r GSCCountryRow
		if err := rows.Scan(&r.Country, &r.Clicks, &r.Impressions, &r.CTR, &r.Position); err != nil {
			return nil, 0, fmt.Errorf("get gsc top countries scan: %w", err)
		}
		results = append(results, r)
	}
	return results, total, rows.Err()
}

// * GetGSCTopDevices returns top devices aggregated by clicks
func (c *Client) GetGSCTopDevices(ctx context.Context, siteID string, startDate, endDate time.Time) ([]GSCDeviceRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	dataQuery := `
		SELECT device,
			SUM(clicks)::int AS clicks,
			SUM(impressions)::int AS impressions,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END AS ctr,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
		FROM gsc_devices
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		GROUP BY device
		ORDER BY clicks DESC, impressions DESC, device ASC
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get gsc top devices: %w", err)
	}
	defer rows.Close()

	var results []GSCDeviceRow
	for rows.Next() {
		var r GSCDeviceRow
		if err := rows.Scan(&r.Device, &r.Clicks, &r.Impressions, &r.CTR, &r.Position); err != nil {
			return nil, fmt.Errorf("get gsc top devices scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// * GSCQueryTrendPoint represents a single day's aggregated metrics for a specific query
type GSCQueryTrendPoint struct {
	Date        string  `json:"date"`
	Position    float64 `json:"position"`
	Clicks      int     `json:"clicks"`
	Impressions int     `json:"impressions"`
	CTR         float64 `json:"ctr"`
}

// * GetGSCQueryTrend returns daily aggregated metrics for a specific query over a date range
func (c *Client) GetGSCQueryTrend(ctx context.Context, siteID, query string, startDate, endDate time.Time) ([]*GSCQueryTrendPoint, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	q := `
		SELECT date::text,
			CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS avg_position,
			COALESCE(SUM(clicks), 0)::int as clicks,
			COALESCE(SUM(impressions), 0)::int as impressions,
			CASE WHEN SUM(impressions) > 0 THEN SUM(clicks)::float / SUM(impressions)::float ELSE 0 END as ctr
		FROM gsc_data
		WHERE site_id = $1 AND query = $2 AND date >= $3 AND date <= $4
		GROUP BY date ORDER BY date ASC
	`

	rows, err := c.getDB().QueryContext(ctx, q, siteID, query, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get gsc query trend: %w", err)
	}
	defer rows.Close()

	var results []*GSCQueryTrendPoint
	for rows.Next() {
		var r GSCQueryTrendPoint
		if err := rows.Scan(&r.Date, &r.Position, &r.Clicks, &r.Impressions, &r.CTR); err != nil {
			return nil, fmt.Errorf("scan gsc query trend: %w", err)
		}
		results = append(results, &r)
	}
	return results, rows.Err()
}

// * GetGSCOpportunities returns a page of the searches just off the first page (weighted position 4 to 20, at least 10
// * impressions), the most to gain first: each one's Could gain is measured against the click rate this site gets in
// * the top three places in the same range. Without that rate (too few impressions there) they come by impressions.
func (c *Client) GetGSCOpportunities(ctx context.Context, siteID string, startDate, endDate time.Time, limit, offset int) (GSCOpportunities, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * The site's own click rate in the top three places: the rows (a search, a page, a day) at a position under 3.5.
	var topClicks, topImpressions int64
	rateQuery := `
		SELECT COALESCE(SUM(clicks), 0)::bigint, COALESCE(SUM(impressions), 0)::bigint
		FROM gsc_data
		WHERE site_id = $1 AND date >= $2 AND date <= $3 AND position < 3.5
	`
	if err := c.getDB().QueryRowContext(ctx, rateQuery, siteID, startDate, endDate).Scan(&topClicks, &topImpressions); err != nil {
		return GSCOpportunities{}, fmt.Errorf("get gsc top click rate: %w", err)
	}
	var rate *float64
	if topImpressions >= minTopRateImpressions {
		r := float64(topClicks) / float64(topImpressions)
		rate = &r
	}

	// * Count qualifying queries first
	var total int
	countQuery := `
		SELECT COUNT(*) FROM (
			SELECT query
			FROM gsc_data
			WHERE site_id = $1 AND date >= $2 AND date <= $3
			GROUP BY query
			HAVING (CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END) BETWEEN 4 AND 20 AND SUM(impressions) >= 10
		) sub
	`
	if err := c.getDB().QueryRowContext(ctx, countQuery, siteID, startDate, endDate).Scan(&total); err != nil {
		return GSCOpportunities{}, fmt.Errorf("get gsc opportunities count: %w", err)
	}

	// * Could gain is computed here, in the statement that orders by it, so the order and the figure cannot disagree
	// * (Go's rounding and Postgres's differ at .5). A NULL rate leaves it NULL and the order falls to impressions.
	dataQuery := `
		SELECT query, clicks, impressions, position,
			CASE WHEN $4::float8 IS NULL THEN NULL
				ELSE GREATEST(0, ROUND(impressions * $4::float8)::int - clicks) END AS could_gain
		FROM (
			SELECT query,
				SUM(clicks)::int AS clicks,
				SUM(impressions)::int AS impressions,
				CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END AS position
			FROM gsc_data
			WHERE site_id = $1 AND date >= $2 AND date <= $3
			GROUP BY query
			HAVING (CASE WHEN SUM(impressions) > 0 THEN SUM(position * impressions) / SUM(impressions)::float ELSE AVG(position) END) BETWEEN 4 AND 20 AND SUM(impressions) >= 10
		) q
		ORDER BY could_gain DESC NULLS LAST, impressions DESC, query ASC
		LIMIT $5 OFFSET $6
	`
	rows, err := c.getDB().QueryContext(ctx, dataQuery, siteID, startDate, endDate, rate, limit, offset)
	if err != nil {
		return GSCOpportunities{}, fmt.Errorf("get gsc opportunities: %w", err)
	}
	defer rows.Close()

	out := GSCOpportunities{Total: total, TopClickRate: rate}
	for rows.Next() {
		var r GSCOpportunityRow
		var gain sql.NullInt64
		if err := rows.Scan(&r.Query, &r.Clicks, &r.Impressions, &r.Position, &gain); err != nil {
			return GSCOpportunities{}, fmt.Errorf("get gsc opportunities scan: %w", err)
		}
		if gain.Valid {
			g := int(gain.Int64)
			r.CouldGain = &g
		}
		r.PotentialClicks = int(float64(r.Impressions) * 0.085)
		out.Rows = append(out.Rows, r)
	}
	return out, rows.Err()
}

// * ---------------------------------------------------------------------------
// * The demo site's Search Console writers (PUL-34 PR 3b, plan §4). The demo has no Google account behind it: its
// * rows are written by the generator, so its connection is written once, in its final state, with no credential.
// * ---------------------------------------------------------------------------

// * syncedConnectionNamespace is the UUIDv5 namespace of the ids of the demo's three connection rows. It never changes.
var syncedConnectionNamespace = uuid.MustParse("80a0ac03-bd77-41ac-80d8-957a56c050ec")

// * syncedConnectionID is the id of a provider's connection for a site: one per (provider, site), so a repeat is the
// * same row.
func syncedConnectionID(provider, siteID string) string {
	return uuid.NewSHA1(syncedConnectionNamespace, []byte(provider+"|"+siteID)).String()
}

// * requireDemoSite fails unless siteID is a live demo site. The *Synced connection writers call it: a connection
// * with an EMPTY credential on an ordinary site would be picked up by its syncer, which sets status 'syncing', fails
// * to decrypt nothing, parks the row in 'error' and raises an ops alert (census pg-surfaces T21).
func (c *Client) requireDemoSite(ctx context.Context, siteID string) error {
	if _, err := uuid.Parse(siteID); err != nil {
		return fmt.Errorf("site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var isDemo bool
	err := c.getDB().QueryRowContext(ctx, `SELECT is_demo FROM sites WHERE id = $1 AND deleted_at IS NULL`, siteID).Scan(&isDemo)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("no site %s", siteID)
	}
	if err != nil {
		return fmt.Errorf("read site %s: %w", siteID, err)
	}
	if !isDemo {
		return fmt.Errorf("site %s is not the demo site", siteID)
	}
	return nil
}

// * checkSyncedConnection validates what the three *Synced writers share: an organization, and instants that are given,
// * ordered and not in the future (a connection cannot have been synced after the present).
func checkSyncedConnection(provider, orgID string, createdAt, syncedAt time.Time) error {
	if _, err := uuid.Parse(orgID); err != nil {
		return fmt.Errorf("create %s connection synced: organization id %q is not a uuid", provider, orgID)
	}
	if createdAt.IsZero() || syncedAt.IsZero() {
		return fmt.Errorf("create %s connection synced: created_at and last_synced_at are required", provider)
	}
	if syncedAt.Before(createdAt) {
		return fmt.Errorf("create %s connection synced: last_synced_at is before created_at", provider)
	}
	if syncedAt.After(time.Now()) {
		return fmt.Errorf("create %s connection synced: last_synced_at is in the future", provider)
	}
	return nil
}

// * CreateGSCConnectionSynced inserts the demo site's Search Console connection in ONE statement, in its final state:
// * status 'active', retry_count 0, created_at and last_synced_at (and last_attempt_at) as given, an EMPTY credential
// * and no connected_by_user_id. CreateGSCConnection cannot: it stamps created_at NOW(), leaves last_synced_at NULL
// * (which is "due" for the syncer, and a first pass is a full sync) and fails on a second call (census T7). A repeat
// * for the same site changes nothing (ON CONFLICT DO NOTHING).
// *
// * It refuses a site that is not the demo site, and a Google address that is not on the reserved .example domain
// * (google_email is public on the Search page, and an empty credential is never a grant: CountGSCGrantHolders
// * ignores it). conn.EncryptedTokens, Status, ConnectedByUserID and the instants are not read from conn; conn.ID is
// * set to the deterministic id.
func (c *Client) CreateGSCConnectionSynced(ctx context.Context, conn *GSCConnection, createdAt, syncedAt time.Time) error {
	if conn == nil {
		return errors.New("create gsc connection synced: no connection")
	}
	if err := checkSyncedConnection("gsc", conn.OrgID, createdAt, syncedAt); err != nil {
		return err
	}
	if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(conn.GoogleEmail)), ".example") {
		return fmt.Errorf("create gsc connection synced: google address %q is not on the reserved .example domain", conn.GoogleEmail)
	}
	if err := c.requireDemoSite(ctx, conn.SiteID); err != nil {
		return fmt.Errorf("create gsc connection synced: %w", err)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	conn.ID = syncedConnectionID("gsc", conn.SiteID)
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO gsc_connections (id, site_id, org_id, google_email, gsc_property, encrypted_tokens, status, retry_count,
			last_attempt_at, last_synced_at, created_at, connected_by_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, 'active', 0, $7, $7, $8, NULL)
		ON CONFLICT (site_id) DO NOTHING
	`, conn.ID, conn.SiteID, conn.OrgID, conn.GoogleEmail, conn.GSCProperty, []byte{}, syncedAt, createdAt)
	if err != nil {
		return fmt.Errorf("create gsc connection synced: %w", err)
	}
	return nil
}

// * DeleteSearchRowsBefore trims a site's Search Console rows to a horizon: every row of gsc_data, gsc_countries,
// * gsc_devices and gsc_daily dated before before's calendar date, in one transaction. Nothing purges these tables by
// * row (only whole partitions past the GLOBAL longest retention are dropped), so a generator that keeps running
// * would grow the page's "all time" window forever (census pg-surfaces T9). One literal statement per table: a
// * dynamic table name is what the presence-writers tripwire has to allowlist, and these tables have nothing to do
// * with it.
func (c *Client) DeleteSearchRowsBefore(ctx context.Context, siteID string, before time.Time) error {
	if _, err := uuid.Parse(siteID); err != nil {
		return fmt.Errorf("delete search rows before: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete search rows before: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	day := before.Format("2006-01-02")
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_data WHERE site_id = $1 AND date < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_data: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_countries WHERE site_id = $1 AND date < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_countries: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_devices WHERE site_id = $1 AND date < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_devices: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_daily WHERE site_id = $1 AND date < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_daily: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_totals WHERE site_id = $1 AND date < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_totals: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_rows WHERE site_id = $1 AND date < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_index_checks WHERE site_id = $1 AND day < $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete search rows before: gsc_index_checks: %w", err)
	}
	return tx.Commit()
}

// * ListGSCDailyDates returns the dates ("2006-01-02") of a site's gsc_daily rows from from to to, both inclusive,
// * oldest first. It reads gsc_daily itself, whatever the watermark says: GetGSCDailyTotals reads gsc_data until the
// * watermark is stamped, so it cannot show which daily rows exist. A generator that resumes a backfill writes the
// * days this does not list (census pg-surfaces G14).
func (c *Client) ListGSCDailyDates(ctx context.Context, siteID string, from, to time.Time) ([]string, error) {
	if _, err := uuid.Parse(siteID); err != nil {
		return nil, fmt.Errorf("list gsc daily dates: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT date::text FROM gsc_daily
		WHERE site_id = $1 AND date >= $2::date AND date <= $3::date
		ORDER BY date
	`, siteID, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list gsc daily dates: %w", err)
	}
	defer rows.Close()

	var dates []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, fmt.Errorf("list gsc daily dates: %w", err)
		}
		dates = append(dates, d)
	}
	return dates, rows.Err()
}
