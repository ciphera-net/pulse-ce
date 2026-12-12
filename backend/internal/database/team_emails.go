package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lib/pq"
)

// Team members' email addresses, end-to-end encrypted for the team's owners and admins (migration 264;
// design an internal note §16). The same keys, the same row size and the
// same rules as the team names in team_names.go, with one more: a row is only ever sealed FOR an owner or an
// admin. Every value here is a key id, a tag or ciphertext: the server reads none of them, and nothing in this
// file logs or formats one into an error.
//
// 🔑 WHO MAY RECEIVE A ROW IS DECIDED UNDER A LOCK A ROLE CHANGE MUST WAIT FOR. PutTeamSealedEmails locks each
// recipient's membership FOR SHARE, not the FOR KEY SHARE the names write takes: a plain UPDATE of role_id
// takes FOR NO KEY UPDATE, which FOR KEY SHARE does not block, so only FOR SHARE keeps a demotion from landing
// between the role check and the insert. A demotion that lands first is waited for, and then seen; one that
// comes after the write finds its rows and the role trigger of migration 264 deletes them.

// TeamEmailNotAdmin is the refusal of a recipient who is a member but neither an owner nor an admin now. The
// write's other two refusals are the names write's (TeamNameNotMember, TeamNameStaleKey).
const TeamEmailNotAdmin = "not_admin"

// TeamEmailRefusal is an entry PutTeamSealedEmails refused, and why: the names write's shape.
type TeamEmailRefusal = TeamNameRefusal

// TeamEmailEntry is one row the caller seals for an owner or an admin.
type TeamEmailEntry struct {
	RecipientID    string
	RecipientKeyID []byte
	SenderKeyID    []byte
	EmailTag       []byte
	Sealed         []byte
}

// TeamSealedEmailMine is the metadata of a row the caller sealed and SHA-256 of the row as stored, computed by
// the query: the email tag binds that hash, never the ciphertext (design §16.2).
type TeamSealedEmailMine struct {
	RecipientID    string
	RecipientKeyID []byte
	EmailTag       []byte
	SealedHash     []byte
}

// TeamEmailsDirectory is GET /api/v1/organizations/:id/team-emails, read in one snapshot.
type TeamEmailsDirectory struct {
	// Keys are the public keys of every person the directory names, and of nobody else: each recipient, and
	// each sender of a row in ForMe (a former member's included, while a row of theirs is kept for the caller).
	Keys []TeamDirectoryKey
	// Recipients are the ids of the owners and admins with a key, the caller left out.
	Recipients []string
	// ForMe are the rows sealed for the caller; empty unless the caller is an owner or an admin.
	ForMe []TeamSealedForMe
	// Mine are the caller's own rows.
	Mine []TeamSealedEmailMine
}

// isTeamEmailRecipientRole is the one rule of who may hold a row: an owner or an admin. Migration 264's role
// trigger states the same rule in SQL.
func isTeamEmailRecipientRole(slug string) bool { return slug == "owner" || slug == "admin" }

// DeleteTeamSealedEmailsBySender deletes every email row the person sealed, in every team, current or left:
// they took their address back (DELETE /api/v1/me/team-emails), the twin of DeleteTeamSealedNamesBySender.
// Rows sealed FOR the person are not theirs to delete.
func (c *Client) DeleteTeamSealedEmailsBySender(ctx context.Context, senderID string) (int64, error) {
	return c.execCount(ctx, `DELETE FROM team_sealed_emails WHERE sender_id = $1`, senderID, "delete sealed emails by sender")
}

