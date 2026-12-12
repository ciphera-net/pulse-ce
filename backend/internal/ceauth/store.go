//go:build community

package ceauth

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// The accounts tables (migrations/community/001_users_and_sessions.sql).

// User is one person with an account on this server.
type User struct {
	ID              string
	Email           string
	DisplayName     string
	PasswordHash    sql.NullString
	IsInstanceAdmin bool
	AvatarSeed      string
	TOTPEnabled     bool
	DisabledAt      sql.NullTime
	CreatedAt       time.Time
	// The security-alert switches (migration community/004).
	LoginAlerts, PasswordAlerts, TwoFactorAlerts bool
}

var (
	errEmailTaken   = errors.New("ceauth: an account already has this email address")
	errAlreadySetUp = errors.New("ceauth: this server already has its first account")
	errNoSession    = errors.New("ceauth: no such session")
)

// store reads the pool through db on every call: the database client replaces its pool when its credentials
// rotate, so a pool held from start would break at the next rotation.
type store struct{ db func() *sql.DB }

const userColumns = `id, email, display_name, password_hash, is_instance_admin, avatar_seed, disabled_at, created_at,
	EXISTS (SELECT 1 FROM user_totp t WHERE t.user_id = users.id AND t.enabled_at IS NOT NULL),
	login_alerts, password_alerts, two_factor_alerts`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	u := &User{}
	if err := row.Scan(&u.ID, &u.Email, &u.DisplayName, &u.PasswordHash, &u.IsInstanceAdmin, &u.AvatarSeed,
		&u.DisabledAt, &u.CreatedAt, &u.TOTPEnabled, &u.LoginAlerts, &u.PasswordAlerts, &u.TwoFactorAlerts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return u, nil
}

// normalizeEmail trims an address; uniqueness and look-ups ignore case (users_email_lower_key).
func normalizeEmail(s string) string { return strings.TrimSpace(s) }

// normalizeLower is an address as the limits count it: trimmed, in lower case.
func normalizeLower(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func (s *store) countUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db().QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

// setupLockKey serialises the first account: with no row yet there is nothing to lock, so an advisory lock does it.
const setupLockKey = 7346_2026_1207

// createFirstUser makes the first account, the server's admin, and refuses when one exists: two set-up requests at
// the same moment cannot both win.
func (s *store) createFirstUser(ctx context.Context, email, name, passwordHash, avatarSeed string) (*User, error) {
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, setupLockKey); err != nil {
		return nil, err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users)`).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return nil, errAlreadySetUp
	}
	u, err := insertUser(ctx, tx, email, name, passwordHash, avatarSeed, true)
	if err != nil {
		return nil, err
	}
	return u, tx.Commit()
}

func insertUser(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, email, name, passwordHash, avatarSeed string, admin bool) (*User, error) {
	u, err := scanUser(q.QueryRowContext(ctx, `
		INSERT INTO users (email, display_name, password_hash, is_instance_admin, avatar_seed)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+userColumns, email, name, passwordHash, admin, avatarSeed))
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return nil, errEmailTaken
	}
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, errors.New("ceauth: the new account was not returned")
	}
	return u, nil
}

