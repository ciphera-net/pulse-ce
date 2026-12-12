//go:build community

package ceauth

import "time"

// The account emails (an internal note, "Phase 3 build" and §16): Ciphera
// ID's, sent at ID's moments behind ID's three switches (id-backend internal/api/notify.go): the sign-in switch
// (login_alerts) covers a browser's first sign-in; the password switch (password_alerts) a password change and a
// sign-in with a recovery code; the two-step switch (two_factor_alerts) the codes on and off, a new set of recovery
// codes, and a passkey added or removed. Always sent: a sign-in used twice, the account's deletion, and the email
// change's three messages. The paid self-hosted edition sends them (alerts_paid.go); the free edition sends no email at
// all (ruled 10-12-2026), and its versions of the senders do nothing (alerts_free.go).

// alertTime is ID's: the moment in the person's time zone when the request named one, else UTC.
func alertTime(t time.Time, timezone string) string {
	if timezone != "" {
		if loc, err := time.LoadLocation(timezone); err == nil {
			return t.In(loc).Format("2 Jan 2006 at 15:04 MST")
		}
	}
	return t.UTC().Format("2 Jan 2006 at 15:04 MST")
}

// signInHow says how a session was opened, which decides the emails it sends.
type signInHow int

const (
	// signInNewAccount: the set-up or a sign-up; the browser that made the account is its first, and is not news.
	signInNewAccount signInHow = iota
	signInPassword
	signInRecoveryCode
	signInPasskey
)