// GetTeamEmailsDirectory reads a team's email directory for the caller in one snapshot (REPEATABLE READ), so
// the lists agree with each other. The caller's membership is the route's to check, and so is their role:
// ownerOrAdmin is what the route read, and only then is ForMe read at all.
//
//   - Recipients: every current owner and admin with a key, except the caller (nobody seals for themselves,
//     and the write refuses a row to oneself).
//   - ForMe: the rows sealed for the caller, kept rows of former members included (R75).
//   - Keys: the public key of each recipient and of each sender in ForMe, read in the same snapshot, so the
//     feature needs nothing from the team-names directory (whose former members' keys follow kept NAME rows:
//     a former member who never set a name would otherwise leave email rows nobody could open). A key names
//     only people the directory already names.
//   - Mine: the metadata of the rows the caller sealed.
//
// Erased people (deleted_users) are left out: their rows are on their way out.
func (c *Client) GetTeamEmailsDirectory(ctx context.Context, orgID, userID string, ownerOrAdmin bool) (*TeamEmailsDirectory, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("team emails directory: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var members int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM organization_members WHERE organization_id = $1`, orgID).Scan(&members); err != nil {
		return nil, fmt.Errorf("team emails directory: count members: %w", err)
	}
	if members > TeamNamesMaxMembers {
		return nil, ErrTeamTooLarge
	}

	dir := &TeamEmailsDirectory{Keys: []TeamDirectoryKey{}, Recipients: []string{}, ForMe: []TeamSealedForMe{}, Mine: []TeamSealedEmailMine{}}
	recipients, err := tx.QueryContext(ctx, `
		SELECT m.user_id
		  FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1 AND r.slug IN ('owner', 'admin') AND m.user_id <> $2
		   AND EXISTS (SELECT 1 FROM team_identity_keys k WHERE k.user_id = m.user_id)
		   AND NOT EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = m.user_id)
		 ORDER BY m.user_id`, orgID, userID)
	if err != nil {
		return nil, fmt.Errorf("team emails directory: recipients: %w", err)
	}
	for recipients.Next() {
		var id string
		if err := recipients.Scan(&id); err != nil {
			recipients.Close()
			return nil, fmt.Errorf("team emails directory: recipients: %w", err)
		}
		dir.Recipients = append(dir.Recipients, id)
	}
	if err := closeRows(recipients); err != nil {
		return nil, fmt.Errorf("team emails directory: recipients: %w", err)
	}

	if ownerOrAdmin {
		forMe, err := tx.QueryContext(ctx, `
			SELECT e.sender_id, e.sender_key_id, e.recipient_key_id, e.sealed
			  FROM team_sealed_emails e
			 WHERE e.organization_id = $1 AND e.recipient_id = $2
			   AND NOT EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = e.sender_id)
			 ORDER BY e.sender_id`, orgID, userID)
		if err != nil {
			return nil, fmt.Errorf("team emails directory: for me: %w", err)
		}
		for forMe.Next() {
			var r TeamSealedForMe
			if err := forMe.Scan(&r.SenderID, &r.SenderKeyID, &r.RecipientKeyID, &r.Sealed); err != nil {
				forMe.Close()
				return nil, fmt.Errorf("team emails directory: for me: %w", err)
			}
			dir.ForMe = append(dir.ForMe, r)
		}
		if err := closeRows(forMe); err != nil {
			return nil, fmt.Errorf("team emails directory: for me: %w", err)
		}
	}

	// The keys of exactly the people named above. Every one of them has a key row: a recipient by the query's
	// own condition, a sender of a row in ForMe by the row's foreign key on (sender, sender key id).
	named := make([]string, 0, len(dir.Recipients)+len(dir.ForMe))
	named = append(named, dir.Recipients...)
	for _, r := range dir.ForMe {
		named = append(named, r.SenderID)
	}
	if len(named) > 0 {
		keys, err := tx.QueryContext(ctx, `
			SELECT k.user_id, k.public_key FROM team_identity_keys k
			 WHERE k.user_id = ANY($1::uuid[])
			 ORDER BY k.user_id`, pq.Array(named))
		if err != nil {
			return nil, fmt.Errorf("team emails directory: keys: %w", err)
		}
		for keys.Next() {
			var k TeamDirectoryKey
			if err := keys.Scan(&k.UserID, &k.PublicKey); err != nil {
				keys.Close()
				return nil, fmt.Errorf("team emails directory: keys: %w", err)
			}
			dir.Keys = append(dir.Keys, k)
		}
		if err := closeRows(keys); err != nil {
			return nil, fmt.Errorf("team emails directory: keys: %w", err)
		}
	}

	mine, err := tx.QueryContext(ctx, `
		SELECT e.recipient_id, e.recipient_key_id, e.email_tag, sha256(e.sealed)
		  FROM team_sealed_emails e
		 WHERE e.organization_id = $1 AND e.sender_id = $2
		 ORDER BY e.recipient_id`, orgID, userID)
	if err != nil {
		return nil, fmt.Errorf("team emails directory: mine: %w", err)
	}
	for mine.Next() {
		var r TeamSealedEmailMine
		if err := mine.Scan(&r.RecipientID, &r.RecipientKeyID, &r.EmailTag, &r.SealedHash); err != nil {
			mine.Close()
			return nil, fmt.Errorf("team emails directory: mine: %w", err)
		}
		dir.Mine = append(dir.Mine, r)
	}
	if err := closeRows(mine); err != nil {
		return nil, fmt.Errorf("team emails directory: mine: %w", err)
	}
	return dir, nil
}

