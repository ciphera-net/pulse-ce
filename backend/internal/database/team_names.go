package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

// End-to-end encrypted team names (migration 260; design
// an internal note §5, §6). Every value here is a public key, a key
// id, a tag or ciphertext: the server reads none of them, and nothing in this file logs or formats one
// into an error.
//
// 🔑 WHO MAY WRITE WHAT IS DECIDED IN ONE TRANSACTION, UNDER ROW LOCKS. A sealed row is only ever
// written for the caller as sender, to a recipient who is a member now, with the key ids that are both
// people's keys now. PutTeamSealedNames locks the caller's membership, every recipient's membership and
// every key row it relies on (FOR KEY SHARE) before it checks them, so a removal, a leave or a key reset
// that races the write waits for it and then cascades what it wrote, instead of failing it with a
// foreign-key error halfway through a batch.

// TeamNamesMaxMembers is the largest team that gets a directory in v1 (design §6.5): a bigger one is
// answered ErrTeamTooLarge and its browsers show ids.
const TeamNamesMaxMembers = 500

// Why a sealed row was refused (design §6.2's 409 reasons).
const (
	TeamNameStaleKey  = "stale_key"
	TeamNameNotMember = "not_member"
)

var (
	// ErrTeamKeyInUse is a public key another person already published. Rows sealed to it would bind
	// the caller's own id, so only a key nobody holds could open them; the constraint just keeps the
	// directory unambiguous.
	ErrTeamKeyInUse = errors.New("team names: the public key is already published")
	// ErrNotTeamMember is a caller who is not a member of the team (any more).
	ErrNotTeamMember = errors.New("team names: not a member of the team")
	// ErrTeamTooLarge is a team over TeamNamesMaxMembers.
	ErrTeamTooLarge = errors.New("team names: the team is too large for a directory")
)

// TeamIdentityKey is one person's published key and their sealed private key.
type TeamIdentityKey struct {
	UserID           string
	PublicKey        []byte
	KeyID            []byte
	SealedPrivateKey []byte
	CreatedAt        time.Time
}

// TeamDirectoryKey is a public key the directory serves: every current member's, and those of former
// members whose rows to the caller are kept.
type TeamDirectoryKey struct {
	UserID    string
	PublicKey []byte
}

// TeamSealedForMe is a row sealed for the caller.
type TeamSealedForMe struct {
	SenderID       string
	SenderKeyID    []byte
	RecipientKeyID []byte
	Sealed         []byte
}

// TeamSealedMine is the metadata of a row the caller sealed and SHA-256 of the row as stored, computed by
// the query: enough for their browser to tell a current row from a stale or foreign one (design §5.3),
// since the name tag binds the team and that hash, never the ciphertext.
type TeamSealedMine struct {
	RecipientID    string
	RecipientKeyID []byte
	NameTag        []byte
	SealedHash     []byte
}

// TeamNamesDirectory is GET /api/v1/organizations/:id/team-names, read in one snapshot.
type TeamNamesDirectory struct {
	Keys  []TeamDirectoryKey
	ForMe []TeamSealedForMe
	Mine  []TeamSealedMine
}

// TeamNameEntry is one row the caller seals for a recipient.
type TeamNameEntry struct {
	RecipientID    string
	RecipientKeyID []byte
	SenderKeyID    []byte
	NameTag        []byte
	Sealed         []byte
}

// TeamNameRefusal is an entry PutTeamSealedNames refused, and why (TeamNameStaleKey, TeamNameNotMember).
type TeamNameRefusal struct {
	RecipientID string `json:"recipient_id"`
	Reason      string `json:"reason"`
}

// TeamNamesErasure is what the erase step (or a key reset) removed: the key row, and the sealed names and
// sealed emails (migration 264) sent and received.
type TeamNamesErasure struct {
	Keys           int64
	SentRows       int64
	ReceivedRows   int64
	EmailsSent     int64
	EmailsReceived int64
}

// TeamNamesCounts are the gauges' numbers: counts only, nothing per team or person. EmailRows and
// EmailKeptRows are team_sealed_emails' (migration 264); the keys are shared by both kinds of row.
type TeamNamesCounts struct {
	Keys          int64
	Rows          int64
	KeptRows      int64
	EmailRows     int64
	EmailKeptRows int64
}

