package api

import (
	"encoding/json"
	"sort"
)

// keysOf is a JSON object's keys, sorted.
func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ptr and strPtr point at a copy of s.
func ptr(s string) *string { return &s }

func strPtr(s string) *string { return &s }
