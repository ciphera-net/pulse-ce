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
	"github.com/ciphera/pulse-backend/internal/installlook"
)

// The install reminders' payload contract with Iris, pinned (08-12-2026).
//
// testdata/iris/pulse.lifecycle_install_stalled.v1.json is a byte-for-byte copy of Iris's
// internal/schemas/documents/pulse.lifecycle_install_stalled.v1.json with site_key and site_look (Iris branch
// install-reminders-what-was-found): the document Iris checks every produce of the five install types against, where a
// payload it refuses is a 422 and the reminder is lost (Dittofeed does not ask again). The copy is pinned by its SHA-256
// below: when Iris changes its document, the copy, this pin and the payload's structs change together.
const irisInstallSchemaFile = "testdata/iris/pulse.lifecycle_install_stalled.v1.json"

const irisInstallSchemaSHA256 = "50668a2c5f4612497480c783b43a946d4ed2c9d7c38e5f8da1ca2749e9ee2149"

func irisInstallDocument(t *testing.T) (map[string]any, *jsonschema.Resolved) {
	t.Helper()
	raw, err := os.ReadFile(irisInstallSchemaFile)
	if err != nil {
		t.Fatalf("read the copy of Iris's document: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != irisInstallSchemaSHA256 {
		t.Fatalf("the copy of Iris's document changed (sha256 %s, pinned %s): copy Iris's current document byte for byte, "+
			"then update the pin and the payload's structs together", got, irisInstallSchemaSHA256)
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

// installJSONKeys is a struct's JSON keys and the ones that carry omitempty, each sorted.
func installJSONKeys(v any) (keys, omitempty []string) {
	typ := reflect.TypeOf(v)
	for i := 0; i < typ.NumField(); i++ {
		name, opts, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		keys = append(keys, name)
		if strings.Contains(opts, "omitempty") {
			omitempty = append(omitempty, name)
		}
	}
	sort.Strings(keys)
	sort.Strings(omitempty)
	return keys, omitempty
}

// TestInstallPayloadKeysAreIrisSchemas: the payload and its look declare exactly the keys Iris's document declares, the
// new ones are optional on both sides, and both objects are closed.
//
// MUST FAIL ON: a renamed JSON tag, a key Iris does not know, site_key or site_look losing omitempty (a payload of a team
// without the beta would then carry them, empty, and Iris refuses an empty key), the look's facts losing omitempty (an
// empty fact is refused by its pattern), and either document no longer closed.
func TestInstallPayloadKeysAreIrisSchemas(t *testing.T) {
	doc, _ := irisInstallDocument(t)
	keys, omitempty := installJSONKeys(LifecycleInstallStalledPayload{})
	declared, required := docKeys(doc)
	if !reflect.DeepEqual(keys, declared) {
		t.Errorf("the payload sends %v, Iris declares %v", keys, declared)
	}
	if !reflect.DeepEqual(required, []string{"site_created_at", "site_id"}) {
		t.Errorf("Iris requires %v", required)
	}
	for _, k := range []string{"site_key", "site_look"} {
		if i := sort.SearchStrings(omitempty, k); i >= len(omitempty) || omitempty[i] != k {
			t.Errorf("%s is not omitempty: every payload would carry it", k)
		}
	}
	if doc["additionalProperties"] != false {
		t.Error("Iris's document is no longer closed")
	}
	props, _ := doc["properties"].(map[string]any)
	look, _ := props["site_look"].(map[string]any)
	lookKeys, lookOmit := installJSONKeys(InstallSiteLook{})
	lookDeclared, lookRequired := docKeys(look)
	if !reflect.DeepEqual(lookKeys, lookDeclared) {
		t.Errorf("the look sends %v, Iris declares %v", lookKeys, lookDeclared)
	}
	if !reflect.DeepEqual(lookRequired, []string{"looked_at", "state"}) {
		t.Errorf("Iris requires %v of the look", lookRequired)
	}
	if want := []string{"final_host", "http_status", "platform", "platform_name", "script_domain"}; !reflect.DeepEqual(lookOmit, want) {
		t.Errorf("omitempty on %v, want %v", lookOmit, want)
	}
	if look["additionalProperties"] != false {
		t.Error("Iris's site_look is no longer closed")
	}
	// * The states: installlook's and Iris's enum are one list.
	stateDoc, _ := look["properties"].(map[string]any)["state"].(map[string]any)
	var enum []string
	for _, s := range stateDoc["enum"].([]any) {
		enum = append(enum, s.(string))
	}
	got := append([]string(nil), installlook.States...)
	sort.Strings(enum)
	sort.Strings(got)
	if !reflect.DeepEqual(got, enum) {
		t.Errorf("installlook's states %v, Iris's %v", got, enum)
	}
}

// TestInstallPayloadValidatesAtIris: a payload carrying each state, built as the producer builds it, is accepted by the
// copy of Iris's document and by ValidatePayload for all five install types; every platform the fingerprint names fits
// Iris's patterns; and the copy refuses what Iris refuses, so the accepts are not a validator that accepts anything.
func TestInstallPayloadValidatesAtIris(t *testing.T) {
	_, rs := irisInstallDocument(t)
	base := LifecycleInstallStalledPayload{SiteID: "22222222-2222-2222-2222-222222222222", SiteCreatedAt: "2026-10-08T09:30:00Z",
		Domain: "example.com", Traffic: "none", SiteKey: "0123456789abcdef"}
	looks := []*InstallSiteLook{
		nil,
		{State: installlook.StateNoSuchName},
		{State: installlook.StateNoAnswer},
		{State: installlook.StateErrorStatus, HTTPStatus: 503},
		{State: installlook.StateNotLetIn},
		{State: installlook.StateNotLetIn, HTTPStatus: 403},
		{State: installlook.StateRedirectsElsewhere, FinalHost: "example.org"},
		{State: installlook.StateScriptOtherDomain, ScriptDomain: "example.org"},
		{State: installlook.StateScriptBlockedCSP},
		{State: installlook.StateScriptWorks},
		{State: installlook.StateScriptMissing},
	}
	for _, id := range detect.FrameworkIDs() {
		looks = append(looks, &InstallSiteLook{State: installlook.StatePlatform, Platform: id, PlatformName: detect.FrameworkName(id)})
	}
	types := []NotificationType{LifecycleInstallStalled, LifecycleInstallNote, LifecycleInstallFinal, LifecycleInstallLive, LifecycleInstallLast}
	for _, l := range looks {
		p := base
		if l != nil {
			c := *l
			c.LookedAt = "2026-12-08T09:00:00Z"
			p.SiteLook = &c
		}
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if err := rs.Validate(got); err != nil {
			t.Errorf("the copy of Iris's document refuses %s: %v", raw, err)
		}
		for _, typ := range types {
			if err := ValidatePayload(typ, raw); err != nil {
				t.Errorf("ValidatePayload(%s) refuses %s: %v", typ, raw, err)
			}
		}
	}
	// * A team without the beta sends exactly today's keys.
	plain, _ := json.Marshal(LifecycleInstallStalledPayload{SiteID: base.SiteID, SiteCreatedAt: base.SiteCreatedAt, Domain: "example.com", Traffic: "none"})
	if strings.Contains(string(plain), "site_key") || strings.Contains(string(plain), "site_look") {
		t.Errorf("a payload without the new fields carries them: %s", plain)
	}

	for what, payload := range map[string]string{
		"an error status without its status": `{"site_id":"s","site_created_at":"x","site_look":{"state":"error_status","looked_at":"2026-12-08T09:00:00Z"}}`,
		"a redirect without its host":        `{"site_id":"s","site_created_at":"x","site_look":{"state":"redirects_elsewhere","looked_at":"2026-12-08T09:00:00Z"}}`,
		"a platform without its name":        `{"site_id":"s","site_created_at":"x","site_look":{"state":"platform","platform":"wordpress","looked_at":"2026-12-08T09:00:00Z"}}`,
		"another address without it":         `{"site_id":"s","site_created_at":"x","site_look":{"state":"script_other_domain","looked_at":"2026-12-08T09:00:00Z"}}`,
		"a state of nobody's":                `{"site_id":"s","site_created_at":"x","site_look":{"state":"parked","looked_at":"2026-12-08T09:00:00Z"}}`,
		"the page's text":                    `{"site_id":"s","site_created_at":"x","site_look":{"state":"script_works","looked_at":"2026-12-08T09:00:00Z","site_name":"Shop"}}`,
		"a host with markup":                 `{"site_id":"s","site_created_at":"x","site_look":{"state":"redirects_elsewhere","final_host":"<b>x.org","looked_at":"2026-12-08T09:00:00Z"}}`,
		"an empty key":                       `{"site_id":"s","site_created_at":"x","site_key":""}`,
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
