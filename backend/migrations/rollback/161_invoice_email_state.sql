-- Rollback 161: drop the invoice email three-state claim columns.
-- invoice_email_sent_at (migration 108) is untouched — completions kept
-- stamping it, so the set-once boolean world resumes exactly where it was.
DROP INDEX IF EXISTS idx_invoices_email_due;
ALTER TABLE invoices
  DROP COLUMN IF EXISTS invoice_email_status,
  DROP COLUMN IF EXISTS invoice_email_attempts,
  DROP COLUMN IF EXISTS invoice_email_last_error,
  DROP COLUMN IF EXISTS invoice_email_claimed_at;
