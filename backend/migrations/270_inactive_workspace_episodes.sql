-- 270: inactive_workspace_episodes and inactive_workspace_members, the inactive-workspace rule's ledger (Terms 14.3,
-- in force since 13-11-2026; plan an internal note).
--
-- WHY A TABLE. The rule is level-triggered (internal/inactivedeletion recomputes every workspace's quiet on every
-- pass), but what it does is not: two warnings that announce a date, a deletion on that date, a confirmation, then an
-- erase at Ciphera ID. An EPISODE records each step once, so two replicas and hundreds of hourly passes send each
-- warning once (the dedup key carries the episode id) and delete once, and the date the first warning announced is the
-- date the deletion keeps. site_install_episodes (183) is the template.
--
-- 🔴 NO FOREIGN KEY to organizations, on either table: the episode outlives the workspace it deletes, and the steps
-- after the deletion (the confirmation, the erase) read it once the workspace row is gone. The members table has no
-- foreign key to anything outside this migration either: a member's user id names an account at Ciphera ID.
--
-- episodes
--   quiet_since        the instant the workspace's quiet began when the episode opened. The rule closes the episode
--                      when a later pass computes a later one (someone signed in, a site received data).
--   deletion_on        the UTC day of the deletion. The first warning announces it; the second may move it later
--                      (never earlier) when it goes out late, so the second warning is always 7 days before.
--   last_active_on,    what the emails say ("Nobody has signed in since …", "its sites have not received data
--   last_data_on       since …"), kept here because the confirmation is written after the workspace's rows are
--                      gone. last_data_on is NULL when no site ever received data.
--   deleted_at         set once DeleteTeamCascade has run; the episode stays open until every member is finished.
--   closed_at          with close_reason: active_again, paying, demo (the workspace qualified no more, nothing was
--                      deleted), workspace_gone (deleted by its own team meanwhile) or completed.
-- members, one row per person a warning or the deletion concerned
--   told_account_too   what the LAST warning told them: that their Ciphera ID account goes too. A person told it stays
--                      keeps it, whatever happens before the deletion.
--   at_deletion        a member when the workspace was deleted: they get the confirmation.
--   account_too        decided at the deletion (told so, in no other workspace, and Ciphera ID agreed): the
--                      confirmation says so and the account is erased after it has left.
--   confirmed_at       the confirmation was produced (Dittofeed then Iris).
--   id_outcome         what Ciphera ID answered, or why it was not asked; id_done_at when that was settled.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS inactive_workspace_episodes (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id   UUID NOT NULL,
    quiet_since       TIMESTAMPTZ NOT NULL,
    deletion_on       DATE NOT NULL,
    last_active_on    DATE NOT NULL,
    last_data_on      DATE,
    opened_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    first_warning_at  TIMESTAMPTZ,
    second_warning_at TIMESTAMPTZ,
    deleted_at        TIMESTAMPTZ,
    closed_at         TIMESTAMPTZ,
    close_reason      TEXT,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ck_inactive_episode_close_reason CHECK (close_reason IN
        ('active_again', 'paying', 'demo', 'workspace_gone', 'completed')),
    CONSTRAINT ck_inactive_episode_closed_has_reason CHECK ((closed_at IS NULL) = (close_reason IS NULL)),
    CONSTRAINT ck_inactive_episode_second_after_first CHECK (second_warning_at IS NULL OR first_warning_at IS NOT NULL)
);

-- At most one open episode per workspace, as a database invariant rather than a job's promise.
CREATE UNIQUE INDEX IF NOT EXISTS uq_inactive_workspace_episodes_open
    ON inactive_workspace_episodes (organization_id) WHERE closed_at IS NULL;

CREATE TABLE IF NOT EXISTS inactive_workspace_members (
    episode_id       UUID NOT NULL REFERENCES inactive_workspace_episodes (id) ON DELETE CASCADE,
    user_id          UUID NOT NULL,
    told_account_too BOOLEAN NOT NULL DEFAULT FALSE,
    at_deletion      BOOLEAN NOT NULL DEFAULT FALSE,
    account_too      BOOLEAN NOT NULL DEFAULT FALSE,
    confirmed_at     TIMESTAMPTZ,
    id_outcome       TEXT,
    id_done_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (episode_id, user_id),
    CONSTRAINT ck_inactive_member_id_outcome CHECK (id_outcome IN
        ('erased', 'not_found', 'kept_active', 'kept_owner', 'kept_member', 'kept_told')),
    CONSTRAINT ck_inactive_member_done_has_outcome CHECK ((id_done_at IS NULL) = (id_outcome IS NULL))
);

COMMENT ON TABLE inactive_workspace_episodes IS
    'The inactive-workspace rule (Terms 14.3): one row per workspace the rule began to act on; internal/inactivedeletion.';
COMMENT ON TABLE inactive_workspace_members IS
    'The people an inactive-workspace episode warned or deleted: what they were told, the confirmation, the ID erase.';
