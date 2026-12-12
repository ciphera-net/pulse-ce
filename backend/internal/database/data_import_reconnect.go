package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ReconnectDataImport stores a new credential on a connected (pull) import IN PLACE and, when the
// import had failed, resumes it from its cursor (design §3.3 "A reconnect stores a new credential on
// the same row and resumes"; §3.12m10's reconnect route, PULSE-117). The import must be on this site,
// of a pull kind, and not finished: awaiting its property, pending, running, waiting, or failed.
//
//   - awaiting_property: the new credential, the new source options, and a fresh connect window
//     (DataImportConnectTTL), since the customer is connecting again;
//   - pending, running, waiting: the new credential only, and due now — a quota wait is not cut
//     short, a retry backoff is (the credential that failed it is gone);
//   - failed: the new credential, and back to where it stopped — pending if no step ran, running if
//     one did, awaiting_property if it had no plan — with its error, attempts and finish cleared.
//     sites.import_through keeps the partial value the failure set until completion replaces it, so
//     the days it resumes are not shown before they are whole (the upload revival's rule).
//
// The old credential is NOT queued for revocation: the migration's rule for a value replaced by
// another (for Google, revoking the old token of a grant revokes the grant the new one belongs to),
// and a Matomo token cannot be revoked over its API at all. Returns ErrDataImportStale when no such
// import is there — cancelled, completed, an upload, another site's.
func (c *Client) ReconnectDataImport(ctx context.Context, importID, siteID string, sealed []byte, options json.RawMessage,
	connectedBy *string) (*DataImport, error) {
	return c.ReconnectDataImportAccount(ctx, importID, siteID, sealed, options, nil, nil, connectedBy)
}

// ReconnectDataImportAccount is ReconnectDataImport for a source whose credential belongs to an ACCOUNT
// (GA4, PULSE-140 M5-b): accountPatch is merged into the source options in EVERY state — a planned
// import keeps its options (its streams and hostnames) but takes the new account's identity
// (google_sub, google_email) — and accountLabel, when non-nil, replaces source_account_label, the
// address the customer sees on the import row. 🔴 Neither is ever written to the audit log. nil, nil is
// ReconnectDataImport exactly.
func (c *Client) ReconnectDataImportAccount(ctx context.Context, importID, siteID string, sealed []byte, options, accountPatch json.RawMessage,
	accountLabel *string, connectedBy *string) (*DataImport, error) {
	if len(sealed) == 0 {
		return nil, errors.New("reconnect data import: an empty credential")
	}
	var opts, patch any
	if len(options) > 0 {
		opts = []byte(options)
	}
	if len(accountPatch) > 0 {
		patch = []byte(accountPatch)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var id string
	err := c.getDB().QueryRowContext(ctx, `
		UPDATE data_imports SET
			encrypted_credential = $3,
			connected_by_user_id = COALESCE($5, connected_by_user_id),
			source_options = (CASE WHEN status = 'awaiting_property' OR (status = 'failed' AND steps_total IS NULL)
			                      THEN COALESCE($4::jsonb, source_options) ELSE source_options END) || COALESCE($7::jsonb, '{}'::jsonb),
			source_account_label = COALESCE($8, source_account_label),
			status = CASE
				WHEN status <> 'failed' THEN status
				WHEN steps_total IS NULL THEN 'awaiting_property'
				WHEN started_at IS NULL THEN 'pending'
				ELSE 'running' END,
			expires_at = CASE WHEN status = 'awaiting_property' OR (status = 'failed' AND steps_total IS NULL)
			                  THEN now() + make_interval(secs => $6) ELSE NULL END,
			next_attempt_at = CASE
				WHEN status = 'awaiting_property' OR (status = 'failed' AND steps_total IS NULL) THEN NULL
				WHEN status = 'waiting' AND error_code = 'quota_waiting' THEN next_attempt_at
				ELSE now() END,
			attempts = CASE WHEN status IN ('failed', 'pending', 'running') THEN 0 ELSE attempts END,
			error_code = CASE WHEN status = 'failed' THEN NULL ELSE error_code END,
			finished_at = CASE WHEN status = 'failed' THEN NULL ELSE finished_at END,
			progressed_at = CASE WHEN status = 'failed' THEN now() ELSE progressed_at END
		WHERE id = $1 AND site_id = $2 AND kind NOT IN `+dataImportUploadKindsSQL+`
		  AND status IN ('awaiting_property', 'pending', 'running', 'waiting', 'failed')
		RETURNING id`,
		importID, siteID, sealed, opts, connectedBy, DataImportConnectTTL.Seconds(), patch, accountLabel,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDataImportStale
	}
	if err != nil {
		return nil, fmt.Errorf("reconnect data import: %w", err)
	}
	return c.GetSiteDataImportByID(ctx, id, siteID)
}

// CountDataImportCredentialHolders is how many imports of source — on any site of any organization —
// still HOLD a credential (encrypted_credential IS NOT NULL) whose source_options[optionKey] is value:
// the reference count for a grant the source shares across every credential of one account (GA4's
// google_sub, PULSE-140, ruling 29-09-2026). A forgotten credential holds nothing. The revocation
// queue revokes a GA4 grant only when this is 0; the queue drains under the worker's lock, so of two
// imports of one account finishing together, the last one's drain is the one that revokes.
func (c *Client) CountDataImportCredentialHolders(ctx context.Context, source, optionKey, value string) (int, error) {
	if optionKey == "" || value == "" {
		return 0, errors.New("count credential holders: an empty account")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var n int
	err := c.getDB().QueryRowContext(ctx, `
		SELECT count(*) FROM data_imports
		 WHERE source = $1 AND encrypted_credential IS NOT NULL AND source_options->>$2 = $3`,
		source, optionKey, value).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count credential holders: %w", err)
	}
	return n, nil
}
