package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// * BingConnection is a Bing Webmaster Tools credential bound to one site.
// *
// * ⚠️ THE API KEY IS PER-ACCOUNT, NOT PER-SITE. Bing issues one key per Webmaster Tools account
// * and it reaches every property in that account — strictly wider than GSC's per-property OAuth
// * scope. The connect UI states that before the paste, and a rejected key surfaces as a
// * reconnect prompt rather than a retry, because the usual cause is the user regenerating it for
// * a different SEO tool.
type BingConnection struct {
	ID string `json:"id"`
	// SiteURL is the exact verified property string, including scheme. NOT derivable from
	// sites.domain: http://, https:// and a www prefix are different properties to Bing, and
	// asking for an unverified one returns an empty list that looks just like "no traffic".
	SiteID          string     `json:"site_id"`
	OrgID           string     `json:"org_id"`
	SiteURL         string     `json:"site_url"`
	EncryptedAPIKey []byte     `json:"-"`
	Status          string     `json:"status"`
	ErrorMessage    *string    `json:"error_message"`
	LastSyncedAt    *time.Time `json:"last_synced_at"`
	CreatedAt       time.Time  `json:"created_at"`
	// RetryCount counts consecutive failed passes (migration 250): at BingMaxRetries only a reconnect helps.
	RetryCount    int        `json:"retry_count"`
	LastAttemptAt *time.Time `json:"last_attempt_at"`
}

// BingMaxRetries is how many consecutive failed passes a connection is retried before only a reconnect helps: the
// Search Console rule (gsc.MaxRetries), on its backoff of 1, 2, 4, 8 and 16 hours.
const BingMaxRetries = 5

// * BingDailyRow is one day of Bing search performance.
// *
// * 🔑 Date is BING'S bucket in BING'S timezone, stored verbatim. It is NOT the site's local day
// * and it must never be joined to gsc_daily on a bare date: Google buckets in its own timezone,
// * so the two can disagree by up to 24 hours while looking like the same column.
// *
// * CTR is derived here rather than stored. GetRankAndTrafficStats does not return it, and a
// * frozen ratio is a value that can silently disagree with its own operands.
type BingDailyRow struct {
	Date        string  `json:"date"`
	Clicks      int     `json:"clicks"`
	Impressions int     `json:"impressions"`
	CTR         float64 `json:"ctr"`
}

// * BingOverview holds period totals plus the previous period, for the same comparison the Search
// * tab already renders for Google.
type BingOverview struct {
	TotalClicks          int     `json:"total_clicks"`
	TotalImpressions     int     `json:"total_impressions"`
	CTR                  float64 `json:"ctr"`
	PrevTotalClicks      int     `json:"prev_total_clicks"`
	PrevTotalImpressions int     `json:"prev_total_impressions"`
	PrevCTR              float64 `json:"prev_ctr"`
	// Through is the last day the figures count (YYYY-MM-DD, Bing's day): the range's end, or the last day Bing has
	// reported when that is earlier. Set by the handler; the period before has the same number of days.
	Through string `json:"through,omitempty"`
}

// * GetBingConnection returns the connection for a site, or nil when none exists.
// *
// * nil-with-nil-error is deliberate and matches the Bunny/GSC readers: "not connected" is an
// * ordinary state of a site, not a failure, and the handler renders a connect card for it.
func (c *Client) GetBingConnection(ctx context.Context, siteID string) (*BingConnection, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var conn BingConnection
	err := c.getDB().QueryRowContext(ctx, `
		SELECT id, site_id, org_id, site_url, encrypted_api_key,
		       status, error_message, last_synced_at, created_at, retry_count, last_attempt_at
		FROM bing_connections WHERE site_id = $1
	`, siteID).Scan(
		&conn.ID, &conn.SiteID, &conn.OrgID, &conn.SiteURL, &conn.EncryptedAPIKey,
		&conn.Status, &conn.ErrorMessage, &conn.LastSyncedAt, &conn.CreatedAt, &conn.RetryCount, &conn.LastAttemptAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get bing connection: %w", err)
	}
	return &conn, nil
}

