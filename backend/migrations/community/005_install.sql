-- This server's own record (an internal note, D7 and D14): one row. The
-- install id is random, made once, and is all the daily ping sends besides the version; the newest version Ciphera
-- answered with is kept for the dashboard's update notice.
CREATE TABLE IF NOT EXISTS ce_install (
    singleton          BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    install_id         UUID NOT NULL DEFAULT gen_random_uuid(),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    latest_version     TEXT,
    latest_is_security BOOLEAN NOT NULL DEFAULT FALSE,
    latest_release_url TEXT,
    checked_at         TIMESTAMPTZ
);

INSERT INTO ce_install (singleton) VALUES (TRUE) ON CONFLICT (singleton) DO NOTHING;