const teamIdentityKeyColumns = `user_id, public_key, key_id, sealed_private_key, created_at`

func scanTeamIdentityKey(row interface{ Scan(...any) error }) (*TeamIdentityKey, error) {
	var k TeamIdentityKey
	if err := row.Scan(&k.UserID, &k.PublicKey, &k.KeyID, &k.SealedPrivateKey, &k.CreatedAt); err != nil {
		return nil, err
	}
	return &k, nil
}

// GetTeamIdentityKey returns the person's key row, or nil when they have none.
func (c *Client) GetTeamIdentityKey(ctx context.Context, userID string) (*TeamIdentityKey, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	k, err := scanTeamIdentityKey(c.getDB().QueryRowContext(ctx,
		`SELECT `+teamIdentityKeyColumns+` FROM team_identity_keys WHERE user_id = $1`, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get team identity key: %w", err)
	}
	return k, nil
}

// TeamPublicKeyTaken reports whether someone other than userID already published publicKey. The key
// routes ask before they spend a re-auth token, so a key that cannot be stored never costs one.
func (c *Client) TeamPublicKeyTaken(ctx context.Context, publicKey []byte, userID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var taken bool
	if err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM team_identity_keys WHERE public_key = $1 AND user_id <> $2)`,
		publicKey, userID).Scan(&taken); err != nil {
		return false, fmt.Errorf("team public key taken: %w", err)
	}
	return taken, nil
}

// insertTeamIdentityKeySQL writes a person's first key and never overwrites one (ON CONFLICT DO
// NOTHING: the database, not a last writer, decides which key a person has). An erased person
// (deleted_users) gets none: the erase step removed their key and nothing may grow it back.
const insertTeamIdentityKeySQL = `
	INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key)
	SELECT $1, $2, $3, $4
	 WHERE NOT EXISTS (SELECT 1 FROM deleted_users WHERE user_id = $1)
	ON CONFLICT (user_id) DO NOTHING
	RETURNING ` + teamIdentityKeyColumns

func isTeamKeyInUse(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == "team_identity_keys_public_key_key"
}

// InsertTeamIdentityKey publishes a person's first key. created is false when another device's row
// already stood (or won a race): that row is returned and nothing was written. ErrUserErased when the
// person is erased, ErrTeamKeyInUse when someone else holds the public key.
func (c *Client) InsertTeamIdentityKey(ctx context.Context, userID string, publicKey, keyID, sealedPrivateKey []byte) (*TeamIdentityKey, bool, error) {
	qctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	k, err := scanTeamIdentityKey(c.getDB().QueryRowContext(qctx, insertTeamIdentityKeySQL, userID, publicKey, keyID, sealedPrivateKey))
	switch {
	case err == nil:
		return k, true, nil
	case isTeamKeyInUse(err):
		return nil, false, ErrTeamKeyInUse
	case !errors.Is(err, sql.ErrNoRows):
		return nil, false, fmt.Errorf("insert team identity key: %w", err)
	}
	// Nothing written: the person's row stands already, or they are erased.
	existing, err := c.GetTeamIdentityKey(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	if err := c.MembershipRefusal(ctx, userID); err != nil {
		return nil, false, err
	}
	return nil, false, errors.New("insert team identity key: nothing was written and no row stands")
}

// ResetTeamIdentityKey replaces a person's key in one transaction: the old row's delete cascades every
// row sealed to or by them, in every team, kept rows included, then the new key is inserted. Teammates
// re-seal to the new key at their next session. The counts are what the cascade removed.
func (c *Client) ResetTeamIdentityKey(ctx context.Context, userID string, publicKey, keyID, sealedPrivateKey []byte) (*TeamIdentityKey, TeamNamesErasure, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var (
		k       *TeamIdentityKey
		removed TeamNamesErasure
	)
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		if removed, err = deleteTeamNamesOf(ctx, tx, userID); err != nil {
			return err
		}
		k, err = scanTeamIdentityKey(tx.QueryRowContext(ctx, insertTeamIdentityKeySQL, userID, publicKey, keyID, sealedPrivateKey))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// The delete above emptied the conflict target, so only the tombstone guard can refuse.
			return ErrUserErased
		case isTeamKeyInUse(err):
			return ErrTeamKeyInUse
		case err != nil:
			return fmt.Errorf("insert: %w", err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrUserErased) || errors.Is(err, ErrTeamKeyInUse) {
			return nil, TeamNamesErasure{}, err
		}
		return nil, TeamNamesErasure{}, fmt.Errorf("reset team identity key: %w", err)
	}
	return k, removed, nil
}

// deleteTeamNamesOf deletes a person's key and every row sealed to or by them, names and emails, inside tx,
// counting each. The key row is locked FOR UPDATE first, which waits out any writer still inserting a row
// that names it (their foreign-key check holds FOR KEY SHARE on it) and keeps new ones out until tx ends,
// so the counts are exact. The key row's own cascade would remove the rows anyway: the explicit deletes
// are there to count them.
func deleteTeamNamesOf(ctx context.Context, tx *sql.Tx, userID string) (TeamNamesErasure, error) {
	var out TeamNamesErasure
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM team_identity_keys WHERE user_id = $1 FOR UPDATE`, userID); err != nil {
		return out, fmt.Errorf("lock key: %w", err)
	}
	for _, step := range []struct {
		stmt string
		into *int64
	}{
		{`DELETE FROM team_sealed_names WHERE sender_id = $1`, &out.SentRows},
		{`DELETE FROM team_sealed_names WHERE recipient_id = $1`, &out.ReceivedRows},
		{`DELETE FROM team_sealed_emails WHERE sender_id = $1`, &out.EmailsSent},
		{`DELETE FROM team_sealed_emails WHERE recipient_id = $1`, &out.EmailsReceived},
		{`DELETE FROM team_identity_keys WHERE user_id = $1`, &out.Keys},
	} {
		res, err := tx.ExecContext(ctx, step.stmt, userID)
		if err != nil {
			return out, fmt.Errorf("delete: %w", err)
		}
		if *step.into, err = res.RowsAffected(); err != nil {
			return out, fmt.Errorf("delete: rows affected: %w", err)
		}
	}
	return out, nil
}

