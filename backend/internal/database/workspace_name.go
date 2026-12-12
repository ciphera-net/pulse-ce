package database

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// PULSE-92 (an internal note §5):
// the calm name generator, moved over from ciphera-id's
// internal/api/workspace_name.go verbatim — word lists, crypto/rand,
// slug derivation, all unchanged. A new person's first team is named
// something calm and generated, never a form asking them to type a word the
// product does not otherwise use, and renamed later by anyone who cares.
//
// 🔑 THE STYLE IS BORROWED ON PURPOSE, same as ciphera-id's own comment: these
// are the same two-word, adjective + occupation names Pulse gives visitors on
// its Visitors page, so a generated name reads as part of the product rather
// than a placeholder somebody forgot to fill in. The vocabulary is workplaces,
// not people — calm, warm, never cute.

var teamNameAdjectives = []string{
	"Quiet", "Curious", "Patient", "Midnight", "Loyal", "Brisk",
	"Distant", "Careful", "Early", "Fleeting", "Steady", "Gentle",
	"Sunday", "Restless", "Thoughtful", "Wandering", "Sudden", "Faithful",
	"Idle", "Attentive", "Familiar", "Passing", "Deliberate", "Unhurried",
	"Returning", "Watchful", "Solitary", "Frequent", "Autumn", "Northern",
	"Wintry", "Kindly",
}

var teamNamePlaces = []string{
	"Workshop", "Atelier", "Foundry", "Studio", "Observatory", "Bindery",
	"Pressroom", "Drafting Room", "Reading Room", "Map Room", "Toolhouse", "Loft",
	"Boathouse", "Greenhouse", "Bakehouse", "Clockhouse", "Forge", "Mill",
	"Orchard", "Harbour", "Lighthouse", "Almanac", "Ledger", "Compass",
	"Lantern", "Anvil", "Quarry", "Wharf", "Beacon", "Archive",
	"Conservatory", "Printworks",
}

// randomIndex returns a uniform index below n using crypto/rand.
//
// 🔴 crypto/rand, never math/rand — not because a team name is a secret, but
// because the same function feeds the slug's random suffix, and that suffix
// is what keeps two teams with the same base slug apart: a team renamed away
// from "Quiet Forge" keeps its quiet-forge slug, a typed name can slugify the
// same way, and every name repeats once all 1,024 are in use. A predictable
// suffix turns a rare collision into a reproducible one.
func randomIndex(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("randomIndex: n must be positive, got %d", n)
	}
	i, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, fmt.Errorf("randomIndex: %w", err)
	}
	return int(i.Int64()), nil
}

// calmTeamNames returns every generated name, adjective then place, in a
// fixed order: 32 × 32 = 1,024 names like "Quiet Forge" or "Northern Bindery".
func calmTeamNames() []string {
	names := make([]string, 0, len(teamNameAdjectives)*len(teamNamePlaces))
	for _, a := range teamNameAdjectives {
		for _, p := range teamNamePlaces {
			names = append(names, a+" "+p)
		}
	}
	return names
}

// PickCalmTeamName draws a generated name uniformly from the ones not in
// taken, whose keys are LOWERCASED names (takenCalmTeamNamesTx builds it).
//
// 🔑 A GENERATED NAME NEVER REPEATS WHILE ONE IS FREE (14-11-2026). Until then
// the draw ignored the names in use, and random draws from 1,024 repeat early:
// a 50% chance of a shared name by 38 teams, and production had two teams
// called "Deliberate Drafting Room" at 29. Growing the lists alone only delays
// that (4,096 names still repeat with a 70% chance by 100 teams); skipping the
// names in use is what removes it. Record:
// an internal note
//
// When every name is taken it draws from the whole pool and reports
// repeat=true, so a person always gets a team; the caller logs it, because
// that is the moment the word lists above need to grow.
func PickCalmTeamName(taken map[string]struct{}) (name string, repeat bool, err error) {
	all := calmTeamNames()
	free := make([]string, 0, len(all))
	for _, n := range all {
		if _, held := taken[strings.ToLower(n)]; !held {
			free = append(free, n)
		}
	}
	pool := free
	if len(pool) == 0 {
		pool, repeat = all, true
	}
	i, err := randomIndex(len(pool))
	if err != nil {
		return "", false, err
	}
	return pool[i], repeat, nil
}

const slugSuffixAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

var slugNonAlphanumeric = regexp.MustCompile(`[^a-z0-9]+`)

// SlugifyTeamName mirrors the frontend's slugFromName
// (pulse-frontend/app/setup/org/page.tsx), so the same typed name produces
// the same slug whether a person creates a team by hand or the server makes
// one for them. That equivalence is the contract; the wording of the name
// lists is not.
func SlugifyTeamName(name string) string {
	s := slugNonAlphanumeric.ReplaceAllString(strings.ToLower(name), "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "team"
	}
	return s
}

// GenerateCalmTeamSlug appends a short random suffix to a slugified name.
//
// 🔴 THE SUFFIX IS NOT OPTIONAL. `organizations.slug` is globally UNIQUE and
// the name pool is 1024 combinations — small enough that bare slugs would
// start colliding almost immediately, and a collision here is a failed
// provisioning for somebody who never asked for a team name in the first
// place. Four base-36 characters give ~1.7M variants per name; the caller
// still retries on the unique constraint, because the constraint is the only
// thing that is actually authoritative.
//
// The result stays within the estate's slug rules (lowercase, digits,
// hyphens) and the 30-character bound the manual create route enforces: the
// longest name here, "Deliberate Drafting Room", slugifies to 24 characters,
// which this function truncates before appending "-xxxx".
func GenerateCalmTeamSlug(name string) (string, error) {
	base := SlugifyTeamName(name)
	const maxBase = 25 // 25 + len("-xxxx") = 30, the manual create route's ceiling
	if len(base) > maxBase {
		base = strings.Trim(base[:maxBase], "-")
	}
	suffix := make([]byte, 4)
	for i := range suffix {
		idx, err := randomIndex(len(slugSuffixAlphabet))
		if err != nil {
			return "", err
		}
		suffix[i] = slugSuffixAlphabet[idx]
	}
	return base + "-" + string(suffix), nil
}