// * ConnectBingConnection stores the site's Bing Webmaster connection: the first one, or "Connect again" over the one
// * it has (integration_connect.go), the three outcomes Search Console's and bunny.net's connects have. One
// * transaction, which locks the existing row; what it does depends on the property that row names, and it returns
// * that outcome and the property ("" when there was none):
// *
// *   - No connection (ConnectNew): the site's bing_daily rows are deleted first, as the other two connects do
// *     (nothing records which property rows without a connection came from), then the connection is inserted. Its
// *     first pass is due at once, because last_synced_at is NULL.
// *   - The same property (ConnectAgain): the API key and org_id are replaced and the error state is cleared (status
// *     'active', no error_message or failure_kind, retry_count 0), so ListBingConnectionsDueSync lists it again: a
// *     reconnect after a key rotation is the most likely reason anybody comes back to this screen. Every bing_daily
// *     row is kept, and so are last_synced_at, last_attempt_at, first_synced_at and created_at: the "data is in Pulse"
// *     email (site_integration_ready, keyed on created_at, announced from first_synced_at) is not sent a second time.
// *     Bing answers with everything it holds on every call, so the pass the connect triggers fills the days the
// *     connection was stopped; no full-sync request is needed.
// *   - A different property (ConnectSwitched): bing_daily is keyed by site and day, not by property, so the old
// *     property's rows cannot stay beside the new one's: http://, https:// and www are different properties to Bing,
// *     and a day only the old one counted would go on showing on the chart. They are deleted as a Bing reset deletes
// *     them (ResetSiteData), and the connection starts over as a new one: last_synced_at, last_attempt_at and
// *     first_synced_at NULL, created_at now, so its first sync is announced as a new connection's. A pass of the old
// *     property still running when this commits can still write after the delete (rows, and the first sync's stamp),
// *     as a pass can after a reset; the pass the connect triggers then overwrites every day the new property holds.
// *
// * conn.ID, conn.CreatedAt and conn.Status are set from the stored row; conn.Status is not read.
func (c *Client) ConnectBingConnection(ctx context.Context, conn *BingConnection) (ConnectOutcome, string, error) {
	if conn == nil {
		return "", "", errors.New("connect bing connection: no connection")
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return "", "", fmt.Errorf("connect bing connection: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * FOR UPDATE: a second connect for the same site waits here, then reads what this one stored.
	var previousSiteURL string
	err = tx.QueryRowContext(ctx,
		`SELECT site_url FROM bing_connections WHERE site_id = $1 FOR UPDATE`, conn.SiteID,
	).Scan(&previousSiteURL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("connect bing connection: read the existing connection: %w", err)
	}
	outcome := connectOutcome(err == nil, previousSiteURL == conn.SiteURL)

	if outcome != ConnectAgain {
		if _, err := tx.ExecContext(ctx, `DELETE FROM bing_daily WHERE site_id = $1`, conn.SiteID); err != nil {
			return "", "", fmt.Errorf("connect bing connection: delete the site's rows: %w", err)
		}
	}

	switch outcome {
	case ConnectNew:
		err = tx.QueryRowContext(ctx, `
			INSERT INTO bing_connections (site_id, org_id, site_url, encrypted_api_key, status)
			VALUES ($1, $2, $3, $4, 'active')
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.SiteURL, conn.EncryptedAPIKey,
		).Scan(&conn.ID, &conn.CreatedAt)
	case ConnectAgain:
		err = tx.QueryRowContext(ctx, `
			UPDATE bing_connections
			   SET org_id = $2, encrypted_api_key = $3,
			       status = 'active', error_message = NULL, failure_kind = NULL, retry_count = 0
			 WHERE site_id = $1
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.EncryptedAPIKey,
		).Scan(&conn.ID, &conn.CreatedAt)
	case ConnectSwitched:
		err = tx.QueryRowContext(ctx, `
			UPDATE bing_connections
			   SET org_id = $2, site_url = $3, encrypted_api_key = $4,
			       status = 'active', error_message = NULL, failure_kind = NULL, retry_count = 0,
			       last_synced_at = NULL, last_attempt_at = NULL, first_synced_at = NULL, created_at = NOW()
			 WHERE site_id = $1
			RETURNING id, created_at`,
			conn.SiteID, conn.OrgID, conn.SiteURL, conn.EncryptedAPIKey,
		).Scan(&conn.ID, &conn.CreatedAt)
	}
	if err != nil {
		return "", "", fmt.Errorf("connect bing connection: store (%s): %w", outcome, err)
	}
	if err := tx.Commit(); err != nil {
		return "", "", fmt.Errorf("connect bing connection: commit: %w", err)
	}
	conn.Status = "active"
	return outcome, previousSiteURL, nil
}

// * DeleteBingConnection removes the connection AND its synced rows.
// *
// * The daily rows go too, deliberately. They are re-fetchable from Bing on reconnect, and leaving
// * them would show a chart that silently stops updating with no visible reason — the "no silent
// * failures" rule. Disconnecting should look like disconnecting.
func (c *Client) DeleteBingConnection(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete bing connection: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM bing_daily WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete bing daily: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bing_connections WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("delete bing connection: %w", err)
	}
	return tx.Commit()
}

// * UpdateBingConnectionStatus sets status and an optional customer-visible error message, and records the attempt.
// * A failed pass is MarkBingSyncFailed, which also counts it.
func (c *Client) UpdateBingConnectionStatus(ctx context.Context, siteID, status string, errorMsg *string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx,
		`UPDATE bing_connections SET status = $2, error_message = $3, last_attempt_at = NOW() WHERE site_id = $1`,
		siteID, status, errorMsg)
	if err != nil {
		return fmt.Errorf("update bing connection status: %w", err)
	}
	return nil
}

