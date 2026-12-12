-- Rollback for 180_user_preferences.sql
--
-- Safe to run. The only cost is that every returning user is shown the product
-- tour once more and the recovery prompt reappears once — the frontend falls
-- back to its localStorage cache and, failing that, to "not yet". No other
-- feature reads this table.

DROP TABLE IF EXISTS user_preferences;
