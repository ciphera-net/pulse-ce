-- 180: per-user UI preferences (07-09-2026).
--
-- WHY THIS EXISTS. "Has this person seen the product tour?" was answered by a
-- localStorage key, `pulse_tour_done_<userId>`, which is not an answer about a
-- PERSON — it is an answer about a browser profile. Two consequences, both
-- reported as the tour resetting:
--
--   1. Deleting a workspace ran a bare `localStorage.clear()`, wiping the flag
--      along with every other key the app had ever written. Someone who had
--      finished the tour was shown "Welcome to Pulse" again on their next
--      dashboard load, in an unrelated workspace.
--   2. A second computer, a second browser, or cleared site data has no flag by
--      construction, so the tour started over. No client-side store can fix
--      this; the fact belongs to the account, not the device.
--
-- 🔴 NULLABLE IS THE POINT, and it is three states, not two. A NULL column means
-- "not yet" — but the ABSENCE of a fetched row means "we do not know yet", which
-- the frontend must treat as a third state. Defaulting an unresolved fetch to
-- "not completed" would auto-open the tour over the dashboard on every cold
-- load until the request landed. The API therefore answers a missing row as an
-- all-null body and never a 404, so "no row" and "no stamps" are the same
-- answer, and only the in-flight request is unknown.
--
-- These are one-way stamps: something happened, at a time. The writer merges
-- with COALESCE, so a field absent from a request keeps its stored value and a
-- write can never clear another. Nothing in the product un-completes a tour —
-- the ⌘K "Take the product tour" action deliberately bypasses the flag rather
-- than resetting it, so re-running the tour never needs a write at all.
--
-- No FK on user_id, as everywhere in this database: pulse has no users table
-- (migration 020 dropped it; identity is ciphera-id's, and this is a bare
-- ciphera-id uuid). The GDPR erasure cascade deletes this row explicitly —
-- internal/database/user_erase.go — because nothing else would.
--
-- ROLLBACK. rollback/180_user_preferences.sql drops the table. Safe: losing it
-- costs returning users one extra viewing of the tour, nothing more.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS user_preferences (
    user_id                      UUID PRIMARY KEY, -- ciphera-id user id (no cross-DB FK, as everywhere)
    tour_completed_at            TIMESTAMPTZ NULL,
    recovery_prompt_dismissed_at TIMESTAMPTZ NULL,
    updated_at                   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE user_preferences IS
    'Per-user UI state that must outlive a browser: has the product tour been completed, has the recovery-setup prompt been dismissed. Keyed by ciphera-id user id with no FK (pulse has no users table). NULL means "not yet"; an absent row is served as all-null, never a 404, so the client can distinguish "not yet" from "not loaded".';

COMMENT ON COLUMN user_preferences.tour_completed_at IS
    'When the person finished or dismissed the product tour, on any device. NULL = never. Replaces the localStorage key pulse_tour_done_<userId>, which a workspace deletion wiped and a second computer never had.';

COMMENT ON COLUMN user_preferences.recovery_prompt_dismissed_at IS
    'When the person dismissed the "set up account recovery" prompt. NULL = never dismissed, so the prompt is still owed. Per account, not per browser: the localStorage key it replaces could not tell two accounts sharing a profile apart.';
