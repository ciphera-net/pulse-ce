-- 161: invoice email three-state claim (F-A31, 25-08-2026).
--
-- The invoice email had a set-once boolean guard (invoice_email_sent_at,
-- migration 108) claimed BEFORE the Relay send, both failure branches only
-- logged, and nothing anywhere re-drove a failure — the Odoo-sync retry
-- predicate reads odoo_sync_status, which is already 'synced' by the time the
-- email is attempted. A Relay blip during any 5-minute window therefore lost
-- that customer's invoice email PERMANENTLY, with one Loki line as the only
-- trace (this estate has had a 20-day silent relay outage). A boolean cannot
-- express "sending", so this is the digest dispatcher's three-state claim
-- (migration 145 precedent): claim → send → complete/fail/skip, with a reclaim
-- window so a crash mid-send costs at most one duplicate instead of wedging the
-- invoice forever.
--
-- invoice_email_sent_at is KEPT and still stamped on completion — it remains
-- the human-readable "when" and older queries keep working; the status column
-- is the machine truth from now on.

ALTER TABLE invoices
  ADD COLUMN IF NOT EXISTS invoice_email_status TEXT NOT NULL DEFAULT 'pending'
    CHECK (invoice_email_status IN ('pending','sending','sent','skipped','failed')),
  ADD COLUMN IF NOT EXISTS invoice_email_attempts INT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS invoice_email_last_error TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS invoice_email_claimed_at TIMESTAMPTZ;

-- Backfill: a stamped row was sent. Every UNSTAMPED pre-migration row is
-- legacy — measured on prod 25-08-2026: 13 such rows, all Apr–May 2026,
-- pre-dating the email feature itself (migration 108) — so they are 'skipped',
-- never resurrected: emailing a four-month-old invoice out of the blue is not
-- recovery, it is confusion. New rows start at the column default 'pending'.
UPDATE invoices SET invoice_email_status =
  CASE WHEN invoice_email_sent_at IS NOT NULL THEN 'sent' ELSE 'skipped' END;

UPDATE invoices SET invoice_email_last_error = 'legacy_pre_email_feature'
  WHERE invoice_email_status = 'skipped';

-- The recovery sweep's due-predicate. Partial index: terminal rows (sent,
-- skipped) fall out, so the sweep scan stays O(open work).
CREATE INDEX IF NOT EXISTS idx_invoices_email_due
  ON invoices (invoice_email_claimed_at)
  WHERE invoice_email_status IN ('pending','sending','failed');
