-- Rollback for 211_dashboard_hourly_scroll_visible.sql.
--
-- Safe on a live production table: DROP COLUMN on a table with no other object depending on
-- these four columns (no index, no FK, no view reads them outside this lane's own Go code) is,
-- like the forward migration, a metadata-only catalog change — Postgres marks the column
-- dropped and reclaims its storage lazily on a later VACUUM, it does not rewrite rows inline.
-- Running this rollback while the post-211 writer/reader code is still deployed would reopen
-- the exact gap this migration closes (the reader's narrowDispatchForHourColumns would then see
-- every row as pre-211-shaped forever, i.e. the hour reader would always fall back to raw) —
-- roll back the application code first.
SET lock_timeout = '5s';

ALTER TABLE dashboard_hourly
    DROP COLUMN IF EXISTS scroll_sum,
    DROP COLUMN IF EXISTS scroll_count,
    DROP COLUMN IF EXISTS visible_sum,
    DROP COLUMN IF EXISTS visible_count;
