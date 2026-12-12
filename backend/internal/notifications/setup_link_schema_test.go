package notifications

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ciphera/pulse-backend/internal/detect"
)

// The setup link payload's contract with Iris, pinned (07-12-2026).
//
// testdata/iris/pulse.identity_setup_link.v1.json is a byte-for-byte copy of Iris's
// internal/schemas/documents/pulse.identity_setup_link.v1.json (migration 065, branch setup-link-email): the document
// Iris checks every produce of identity_setup_link against, where a payload it refuses is a 422 and the person is told
// the link was not sent. The copy is pinned by its SHA-256 below, so it cannot change by accident: when Iris changes its
// document, the copy, this pin and (if a key moved) IdentitySetupLinkPayload change together, in one pulse-backend change.
const irisSetupLinkSchemaFile = "testdata/iris/pulse.identity_setup_link.v1.json"

const irisSetupLinkSchemaSHA256 = "d3c664248497d75a03af56b2765f65bf489fff648ce1cae9cbbca30f28031bb4"

// irisSetupLinkDocument reads the pinned copy: its bytes, decoded, and resolved for validation.
func irisSetupLinkDocument(t *testing.T) (map[string]any, *jsonschema.Resolved) {
	t.Helper()
	raw, err := os.ReadFile(irisSetupLinkSchemaFile)
	if err != nil {
		t.Fatalf("read the copy of Iris's document: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != irisSetupLinkSchemaSHA256 {
		t.Fatalf("the copy of Iris's document changed (sha256 %s, pinned %s): copy Iris's current document byte for byte, "+
			"then update the pin and IdentitySetupLinkPayload together", got, irisSetupLinkSchemaSHA256)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	rs, err := s.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://iris.invalid/schemas/"})
	if err != nil {
		t.Fatalf("resolve the copy of Iris's document: %v", err)
	}
	return doc, rs
}

// TestSetupLinkPayloadKeysAreIrisSchemas: the payload declares exactly the keys Iris's document declares, the domain is
// the one Iris requires, and the platform is omitempty, because Iris refuses an empty platform (minLength 1) and "no
// platform" travels as a missing key.
//
// MUST FAIL ON: a renamed JSON tag (site_domain for domain), a key Iris does not know (a team name), the platform losing
// omitempty, and Iris's document no longer closed.
func TestSetupLinkPayloadKeysAreIrisSchemas(t *testing.T) {
	doc, _ := irisSetupLinkDocument(t)
	typ := reflect.TypeOf(IdentitySetupLinkPayload{})
	var keys, omitempty []string
	for i := 0; i < typ.NumField(); i++ {
		name, opts, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		keys = append(keys, name)
		if strings.Contains(opts, "omitempty") {
			omitempty = append(omitempty, name)
		}
	}
	sort.Strings(keys)
	declared, required := docKeys(doc)
	if !reflect.DeepEqual(keys, declared) {
		t.Errorf("the struct sends %v, Iris declares %v", keys, declared)
	}
	if !reflect.DeepEqual(required, []string{"domain"}) {
		t.Errorf("Iris requires %v, want [domain]", required)
	}
	if !reflect.DeepEqual(omitempty, []string{"platform"}) {
		t.Errorf("omitempty on %v, want [platform] alone: the domain is required, and an empty platform is refused", omitempty)
	}
	if doc["additionalProperties"] != false {
		t.Errorf("Iris's document is no longer closed (additionalProperties false); re-read it")
	}
}

// TestSetupLinkPayloadValidatesAtIris: both payloads the route builds (a platform Pulse knows, and none) marshal to a
// document Iris accepts and ValidatePayload accepts; and EVERY display name the route can send, which is every name of
// detect's list, fits Iris's pattern and length. A name added to that list that Iris would refuse (an ampersand, a
// slash, a long name) fails here instead of failing a person's request with a 422.
//
// MUST FAIL ON: a platform name Iris refuses, the route's payload losing omitempty (an empty platform is a 422), and a
// payload ValidatePayload refuses.
func TestSetupLinkPayloadValidatesAtIris(t *testing.T) {
	_, rs := irisSetupLinkDocument(t)
	check := func(what string, p IdentitySetupLinkPayload) {
		t.Helper()
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if err := rs.Validate(got); err != nil {
			t.Errorf("%s: the copy of Iris's document refuses %s: %v", what, raw, err)
		}
		if err := ValidatePayload(IdentitySetupLink, raw); err != nil {
			t.Errorf("%s: ValidatePayload refuses %s: %v", what, raw, err)
		}
	}
	check("no platform", IdentitySetupLinkPayload{Domain: "example.com"})
	ids := detect.FrameworkIDs()
	if len(ids) < 15 {
		t.Fatalf("detect names only %d platforms: FrameworkIDs no longer lists them", len(ids))
	}
	for _, id := range ids {
		name := detect.FrameworkName(id)
		if name == "" {
			t.Errorf("detect lists %q with no name", id)
			continue
		}
		check("platform "+id, IdentitySetupLinkPayload{Domain: "example.com", Platform: name})
	}

	// n−1: the copy really refuses what Iris refuses, so the accepts above are not a validator that accepts anything.
	for what, payload := range map[string]string{
		"an empty platform": `{"domain":"example.com","platform":""}`,
		"a team name":       `{"domain":"example.com","team":"Northwind Studio"}`,
		"no domain":         `{"platform":"Next.js"}`,
		"markup":            `{"domain":"example.com","platform":"<b>Next.js</b>"}`,
	} {
		var got any
		if err := json.Unmarshal([]byte(payload), &got); err != nil {
			t.Fatal(err)
		}
		if err := rs.Validate(got); err == nil {
			t.Errorf("%s: the copy of Iris's document accepts %s", what, payload)
		}
	}
}
