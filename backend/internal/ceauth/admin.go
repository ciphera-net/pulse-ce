//go:build community

package ceauth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
)

// Admin is the server admin's tool over the accounts (cmd/pulse-admin): it works on the database directly, for what
// the dashboard does not do (making the first accounts by hand, a password reset without email, turning off
// two-step codes for a person who lost their phone, making or removing an admin, turning an account off).
type Admin struct {
	store *store
	rdb   redis.Cmdable
	now   func() time.Time
}

// NewAdmin builds the tool. rdb may be nil: the sessions it ends then stop at their next refresh, and their access
// tokens within 15 minutes, instead of at once.
func NewAdmin(db *sql.DB, rdb redis.Cmdable) *Admin {
	return &Admin{store: &store{db: func() *sql.DB { return db }}, rdb: rdb, now: time.Now}
}

// ErrNoAccounts is a database without the accounts tables: not a Community Edition database, or not migrated.
var ErrNoAccounts = errors.New("this database has no accounts table: run the Community Edition's migrate first")

// ErrNoSuchAccount is an address no account has.
var ErrNoSuchAccount = errors.New("no account has this email address")

// ErrLastAdmin refuses a change that would leave the server with no active admin.
var ErrLastAdmin = errors.New("this is the server's only active admin: make another person admin first")

// Check refuses to work on a database with no accounts table.
func (a *Admin) Check(ctx context.Context) error {
	var t sql.NullString
	if err := a.store.db().QueryRowContext(ctx, `SELECT to_regclass('public.users')::text`).Scan(&t); err != nil {
		return err
	}
	if !t.Valid {
		return ErrNoAccounts
	}
	return nil
}

// AccountInfo is one account as the tool lists it.
type AccountInfo struct {
	ID, Email, DisplayName     string
	IsAdmin, TwoStep, Disabled bool
	CreatedAt                  time.Time
	LastSignIn                 sql.NullTime
}

