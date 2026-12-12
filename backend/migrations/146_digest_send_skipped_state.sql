-- 146_digest_send_skipped_state.sql
--
-- Adds 'skipped' to notification_digest_sends.status.
--
-- WHY A FOURTH STATE RATHER THAN REUSING ONE OF THE THREE. Migration 145 gave
-- the claim three outcomes: 'sending' (in flight), 'sent' (delivered, never
-- reclaimed) and 'failed' (retryable). A digest we deliberately did NOT send
-- fits none of them, and both available lies are expensive:
--
--   'sent'   — consumes the period correctly, and puts a value in the ledger
--              that is simply untrue. Anyone debugging later reads "delivered"
--              for a digest that never left the building. The whole point of
--              this table is to be the record of what happened.
--   'failed' — honest that nothing arrived, but marks the period RETRYABLE, so
--              every pass in the window re-attempts a condition that cannot
--              change without a human creating an email address. It also reads
--              as "delivery is broken" when delivery is fine.
--
-- 'skipped' is the accurate one: we decided not to send, the period is
-- consumed, and nothing retries it. `last_error` carries the reason.
--
-- WHAT PRODUCES IT. Relay answers 404 on /v1/notify when it holds no address
-- for a user id — see relay.ErrRecipientUnknown. Pulse's user ids come from
-- Ciphera ID, but the address lives only in Relay's user_emails table, written
-- at signup, so a user who arrived by another path has no row and never will
-- without intervention. Measured on production 18-08-2026: of the four users
-- who became digest-eligible when the loader started honouring default
-- preferences, TWO have no Relay row at all.
--
-- This matters beyond tidiness. Without the distinction those two users
-- generate a delivery failure every single morning, and
-- PulseNotificationEmailDeliveryFailing — installed the same day — fires
-- forever on a known, unfixable-by-retry condition. An alert that is always on
-- is an alert people mute, which would quietly undo the observability this
-- whole change exists to add.

ALTER TABLE notification_digest_sends
    DROP CONSTRAINT IF EXISTS notification_digest_sends_status_check;

ALTER TABLE notification_digest_sends
    ADD CONSTRAINT notification_digest_sends_status_check
    CHECK (status IN ('sending', 'sent', 'failed', 'skipped'));