// * MarkBingSyncFailed parks a connection after a failed pass and returns its new retry count. A passing failure
// * (Bing did not answer, a day was not stored) counts one try, and ListBingConnectionsDueSync retries it on the
// * backoff until BingMaxRetries; a failure only the user can fix (a rejected or unreadable key) goes straight to
// * BingMaxRetries, so it is not retried and the next step is a reconnect. keyRejected records that Bing refused the
// * key (failure_kind 'auth'), which the integration email states; an unreadable key is not Bing's refusal.
func (c *Client) MarkBingSyncFailed(ctx context.Context, siteID, errorMsg string, retryable, keyRejected bool) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var count int
	err := c.getDB().QueryRowContext(ctx, `
		UPDATE bing_connections
		SET status = 'error', error_message = $2, last_attempt_at = NOW(),
		    retry_count = CASE WHEN $3 THEN LEAST(retry_count + 1, $4) ELSE $4 END,
		    failure_kind = CASE WHEN $5 THEN 'auth' ELSE 'other' END
		WHERE site_id = $1
		RETURNING retry_count`,
		siteID, errorMsg, retryable, BingMaxRetries, keyRejected).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("mark bing sync failed: %w", err)
	}
	return count, nil
}

// * UpdateBingConnectionSynced marks a successful sync and clears any prior error. The first one stamps
// * first_synced_at: Bing answers with everything it holds in one call, so the first success is the whole import.
func (c *Client) UpdateBingConnectionSynced(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx,
		`UPDATE bing_connections SET status = 'active', error_message = NULL, last_synced_at = NOW(),
		        retry_count = 0, last_attempt_at = NOW(), failure_kind = NULL,
		        first_synced_at = COALESCE(first_synced_at, NOW()) WHERE site_id = $1`,
		siteID)
	if err != nil {
		return fmt.Errorf("update bing connection synced: %w", err)
	}
	return nil
}

