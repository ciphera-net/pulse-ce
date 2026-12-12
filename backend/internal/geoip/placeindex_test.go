package geoip

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oschwald/maxminddb-golang"
)

// wantCities and wantRegions are the WHOLE index the fixture must produce: an exact match, so a
// phantom key (the decode-target-reuse bug), a second subdivision level indexed as a region, or
// GeoNames id 0 indexed as a city all fail it.
//
// The fixture's networks, in address order (a reused decode target leaks FORWARD, so each partial
// network follows a fuller one):
//
//  1. 192.0.2.0/26    BE, subdivision VOV "Test Region VOV", city 2797656 "Testville (Old Town)"
//  2. 192.0.2.64/26   DE, no subdivision, no city
//  3. 192.0.2.128/26  LU, no subdivision, city 2960316 with a French name only
//  4. 198.51.100.0/24 FR, subdivisions [07 "Coarse Region", 99 "Fine District"], a city named
//     "Zero Town" with no GeoNames id
//  5. 203.0.113.0/25  NL, subdivision XY with a German name only
//  6. 203.0.113.128/26 ES, subdivision ZZ whose name carries a bidi override, a zero-width space,
//     angle brackets and a tab; city 9990001 whose name carries an invalid UTF-8 byte
//  7. 203.0.113.192/26 PT, subdivision YY and city 9990002 whose names are invisible characters only
//  8. 2001:db8::/48   IT, subdivision 72 "Test Region 72" (a numeric code), city 3169070 "Numerica"
//
// 🔑 Networks 6 and 7 are indexed BYTE FOR BYTE as Lookup reads them: the index is what Lookup
// would store, and cleaning a name is the upload pipeline's job (stage 5, textclean.Clean), which
// internal/dataimport/upload's TestDataImportPlaceNamesResolveOrStoreUnknown pins on these names.
var (
	wantCities = map[uint]string{
		2797656: "Testville", // * CleanCityName strips "(Old Town)"
		3169070: "Numerica",
		9990001: "Dirtyville\xff",
		9990002: "\u200b",
	}
	wantRegions = map[regionKey]string{
		{"BE", "VOV"}: "Test Region VOV",
		{"FR", "07"}:  "Coarse Region", // * Subdivisions[0] only: "99" is never a region
		{"NL", "XY"}:  "XY",            // * no English name: the bare ISO code, as Lookup stores it
		{"ES", "ZZ"}:  "\u202eTest Region\u200b <ZZ>\t",
		{"PT", "YY"}:  "\u200b\u200e", // * a non-empty English name, so not the ISO-code fallback
		{"IT", "72"}:  "Test Region 72",
	}
)

func TestPlaceIndexHoldsExactlyTheFixture(t *testing.T) {
	idx := WaitForPlaceIndex()
	if !reflect.DeepEqual(idx.cities, wantCities) {
		t.Errorf("cities = %v, want %v", idx.cities, wantCities)
	}
	if !reflect.DeepEqual(idx.regions, wantRegions) {
		t.Errorf("regions = %v, want %v", idx.regions, wantRegions)
	}
}

