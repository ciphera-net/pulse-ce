-- Rollback of 316_site_install_looks.sql: drops the table of looks before install reminders. The code that reads and
-- writes it (internal/database/install_looks.go, the install look job, the install reminders' producer) must be rolled
-- back first or its statements will error. Nothing is lost that matters: every row is replaced within hours by the next
-- look, and a reminder without a row says what it said before the table existed.

SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS site_install_looks;
