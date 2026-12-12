// Package accounts names what Pulse asks the service that owns people's accounts, whichever service that is: Ciphera
// ID in Cloud (internal/identity), the Community Edition's own accounts later (Community Edition plan, Phase 2).
// Product code holds these interfaces and values, never a concrete client, so the community build compiles without
// Cloud's identity client.
package accounts

import (
	"context"
	"errors"
)

// Directory answers whether an account exists. (false, nil) is an authoritative "no such account"; any error is a
// broken lookup and must never be read as non-existence.
type Directory interface {
	UserExists(ctx context.Context, userID string) (bool, error)
}

// ErrReauthRefused is the account service's verdict that a re-auth token is not live for its purpose and person:
// spent, expired, minted for another purpose or another person. The person must enter their password again.
var ErrReauthRefused = errors.New("accounts: the re-auth token was refused")

// ReauthPurposeTeamKey is the re-auth purpose a person's team-names key is replaced under.
const ReauthPurposeTeamKey = "tmk"

// ReauthPurposeTeamKeyProof is the re-auth purpose a person's first team-names key is published under when their
// account has a vault-proof key.
const ReauthPurposeTeamKeyProof = "tkp"
