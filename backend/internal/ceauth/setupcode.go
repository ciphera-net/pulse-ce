//go:build community

package ceauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"net/url"
	"time"
)

// The setup code (review F1, an internal note).
//
// 🔴 A NEW SERVER'S NAME IS PUBLIC WITHIN MINUTES. Its HTTPS certificate is published in the certificate logs, and
// until the first account exists, whoever opens the server could make that account and become its admin. So making
// the first account takes a code only the operator has: setup.sh writes SETUP_CODE into .env and prints the address
// that carries it, <PUBLIC_URL>/login?code=<code> (rulings, 08-12-2026: the address is the first run's own,
// /login, and there is no /setup address). The dashboard's first run reads the code from that address and sends it in
// SetupCodeHeader with each of its calls: the setup status, the site look-up and its picture, and the setup itself.
// An install without SETUP_CODE gets a code made at each start. Either way the address is in the server's log
// (LogSetupAddress), which is where the first run sends a person who opened the server without it.

// SetupCodeHeader carries the setup code on the first run's calls.
const SetupCodeHeader = "X-Pulse-Setup-Code"

// SetupCodeRefused is what a call without the right code is told: the first run's own words (ruling,
// 08-12-2026), so any client shows the same sentence.
const SetupCodeRefused = "To create the first account, open the address setup.sh printed. It is also in the server's log."

// newSetupCode makes a code of 32 hex characters (128 random bits), the form setup.sh writes. crypto/rand.Read never
// returns an error: on a system with no randomness the program stops instead.
func newSetupCode() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// SetupCodeMatches reports whether given is this server's setup code, in a time that does not depend on how much of
// it is right.
func (s *Service) SetupCodeMatches(given string) bool {
	return given != "" && subtle.ConstantTimeCompare([]byte(given), []byte(s.setupCode)) == 1
}

// SetupAddress is the address that opens the first run with the setup code: the one setup.sh prints.
func (s *Service) SetupAddress() string {
	return s.opts.AppURL + "/login?code=" + url.QueryEscape(s.setupCode)
}

// LogSetupAddress writes the setup address to the server's log while the server has no account, for an operator who
// no longer has setup.sh's output, or installed without it.
func (s *Service) LogSetupAddress(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	open, err := s.SetupOpen(ctx)
	if err != nil {
		slog.Error("setup: the accounts could not be counted, so the address that creates the first account is not "+
			"logged; restart the server once its database answers", "error", err)
		return
	}
	if !open {
		return
	}
	if s.setupCodeMade {
		slog.Info("setup: this server has no account yet. Open this address to create the first account. SETUP_CODE "+
			"is not set, so the code in it is new at each start", "address", s.SetupAddress())
		return
	}
	slog.Info("setup: this server has no account yet. Open this address to create the first account",
		"address", s.SetupAddress())
}
