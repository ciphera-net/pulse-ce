-- Rollback of 261_workspace_usage_and_traffic.sql. Only with the binary reverted first: the usage checker, the
-- workspace traffic pass and the lifecycle feed read or write all three tables. The facts they hold are rebuilt by the next
-- passes after a re-apply.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS workspace_reach;
DROP TABLE IF EXISTS workspace_traffic;
DROP TABLE IF EXISTS workspace_usage;
