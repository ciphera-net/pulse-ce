-- Rollback of 248_lifecycle_feed_state.sql. Only with the binary reverted first: the lifecycle feed reads and
-- writes lifecycle_feed_state every pass.
--
-- It forgets which workspaces Dittofeed was told about. A later feed resends every workspace once (harmless:
-- an identify is idempotent), but a workspace deleted while the table was gone is never erased in Dittofeed:
-- erase those by hand (DELETE /api/admin/users) before dropping it on a live system.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS lifecycle_feed_state;