// EraseTeamNames is the erase step (design §5.8, §16.5): the person's key row and every row sealed to or
// by them, names and emails, in every team, kept rows in teams they left included. Idempotent. Its caller
// treats a failure as fatal: the rows a person sent are readable by their former teammates, so an erasure
// that skipped them must be retried, not reported complete.
//
// lock_timeout bounds a wait on a writer holding the key row, so a stuck lock fails the call (and the
// caller retries) instead of holding it open.
func (c *Client) EraseTeamNames(ctx context.Context, userID string) (TeamNamesErasure, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var out TeamNamesErasure
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '3s'`); err != nil {
			return err
		}
		var err error
		out, err = deleteTeamNamesOf(ctx, tx, userID)
		return err
	})
	if err != nil {
		return TeamNamesErasure{}, fmt.Errorf("erase team names: %w", err)
	}
	return out, nil
}

// DeleteTeamSealedNamesBySender deletes every row the person sealed, in every team, current or left:
// they cleared their name (design §5.6), and this is how a former member takes it out of a team they
// left.
func (c *Client) DeleteTeamSealedNamesBySender(ctx context.Context, senderID string) (int64, error) {
	return c.execCount(ctx, `DELETE FROM team_sealed_names WHERE sender_id = $1`, senderID, "delete sealed names by sender")
}

// GetTeamNamesDirectory reads a team's directory for the caller in one snapshot (REPEATABLE READ), so
// the keys and the rows agree with each other. The caller's membership is the route's to check.
//
//   - Keys: every current member with a key (the caller included: their browsers compare it with their
//     own envelope), plus every former member who still has a kept row FOR THE CALLER, so the caller can
//     open it. A former member's key is served to nobody else.
//   - ForMe: the rows sealed for the caller.
//   - Mine: the metadata of the rows the caller sealed, with each row's ephemeral key (its bytes 1-65).
//
// Erased people (deleted_users) are left out: their rows are on their way out.
func (c *Client) GetTeamNamesDirectory(ctx context.Context, orgID, userID string) (*TeamNamesDirectory, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("team names directory: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var members int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM organization_members WHERE organization_id = $1`, orgID).Scan(&members); err != nil {
		return nil, fmt.Errorf("team names directory: count members: %w", err)
	}
	if members > TeamNamesMaxMembers {
		return nil, ErrTeamTooLarge
	}

	dir := &TeamNamesDirectory{Keys: []TeamDirectoryKey{}, ForMe: []TeamSealedForMe{}, Mine: []TeamSealedMine{}}
	keys, err := tx.QueryContext(ctx, `
		SELECT k.user_id, k.public_key
		  FROM team_identity_keys k
		 WHERE (k.user_id IN (SELECT m.user_id FROM organization_members m WHERE m.organization_id = $1)
		        OR k.user_id IN (SELECT n.sender_id FROM team_sealed_names n
		                          WHERE n.organization_id = $1 AND n.recipient_id = $2))
		   AND NOT EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = k.user_id)
		 ORDER BY k.user_id`, orgID, userID)
	if err != nil {
		return nil, fmt.Errorf("team names directory: keys: %w", err)
	}
	for keys.Next() {
		var k TeamDirectoryKey
		if err := keys.Scan(&k.UserID, &k.PublicKey); err != nil {
			keys.Close()
			return nil, fmt.Errorf("team names directory: keys: %w", err)
		}
		dir.Keys = append(dir.Keys, k)
	}
	if err := closeRows(keys); err != nil {
		return nil, fmt.Errorf("team names directory: keys: %w", err)
	}

	forMe, err := tx.QueryContext(ctx, `
		SELECT n.sender_id, n.sender_key_id, n.recipient_key_id, n.sealed
		  FROM team_sealed_names n
		 WHERE n.organization_id = $1 AND n.recipient_id = $2
		   AND NOT EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = n.sender_id)
		 ORDER BY n.sender_id`, orgID, userID)
	if err != nil {
		return nil, fmt.Errorf("team names directory: for me: %w", err)
	}
	for forMe.Next() {
		var r TeamSealedForMe
		if err := forMe.Scan(&r.SenderID, &r.SenderKeyID, &r.RecipientKeyID, &r.Sealed); err != nil {
			forMe.Close()
			return nil, fmt.Errorf("team names directory: for me: %w", err)
		}
		dir.ForMe = append(dir.ForMe, r)
	}
	if err := closeRows(forMe); err != nil {
		return nil, fmt.Errorf("team names directory: for me: %w", err)
	}

	mine, err := tx.QueryContext(ctx, `
		SELECT n.recipient_id, n.recipient_key_id, n.name_tag, sha256(n.sealed)
		  FROM team_sealed_names n
		 WHERE n.organization_id = $1 AND n.sender_id = $2
		 ORDER BY n.recipient_id`, orgID, userID)
	if err != nil {
		return nil, fmt.Errorf("team names directory: mine: %w", err)
	}
	for mine.Next() {
		var r TeamSealedMine
		if err := mine.Scan(&r.RecipientID, &r.RecipientKeyID, &r.NameTag, &r.SealedHash); err != nil {
			mine.Close()
			return nil, fmt.Errorf("team names directory: mine: %w", err)
		}
		dir.Mine = append(dir.Mine, r)
	}
	if err := closeRows(mine); err != nil {
		return nil, fmt.Errorf("team names directory: mine: %w", err)
	}
	return dir, nil
}

