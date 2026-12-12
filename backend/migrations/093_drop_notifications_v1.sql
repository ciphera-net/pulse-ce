-- Drop legacy v1 notifications schema (superseded by event+receipt model in migration 092).
-- All callers migrated to v2 CreateAndFanoutEvent in commits ef74745, 49bc299, 338d0ea.
-- Settings handlers migrated to notification_category_settings in commit 2cd0d35.

DROP TABLE IF EXISTS notification_settings;
DROP TABLE IF EXISTS notifications;
