-- 193: validate the two api_key_usage constraints 192 added NOT VALID (24-09-2026, PULSE-41).
--
-- ITS OWN FILE ON PURPOSE. cmd/migrate runs each file as one transaction, and a
-- transaction keeps the strongest lock it has taken until it commits (125's
-- header). In 192 these would have run after ALTER TABLE's ACCESS EXCLUSIVE and
-- scanned api_key_usage with every read and write of it blocked. As the FIRST
-- statements here, VALIDATE CONSTRAINT takes SHARE UPDATE EXCLUSIVE on
-- api_key_usage — reads and writes continue while it scans — and the foreign
-- key's check takes ROW SHARE on mcp_grants.
--
-- Both are true of every existing row by construction: 192 created mcp_grant_id
-- empty, and every row before it carried an api_key_id (NOT NULL since 113).
--
-- ROLLBACK. rollback/193_mcp_oauth_validate.sql is a no-op by design: an
-- unvalidated constraint still binds every new row, and rolling 192 back drops
-- both constraints.

SET lock_timeout = '5s';

ALTER TABLE api_key_usage VALIDATE CONSTRAINT api_key_usage_one_credential;
ALTER TABLE api_key_usage VALIDATE CONSTRAINT api_key_usage_mcp_grant_fk;
