-- Two-step codes (TOTP, RFC 6238) and their recovery codes for the Community Edition's accounts
-- (an internal note, §13).

-- One authenticator per person. The secret is sealed with ENCRYPTION_KEY (AES-256-GCM, internal/encryption).
-- enabled_at is NULL while it is being set up (a QR code shown, no code confirmed yet); the sign-in asks for a code
-- only once it is set. last_used_step refuses a code a second time (RFC 6238 §5.2).
CREATE TABLE IF NOT EXISTS user_totp (
    user_id          UUID PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    secret_encrypted BYTEA NOT NULL,
    enabled_at       TIMESTAMPTZ,
    last_used_step   BIGINT NOT NULL DEFAULT 0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Single-use codes for when the authenticator is lost, stored as SHA-256 hashes (each carries 50 bits).
CREATE TABLE IF NOT EXISTS user_recovery_codes (
    id        BIGSERIAL PRIMARY KEY,
    user_id   UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash BYTEA NOT NULL,
    used_at   TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS user_recovery_codes_user_idx ON user_recovery_codes (user_id) WHERE used_at IS NULL;
