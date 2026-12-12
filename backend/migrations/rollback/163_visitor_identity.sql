-- Rollback for 163_visitor_identity.sql.
-- Dropping the column discards visitor identity that can NEVER be recomputed (the
-- client IP it derives from is not stored). Roll back only if the column itself is the
-- problem; the read paths degrade gracefully to session_id semantics while it exists.

ALTER TABLE events DROP COLUMN IF EXISTS visitor_id;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS visitor_id;