func closeRows(rows *sql.Rows) error {
	err := rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return err
}

// PutTeamSealedNames writes the caller's rows for a team, all or nothing (design §6.2). It locks and
// checks, in this order: the caller is a member (else ErrNotTeamMember, nothing written); the team is
// not over TeamNamesMaxMembers (else ErrTeamTooLarge); then, per entry, the recipient is a member now
// (else not_member) and both key ids are the two people's current ones (else stale_key). Any refusal
// writes nothing and returns every refused entry. Otherwise every entry is upserted with the caller as
// sender and sender_left_at cleared.
//
// The caller has checked each entry's shape, that no recipient appears twice and that none is the
// caller.
func (c *Client) PutTeamSealedNames(ctx context.Context, orgID, senderID string, entries []TeamNameEntry) ([]TeamNameRefusal, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	// One order for every writer: two tabs of one person upserting the same rows in different orders
	// would otherwise deadlock on each other's row locks.
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b TeamNameEntry) int { return strings.Compare(a.RecipientID, b.RecipientID) })
	var refused []TeamNameRefusal
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		// The caller's own membership, locked: a leave or a removal racing this write waits for it, and
		// its trigger then stamps what this wrote (migration 260). Without the lock a row could be
		// written for a sender whose membership just ended, unstamped, and never swept.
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
		current, err := lockedMembers(ctx, tx, orgID, recipients)
		if err != nil {
			return err
		}
		keyIDs, err := lockedKeyIDs(ctx, tx, append([]string{senderID}, recipients...))
		if err != nil {
			return err
		}
		senderKey := keyIDs[senderID]
		for _, e := range entries {
			switch {
			case !current[e.RecipientID]:
				refused = append(refused, TeamNameRefusal{RecipientID: e.RecipientID, Reason: TeamNameNotMember})
			case senderKey == "" || string(e.SenderKeyID) != senderKey ||
				keyIDs[e.RecipientID] == "" || string(e.RecipientKeyID) != keyIDs[e.RecipientID]:
				refused = append(refused, TeamNameRefusal{RecipientID: e.RecipientID, Reason: TeamNameStaleKey})
			}
		}
		if len(refused) > 0 {
			return nil // nothing was written: committing only releases the locks
		}

		senderKeys, recipientKeys, tags, sealed := make([][]byte, len(entries)), make([][]byte, len(entries)), make([][]byte, len(entries)), make([][]byte, len(entries))
		for i, e := range entries {
			senderKeys[i], recipientKeys[i], tags[i], sealed[i] = e.SenderKeyID, e.RecipientKeyID, e.NameTag, e.Sealed
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO team_sealed_names
			       (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, name_tag, sealed, sealed_at, sender_left_at)
			SELECT $1, $2, e.recipient_id, e.sender_key_id, e.recipient_key_id, e.name_tag, e.sealed, now(), NULL
			  FROM unnest($3::uuid[], $4::bytea[], $5::bytea[], $6::bytea[], $7::bytea[])
			       AS e(recipient_id, sender_key_id, recipient_key_id, name_tag, sealed)
			ON CONFLICT (organization_id, sender_id, recipient_id) DO UPDATE
			   SET sender_key_id    = EXCLUDED.sender_key_id,
			       recipient_key_id = EXCLUDED.recipient_key_id,
			       name_tag         = EXCLUDED.name_tag,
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
		return nil, fmt.Errorf("put team sealed names: %w", err)
	}
	if len(refused) > 0 {
		return refused, nil
	}
	return nil, nil
}