func TestRegionName(t *testing.T) {
	idx := WaitForPlaceIndex()
	for in, want := range map[string]string{
		"BE-VOV": "Test Region VOV",
		"be-vov": "Test Region VOV", // * any case
		"Be-Vov": "Test Region VOV",
		"FR-07":  "Coarse Region",
		"NL-XY":  "XY",
		"IT-72":  "Test Region 72", // * a purely numeric subdivision code (the real export has IT-72, PL-24)
	} {
		if got, ok := idx.RegionName(in); !ok || got != want {
			t.Errorf("RegionName(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"FR-99",    // * the second subdivision level is never a region
		"DE-VOV",   // * the phantom a reused decode target would invent
		"LU-VOV",   // * likewise
		"BE-XXX",   // * a subdivision this database does not have
		"NL-VOV",   // * a real code under the wrong country
		"VOV",      // * no country prefix
		"BE",       // * no "-"
		"BE-",      // * an empty half
		"-VOV",     // * an empty half
		"",         //
		"BE-VOV-2", // * split on the FIRST "-": code "VOV-2" does not exist
		"(other)",  // * the cap's bucket is never a code
	} {
		if got, ok := idx.RegionName(in); ok {
			t.Errorf("RegionName(%q) = %q, want a miss", in, got)
		}
	}
}

func TestCityName(t *testing.T) {
	idx := WaitForPlaceIndex()
	for in, want := range map[string]string{"2797656": "Testville", "3169070": "Numerica"} {
		if got, ok := idx.CityName(in); !ok || got != want {
			t.Errorf("CityName(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"0",       // * never a GeoNames id (FR's "Zero Town" has no id and must not be indexed as 0)
		"2960316", // * an id whose city has no English name: Lookup stores no city for it
		"123",     // * not in this database
		"", "-1", "+2797656", " 2797656", "2797656.0", "0x2AB058", "abc", "(other)",
		"99999999999999999999999999", // * overflows: a parse failure, not a wrapped id
	} {
		if got, ok := idx.CityName(in); ok {
			t.Errorf("CityName(%q) = %q, want a miss", in, got)
		}
	}
}

// A nil index (geo lookups disabled, or its build failed) resolves nothing and never panics.
func TestANilPlaceIndexResolvesNothing(t *testing.T) {
	var idx *PlaceIndex
	if name, ok := idx.RegionName("BE-VOV"); ok || name != "" {
		t.Errorf("nil RegionName = %q, %v", name, ok)
	}
	if name, ok := idx.CityName("2797656"); ok || name != "" {
		t.Errorf("nil CityName = %q, %v", name, ok)
	}
}

// 🔴 The decode-target-reuse regression (M6-a, Finding #2 of the M6 research). maxminddb decodes
// only the keys a record HAS, into a nested struct in place, so ONE decode target reused across
// networks carries the previous network's city and subdivision onto a network that has none. The
// first half proves the fixture reproduces that shape — with a reused target the index invents
// DE-VOV and LU-VOV and names city 2960316, which has no English name — so the second half, BuildPlaceIndex
// producing exactly the fixture's index, would fail if the fresh target were ever hoisted out of
// its loop (mutation-checked).
func TestPlaceIndexDecodesEachNetworkFresh(t *testing.T) {
	db, err := maxminddb.Open(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b := newPlaceIndexBuilder()
	var reused placeRecord
	networks := db.Networks(maxminddb.SkipAliasedNetworks)
	for networks.Next() {
		if _, err := networks.Network(&reused); err != nil {
			t.Fatal(err)
		}
		b.add(&reused)
	}
	if err := networks.Err(); err != nil {
		t.Fatal(err)
	}
	if name, ok := b.idx.RegionName("DE-VOV"); !ok || name != "Test Region VOV" {
		t.Errorf("a reused target should invent DE-VOV from the network before it; got %q, %v: the fixture lost its shape", name, ok)
	}
	if name, ok := b.idx.RegionName("LU-VOV"); !ok || name != "Test Region VOV" {
		t.Errorf("a reused target should invent LU-VOV; got %q, %v: the fixture lost its shape", name, ok)
	}
	// * 2960316 has no English name of its own: a reused target gives it BE's ("Testville"), then
	// * FR's nameless-id city keeps LU's id and renames it "Zero Town" — the invented-conflict
	// * shape the research measured 5,004 times on the production database.
	if name, ok := b.idx.CityName("2960316"); !ok || b.cityConflicts == 0 {
		t.Errorf("a reused target should name 2960316 and invent a conflict; got %q, %v, %d conflicts: the fixture lost its shape",
			name, ok, b.cityConflicts)
	}

	idx, err := BuildPlaceIndex(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(idx.cities, wantCities) || !reflect.DeepEqual(idx.regions, wantRegions) {
		t.Fatalf("BuildPlaceIndex = cities %v regions %v; want cities %v regions %v (a decode target leaked between networks?)",
			idx.cities, idx.regions, wantCities, wantRegions)
	}
}

// Two networks naming one id or code differently: the last one read wins, and each is counted
// for the build's one log line.
func TestPlaceIndexKeepsTheLastConflictingName(t *testing.T) {
	b := newPlaceIndexBuilder()
	rec := func(country, code, sub string, id uint, city string) *placeRecord {
		r := &placeRecord{}
		r.Country.IsoCode = country
		r.City.GeoNameID = id
		r.City.Names.En = city
		if code != "" {
			r.Subdivisions = append(r.Subdivisions, struct {
				IsoCode string `maxminddb:"iso_code"`
				Names   enName `maxminddb:"names"`
			}{IsoCode: code, Names: enName{En: sub}})
		}
		return r
	}
	b.add(rec("BE", "VOV", "East Flanders", 1, "Ghent"))
	b.add(rec("BE", "VOV", "East Flanders", 1, "Ghent (Centre)")) // * cleans to the same name: no conflict
	b.add(rec("be", "vov", "Oost-Vlaanderen", 1, "Gent"))
	if b.cityConflicts != 1 || b.regionConflicts != 1 || b.example == "" {
		t.Fatalf("conflicts: city %d region %d example %q", b.cityConflicts, b.regionConflicts, b.example)
	}
	if name, _ := b.idx.CityName("1"); name != "Gent" {
		t.Errorf("city 1 = %q, want the last name read", name)
	}
	if name, _ := b.idx.RegionName("BE-VOV"); name != "Oost-Vlaanderen" {
		t.Errorf("BE-VOV = %q, want the last name read", name)
	}
	// * A network with a subdivision but no country, or a subdivision with no code, names no region.
	b.add(rec("", "ZZ", "Nowhere", 0, ""))
	b.add(rec("CH", "", "No Code", 0, ""))
	if len(b.idx.regions) != 1 || len(b.idx.cities) != 1 {
		t.Fatalf("regions %v cities %v", b.idx.regions, b.idx.cities)
	}
}

func TestBuildPlaceIndexRefusesWhatIsNotAnMMDB(t *testing.T) {
	for _, path := range []string{"testdata/no-such-file.mmdb", "geoip.go"} {
		if idx, err := BuildPlaceIndex(path); err == nil || idx != nil {
			t.Errorf("BuildPlaceIndex(%q) = %v, %v; want an error", path, idx, err)
		}
	}
}

// The readiness gate, on a fresh build state (the package's own was started by TestMain).
func TestPlaceIndexBuildGate(t *testing.T) {
	t.Run("an empty path finishes at once with no index", func(t *testing.T) {
		b := newPlaceIndexBuild()
		b.start("", func(string) (*PlaceIndex, error) {
			t.Error("an empty path must not build")
			return nil, nil
		})
		select {
		case <-b.ready:
		default:
			t.Fatal("ready is not closed at once for an empty path")
		}
		if b.wait() != nil {
			t.Fatal("an empty path has an index")
		}
	})
	t.Run("the build runs once", func(t *testing.T) {
		b := newPlaceIndexBuild()
		var calls atomic.Int32
		build := func(string) (*PlaceIndex, error) {
			calls.Add(1)
			return newPlaceIndexBuilder().idx, nil
		}
		b.start(fixturePath, build)
		b.start(fixturePath, build)
		b.start("", build)
		if b.wait() == nil || calls.Load() != 1 {
			t.Fatalf("index %v after %d builds, want one build", b.wait(), calls.Load())
		}
	})
	t.Run("a failed build leaves no index", func(t *testing.T) {
		b := newPlaceIndexBuild()
		b.start(fixturePath, func(string) (*PlaceIndex, error) { return nil, errors.New("boom") })
		if b.wait() != nil {
			t.Fatal("a failed build has an index")
		}
	})
	t.Run("a panicking build leaves no index and does not hang its waiters", func(t *testing.T) {
		b := newPlaceIndexBuild()
		b.start(fixturePath, func(string) (*PlaceIndex, error) { panic("corrupt database") })
		done := make(chan *PlaceIndex)
		go func() { done <- b.wait() }()
		select {
		case idx := <-done:
			if idx != nil {
				t.Fatal("a panicked build has an index")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a waiter hung on a build that panicked")
		}
	})
	t.Run("waiting before any build panics instead of hanging", func(t *testing.T) {
		b := newPlaceIndexBuild()
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "before StartPlaceIndexBuild") {
				t.Fatalf("recovered %v, want the never-started panic", r)
			}
		}()
		b.wait()
	})
	t.Run("the real build of the fixture", func(t *testing.T) {
		b := newPlaceIndexBuild()
		b.start(fixturePath, BuildPlaceIndex)
		if idx := b.wait(); idx == nil || !reflect.DeepEqual(idx.cities, wantCities) {
			t.Fatalf("index %v", idx)
		}
	})
}

// 🔑 THE INDEX AGREES WITH LOOKUP, network by network: for every network of the database, the name
// the index gives the network's own GeoNames id and subdivision code is the name Lookup — what
// native ingest stores — gives an address in it. That is the whole point of M6: an imported city
// and a measured one land in one row. Run on the fixture always; set PULSE_GEOIP_PARITY_MMDB to a
// real GeoLite2-City file to run it over every network of that database too: on the production
// MMDB (sha256 9a44fc3a21f0…, 27-09-2026) all 4,583,755 city-bearing and 4,680,005
// subdivision-bearing networks agreed, in ~3 minutes.
func TestPlaceIndexAgreesWithLookup(t *testing.T) {
	paths := []string{fixturePath}
	if p := os.Getenv("PULSE_GEOIP_PARITY_MMDB"); p != "" {
		paths = append(paths, p)
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) { assertLookupParity(t, path) })
	}
}

func assertLookupParity(t *testing.T, path string) {
	idx, err := BuildPlaceIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	Init(path)
	t.Cleanup(func() {
		Close()
		reader = nil
	})
	if reader == nil {
		t.Fatalf("Init(%q) left no reader", path)
	}
	db, err := maxminddb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var checkedCities, checkedRegions, failures int
	networks := db.Networks(maxminddb.SkipAliasedNetworks)
	for networks.Next() && failures < 20 {
		var rec placeRecord
		network, err := networks.Network(&rec)
		if err != nil {
			t.Fatal(err)
		}
		native := Lookup(network.IP.String())
		if id := rec.City.GeoNameID; id != 0 {
			checkedCities++
			name, ok := idx.CityName(strconv.FormatUint(uint64(id), 10))
			if native.City == "" && ok || native.City != "" && name != native.City {
				failures++
				t.Errorf("%s: city %d resolves to %q, %v; Lookup stores %q", network, id, name, ok, native.City)
			}
		}
		if len(rec.Subdivisions) > 0 && rec.Country.IsoCode != "" && rec.Subdivisions[0].IsoCode != "" {
			checkedRegions++
			code := rec.Country.IsoCode + "-" + rec.Subdivisions[0].IsoCode
			if name, ok := idx.RegionName(code); !ok || name != native.Region {
				failures++
				t.Errorf("%s: region %s resolves to %q, %v; Lookup stores %q", network, code, name, ok, native.Region)
			}
		}
	}
	if err := networks.Err(); err != nil {
		t.Fatal(err)
	}
	if checkedCities == 0 || checkedRegions == 0 {
		t.Fatalf("checked %d cities and %d regions: the parity test compared nothing", checkedCities, checkedRegions)
	}
	t.Logf("%s: %d city ids and %d regions agree with Lookup", path, checkedCities, checkedRegions)
}
