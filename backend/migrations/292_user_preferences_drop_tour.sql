-- 292_user_preferences_drop_tour.sql: the product tour's stamp leaves user_preferences (04-12-2026).
--
-- The dashboard's product tour was removed (ciphera-net/pulse#1202; record an internal note
-- tour-removal.md), and since pulse-backend#1459 no code reads or writes tour_completed_at: code first, then this
-- migration (the order the #264 cleanup contract set). The table's comment is restated without the tour.
--
-- LOCK: DROP COLUMN is a catalog change (no rewrite) under ACCESS EXCLUSIVE on a small table, bounded below.
--
-- ROLLBACK: rollback/292_rollback_user_preferences_drop_tour.sql (the binary reverted first). It restores the column
-- empty: it held when each person finished or skipped the tour, which nothing reads any more.

SET LOCAL lock_timeout = '5s';

ALTER TABLE IF EXISTS user_preferences DROP COLUMN IF EXISTS tour_completed_at;

COMMENT ON TABLE user_preferences IS
    'Per-user UI state that must outlive a browser: whether the recovery-setup prompt has been dismissed, how times and the theme are drawn, and which changelog posts What''s new has shown. Keyed by ciphera-id user id with no FK (pulse has no users table). NULL means "not yet"; an absent row is served as defaults, never a 404, so the client can tell "not yet" from "not loaded".';