// lockedMembers locks the memberships of ids in the team (FOR KEY SHARE) and returns which exist. An
// erased person is not a member.
func lockedMembers(ctx context.Context, tx *sql.Tx, orgID string, ids []string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.user_id FROM organization_members m
		 WHERE m.organization_id = $1 AND m.user_id = ANY($2::uuid[])
		   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = m.user_id)
		   FOR KEY SHARE`, orgID, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("lock recipient memberships: %w", err)
	}
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lock recipient memberships: %w", err)
		}
		out[id] = true
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("lock recipient memberships: %w", err)
	}
	return out, nil
}

// lockedKeyIDs locks the key rows of ids (FOR KEY SHARE: a reset or an erasure waits for this
// transaction) and returns each person's key id as a string of its bytes, absent when they have none.
func lockedKeyIDs(ctx context.Context, tx *sql.Tx, ids []string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT user_id, key_id FROM team_identity_keys WHERE user_id = ANY($1::uuid[]) FOR KEY SHARE`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("lock keys: %w", err)
	}
	out := map[string]string{}
	for rows.Next() {
		var id string
		var keyID []byte
		if err := rows.Scan(&id, &keyID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lock keys: %w", err)
		}
		out[id] = string(keyID)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("lock keys: %w", err)
	}
	return out, nil
}

// TeamNamesCounts reads the five gauges in one statement.
func (c *Client) TeamNamesCounts(ctx context.Context) (TeamNamesCounts, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var out TeamNamesCounts
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM team_identity_keys),
		       (SELECT count(*) FROM team_sealed_names),
		       (SELECT count(*) FROM team_sealed_names WHERE sender_left_at IS NOT NULL),
		       (SELECT count(*) FROM team_sealed_emails),
		       (SELECT count(*) FROM team_sealed_emails WHERE sender_left_at IS NOT NULL)`).
		Scan(&out.Keys, &out.Rows, &out.KeptRows, &out.EmailRows, &out.EmailKeptRows); err != nil {
		return out, fmt.Errorf("team names counts: %w", err)
	}
	return out, nil
}
