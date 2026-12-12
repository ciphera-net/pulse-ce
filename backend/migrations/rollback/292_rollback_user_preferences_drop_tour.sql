-- Rollback of 292_user_preferences_drop_tour.sql: tour_completed_at comes back, empty, with migration 180's type and
-- comment. Revert the binary first only if it should read the column again (since pulse-backend#1459 it does not).

SET LOCAL lock_timeout = '5s';

ALTER TABLE IF EXISTS user_preferences ADD COLUMN IF NOT EXISTS tour_completed_at TIMESTAMPTZ NULL;

COMMENT ON COLUMN user_preferences.tour_completed_at IS
    'When the person finished or dismissed the product tour, on any device. NULL = never. Replaces the localStorage key pulse_tour_done_<userId>, which a workspace deletion wiped and a second computer never had.';
