-- * ============================================================================
-- * INITIALIZE MIGRATION TRACKING
-- * ============================================================================
-- * Run this FIRST if your database already has migrations applied
-- * This records which migrations have already been run so they won't run again
-- * ============================================================================

-- * Create migrations tracking table
CREATE TABLE IF NOT EXISTS schema_migrations (
    filename VARCHAR(255) PRIMARY KEY,
    applied_at TIMESTAMPTZ DEFAULT NOW()
);

-- * Record migrations 001-035 as already applied
-- * (Adjust this list based on your actual database state)
INSERT INTO schema_migrations (filename) VALUES
('001_initial_schema.sql'),
('002_add_city_region.sql'),
('003_add_screen_resolution.sql'),
('004_add_session_index.sql'),
('005_add_web_vitals.sql'),
('006_add_site_settings.sql'),
('007_add_data_collection_settings.sql'),
('008_add_session_replay.sql'),
('009_remove_consent_required_replay_mode.sql'),
('010_add_performance_insights_setting.sql'),
('011_add_bot_filtering.sql'),
('012_add_organization_id.sql'),
('013_migrate_user_site.sql'),
('014_add_bounce_rate_duration_to_daily_stats.sql'),
('015_remove_session_replay.sql'),
('016_rename_plan_tier_to_plan_id.sql'),
('017_add_organizations_billing_columns.sql'),
('018_organization_billing.sql'),
('019_migrate_organizations_to_billing.sql'),
('020_drop_users_table.sql'),
('021_add_event_name.sql'),
('022_add_goals_table.sql'),
('023_add_utm_columns.sql'),
('024_add_funnels_table.sql'),
('025_add_org_audit_log.sql'),
('026_add_actor_email_to_org_audit_log.sql'),
('027_remove_resource_id_from_org_audit_log.sql'),
('028_change_audit_log_id_to_text.sql'),
('029_uptime_monitoring.sql'),
('030_uptime_checks_effective_status.sql'),
('031_notifications.sql'),
('032_notification_settings.sql'),
('033_add_business_name_to_organization_billing.sql'),
('034_add_last_payment_at_to_organization_billing.sql'),
('035_add_data_retention.sql')
ON CONFLICT (filename) DO NOTHING;

-- * Check current state
SELECT filename, applied_at FROM schema_migrations ORDER BY filename;
