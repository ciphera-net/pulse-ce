-- Rollback for 146 — narrows status back to the three states of migration 145.
--
-- ⚠️ ORDER MATTERS, and this one bites. Any existing 'skipped' row violates the
-- narrowed CHECK, so the ALTER fails outright rather than silently. Those rows
-- must be resolved first, and the rewrite below is deliberate rather than
-- convenient:
--
--   'skipped' -> 'sent', NOT 'failed'. Both are wrong (see 146's header); the
--   question is which wrongness is safe. 'sent' leaves the period CONSUMED,
--   which preserves the actual behaviour — nothing was emailed and nothing will
--   be. 'failed' would mark every one of them retryable, so rolling back would
--   start re-attempting sends for users who have no address, on a code version
--   that counts each attempt as a delivery failure. The rollback would trigger
--   the alert storm the forward migration exists to prevent.
--
-- Roll the CODE back first. On 146's code a 'sent' row is simply never
-- reclaimed, which is the correct end state either way.

UPDATE notification_digest_sends
SET status = 'sent',
    last_error = CASE
        WHEN last_error = '' THEN 'rolled back from skipped (migration 146)'
        ELSE last_error
    END
WHERE status = 'skipped';

ALTER TABLE notification_digest_sends
    DROP CONSTRAINT IF EXISTS notification_digest_sends_status_check;

ALTER TABLE notification_digest_sends
    ADD CONSTRAINT notification_digest_sends_status_check
    CHECK (status IN ('sending', 'sent', 'failed'));
