-- 264_team_emails.sql — team members' email addresses, end-to-end encrypted for the team's owners and admins
-- (design an internal note §16, rulings R73 to R77).
--
--   team_sealed_emails  one row per (team, sender, recipient): the sender's email address sealed to the
--                       recipient's public key (HPKE auth mode, info "pulse/team-emails/v1", padded as a name
--                       is, 594 bytes always), and a 16-byte tag only the sender's own browsers can recompute.
--                       The recipient is an owner or an admin of the team. Nothing here is readable by the
--                       server, and a row's size does not say which of the two kinds of row it is.
--
-- 🔑 SHAPED AS team_sealed_names (migration 260), for the same reasons, which 260's header gives in full: both
-- people reference team_identity_keys on (user, key id) with ON DELETE CASCADE, so a reset or an erasure removes
-- every row of the key in both directions and a row sealed to a superseded key cannot be stored; the
-- RECIPIENT's membership references organization_members with ON DELETE CASCADE, so the rows sealed for a
-- person go when they leave or are removed; and there is deliberately NO such key on the sender (R75): what a
-- person sealed for the owners and admins is kept after they leave, so the activity log can still show a
-- former member's address beside their name, for up to 12 calendar months.
--
-- 🔑 ONLY AN OWNER OR AN ADMIN HOLDS A ROW, AND A TRIGGER KEEPS IT SO. AFTER UPDATE OF role_id on
-- organization_members, when the new role is neither owner nor admin, the rows sealed FOR that person in that
-- team are deleted, in the same transaction. In Postgres, so every path that changes a role obeys it: the role
-- route, the customer's ownership transfer and Warden's promotion (each makes the old owner a member), and any
-- path added later. The write route (PutTeamSealedEmails) refuses a recipient who is not an owner or admin now
-- (not_admin), with the recipient's membership locked FOR SHARE, which a role UPDATE (FOR NO KEY UPDATE) must
-- wait for; the trigger covers the other order. A promotion writes nothing: the members' browsers seal to the
-- new admin at their next visit.
--
-- 🔑 sender_left_at IS KEPT TRUE BY 260's TWO MEMBERSHIP TRIGGERS. Their functions are replaced below with
-- their 260 bodies verbatim plus the same statement for this table: AFTER DELETE stamps the rows a departing
-- member sent in that team, AFTER INSERT clears the stamp of a member who joins again. The triggers are not
-- touched, and the functions keep their 260 names, which a trigger references. The retention sweep
-- (cmd/retention-sweeps) deletes rows whose sender_left_at is older than 12 calendar months, and rows whose
-- person is erased (deleted_users), as the backstop of the erase step.
--
-- organizations(id) ON DELETE CASCADE removes a deleted team's rows, kept ones included.
--
-- INDEXES, as 260's. The primary key serves a sender's rows in a team (the directory's `mine`, the stamp
-- triggers) and the organizations cascade; (recipient_id, organization_id) serves the directory's `for_me`,
-- the membership cascade, the role trigger and the recipient key's cascade; (sender_id) serves the sender
-- key's cascade.
--
-- LOCK: the foreign keys take SHARE ROW EXCLUSIVE on organizations, organization_members and
-- team_identity_keys, and CREATE TRIGGER takes it on organization_members again, which waits for in-flight
-- writes to them and blocks new ones while it waits; lock_timeout bounds it. The table is new; replacing a
-- function locks no table.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT,
-- INSERT, UPDATE and DELETE from pulse_owner's default privileges on public tables, as for 260's tables. The
-- trigger functions run as the role whose statement fires them, which is pulse-backend's: it writes this
-- table and reads organization_roles. The retention sweeps' login needs its own grant (internal/retention/
-- sweeps.go, sweepGrantsSQL, copied to Infra's pulse-retention-grant.sql) before a sweep image that sweeps
-- this table is pinned.
--
-- NOTHING WRITES THIS TABLE until its routes are mounted, only beside the team-names routes (so only once
-- REAUTH_CONSUME_PULSE_SECRET is set); until then the triggers, the erase step and the sweep find nothing to
-- change.
--
-- ROLLBACK: rollback/264_rollback_team_emails.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS team_sealed_emails (
    organization_id  UUID        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    sender_id        UUID        NOT NULL,
    recipient_id     UUID        NOT NULL,
    sender_key_id    BYTEA       NOT NULL CHECK (octet_length(sender_key_id) = 32),
    recipient_key_id BYTEA       NOT NULL CHECK (octet_length(recipient_key_id) = 32),
    email_tag        BYTEA       NOT NULL CHECK (octet_length(email_tag) = 16),
    sealed           BYTEA       NOT NULL CHECK (octet_length(sealed) = 594),
    sealed_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    sender_left_at   TIMESTAMPTZ NULL,
    PRIMARY KEY (organization_id, sender_id, recipient_id),
    CONSTRAINT team_sealed_emails_two_people CHECK (sender_id <> recipient_id),
    CONSTRAINT team_sealed_emails_sender_key FOREIGN KEY (sender_id, sender_key_id)
        REFERENCES team_identity_keys (user_id, key_id) ON DELETE CASCADE,
    CONSTRAINT team_sealed_emails_recipient_key FOREIGN KEY (recipient_id, recipient_key_id)
        REFERENCES team_identity_keys (user_id, key_id) ON DELETE CASCADE,
    CONSTRAINT team_sealed_emails_recipient_member FOREIGN KEY (organization_id, recipient_id)
        REFERENCES organization_members (organization_id, user_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_team_sealed_emails_recipient ON team_sealed_emails (recipient_id, organization_id);
CREATE INDEX IF NOT EXISTS idx_team_sealed_emails_sender ON team_sealed_emails (sender_id);
CREATE INDEX IF NOT EXISTS idx_team_sealed_emails_left ON team_sealed_emails (sender_left_at) WHERE sender_left_at IS NOT NULL;

-- 260's departure and rejoin functions, each with the same statement for team_sealed_emails added.
CREATE OR REPLACE FUNCTION team_sealed_names_stamp_departure() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_sealed_names SET sender_left_at = now()
     WHERE organization_id = OLD.organization_id AND sender_id = OLD.user_id AND sender_left_at IS NULL;
    UPDATE team_sealed_emails SET sender_left_at = now()
     WHERE organization_id = OLD.organization_id AND sender_id = OLD.user_id AND sender_left_at IS NULL;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION team_sealed_names_clear_departure() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_sealed_names SET sender_left_at = NULL
     WHERE organization_id = NEW.organization_id AND sender_id = NEW.user_id AND sender_left_at IS NOT NULL;
    UPDATE team_sealed_emails SET sender_left_at = NULL
     WHERE organization_id = NEW.organization_id AND sender_id = NEW.user_id AND sender_left_at IS NOT NULL;
    RETURN NULL;
END;
$$;

-- The role trigger. A role is read by slug through its row, as the members route reads it
-- (GetOrgMemberRoleSlug); a membership with no role, or a role that is neither owner nor admin, holds no row.
CREATE OR REPLACE FUNCTION team_sealed_emails_drop_for_non_admin() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM team_sealed_emails
     WHERE organization_id = NEW.organization_id AND recipient_id = NEW.user_id
       AND NOT EXISTS (SELECT 1 FROM organization_roles r WHERE r.id = NEW.role_id AND r.slug IN ('owner', 'admin'));
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS organization_members_role_team_emails ON organization_members;
CREATE TRIGGER organization_members_role_team_emails
    AFTER UPDATE OF role_id ON organization_members
    FOR EACH ROW WHEN (OLD.role_id IS DISTINCT FROM NEW.role_id)
    EXECUTE FUNCTION team_sealed_emails_drop_for_non_admin();

COMMENT ON TABLE team_sealed_emails IS
    'Team emails (migration 264): a sender''s email address sealed to one owner''s or admin''s key (HPKE auth mode, info pulse/team-emails/v1, padded, 594 bytes), unreadable by the server. Rows sealed for a person go with their membership and when their role stops being owner or admin; rows they sealed for others are stamped sender_left_at when they leave and swept 12 months later.';
COMMENT ON COLUMN team_sealed_emails.sender_left_at IS
    'When the sender''s membership of this team ended (set and cleared by triggers on organization_members); NULL while they are a member. The retention sweep deletes the row 12 calendar months after it.';
