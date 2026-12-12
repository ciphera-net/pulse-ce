-- 168_gsc_connected_by.sql
--
-- G17 (gap register, data-retention-policy.md §9): gsc_connections.google_email
-- holds a real Google address on every production row and NO erasure path could
-- touch it — the table had no user link, and pulse never learns any user's
-- email (ciphera-id is zero-knowledge), so the address could not be scoped to
-- an erased person at all.
--
-- connected_by_user_id records WHO authorised the OAuth, stamped at connection
-- time from the state JWT (which already carried user_id, signed, minted from
-- the authenticated session). Erasing that user now severs the connection —
-- the whole row, because the refresh token in it belongs to the same Google
-- account as the address: erasing the name while keeping the credential would
-- be incoherent. The site's gsc_daily / gsc_data aggregates are ORG data and
-- survive; the org reconnects with another account if it wants the sync back.
--
-- 🔴 NULLABLE, AND NULL IS FOREVER ON PRE-EXISTING ROWS. There is no backfill
-- source: nothing recorded who connected them, and pulse cannot compare
-- addresses it never learns. A NULL row is "connector unknown" — erasure
-- leaves it alone (severing every unknown connection on every erasure would
-- damage surviving customers), and it closes only if that org reconnects.
--
-- ROLLBACK. rollback/168_gsc_connected_by.sql drops the column. The loss is
-- the connector attribution — after which G17 is open again.

SET lock_timeout = '5s';

ALTER TABLE gsc_connections ADD COLUMN IF NOT EXISTS connected_by_user_id UUID;

COMMENT ON COLUMN gsc_connections.connected_by_user_id IS
	'The ciphera-id user who authorised the OAuth, stamped at connect time from the state JWT. NULL = connected before 28-08-2026; no backfill source exists. Erasing this user deletes the connection row (token + address), never the site''s aggregates.';
