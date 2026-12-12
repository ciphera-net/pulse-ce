-- 261_workspace_usage_and_traffic.sql — the last segment facts' numbers, kept where the lifecycle feed can read them
-- (plan an internal note, "The last segment facts", 07-11-2026).
--
-- workspace_usage: the usage checker's last measurement of a workspace (its billing window, the pageviews in it, the
-- plan limit), written every 6 hours by the checker that already computes it, for the facts "80% / 100% of the plan
-- this month" (G4). workspace_traffic: a workspace's pageviews and custom events over its sites' last 30 days, written
-- once a day by the workspace traffic pass through the dashboard's own reads, for "size" (G10) and "custom events in
-- use" (G7). workspace_reach: how many of a workspace's members Pulse's email is not reaching (Iris's answer, read by
-- the same daily pass), for "a member's mail is not arriving" (G12); every workspace gets a row, 0 included, so a
-- measured zero and no measurement stay different. All three are caches of numbers that already exist: a row is
-- rebuilt by the next pass, and the feed treats one older than its freshness window as unmeasured. Ids and counts only.
-- A deleted workspace takes its rows with it.
--
-- LOCK: three new tables; each FOREIGN KEY takes a SHARE ROW EXCLUSIVE lock on organizations while it is created,
-- bounded by lock_timeout.
--
-- ROLLBACK: rollback/261_rollback_workspace_usage_and_traffic.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS workspace_usage (
    organization_id UUID PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    window_start    TIMESTAMPTZ NOT NULL,
    window_end      TIMESTAMPTZ NOT NULL,
    pageviews       BIGINT NOT NULL CHECK (pageviews >= 0),
    plan_limit      BIGINT NOT NULL CHECK (plan_limit > 0),
    measured_at     TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS workspace_traffic (
    organization_id   UUID PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    pageviews_30d     BIGINT NOT NULL CHECK (pageviews_30d >= 0),
    custom_events_30d BIGINT NOT NULL CHECK (custom_events_30d >= 0),
    measured_at       TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS workspace_reach (
    organization_id    UUID PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    members_unreachable INT NOT NULL CHECK (members_unreachable >= 0),
    measured_at        TIMESTAMPTZ NOT NULL
);
