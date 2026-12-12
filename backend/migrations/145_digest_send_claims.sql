-- 145_digest_send_claims.sql
--
-- One digest email per user per period, enforced by the DATABASE.
--
-- WHAT WAS WRONG. Both pulse-backend replicas run their own 15-minute digest
-- timer. Measured in production on 18-08-2026 the two ticks land 11 seconds
-- apart (07:02:16.687 and 07:02:27.735 UTC, `distributed lock acquired`
-- lockName=digest-dispatch on each pod), and the digest-dispatch lock is held
-- for ~2.5ms — so neither replica ever contends for it and BOTH run a full
-- pass inside the same user's ±7-minute window. The lock serialises; it does
-- not deduplicate.
--
-- What has been standing in for deduplication is a per-RECEIPT read in
-- notifications_digest_loader.go: "no notification_deliveries row with
-- channel='email_digest' AND status='sent'". That is genuinely load-bearing
-- and it does suppress an identical second digest — but it is the wrong shape
-- for the job:
--
--   * it is a READ taken seconds before the write it guards, with no claim
--     and no constraint behind it (notification_deliveries has no unique
--     index — see 092_notifications_v2.sql:37-49);
--   * it keys on the receipt, so it says nothing about the USER. A receipt
--     created between two passes of the same window passes it cleanly and
--     produces a second complete digest email;
--   * the write it depends on is best-effort — RecordDelivery's error is
--     discarded at the call site — so a send that succeeded can leave no
--     evidence that it did, and repeat;
--   * a 'failed' row does not suppress, which is correct for retry and wrong
--     for "we already emailed this person today".
--
-- WHAT THIS TABLE IS. A claim, taken BEFORE the send, on (user, period),
-- where period is the user's LOCAL calendar date — the same timezone the
-- digest window is evaluated in, so the claim and the window can never
-- disagree about which day it is. The unique key is the primary key, so the
-- guarantee survives concurrent replicas, a lost Redis lock, and single-
-- instance mode where there is no lock at all.
--
-- This is deliberately the same claim-then-work shape as
-- billing_webhook_events (108_billing_hardening.sql), including its reclaim
-- window, because that pattern already survived review for exactly this
-- problem: at most one caller may observe "claimed", and a crashed attempt
-- must not wedge the row forever.
--
-- STATUS VOCABULARY, and what each one buys:
--   'sending' — claimed, send in flight. Reclaimable only once claimed_at is
--               older than the reclaim window, so a pod killed mid-pass does
--               not block tomorrow's digest and does not immediately produce
--               a second one.
--   'sent'    — delivered. NEVER reclaimed. This is the property the whole
--               table exists for.
--   'failed'  — the send returned an error. Immediately reclaimable, because
--               a failed digest must remain retryable; that is the difference
--               between this and a watermark.
--
-- HONEST LIMIT, stated rather than implied: the send is an external side
-- effect and Relay's /v1/notify carries no idempotency key, so exactly-once
-- is not available. A crash in the window between "Relay accepted" and
-- "status='sent' committed" can still produce one duplicate after the
-- reclaim window elapses. That is a bounded at-most-one-extra, replacing
-- today's unbounded repeat.

CREATE TABLE IF NOT EXISTS notification_digest_sends (
    -- The Ciphera ID user id. There is no users table in this database to
    -- reference, which is why this carries no foreign key.
    user_id      UUID        NOT NULL,

    -- The user's local calendar date, 'YYYY-MM-DD'. TEXT rather than DATE
    -- because it is a period LABEL derived in the user's timezone, not an
    -- instant: storing it as DATE invites a later `::timestamptz` cast that
    -- would re-interpret it in the server's zone. Migration 142 was written
    -- against that exact class of bug.
    period_key   TEXT        NOT NULL,

    status       TEXT        NOT NULL,
    attempts     INTEGER     NOT NULL DEFAULT 1,
    claimed_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    last_error   TEXT        NOT NULL DEFAULT '',

    -- The dedup guarantee. Not an index we could later drop as "redundant".
    PRIMARY KEY (user_id, period_key),

    CONSTRAINT notification_digest_sends_status_check
        CHECK (status IN ('sending', 'sent', 'failed'))
);

-- Supports the retention sweep only (purge by age). The claim path always
-- addresses the primary key.
CREATE INDEX IF NOT EXISTS idx_notification_digest_sends_claimed_at
    ON notification_digest_sends (claimed_at);

COMMENT ON TABLE notification_digest_sends IS
    'One row per (user, local calendar date) claiming that day''s digest email. Claimed before the send; ''sent'' is never reclaimed. See migration 145.';