// * ListBingConnectionsDueSync returns connections needing a sync.
// *
// * Six hours, matching GSC rather than Bunny's three: GetRankAndTrafficStats refreshes once a
// * day, so polling more often spends requests to re-read identical rows.
// *
// * A parked connection ('error') is listed again only while retry_count < BingMaxRetries, on the Search Console
// * backoff (1, 2, 4, 8, 16 h from last_attempt_at; 10 minutes for a connection that never synced): a passing
// * failure at Bing heals itself (migration 250). A rejected key is parked AT the limit by MarkBingSyncFailed, so it
// * stays excluded until the user reconnects: retrying a dead credential every six hours would turn one broken
// * connection into a permanent stream of alerts.
// *
// * 🔴 The demo site's connection is never due. The demo site is synthetic: the generator writes its Bing
// * rows, its connection holds no real API key and its .example domain resolves nowhere, so a real pass
// * would fail, park the connection in 'error' (a public "Sync failed" line) and raise an ops alert
// * (design §5b E8, an internal note). The WHERE is a plain
// * conjunction, so the fence is one more AND; NOT EXISTS rather than a JOIN, because the selected column
// * list is unqualified and a JOIN would make it ambiguous.
func (c *Client) ListBingConnectionsDueSync(ctx context.Context) ([]*BingConnection, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, site_id, org_id, site_url, encrypted_api_key,
		       status, error_message, last_synced_at, created_at, retry_count, last_attempt_at
		FROM bing_connections
		WHERE (
			(status != 'error'
			 AND (last_synced_at IS NULL OR last_synced_at < NOW() - INTERVAL '6 hours'))
			OR
			(status = 'error'
			 AND retry_count < $1
			 AND last_attempt_at IS NOT NULL
			 AND (
				(last_synced_at IS NULL AND last_attempt_at < NOW() - INTERVAL '10 minutes')
				OR
				(last_synced_at IS NOT NULL
				 AND last_attempt_at < NOW() - (INTERVAL '1 hour' * POWER(2, LEAST(GREATEST(retry_count, 1) - 1, 4))))
			 ))
		)
		  AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = bing_connections.site_id AND s.is_demo)
		ORDER BY last_synced_at ASC NULLS FIRST
	`, BingMaxRetries)
	if err != nil {
		return nil, fmt.Errorf("list bing connections due sync: %w", err)
	}
	defer rows.Close()

	var connections []*BingConnection
	for rows.Next() {
		var conn BingConnection
		if err := rows.Scan(
			&conn.ID, &conn.SiteID, &conn.OrgID, &conn.SiteURL, &conn.EncryptedAPIKey,
			&conn.Status, &conn.ErrorMessage, &conn.LastSyncedAt, &conn.CreatedAt, &conn.RetryCount, &conn.LastAttemptAt,
		); err != nil {
			return nil, fmt.Errorf("list bing connections due sync scan: %w", err)
		}
		connections = append(connections, &conn)
	}
	return connections, rows.Err()
}

// * UpsertBingDaily writes one day of stats, keyed on (site_id, date).
// *
// * Idempotent by design: the Bing endpoint takes no date range and returns everything it holds on
// * every call, so each sync re-writes overlapping days. Bing also revises recent days after first
// * publishing them, which is why this overwrites rather than skipping on conflict.
func (c *Client) UpsertBingDaily(ctx context.Context, siteID string, date time.Time, clicks, impressions int) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO bing_daily (site_id, date, clicks, impressions, synced_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (site_id, date) DO UPDATE SET
			clicks      = EXCLUDED.clicks,
			impressions = EXCLUDED.impressions,
			synced_at   = NOW()
	`, siteID, date, clicks, impressions)
	if err != nil {
		return fmt.Errorf("upsert bing daily: %w", err)
	}
	return nil
}

