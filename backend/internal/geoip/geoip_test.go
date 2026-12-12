package geoip

import (
	"fmt"
	"os"
	"testing"
)

// fixturePath is the hand-built MMDB every place-name test reads (M6-j): RFC 5737 / RFC 3849
// documentation ranges only, so nothing in it resembles real geography. Its networks, in address
// order, are listed in TestPlaceIndexHoldsExactlyTheFixture.
const fixturePath = "testdata/fixture.mmdb"

// TestMain builds the package's place-name index from the fixture before any test runs, as main
// does at boot: WaitForPlaceIndex panics in a process that never started a build.
func TestMain(m *testing.M) {
	StartPlaceIndexBuild(fixturePath, "")
	if WaitForPlaceIndex() == nil {
		fmt.Fprintln(os.Stderr, "geoip: the place-name index did not build from "+fixturePath)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestLookup_NilReader(t *testing.T) {
	result := Lookup("8.8.8.8")
	if result != (GeoResult{}) {
		t.Errorf("expected empty GeoResult when reader is nil, got %+v", result)
	}
}

func TestLookup_InvalidIP(t *testing.T) {
	result := Lookup("not-an-ip")
	if result != (GeoResult{}) {
		t.Errorf("expected empty GeoResult for invalid IP, got %+v", result)
	}
}

func TestLookup_EmptyIP(t *testing.T) {
	result := Lookup("")
	if result != (GeoResult{}) {
		t.Errorf("expected empty GeoResult for empty IP, got %+v", result)
	}
}

// TestLookupCarriesTheCountry: a lookup carries the record's country wherever the database names one, a network with
// no region and no city included (the fixture's 192.0.2.64/26, DE). A Community Edition server has no CDN in front, so
// this is the only country its events get (internal/api getCountry); before Country existed, every event such a server
// stored had none.
//
// MUTATION CHECK: delete the `result.Country = ...` line in Lookup and every row fails on its country.
func TestLookupCarriesTheCountry(t *testing.T) {
	Init(fixturePath)
	t.Cleanup(func() {
		Close()
		reader = nil
	})
	if reader == nil {
		t.Fatalf("Init(%q) left no reader", fixturePath)
	}
	for _, tc := range []struct {
		ip   string
		want GeoResult
	}{
		{"192.0.2.1", GeoResult{Country: "BE", Region: "Test Region VOV", City: "Testville"}},
		{"192.0.2.65", GeoResult{Country: "DE"}},
		{"198.51.100.7", GeoResult{Country: "FR", Region: "Coarse Region", City: "Zero Town"}},
		{"2001:db8::1", GeoResult{Country: "IT", Region: "Test Region 72", City: "Numerica"}},
	} {
		if got := Lookup(tc.ip); got != tc.want {
			t.Errorf("Lookup(%q) = %+v, want %+v", tc.ip, got, tc.want)
		}
	}
	// * An address the database has no network for: nothing, the country included.
	if got := Lookup("8.8.8.8"); got != (GeoResult{}) {
		t.Errorf("Lookup(8.8.8.8), outside the fixture = %+v, want an empty GeoResult", got)
	}
}

func TestCleanCityName(t *testing.T) {
	for in, want := range map[string]string{
		"Islamabad (H 9/1)":       "Islamabad",
		"Sofia (Old City Center)": "Sofia",
		"Testville (Old Town)":    "Testville",
		"Brussels":                "Brussels",
		"":                        "",
		" (Leading)":              " (Leading)", // * nothing before the parenthesis: kept, never emptied
		"A (b) (c)":               "A",
	} {
		if got := CleanCityName(in); got != want {
			t.Errorf("CleanCityName(%q) = %q, want %q", in, got, want)
		}
	}
}
