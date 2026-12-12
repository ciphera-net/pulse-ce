-- 203: report_snapshots (PULSE-133, P2 of the export-in-settings programme, 29-09-2026).
--
-- Design: an internal note §5.3 (one template, two
-- outputs), §6.1 D1/D2 (report link + PDF; NO privacy floor on shared reports), §6.1b R2/R3/R5
-- (five 16:9 slides; the PDF theme is set per report, in the form).
--
-- A report is a FROZEN read-only snapshot: `payload` holds the numbers computed at creation, so a
-- link sent in March still says what it said in March. Aggregates only — the payload is built from
-- the dashboard's own leaf reads and never carries a visitor, a session or a raw event.
--
-- token_hash / token_enc: the link's token (a random 32-byte base64url string) is never stored in
-- the clear. token_hash is its SHA-256 hex, the anonymous route's lookup key (a 256-bit random
-- token needs no key stretching; this is how API keys are stored). token_enc is the same token
-- under AES-256-GCM (internal/encryption with ENCRYPTION_KEY — the key GSC and Bunny credentials
-- are sealed with), so a member can copy the link again and the server can print the PDF. It is
-- NULLed when the report is revoked: a revoked report has no link to recover.
--
-- password_hash: bcrypt, exactly as the share page's password (sites.password_hash).
--
-- REVOCATION deletes the numbers: revoked_at = now(), payload = '{}', token_enc and
-- password_hash NULL, and the cached PDFs are deleted from SOS by the handler. The row stays so
-- the list can say "Link closed" and the audit trail has something to point at.
--
-- view_count is a NUMBER ONLY: the anonymous read increments it and stores nothing about the
-- viewer (no IP, no user agent, no time). It is not a visitor log.
--
-- schedule_id: set on the reports a schedule froze (P3). Migration 204 adds its foreign key, since
-- report_schedules does not exist yet here; the one-report-per-period unique index is below.
--
-- FAST: new, empty table.
--
-- ROLLBACK: rollback/203_report_snapshots.sql drops the table (and every frozen report with it).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS report_snapshots (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id         UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL,
    created_by      UUID,
    name            TEXT NOT NULL,
    token_hash      TEXT NOT NULL UNIQUE,
    token_enc       BYTEA,
    period_from     DATE NOT NULL,
    period_to       DATE NOT NULL,
    compare         TEXT NOT NULL CHECK (compare IN ('previous', 'year', 'none')),
    sections        TEXT[] NOT NULL,
    pdf_theme       TEXT NOT NULL DEFAULT 'light' CHECK (pdf_theme IN ('light', 'dark')),
    password_hash   TEXT,
    expires_at      TIMESTAMPTZ,
    revoked_at      TIMESTAMPTZ,
    payload         JSONB NOT NULL DEFAULT '{}'::jsonb,
    schedule_id     UUID,
    view_count      BIGINT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (period_from <= period_to),
    CHECK (sections <@ ARRAY['headline', 'growth', 'sources', 'content', 'devices', 'goals']::TEXT[])
);

-- One frozen report per schedule per period (P3's run idempotency: two replicas, or a retried
-- pass, freezing the same schedule's period meet here and the loser reads the winner's row). It
-- lives in 203, not 204, because CreateReportSnapshot's ON CONFLICT names it on every insert.
CREATE UNIQUE INDEX IF NOT EXISTS uq_report_snapshots_schedule_period
    ON report_snapshots (schedule_id, period_from)
    WHERE schedule_id IS NOT NULL;

-- The member list: a site's reports, newest first.
CREATE INDEX IF NOT EXISTS idx_report_snapshots_site_created
    ON report_snapshots (site_id, created_at DESC);

COMMENT ON TABLE report_snapshots IS
    'Frozen growth reports (PULSE-133). payload is computed at creation and never recomputed; revoking replaces it with {} and NULLs token_enc and password_hash. view_count is a number only: nothing about a viewer is stored.';
COMMENT ON COLUMN report_snapshots.token_hash IS
    'SHA-256 hex of the link token (32 random bytes, base64url). The token itself is never stored in the clear.';
COMMENT ON COLUMN report_snapshots.token_enc IS
    'The link token under AES-256-GCM (internal/encryption, ENCRYPTION_KEY), so members can copy the link again and the server can print the PDF. NULL once revoked.';
