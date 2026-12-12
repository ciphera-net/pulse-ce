package features

// THE LIST OF PULSE'S BETAS (ruling R2, 30-11-2026). betas.json beside this file names every feature that is in
// beta now: its Unleash flag and the name a person knows it by, in the order the dashboard's Beta tab shows them. It is
// the one list. The dashboard's Beta tab reads it from GET /api/v1/me (`betas`, MeHandler), Warden's Switches and betas
// page reads it through GET /internal/admin/switches (ReadSwitches), and the docs repo's Monday changelog job reads
// betas.json itself from this repository's main branch, so the file's shape is a contract with that job.
//
// A beta joins the list in the change that ships it, and leaves it in the change that stops reading its flag (after the
// Monday release to everyone, before the flag is archived in Unleash). The list says which betas exist and what they
// are called, nothing more: who has a beta on stays Unleash's to decide (the Ciphera team, the teams that switched beta
// features on, the release to everyone), and a team's `features` in GET /api/v1/me say whether that team has one.
//
// The contract: a top-level JSON array of objects with exactly the keys "flag" and "name", both non-empty strings with
// no space around them, no flag twice, and never a kill switch's flag. It is parsed once, when the process starts; a
// file that breaks the contract stops every process at start-up (mustParseBetas), and the TestBetas_ tests fail on it
// before it can be merged.

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Beta is one beta in the list.
type Beta struct {
	// Flag is the beta's Unleash flag, exactly as Unleash and the code name it (GA4Import, DailySummary, ...).
	Flag string `json:"flag"`
	// Name is the feature as a person knows it, as the Beta tab shows it.
	Name string `json:"name"`
}

//go:embed betas.json
var betasFile []byte

// betas is betas.json, parsed once.
var betas = mustParseBetas(betasFile)

// Betas returns every beta in the list, in the list's order. It is a copy, so a caller may change it.
func Betas() []Beta { return append([]Beta{}, betas...) }

func mustParseBetas(data []byte) []Beta {
	list, err := parseBetas(data)
	if err != nil {
		panic(err)
	}
	return list
}

// parseBetas reads a list of betas and refuses one that breaks the contract (see the top of this file). An empty list
// is a list: there may be a week with no beta.
func parseBetas(data []byte) ([]Beta, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var rows []map[string]json.RawMessage
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("features: betas.json is not a list of objects: %w", err)
	}
	if rows == nil {
		return nil, errors.New("features: betas.json is null where a list belongs")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("features: betas.json goes on after its list")
	}
	out := make([]Beta, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for i, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("features: betas.json entry %d is null where an object belongs", i)
		}
		flag, err := betaField(row, "flag", i)
		if err != nil {
			return nil, err
		}
		name, err := betaField(row, "name", i)
		if err != nil {
			return nil, err
		}
		if len(row) != 2 {
			return nil, fmt.Errorf("features: betas.json entry %d (%s) has keys besides \"flag\" and \"name\"", i, flag)
		}
		if seen[flag] {
			return nil, fmt.Errorf("features: betas.json lists %s twice", flag)
		}
		if IsKillSwitch(flag) {
			return nil, fmt.Errorf("features: betas.json lists %s, which is a kill switch and never a beta", flag)
		}
		seen[flag] = true
		out = append(out, Beta{Flag: flag, Name: name})
	}
	return out, nil
}

// betaField reads one key of an entry: present, a JSON string, not empty, and with no space around it (" ga4-import"
// would be another flag, one Unleash does not have).
func betaField(row map[string]json.RawMessage, key string, i int) (string, error) {
	raw, ok := row[key]
	if !ok {
		return "", fmt.Errorf("features: betas.json entry %d has no %q", i, key)
	}
	var s *string
	if err := json.Unmarshal(raw, &s); err != nil || s == nil {
		return "", fmt.Errorf("features: betas.json entry %d: %q is not a string", i, key)
	}
	if *s == "" || strings.TrimSpace(*s) != *s {
		return "", fmt.Errorf("features: betas.json entry %d: %q is empty or has space around it", i, key)
	}
	return *s, nil
}