// * GetBingDailyStats returns the daily series for a window, oldest first.
// *
// * The bounds are compared against Bing's own date column, so the window means "Bing's days",
// * not the site's. That is the honest reading: re-bucketing here would invent precision the
// * upstream data does not have.
func (c *Client) GetBingDailyStats(ctx context.Context, siteID string, startDate, endDate time.Time) ([]BingDailyRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT date, clicks, impressions
		FROM bing_daily
		WHERE site_id = $1 AND date >= $2 AND date <= $3
		ORDER BY date ASC
	`, siteID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get bing daily stats: %w", err)
	}
	defer rows.Close()

	out := []BingDailyRow{}
	for rows.Next() {
		var d time.Time
		var r BingDailyRow
		if err := rows.Scan(&d, &r.Clicks, &r.Impressions); err != nil {
			return nil, fmt.Errorf("get bing daily stats scan: %w", err)
		}
		r.Date = d.Format("2006-01-02")
		r.CTR = ctr(r.Clicks, r.Impressions)
		out = append(out, r)
	}
	return out, rows.Err()
}

// * GetBingOverview returns totals for a window and the preceding one.
func (c *Client) GetBingOverview(ctx context.Context, siteID string, startDate, endDate, prevStartDate, prevEndDate time.Time) (*BingOverview, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	var o BingOverview
	err := c.getDB().QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(clicks)      FILTER (WHERE date >= $2 AND date <= $3), 0),
			COALESCE(SUM(impressions) FILTER (WHERE date >= $2 AND date <= $3), 0),
			COALESCE(SUM(clicks)      FILTER (WHERE date >= $4 AND date <= $5), 0),
			COALESCE(SUM(impressions) FILTER (WHERE date >= $4 AND date <= $5), 0)
		FROM bing_daily WHERE site_id = $1
	`, siteID, startDate, endDate, prevStartDate, prevEndDate).Scan(
		&o.TotalClicks, &o.TotalImpressions, &o.PrevTotalClicks, &o.PrevTotalImpressions,
	)
	if err != nil {
		return nil, fmt.Errorf("get bing overview: %w", err)
	}
	o.CTR = ctr(o.TotalClicks, o.TotalImpressions)
	o.PrevCTR = ctr(o.PrevTotalClicks, o.PrevTotalImpressions)
	return &o, nil
}

// * ctr guards the zero-impression case explicitly.
// *
// * Returning 0 for "no impressions" is a real answer here rather than a sentinel: with no
// * impressions there were no opportunities to click, so the click-through rate is genuinely zero
// * and the alternative (NaN) would serialise as invalid JSON.
func ctr(clicks, impressions int) float64 {
	if impressions <= 0 {
		return 0
	}
	return float64(clicks) / float64(impressions)
}

// * CreateBingConnectionSynced inserts the demo site's Bing connection in ONE statement, in its final state: status
// * 'active', created_at and last_synced_at as given, an EMPTY API key. ConnectBingConnection cannot: its first connect
// * leaves last_synced_at NULL (due for the syncer) and created_at NOW(), and a repeat replaces the key and the error
// * state (census pg-surfaces T7). A repeat for the same site changes nothing (ON CONFLICT DO
// * NOTHING). It refuses a site that is not the demo site (an empty key on an ordinary site would be parked in 'error'
// * by its syncer, with an ops alert). conn.EncryptedAPIKey, Status and ErrorMessage are not read from conn;
// * conn.ID is set to the deterministic id.
func (c *Client) CreateBingConnectionSynced(ctx context.Context, conn *BingConnection, createdAt, syncedAt time.Time) error {
	if conn == nil {
		return errors.New("create bing connection synced: no connection")
	}
	if err := checkSyncedConnection("bing", conn.OrgID, createdAt, syncedAt); err != nil {
		return err
	}
	if err := c.requireDemoSite(ctx, conn.SiteID); err != nil {
		return fmt.Errorf("create bing connection synced: %w", err)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	conn.ID = syncedConnectionID("bing", conn.SiteID)
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO bing_connections (id, site_id, org_id, site_url, encrypted_api_key, status, last_synced_at, first_synced_at, created_at)
		VALUES ($1, $2, $3, $4, $5, 'active', $6, $6, $7)
		ON CONFLICT (site_id) DO NOTHING
	`, conn.ID, conn.SiteID, conn.OrgID, conn.SiteURL, []byte{}, syncedAt, createdAt)
	if err != nil {
		return fmt.Errorf("create bing connection synced: %w", err)
	}
	return nil
}

// * DeleteBingDailyBefore trims a site's bing_daily rows to a horizon: those dated before before's calendar date (Bing's
// * own Pacific date, stored verbatim). Nothing purges this table at all, and Bing's endpoint takes no date range, so
// * the horizon is the generator's to keep (census pg-surfaces T9).
func (c *Client) DeleteBingDailyBefore(ctx context.Context, siteID string, before time.Time) error {
	if _, err := uuid.Parse(siteID); err != nil {
		return fmt.Errorf("delete bing daily before: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM bing_daily WHERE site_id = $1 AND date < $2::date`,
		siteID, before.Format("2006-01-02")); err != nil {
		return fmt.Errorf("delete bing daily before: %w", err)
	}
	return nil
}
