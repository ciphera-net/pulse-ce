-- 265_whats_new_seen.sql — the changelog posts a person has seen in the dashboard's What's new panel
-- (the workspace's an internal note, "Phase 2").
--
--   user_preferences.whats_new_seen  the slugs of the posts on docs.ciphera.net/changelog/pulse that were in the
--                                    feed when this person last opened the panel. NULL means they never opened it.
--
-- 🔑 A SET OF SLUGS, NOT A TIMESTAMP. A weekly post is dated at the Monday its week starts and published a week
-- later, and a hand-written post carries its own date, so "newer than my last visit" by date or by timestamp
-- misses posts: a post dated 7 November, read on 8 November, would hide the week-of-2-November post published on
-- 9 November. A post is unread when its slug is not in the set. The set is bounded by the feed (its newest 20
-- posts) and is replaced, never appended to, on each open.
--
-- Nullable with no default: NULL ("never opened") and an empty array ("opened while the feed was empty") are two
-- different facts, and the panel treats them differently (a person with no record sees only the last 14 days as new).

SET lock_timeout = '5s';

ALTER TABLE user_preferences
    ADD COLUMN IF NOT EXISTS whats_new_seen TEXT[];

COMMENT ON COLUMN user_preferences.whats_new_seen IS
    'Slugs of the changelog posts in the docs feed when this person last opened What''s new; NULL = never opened. A post is unread when its slug is absent.';
