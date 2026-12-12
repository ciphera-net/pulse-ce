-- * Add purpose column to report_schedules for alert support
-- * 'report' = scheduled analytics delivery (existing behavior)
-- * 'alert' = event-driven notifications (uptime down/recovered)
ALTER TABLE report_schedules ADD COLUMN purpose TEXT NOT NULL DEFAULT 'report'
    CHECK (purpose IN ('report', 'alert'));

CREATE INDEX IF NOT EXISTS idx_report_schedules_purpose ON report_schedules(purpose, site_id, enabled);