func (s *store) userByEmail(ctx context.Context, email string) (*User, error) {
	return scanUser(s.db().QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE lower(email) = lower($1)`,
		normalizeEmail(email)))
}

func (s *store) userByID(ctx context.Context, id string) (*User, error) {
	return scanUser(s.db().QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, id))
}

func (s *store) userExists(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.db().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&ok)
	return ok, err
}

func (s *store) setPasswordHash(ctx context.Context, userID, hash string) error {
	_, err := s.db().ExecContext(ctx, `UPDATE users SET password_hash = $2, updated_at = NOW() WHERE id = $1`, userID, hash)
	return err
}

func (s *store) touchSignIn(ctx context.Context, userID string) error {
	_, err := s.db().ExecContext(ctx, `UPDATE users SET last_sign_in_at = NOW() WHERE id = $1`, userID)
	return err
}

// createSession opens a session and answers its id (the access tokens' sid).
func (s *store) createSession(ctx context.Context, userID string, refreshHash []byte, now time.Time, device string) (string, error) {
	var sid string
	err := s.db().QueryRowContext(ctx, `
		INSERT INTO user_sessions (user_id, refresh_hash, created_at, last_used_at, expires_at, device)
		VALUES ($1, $2, $3, $3, $4, $5)
		RETURNING id`, userID, refreshHash, now, now.Add(RefreshTokenTTL), device).Scan(&sid)
	return sid, err
}

// refreshOutcome is what presenting a refresh token led to.
type refreshOutcome int

const (
	refreshUnknown  refreshOutcome = iota // no session holds this token, or it ended or expired
	refreshRotated                        // the current token: replaced by a new one
	refreshInGrace                        // the token just replaced, within refreshGrace: an access token only
	refreshReused                         // an older token presented again: the session is ended
	refreshDisabled                       // the account is disabled: the session is ended
)

// refreshed is the session a refresh token belongs to.
type refreshed struct {
	SessionID string
	UserID    string
}

// rotate looks up the session holding token's hash and acts on it, all under the session row's lock so two
// presentations of one token cannot both rotate it.
func (s *store) rotate(ctx context.Context, presented, next []byte, now time.Time) (refreshed, refreshOutcome, error) {
	var out refreshed
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return out, refreshUnknown, err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit

	var current, previous []byte
	var rotatedAt, revokedAt, disabledAt sql.NullTime
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT s.id, s.user_id, s.refresh_hash, s.previous_refresh_hash, s.rotated_at, s.revoked_at, s.expires_at,
		       u.disabled_at
		  FROM user_sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.refresh_hash = $1 OR s.previous_refresh_hash = $1
		 FOR UPDATE OF s`, presented).Scan(&out.SessionID, &out.UserID, &current, &previous, &rotatedAt, &revokedAt,
		&expiresAt, &disabledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, refreshUnknown, nil
	}
	if err != nil {
		return out, refreshUnknown, err
	}
	if revokedAt.Valid || !now.Before(expiresAt) {
		return out, refreshUnknown, nil
	}
	end := func(reason string, outcome refreshOutcome) (refreshed, refreshOutcome, error) {
		if _, err := tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at = $2, revoked_reason = $3 WHERE id = $1`,
			out.SessionID, now, reason); err != nil {
			return out, refreshUnknown, err
		}
		return out, outcome, tx.Commit()
	}
	if disabledAt.Valid {
		return end("disabled", refreshDisabled)
	}
	if !bytes.Equal(current, presented) {
		// * The token presented is the one replaced last.
		if rotatedAt.Valid && now.Sub(rotatedAt.Time) <= refreshGrace {
			if _, err := tx.ExecContext(ctx, `UPDATE user_sessions SET last_used_at = $2 WHERE id = $1`,
				out.SessionID, now); err != nil {
				return out, refreshUnknown, err
			}
			return out, refreshInGrace, tx.Commit()
		}
		return end("reuse_detected", refreshReused)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE user_sessions
		   SET previous_refresh_hash = refresh_hash, refresh_hash = $2, rotated_at = $3, last_used_at = $3
		 WHERE id = $1`, out.SessionID, next, now); err != nil {
		return out, refreshUnknown, err
	}
	return out, refreshRotated, tx.Commit()
}

// endSession ends one session of userID. It answers errNoSession when that person has no such open session.
func (s *store) endSession(ctx context.Context, userID, sid, reason string, now time.Time) error {
	res, err := s.db().ExecContext(ctx, `
		UPDATE user_sessions SET revoked_at = $3, revoked_reason = $4
		 WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, sid, userID, now, reason)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoSession
	}
	return nil
}

// endAllSessions ends every open session of userID, except keep when it is not empty.
func (s *store) endAllSessions(ctx context.Context, userID, keep, reason string, now time.Time) error {
	q := `UPDATE user_sessions SET revoked_at = $2, revoked_reason = $3 WHERE user_id = $1 AND revoked_at IS NULL`
	args := []any{userID, now, reason}
	if keep != "" {
		q += ` AND id <> $4`
		args = append(args, keep)
	}
	if _, err := s.db().ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("ceauth: end sessions: %w", err)
	}
	return nil
}
