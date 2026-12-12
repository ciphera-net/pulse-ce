-- invoices.source_payment_id — the credit-note → payment link, as a column.
--
-- 🔴 WHAT THIS REPLACES. A credit note's only link back to the payment it
-- reverses was its own PRIMARY KEY, by string shape:
--
--     refund_in_<paymentID>          (the webhook mirror)
--     refund_<paymentID>_<unixTime>  (a downgrade proration refund)
--
-- Two conventions for the same economic object, matched with
-- `provider_payment_id LIKE 'refund_' || $1 || '_%'`. That predicate is the
-- reason the second refund on a payment was silently dropped, and it was wrong
-- on its own terms as well: `_` is a LIKE wildcard and was never escaped, so
-- `tr_ABC` also matched `tr0ABC`.
--
-- The mirror key is now `refund_in_<REFUND id>`, which is unique per refund and
-- therefore cannot carry the payment id any more. This column carries it
-- explicitly, so "what has been credited back against this payment" is a plain
-- equality sum rather than a pattern match over a primary key.
--
-- ⚠️ NULLABLE, and deliberately not backfilled by guesswork for the rows whose
-- key shape is genuinely ambiguous. It is populated for existing rows only where
-- the old key is UNAMBIGUOUS, and the reconciler treats a NULL as "cannot be
-- compared" rather than as "nothing was refunded" — an unknown must not read as
-- a clean bill.

SET lock_timeout = '5s';

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS source_payment_id TEXT;

COMMENT ON COLUMN invoices.source_payment_id IS
    'For a credit note: the Mollie payment it reverses. NULL on ordinary invoices, and on legacy credit notes whose key shape could not be resolved unambiguously — NULL means "cannot compare", never "nothing refunded".';

-- Backfill the two legacy key shapes.
--
-- Both use a LEFT-ANCHORED strip of a literal prefix, not a LIKE pattern, so the
-- unescaped-wildcard bug cannot recur here.
--
-- `refund_in_<paymentID>`: every existing row with this shape predates the
-- re-key, so what follows the prefix is a payment id.
UPDATE invoices
   SET source_payment_id = substring(provider_payment_id from 11)
 WHERE document_type = 'credit_note'
   AND source_payment_id IS NULL
   AND provider_payment_id LIKE 'refund\_in\_%'
   AND substring(provider_payment_id from 11) <> '';

-- `refund_<paymentID>_<unixTime>`: strip the prefix, then drop the trailing
-- `_<digits>`. The regexp anchors the timestamp to the END and requires it to be
-- all digits, so a payment id containing an underscore cannot be truncated.
UPDATE invoices
   SET source_payment_id = regexp_replace(substring(provider_payment_id from 8), '_[0-9]+$', '')
 WHERE document_type = 'credit_note'
   AND source_payment_id IS NULL
   AND provider_payment_id LIKE 'refund\_%'
   AND provider_payment_id NOT LIKE 'refund\_in\_%'
   AND substring(provider_payment_id from 8) ~ '_[0-9]+$';

-- The reconciler's access pattern: "every credit note for this payment".
CREATE INDEX IF NOT EXISTS idx_invoices_source_payment
    ON invoices (source_payment_id)
 WHERE source_payment_id IS NOT NULL;
