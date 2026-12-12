-- The Community Edition's daily check-in, received by Cloud (an internal note,
-- D7, D14 and Phase 6): one row per self-hosted install per day, its version that day. No address is kept. Rows go
-- after 400 days (api.StartCEPingPurge).
CREATE TABLE IF NOT EXISTS ce_pings (
    day        DATE NOT NULL,
    install_id UUID NOT NULL,
    version    TEXT NOT NULL CHECK (length(version) <= 16),
    PRIMARY KEY (day, install_id)
);
