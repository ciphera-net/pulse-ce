package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCarrierASNsResolveThroughTheRegistry.
//
// The committed carrier list names OPERATORS, and this is the step that turns them into prefixes.
// It matters because the first version of that file was hand-written prefixes — an unverified
// number that looks like a measurement, which is the failure mode this whole project keeps
// rediscovering. An ASN can be checked against a registry; a /12 in a text file cannot.
func TestCarrierASNsResolveThroughTheRegistry(t *testing.T) {
	dir := t.TempDir()
	asnList := filepath.Join(dir, "carriers.txt")
	mustWrite(t, asnList, `# comment
AS45669   PK   Jazz / Mobilink
AS55836   IN   Reliance Jio
AS64500   XX   An operator the registry has never heard of
`)
	asnMap := filepath.Join(dir, "map.tsv")
	mustWrite(t, asnMap, "39.32.0.0/11\tAS45669\n49.32.0.0/12\tAS55836\n8.8.8.0/24\tAS15169\n")

	asns, err := loadASNs(asnList)
	if err != nil {
		t.Fatalf("loadASNs: %v", err)
	}
	if len(asns) != 3 {
		t.Fatalf("parsed %d operators, want 3", len(asns))
	}
	if asns[0].num != 45669 || asns[0].country != "PK" || asns[0].name == "" {
		t.Fatalf("first entry parsed as %+v — the operator NAME is what makes an unresolved entry actionable", asns[0])
	}

	got, err := resolveASNs(asnMap, asns)
	if err != nil {
		t.Fatalf("resolveASNs: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("resolved %d prefixes, want 2 (the third operator is not in the registry, and 8.8.8.0/24 belongs to an ASN nobody listed)", len(got))
	}

	// * The unresolved half is the point. An operator that resolves to nothing has been mistyped
	// * or has changed hands, and either way its users silently lose the conjunct that protects
	// * them. It must be NAMED, not counted: "2 of 3 resolved" is a number nobody acts on.
	missing := unresolvedASNs(asnMap, asns)
	if len(missing) != 1 {
		t.Fatalf("unresolved = %v, want exactly the unknown operator", missing)
	}
	if !contains(missing[0], "An operator the registry has never heard of") {
		t.Errorf("the unresolved report does not name the operator: %q", missing[0])
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func contains(h, n string) bool {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return true
		}
	}
	return false
}
