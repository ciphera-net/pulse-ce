-- Rollback of 276_site_dashboard_layouts.sql. Revert the binary first: the dashboard-layout routes read this table.
SET lock_timeout = '5s';

DROP TABLE IF EXISTS site_dashboard_layouts;