// PutTeamSealedEmails writes the caller's email rows for a team, all or nothing (design §16.3). It locks and
// checks, in this order: the caller is a member (else ErrNotTeamMember, nothing written); the team is not over
// TeamNamesMaxMembers (else ErrTeamTooLarge); then, per entry, the recipient is a member now (else not_member)
// and an owner or an admin now (else not_admin), and both key ids are the two people's current ones (else
// stale_key). Any refusal writes nothing and returns every refused entry. Otherwise every entry is upserted
// with the caller as sender and sender_left_at cleared.
//
// The caller has checked each entry's shape, that no recipient appears twice and that none is the caller.
func (c *Client) PutTeamSealedEmails(ctx context.Context, orgID, senderID string, entries []TeamEmailEntry) ([]TeamEmailRefusal, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	// One order for every writer: two tabs of one person upserting the same rows in different orders would
	// otherwise deadlock on each other's row locks.
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b TeamEmailEntry) int { return strings.Compare(a.RecipientID, b.RecipientID) })
	var refused []TeamEmailRefusal
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		// The caller's own membership, locked as the names write locks it: a leave or a removal racing this
		// write waits for it, and its trigger then stamps what this wrote (migrations 260 and 264).
		var one int
		err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM organization_members
			 WHERE organization_id = $1 AND user_id = $2
			   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = $2)
			   FOR KEY SHARE`, orgID, senderID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotTeamMember
		}
		if err != nil {
			return fmt.Errorf("lock caller membership: %w", err)
		}
		var members int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM organization_members WHERE organization_id = $1`, orgID).Scan(&members); err != nil {
			return fmt.Errorf("count members: %w", err)
		}
		if members > TeamNamesMaxMembers {
			return ErrTeamTooLarge
		}

		recipients := make([]string, len(entries))
		for i, e := range entries {
			recipients[i] = e.RecipientID
		}
		roles, err := lockedMemberRoles(ctx, tx, orgID, recipients)
		if err != nil {
			return err
		}
		keyIDs, err := lockedKeyIDs(ctx, tx, append([]string{senderID}, recipients...))
		if err != nil {
			return err
		}
		senderKey := keyIDs[senderID]
		for _, e := range entries {
			slug, member := roles[e.RecipientID]
			switch {
			case !member:
				refused = append(refused, TeamEmailRefusal{RecipientID: e.RecipientID, Reason: TeamNameNotMember})
			case !isTeamEmailRecipientRole(slug):
				refused = append(refused, TeamEmailRefusal{RecipientID: e.RecipientID, Reason: TeamEmailNotAdmin})
			case senderKey == "" || string(e.SenderKeyID) != senderKey ||
				keyIDs[e.RecipientID] == "" || string(e.RecipientKeyID) != keyIDs[e.RecipientID]:
				refused = append(refused, TeamEmailRefusal{RecipientID: e.RecipientID, Reason: TeamNameStaleKey})
			}
		}
		if len(refused) > 0 {
			return nil // nothing was written: committing only releases the locks
		}

		senderKeys, recipientKeys, tags, sealed := make([][]byte, len(entries)), make([][]byte, len(entries)), make([][]byte, len(entries)), make([][]byte, len(entries))
		for i, e := range entries {
			senderKeys[i], recipientKeys[i], tags[i], sealed[i] = e.SenderKeyID, e.RecipientKeyID, e.EmailTag, e.Sealed
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO team_sealed_emails
			       (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed, sealed_at, sender_left_at)
			SELECT $1, $2, e.recipient_id, e.sender_key_id, e.recipient_key_id, e.email_tag, e.sealed, now(), NULL
			  FROM unnest($3::uuid[], $4::bytea[], $5::bytea[], $6::bytea[], $7::bytea[])
			       AS e(recipient_id, sender_key_id, recipient_key_id, email_tag, sealed)
			ON CONFLICT (organization_id, sender_id, recipient_id) DO UPDATE
			   SET sender_key_id    = EXCLUDED.sender_key_id,
			       recipient_key_id = EXCLUDED.recipient_key_id,
			       email_tag        = EXCLUDED.email_tag,
			       sealed           = EXCLUDED.sealed,
			       sealed_at        = EXCLUDED.sealed_at,
			       sender_left_at   = NULL`,
			orgID, senderID, pq.Array(recipients), pq.ByteaArray(senderKeys), pq.ByteaArray(recipientKeys),
			pq.ByteaArray(tags), pq.ByteaArray(sealed)); err != nil {
			return fmt.Errorf("upsert: %w", err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotTeamMember) || errors.Is(err, ErrTeamTooLarge) {
			return nil, err
		}
		return nil, fmt.Errorf("put team sealed emails: %w", err)
	}
	if len(refused) > 0 {
		return refused, nil
	}
	return nil, nil
}

// lockedMemberRoles locks the memberships of ids in the team FOR SHARE and returns each member's role slug
// ("" for a membership whose role has none). An erased person is not a member.
//
// 🔴 FOR SHARE, NOT lockedMembers' FOR KEY SHARE (design §16.3): a plain UPDATE of role_id takes FOR NO KEY
// UPDATE, which FOR KEY SHARE does not block, so a demotion could commit between this check and the insert and
// its trigger would find nothing yet to delete. The slugs are read in a SECOND statement, after the lock: when
// the lock had to wait for a role change, READ COMMITTED returns the row at its new version, but a join would
// pair it with the role row it read before waiting, which is the role the person no longer holds.
func lockedMemberRoles(ctx context.Context, tx *sql.Tx, orgID string, ids []string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.user_id, m.role_id FROM organization_members m
		 WHERE m.organization_id = $1 AND m.user_id = ANY($2::uuid[])
		   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = m.user_id)
		   FOR SHARE`, orgID, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("lock recipient memberships: %w", err)
	}
	roleOf := map[string]string{}
	var roleIDs []string
	for rows.Next() {
		var id string
		var roleID sql.NullString
		if err := rows.Scan(&id, &roleID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lock recipient memberships: %w", err)
		}
		roleOf[id] = roleID.String
		if roleID.Valid {
			roleIDs = append(roleIDs, roleID.String)
		}
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("lock recipient memberships: %w", err)
	}

	slugOf := map[string]string{}
	if len(roleIDs) > 0 {
		roles, err := tx.QueryContext(ctx, `SELECT id, slug FROM organization_roles WHERE id = ANY($1::uuid[])`, pq.Array(roleIDs))
		if err != nil {
			return nil, fmt.Errorf("read recipient roles: %w", err)
		}
		for roles.Next() {
			var id, slug string
			if err := roles.Scan(&id, &slug); err != nil {
				roles.Close()
				return nil, fmt.Errorf("read recipient roles: %w", err)
			}
			slugOf[id] = slug
		}
		if err := closeRows(roles); err != nil {
			return nil, fmt.Errorf("read recipient roles: %w", err)
		}
	}
	out := make(map[string]string, len(roleOf))
	for id, roleID := range roleOf {
		out[id] = slugOf[roleID]
	}
	return out, nil
}
