-- 260_team_names.sql — end-to-end encrypted team names (design
-- an internal note §4, §5, §6.1; security review
-- an internal note).
--
--   team_identity_keys  one row per person: their P-256 public key, its id (SHA-256 of the key, computed
--                       by the server and checked here), and their private key sealed under their vault key
--                       in a Tessera envelope the server cannot open.
--   team_sealed_names   one row per (team, sender, recipient): the sender's display name sealed to the
--                       recipient's public key (HPKE auth mode, padded to a fixed length, 594 bytes always),
--                       and a 16-byte tag only the sender's own browsers can recompute. Nothing here is
--                       readable by the server.
--
-- 🔑 EVERY ROW HANGS OFF A KEY ROW. Both people of a row reference team_identity_keys with ON DELETE
-- CASCADE, on (user, key id) rather than the user alone: a row can only ever name the CURRENT key of its
-- sender and of its recipient, so a reset (delete the key row, insert a new one) and an erasure (delete the
-- key row) each remove every row in both directions, in every team, kept rows included, in one statement,
-- and a row sealed to a superseded key cannot be stored at all. The design sketched the two foreign keys on
-- user_id alone; the composite form is the same cascade with that guarantee added.
--
-- 🔑 THE RECIPIENT'S MEMBERSHIP, NOT THE SENDER'S. (organization_id, recipient_id) references
-- organization_members with ON DELETE CASCADE, so whatever deletes a membership (remove, leave, the erase,
-- a team deletion) deletes what was sealed FOR that person in that team: a former member reads no one.
-- There is deliberately NO such key on the sender (ruling R54): what a person sealed for the remaining
-- members outlives their membership, so the activity log and Connected assistants keep naming them.
--
-- 🔑 sender_left_at IS KEPT TRUE BY TWO TRIGGERS on organization_members, not by a call in each code path
-- (the 240 shape): AFTER DELETE stamps the rows a departing member sent in that team, AFTER INSERT clears the
-- stamp of a member who joins again. Every membership writer and every cascade is covered, inside the same
-- transaction. The insert half is not optional: a rejoining sender whose rows still carry matching tags
-- writes nothing (their browser re-seals only a missing or stale row), so without it a returning member's
-- rows would keep a stale stamp and be swept twelve months after a departure that no longer stands. The
-- retention sweep (cmd/retention-sweeps) deletes rows whose sender_left_at is older than 12 calendar months,
-- and both tables' rows whose person is erased (deleted_users), as the backstop of the erase step.
--
-- organizations(id) ON DELETE CASCADE removes a deleted team's rows, kept ones included (the 200 shape).
--
-- INDEXES. The primary key serves a sender's rows in a team (the directory's `mine`, the stamp triggers) and
-- the organizations cascade; (recipient_id, organization_id) serves the directory's `for_me`, the membership
-- cascade and the recipient key's cascade; (sender_id) serves the sender key's cascade and DELETE
-- /api/v1/me/team-names. The design sketched (organization_id, sender_id), which the primary key already is.
--
-- LOCK: the foreign keys take SHARE ROW EXCLUSIVE on organizations and organization_members, and the two
-- CREATE TRIGGERs take it on organization_members again, which waits for in-flight writes to them and blocks
-- new ones while it waits; lock_timeout bounds it. Both tables are new, so nothing else is locked.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT,
-- INSERT, UPDATE and DELETE from pulse_owner's default privileges on public tables. The trigger functions run
-- as the role whose statement fires them, which is pulse-backend's: it already updates team_sealed_names.
-- The retention sweeps' login needs its own grants (internal/retention/sweeps.go, sweepGrantsSQL, copied to
-- Infra's pulse-retention-grant.sql) before a sweep image that sweeps these tables is pinned.
--
-- NOTHING WRITES THESE TABLES until REAUTH_CONSUME_PULSE_SECRET is set: no route is mounted at all without
-- it, and the erase step and the sweep find nothing to delete.
--
-- ROLLBACK: rollback/260_rollback_team_names.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS team_identity_keys (
    user_id            UUID        PRIMARY KEY, -- ciphera-id user id (no cross-database foreign key, as everywhere)
    public_key         BYTEA       NOT NULL UNIQUE CHECK (octet_length(public_key) = 65),
    key_id             BYTEA       NOT NULL CHECK (key_id = sha256(public_key)),
    sealed_private_key BYTEA       NOT NULL CHECK (octet_length(sealed_private_key) = 219),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The target of team_sealed_names' two key references. user_id alone is already unique.
    CONSTRAINT team_identity_keys_user_key UNIQUE (user_id, key_id)
);