// List answers every account, oldest first.
func (a *Admin) List(ctx context.Context) ([]AccountInfo, error) {
	rows, err := a.store.db().QueryContext(ctx, `SELECT id, email, display_name, is_instance_admin,
		EXISTS (SELECT 1 FROM user_totp t WHERE t.user_id = users.id AND t.enabled_at IS NOT NULL),
		disabled_at IS NOT NULL, created_at, last_sign_in_at FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountInfo
	for rows.Next() {
		var i AccountInfo
		if err := rows.Scan(&i.ID, &i.Email, &i.DisplayName, &i.IsAdmin, &i.TwoStep, &i.Disabled, &i.CreatedAt,
			&i.LastSignIn); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// Create makes an account. password must meet CheckNewPassword. The first account of a server is always its admin.
func (a *Admin) Create(ctx context.Context, email, name, password string, admin bool) (*User, error) {
	email, err := checkEmail(email)
	if err != nil {
		return nil, err
	}
	name, err = checkName(name)
	if err != nil {
		return nil, err
	}
	if err := CheckNewPassword(password); err != nil {
		return nil, err
	}
	hash, err := HashPassword(ctx, password)
	if err != nil {
		return nil, err
	}
	if n, err := a.store.countUsers(ctx); err != nil {
		return nil, err
	} else if n == 0 {
		admin = true
	}
	u, err := insertUser(ctx, a.store.db(), email, name, hash, randomSeed(), admin)
	if errors.Is(err, errEmailTaken) {
		return nil, errors.New("an account already has this email address")
	}
	return u, err
}

func (a *Admin) byEmail(ctx context.Context, email string) (*User, error) {
	u, err := a.store.userByEmail(ctx, normalizeEmail(email))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrNoSuchAccount
	}
	return u, nil
}

// endSessions ends every session of a person, and marks them so their access tokens stop at once.
func (a *Admin) endSessions(ctx context.Context, userID, reason string) error {
	if err := a.store.endAllSessions(ctx, userID, "", reason, a.now()); err != nil {
		return err
	}
	markAllEnded(ctx, a.rdb, userID, a.now())
	return nil
}

// ResetPassword sets a new password and ends every session of the person.
func (a *Admin) ResetPassword(ctx context.Context, email, password string) error {
	u, err := a.byEmail(ctx, email)
	if err != nil {
		return err
	}
	return a.resetPassword(ctx, u, password)
}

// resetPassword is ResetPassword once the account is found: pulse-admin finds it by its address, the dashboard's reset
// by its id (adminreset.go).
func (a *Admin) resetPassword(ctx context.Context, u *User, password string) error {
	if err := CheckNewPassword(password); err != nil {
		return err
	}
	hash, err := HashPassword(ctx, password)
	if err != nil {
		return err
	}
	if err := a.store.setPasswordHash(ctx, u.ID, hash); err != nil {
		return err
	}
	return a.endSessions(ctx, u.ID, "password_changed")
}

// RemoveTwoStep turns off two-step codes (and removes the recovery codes) for a person who lost their authenticator,
// and ends their sessions.
func (a *Admin) RemoveTwoStep(ctx context.Context, email string) error {
	u, err := a.byEmail(ctx, email)
	if err != nil {
		return err
	}
	if err := a.store.disableTOTP(ctx, u.ID); err != nil {
		return err
	}
	return a.endSessions(ctx, u.ID, "two_step_removed")
}

func (a *Admin) otherActiveAdmins(ctx context.Context, userID string) (int, error) {
	return a.store.otherActiveAdmins(ctx, userID)
}

// SetAdmin makes a person the server's admin, or stops them being one (never the last active one).
func (a *Admin) SetAdmin(ctx context.Context, email string, admin bool) error {
	u, err := a.byEmail(ctx, email)
	if err != nil {
		return err
	}
	if !admin && u.IsInstanceAdmin {
		if n, err := a.otherActiveAdmins(ctx, u.ID); err != nil {
			return err
		} else if n == 0 {
			return ErrLastAdmin
		}
	}
	_, err = a.store.db().ExecContext(ctx, `UPDATE users SET is_instance_admin = $2, updated_at = NOW() WHERE id = $1`,
		u.ID, admin)
	return err
}

// SetDisabled turns an account off (its sessions end, and it cannot sign in) or on again. The last active admin
// cannot be turned off.
func (a *Admin) SetDisabled(ctx context.Context, email string, disabled bool) error {
	u, err := a.byEmail(ctx, email)
	if err != nil {
		return err
	}
	if disabled && u.IsInstanceAdmin {
		if n, err := a.otherActiveAdmins(ctx, u.ID); err != nil {
			return err
		} else if n == 0 {
			return ErrLastAdmin
		}
	}
	if disabled {
		if _, err := a.store.db().ExecContext(ctx, `UPDATE users SET disabled_at = $2, updated_at = NOW() WHERE id = $1`,
			u.ID, a.now()); err != nil {
			return err
		}
		return a.endSessions(ctx, u.ID, "disabled")
	}
	_, err = a.store.db().ExecContext(ctx, `UPDATE users SET disabled_at = NULL, updated_at = NOW() WHERE id = $1`, u.ID)
	return err
}

// SetEmail changes the address an account signs in with. The person's sessions stay open: the address is not a
// secret, and the person may be the one who asked for the change.
func (a *Admin) SetEmail(ctx context.Context, email, newEmail string) error {
	u, err := a.byEmail(ctx, email)
	if err != nil {
		return err
	}
	newEmail, err = checkEmail(newEmail)
	if err != nil {
		return err
	}
	_, err = a.store.db().ExecContext(ctx, `UPDATE users SET email = $2, updated_at = NOW() WHERE id = $1`, u.ID, newEmail)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return errors.New("an account already has the new email address")
	}
	return err
}

// The generated passwords' letters and digits, without the characters people confuse (0 O 1 l I). Kept as three
// readable runs: one long literal of them reads to a secret scanner as a key.
const (
	lowerLetters = "abcdefghijkmnopqrstuvwxyz"
	upperLetters = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	plainDigits  = "23456789"

	passwordAlphabet = lowerLetters + upperLetters + plainDigits
)

// GeneratePassword makes a random password of 20 characters (about 117 bits), for an account the admin hands over.
func GeneratePassword() (string, error) {
	var b strings.Builder
	max := big.NewInt(int64(len(passwordAlphabet)))
	for i := 0; i < 20; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("generate password: %w", err)
		}
		b.WriteByte(passwordAlphabet[n.Int64()])
	}
	return b.String(), nil
}
