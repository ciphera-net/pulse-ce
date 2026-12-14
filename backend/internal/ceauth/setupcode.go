//go:build community

package ceauth

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net/url"
	"time"
)

// The setup code (review F1, an internal note), and when there is none.
//
// 🔴 A NEW SERVER'S NAME IS PUBLIC WITHIN MINUTES. Its HTTPS certificate is published in the certificate logs, and
// until the first account exists, whoever opens the server could make that account and become its admin.
//
//   - SETUP_CODE set (setup.sh writes one into .env): the first account takes it. setup.sh prints the address that
//     carries it, <PUBLIC_URL>/login?code=<code> (rulings, 08-12-2026: the address is the first run's own, /login, and
//     there is no /setup address). The dashboard's first run reads the code from that address and sends it in
//     SetupCodeHeader with each of its calls: the setup status, the site look-up and its picture, and the setup
//     itself. A call without it is refused with SetupCodeRefused.
//   - SETUP_CODE not set (the one-click templates: Railway, Coolify, Dokploy, CapRover): no code. The first person to
//     open the address the platform gave the server makes the first account and becomes its admin (ruling,
//     14-12-2026: on a one-click install the user only opens the address the platform generated). Until 14-12 a server
//     without SETUP_CODE made a code at each start, and the one-click user had to find it in the platform's log.
//
// Either way, while the server has no account, its log names the address to open (LogSetupAddress).

// SetupCodeHeader carries the setup code on the first run's calls.
const SetupCodeHeader = "X-Pulse-Setup-Code"

// SetupCodeRefused is what a call without the right code is told: the first run's own words (ruling,
// 08-12-2026), so any client shows the same sentence. Only a server with SETUP_CODE set says it.
const SetupCodeRefused = "To create the first account, open the address setup.sh printed. It is also in the server's log."

// SetupCodeRequired reports whether making the first account takes a code: SETUP_CODE is set.
func (s *Service) SetupCodeRequired() bool {
	return s.setupCode != ""
}

// SetupCodeMatches reports whether a first-run call may go on: no code is required, or given is this server's setup
// code, compared in a time that does not depend on how much of it is right.
func (s *Service) SetupCodeMatches(given string) bool {
	if !s.SetupCodeRequired() {
		return true
	}
	return given != "" && subtle.ConstantTimeCompare([]byte(given), []byte(s.setupCode)) == 1
}

// SetupAddress is the address that opens the first run: with the setup code, the one setup.sh prints; without one,
// the first run's page itself.
func (s *Service) SetupAddress() string {
	if !s.SetupCodeRequired() {
		return s.opts.AppURL + "/login"
	}
	return s.opts.AppURL + "/login?code=" + url.QueryEscape(s.setupCode)
}

// LogSetupAddress writes the address that creates the first account to the server's log while the server has no
// account, for an operator who no longer has setup.sh's output, or installed without it.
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
	if !s.SetupCodeRequired() {
		slog.Info("setup: this server has no account yet. The first person to open this address creates the first "+
			"account and becomes the server's admin. Set SETUP_CODE to require a code", "address", s.SetupAddress())
		return
	}
	slog.Info("setup: this server has no account yet. Open this address to create the first account",
		"address", s.SetupAddress())
}
