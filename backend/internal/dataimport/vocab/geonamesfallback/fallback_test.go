// Package geonamesfallback_test proves the importers' place names on a server whose GeoIP database names no place by
// GeoNames id or ISO code: the Community Edition, with DB-IP's free Lite file and GeoNames' files in GEONAMES_DIR. It
// is its own test binary because the place-name index is built once per process, and vocab's own tests build it from
// a database that does name places.
package geonamesfallback_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/geoip"
	"github.com/ciphera/pulse-backend/internal/geoip/geoiptest"
)

// TestMain starts the index as main does on such a server: a country-only database and a GeoNames folder.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "geonames-fallback")
	if err == nil {
		err = geoiptest.WriteGeoNames(dir)
	}
	mmdb := filepath.Join(dir, "country-only.mmdb")
	if err == nil {
		err = geoiptest.WriteCountryOnlyMMDB(mmdb)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "geonamesfallback: fixtures:", err)
		os.Exit(1)
	}
	geoip.StartPlaceIndexBuild(mmdb, dir)
	if geoip.WaitForPlaceIndex() == nil {
		fmt.Fprintln(os.Stderr, "geonamesfallback: the place-name index did not build")
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// Plausible's export names a region by ISO 3166-2 code and a city by GeoNames id; both resolve to names.
func TestPlausiblePlacesResolveThroughGeoNames(t *testing.T) {
	plausible := vocab.For(sourceid.Plausible)
	for code, want := range map[string]string{"BE-BRU": "Brussels Capital", "NL-NH": "North Holland", "DE-NW": "North Rhine-Westphalia", "AT-9": "Vienna"} {
		if got, ok := plausible.Region(code); !ok || got != want {
			t.Errorf("Plausible region %q = %q, %v; want %q", code, got, ok, want)
		}
	}
	for id, want := range map[string]string{"2800866": "Brussels", "2759798": "Amstelveen", "2886242": "Cologne", "5128581": "New York"} {
		if got, ok := plausible.City(id); !ok || got != want {
			t.Errorf("Plausible city %q = %q, %v; want %q", id, got, ok, want)
		}
	}
	// * A place GeoNames' files do not hold is a miss: the pipeline stores Unknown and counts it.
	if got, ok := plausible.City("2650444"); ok {
		t.Errorf("Plausible city 2650444 = %q, want a miss", got)
	}
	if got, ok := plausible.Region("GB-ENG"); ok {
		t.Errorf("Plausible region GB-ENG = %q, want a miss (the fixture holds no GB division)", got)
	}
}

// Umami's export names a region by the same ISO code (padded or not) and a city by its English name, which needs no
// index and is only cleaned.
func TestUmamiPlacesResolveThroughGeoNames(t *testing.T) {
	umami := vocab.For(sourceid.Umami)
	for code, want := range map[string]string{"BE-VLG": "Flanders", " be-wal ": "Wallonia", "US-NY": "New York"} {
		if got, ok := umami.Region(code); !ok || got != want {
			t.Errorf("Umami region %q = %q, %v; want %q", code, got, ok, want)
		}
	}
	for name, want := range map[string]string{"Ghent": "Ghent", "Frankfurt (Oder)": "Frankfurt"} {
		if got, ok := umami.City(name); !ok || got != want {
			t.Errorf("Umami city %q = %q, %v; want %q", name, got, ok, want)
		}
	}
}
