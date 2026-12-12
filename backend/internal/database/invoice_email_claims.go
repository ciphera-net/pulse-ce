//go:build !community

package database

import (
	"fmt"
	"time"

	"context"
)

// Invoice-email three-state claim (migration 161, F-A31 25-08-2026), the digest
// dispatcher's shape (notifications_digest_claims.go) on the invoice mirror:
// claim → send → complete/fail/skip. The old set-once boolean guard was claimed
// BEFORE the Relay send and had no re-drive path, so a Relay blip lost that
// customer's invoice email permanently. The trade is now explicit and the same
// one the digest made: a crash mid-send leaves the row 'sending' until
// invoiceEmailReclaimWindow passes, so a crash costs at most one duplicate
// email instead of a permanent loss — and for a VAT invoice (Belgian issuance
// deadline: the 15th of the month after payment) permanent loss is the far
// worse side.

// invoiceEmailReclaimWindow is how long a claim may sit in 'sending' before
// another pass may steal it. Comfortably longer than any real send (Relay call
// + attachment upload is seconds); short enough that a crashed pod delays the
// customer's invoice by minutes, not days.
const invoiceEmailReclaimWindow = 15 * time.Minute

// ClaimInvoiceEmailSend atomically claims the right to send one invoice's
// email. Claimable states: 'pending' (never attempted), 'failed' (a previous
// send failed — immediately retryable, the whole point of F-A31), and a
// 'sending' row older than the reclaim window (a previous pass died mid-send).
// RowsAffected decides the race: exactly one concurrent caller sees true.
func (c *Client) ClaimInvoiceEmailSend(ctx context.Context, invoiceID string) (claimed bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE invoices
		SET invoice_email_status = 'sending',
		    invoice_email_claimed_at = NOW(),
		    invoice_email_attempts = invoice_email_attempts + 1,
		    updated_at = NOW()
		WHERE id = $1
		  AND (invoice_email_status IN ('pending', 'failed')
		       OR (invoice_email_status = 'sending' AND invoice_email_claimed_at < NOW() - ($2 * interval '1 second')))`
	res, err := c.getDB().ExecContext(ctx, stmt, invoiceID, int64(invoiceEmailReclaimWindow.Seconds()))
	if err != nil {
		return false, fmt.Errorf("claim invoice email send: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim invoice email send: rows affected: %w", err)
	}
	return rows > 0, nil
}

// CompleteInvoiceEmailSend closes a claim as sent. invoice_email_sent_at (the
// migration-108 column) is stamped here too — it stays the human-readable
// "when" and keeps every older query working.
func (c *Client) CompleteInvoiceEmailSend(ctx context.Context, invoiceID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE invoices
		SET invoice_email_status = 'sent',
		    invoice_email_sent_at = NOW(),
		    invoice_email_last_error = '',
		    updated_at = NOW()
		WHERE id = $1 AND invoice_email_status = 'sending'`
	if _, err := c.getDB().ExecContext(ctx, stmt, invoiceID); err != nil {
		return fmt.Errorf("complete invoice email send: %w", err)
	}
	return nil
}

// FailInvoiceEmailSend closes a claim as failed — immediately re-claimable on
// the next sweep pass. The error is recorded on the row so an operator can see
// WHY without going to Loki.
func (c *Client) FailInvoiceEmailSend(ctx context.Context, invoiceID, reason string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE invoices
		SET invoice_email_status = 'failed',
		    invoice_email_last_error = $2,
		    updated_at = NOW()
		WHERE id = $1 AND invoice_email_status = 'sending'`
	if _, err := c.getDB().ExecContext(ctx, stmt, invoiceID, reason); err != nil {
		return fmt.Errorf("fail invoice email send: %w", err)
	}
	return nil
}

// SkipInvoiceEmailSend consumes a claim durably for non-failures that must not
// retry: recipient_unknown (Iris holds no address for the team's owner),
// suppressed (recipient unsubscribed), no_owner (the team has no owner, or no
// longer exists; since 07-12-2026 the email goes to the owner by user id, and
// no_email, a team with no billing email, is gone with the billing email).
// Retrying any of these would loop against Relay forever.
func (c *Client) SkipInvoiceEmailSend(ctx context.Context, invoiceID, reason string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE invoices
		SET invoice_email_status = 'skipped',
		    invoice_email_last_error = $2,
		    updated_at = NOW()
		WHERE id = $1 AND invoice_email_status = 'sending'`
	if _, err := c.getDB().ExecContext(ctx, stmt, invoiceID, reason); err != nil {
		return fmt.Errorf("skip invoice email send: %w", err)
	}
	return nil
}

// ListInvoicesDueEmail returns synced mirrors whose email is still owed: never
// attempted, failed, or stranded mid-send past the reclaim window. Gated on
// odoo_sync_status='synced' because the email needs the Odoo invoice number
// and PDF — an unsynced row's email is driven by the sync path itself. This is
// the recovery sweep's predicate; before F-A31 NOTHING re-drove these rows
// (the Odoo due-list reads odoo_sync_status, already 'synced' by email time).
func (c *Client) ListInvoicesDueEmail(ctx context.Context, limit int) ([]InvoiceMirror, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	stmt := `
		SELECT ` + invoiceMirrorColumns + `
		FROM invoices
		WHERE odoo_sync_status = 'synced'
		  AND (invoice_email_status IN ('pending', 'failed')
		       OR (invoice_email_status = 'sending' AND invoice_email_claimed_at < NOW() - ($1 * interval '1 second')))
		ORDER BY created_at ASC
		LIMIT $2`
	rows, err := c.getDB().QueryContext(ctx, stmt, int64(invoiceEmailReclaimWindow.Seconds()), limit)
	if err != nil {
		return nil, fmt.Errorf("list invoices due email: %w", err)
	}
	defer rows.Close()
	var mirrors []InvoiceMirror
	for rows.Next() {
		m, err := scanInvoiceMirror(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list invoices due email: scan: %w", err)
		}
		mirrors = append(mirrors, m)
	}
	return mirrors, rows.Err()
}
