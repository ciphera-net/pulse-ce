-- Rollback of 283_site_moments.sql. Only with the binary reverted first: the site-moments job reads and writes
-- site_moments every pass.
--
-- It forgets each site's record and milestones. A job brought back would start again from a first pass, which records
-- everything already passed and sends only what is fresh (the last week), and Iris's dedup keys drop any email already
-- sent for the same site and day or mark.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS site_moments;