CREATE TABLE IF NOT EXISTS team_sealed_names (
    organization_id  UUID        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    sender_id        UUID        NOT NULL,
    recipient_id     UUID        NOT NULL,
    sender_key_id    BYTEA       NOT NULL CHECK (octet_length(sender_key_id) = 32),
    recipient_key_id BYTEA       NOT NULL CHECK (octet_length(recipient_key_id) = 32),
    name_tag         BYTEA       NOT NULL CHECK (octet_length(name_tag) = 16),
    sealed           BYTEA       NOT NULL CHECK (octet_length(sealed) = 594),
    sealed_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    sender_left_at   TIMESTAMPTZ NULL,
    PRIMARY KEY (organization_id, sender_id, recipient_id),
    CONSTRAINT team_sealed_names_two_people CHECK (sender_id <> recipient_id),
    CONSTRAINT team_sealed_names_sender_key FOREIGN KEY (sender_id, sender_key_id)
        REFERENCES team_identity_keys (user_id, key_id) ON DELETE CASCADE,
    CONSTRAINT team_sealed_names_recipient_key FOREIGN KEY (recipient_id, recipient_key_id)
        REFERENCES team_identity_keys (user_id, key_id) ON DELETE CASCADE,
    CONSTRAINT team_sealed_names_recipient_member FOREIGN KEY (organization_id, recipient_id)
        REFERENCES organization_members (organization_id, user_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_team_sealed_names_recipient ON team_sealed_names (recipient_id, organization_id);
CREATE INDEX IF NOT EXISTS idx_team_sealed_names_sender ON team_sealed_names (sender_id);
CREATE INDEX IF NOT EXISTS idx_team_sealed_names_left ON team_sealed_names (sender_left_at) WHERE sender_left_at IS NOT NULL;

CREATE OR REPLACE FUNCTION team_sealed_names_stamp_departure() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_sealed_names SET sender_left_at = now()
     WHERE organization_id = OLD.organization_id AND sender_id = OLD.user_id AND sender_left_at IS NULL;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION team_sealed_names_clear_departure() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_sealed_names SET sender_left_at = NULL
     WHERE organization_id = NEW.organization_id AND sender_id = NEW.user_id AND sender_left_at IS NOT NULL;
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS organization_members_stamp_team_names ON organization_members;
CREATE TRIGGER organization_members_stamp_team_names
    AFTER DELETE ON organization_members
    FOR EACH ROW EXECUTE FUNCTION team_sealed_names_stamp_departure();

DROP TRIGGER IF EXISTS organization_members_clear_team_names ON organization_members;
CREATE TRIGGER organization_members_clear_team_names
    AFTER INSERT ON organization_members
    FOR EACH ROW EXECUTE FUNCTION team_sealed_names_clear_departure();

COMMENT ON TABLE team_identity_keys IS
    'Team names (migration 260): one P-256 public key per person, its SHA-256 as key_id, and the private key sealed under the person''s vault key (Tessera envelope, context pulse/team-names/v1/identity). The server cannot open it. Deleting the row cascades every sealed name to or from the person.';
COMMENT ON TABLE team_sealed_names IS
    'Team names (migration 260): a sender''s display name sealed to one teammate''s key (HPKE auth mode, padded, 594 bytes), unreadable by the server. Rows sealed for a person go with their membership; rows they sealed for others are stamped sender_left_at when they leave and swept 12 months later.';
COMMENT ON COLUMN team_sealed_names.sender_left_at IS
    'When the sender''s membership of this team ended (set and cleared by triggers on organization_members); NULL while they are a member. The retention sweep deletes the row 12 calendar months after it.';
