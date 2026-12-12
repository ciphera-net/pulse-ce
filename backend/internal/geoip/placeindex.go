package geoip

// The place-name index (PULSE-113, M6; design an internal note
// §3.12m6). An imported source such as Plausible reports a region as an ISO 3166-2 code ("BE-VOV")
// and a city as a GeoNames id ("2797656"), never as a name. Native ingest stores the NAMES Lookup
// reads from the geo database, so an imported day and a measured day of the same place land in one
// row only if the code and the id are resolved against the SAME database. This file builds that
// resolution once, in the background, from the MMDB Lookup already uses.
//
// 🔑 THE INDEX IS WHAT LOOKUP WOULD STORE, NOT WHAT LOOKS RIGHT. A city's name is CleanCityName of
// its English name; a region's is Subdivisions[0]'s English name, or its bare ISO code when the
// database has none — Lookup's own two rules, applied to every network. Only Subdivisions[0] is
// ever a region: Lookup reads only the first level, and Plausible builds its code from the first
// level too.

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang"
)

// PlaceIndex resolves an imported source's subdivision codes and GeoNames city ids to the names
// Lookup stores. It is read-only once built and safe for concurrent use. A nil *PlaceIndex resolves
// nothing.
type PlaceIndex struct {
	// cities is GeoNames id → English name, cleaned (CleanCityName). Id 0 is never a key.
	cities map[uint]string
	// regions is (country ISO-2, subdivision ISO code), both upper case → English name, or the bare
	// ISO code when the database has no English name.
	regions map[regionKey]string
	// geoNamesDir is GeoNames' folder when the index was built from it (BuildGeoNamesPlaceIndex), empty when it was
	// built from the GeoIP database.
	geoNamesDir string
}

type regionKey struct{ country, code string }

// enName decodes only a record's English name: maxminddb then skips every other language's bytes
// instead of allocating a map entry for each (~25% less wall time and ~65% less allocation on the
// production database, measured 27-09-2026, with identical counts).
type enName struct {
	En string `maxminddb:"en"`
}

// placeRecord is the part of a GeoLite2-City record the index reads.
type placeRecord struct {
	City struct {
		GeoNameID uint   `maxminddb:"geoname_id"`
		Names     enName `maxminddb:"names"`
	} `maxminddb:"city"`
	Country struct {
		IsoCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		IsoCode string `maxminddb:"iso_code"`
		Names   enName `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
}

// BuildPlaceIndex walks every network of the MMDB at path once and returns its place-name index.
// ~10–16 s and ~85 MB peak RSS on the production database (measured 27-09-2026): never call it on a
// request path — StartPlaceIndexBuild runs it in the background at boot.
//
// It opens its OWN *maxminddb.Reader: geoip2.Reader keeps its reader in an unexported field and
// cannot enumerate networks. That is a second mmap of the same file (shared page cache, not a
// second copy in RAM), and it is closed before returning: every value the index needs is copied
// into its maps.
func BuildPlaceIndex(path string) (*PlaceIndex, error) {
	db, err := maxminddb.Open(path)
	if err != nil {
		return nil, fmt.Errorf("geoip: open %s for the place-name index: %w", path, err)
	}
	defer db.Close()

	b := newPlaceIndexBuilder()
	networks := db.Networks(maxminddb.SkipAliasedNetworks)
	for networks.Next() {
		// 🔴 A FRESH DECODE TARGET EVERY ITERATION, never one hoisted out of the loop. maxminddb's
		// decoder visits only the keys a record HAS and decodes a nested struct in place, so a
		// reused target keeps the previous network's city and subdivision on a network that has
		// none: measured on the production database as 5,004 invented regions ("an Algerian
		// province paired with a Rwandan capital"). TestPlaceIndexDecodesEachNetworkFresh pins it.
		var rec placeRecord
		if _, err := networks.Network(&rec); err != nil {
			return nil, fmt.Errorf("geoip: decode a network of %s: %w", path, err)
		}
		b.add(&rec)
	}
	if err := networks.Err(); err != nil {
		return nil, fmt.Errorf("geoip: walk the networks of %s: %w", path, err)
	}
	b.logConflicts(path)
	return b.idx, nil
}

// placeIndexBuilder fills an index and counts the ids and codes two networks name differently.
type placeIndexBuilder struct {
	idx                            *PlaceIndex
	networks                       int
	cityConflicts, regionConflicts int
	example                        string
}

func newPlaceIndexBuilder() *placeIndexBuilder {
	return &placeIndexBuilder{idx: &PlaceIndex{cities: map[uint]string{}, regions: map[regionKey]string{}}}
}

// add indexes one network's record, by Lookup's rules. Two networks that name one id or code
// differently are a conflict: the last one written wins, and the build logs the count once. None
// has ever been observed on the production database (0 of 78,604 cities and 3,157 regions,
// 27-09-2026), so there is nothing a resolver could be tested against.
func (b *placeIndexBuilder) add(rec *placeRecord) {
	b.networks++
	if id := rec.City.GeoNameID; id != 0 {
		// * An id with no English name is left out, so it resolves as a miss (Unknown), exactly as
		// * Lookup stores no city for it.
		if name := CleanCityName(rec.City.Names.En); name != "" {
			if prev, ok := b.idx.cities[id]; ok && prev != name {
				b.cityConflicts++
				b.noteExample(fmt.Sprintf("city %d: %q then %q", id, prev, name))
			}
			b.idx.cities[id] = name
		}
	}
	country := strings.ToUpper(rec.Country.IsoCode)
	if country == "" || len(rec.Subdivisions) == 0 {
		return
	}
	first := rec.Subdivisions[0]
	code := strings.ToUpper(first.IsoCode)
	if code == "" {
		return
	}
	name := first.Names.En
	if name == "" {
		name = first.IsoCode // * Lookup's own fallback
	}
	key := regionKey{country, code}
	if prev, ok := b.idx.regions[key]; ok && prev != name {
		b.regionConflicts++
		b.noteExample(fmt.Sprintf("region %s-%s: %q then %q", country, code, prev, name))
	}
	b.idx.regions[key] = name
}

func (b *placeIndexBuilder) noteExample(s string) {
	if b.example == "" {
		b.example = s
	}
}

// logConflicts reports, once per build, how many ids and codes two networks named differently.
func (b *placeIndexBuilder) logConflicts(path string) {
	if b.cityConflicts == 0 && b.regionConflicts == 0 {
		return
	}
	slog.Warn("geoip: place-name index: networks disagree on a name, the last one read was kept",
		"path", path, "city_conflicts", b.cityConflicts, "region_conflicts", b.regionConflicts, "example", b.example)
}

// RegionName resolves an imported ISO 3166-2 code ("BE-VOV", any case) to the name Lookup stores
// for that subdivision. The country is the code's own prefix, up to its FIRST "-" (Plausible builds
// it as country + "-" + subdivision code, and a subdivision code never holds a "-"), so a row whose
// wire parent is empty still resolves. ok is false for a code with no "-" or an empty half, and for
// a subdivision this database does not have.
func (idx *PlaceIndex) RegionName(sourceCode string) (string, bool) {
	if idx == nil {
		return "", false
	}
	country, code, found := strings.Cut(strings.ToUpper(sourceCode), "-")
	if !found || country == "" || code == "" {
		return "", false
	}
	name, ok := idx.regions[regionKey{country, code}]
	return name, ok
}

// CityName resolves an imported GeoNames id ("2797656") to the city name Lookup stores for it. A
// GeoNames id names one place worldwide, so no country is needed. ok is false for anything that is
// not an unsigned decimal integer, for 0 (never a GeoNames id: the index never holds it), and for
// an id this database does not have.
func (idx *PlaceIndex) CityName(geonameID string) (string, bool) {
	if idx == nil {
		return "", false
	}
	id, err := strconv.ParseUint(geonameID, 10, strconv.IntSize)
	if err != nil || id == 0 {
		return "", false
	}
	name, ok := idx.cities[uint(id)]
	return name, ok
}

// placeIndexBuild is the one background build a process runs, and its readiness gate.
type placeIndexBuild struct {
	once    sync.Once
	started chan struct{} // closed when start is first called
	ready   chan struct{} // closed when the build has finished, whatever its outcome
	idx     *PlaceIndex   // written once, before ready is closed
}

func newPlaceIndexBuild() *placeIndexBuild {
	return &placeIndexBuild{started: make(chan struct{}), ready: make(chan struct{})}
}

// start runs build(path) in the background, once; later calls are no-ops. An empty path (geo
// lookups disabled) finishes at once with no index, as Lookup answers nothing with no reader.
func (b *placeIndexBuild) start(path string, build func(string) (*PlaceIndex, error)) {
	b.once.Do(func() {
		close(b.started)
		if path == "" {
			close(b.ready)
			return
		}
		go func() {
			began := time.Now()
			// * ready is closed whatever happens, a panic included: a waiter must never hang on a
			// * build that died, and a panic in a background goroutine would take the server down.
			defer close(b.ready)
			defer func() {
				if r := recover(); r != nil {
					b.idx = nil
					slog.Error("geoip: place-name index build panicked; imported region and city rows will store Unknown",
						"path", path, "panic", fmt.Sprint(r))
				}
			}()
			idx, err := build(path)
			if err != nil {
				slog.Error("geoip: place-name index build failed; imported region and city rows will store Unknown",
					"path", path, "error", err)
				return
			}
			b.idx = idx
			built := []any{"path", path, "cities", len(idx.cities), "regions", len(idx.regions), "duration", time.Since(began).String()}
			if idx.geoNamesDir != "" {
				built = append(built, "geonames_dir", idx.geoNamesDir)
			}
			slog.Info("geoip: place-name index built", built...)
			if len(idx.cities) == 0 && len(idx.regions) == 0 {
				slog.Warn("geoip: the database names no city and no subdivision (a country-only database?); imported region and city rows will store Unknown",
					"path", path)
			}
		}()
	})
}

// wait blocks until the build has finished and returns its index (nil when disabled or failed).
func (b *placeIndexBuild) wait() *PlaceIndex {
	select {
	case <-b.started:
	default:
		// 🔴 A programming error, made loud: with no build started, ready never closes and every
		// caller would hang for ever. main starts the build right after Init; a test binary that
		// can reach this needs a TestMain that starts it (M6-j).
		panic("geoip: WaitForPlaceIndex called before StartPlaceIndexBuild")
	}
	<-b.ready
	return b.idx
}

var placeIndexState = newPlaceIndexBuild()

// StartPlaceIndexBuild starts building the place-name index from the MMDB at path in a background
// goroutine, once per process (later calls are no-ops). Call it right after Init, with the same
// path. When that database names no city by GeoNames id and no subdivision by ISO code (DB-IP's
// free Lite file, the Community Edition's) and geoNamesDir is set (GEONAMES_DIR), the index is
// built from GeoNames' files in that folder instead (BuildGeoNamesPlaceIndex); an empty geoNamesDir
// (Pulse Cloud) leaves the database's own index, empty or not. An empty path finishes at once with
// no index; a build that fails is logged and leaves no index. Either way WaitForPlaceIndex then
// returns nil and imported region and city rows store Unknown.
func StartPlaceIndexBuild(path, geoNamesDir string) {
	placeIndexState.start(path, func(path string) (*PlaceIndex, error) {
		return buildPlaceIndex(path, geoNamesDir, BuildPlaceIndex, BuildGeoNamesPlaceIndex)
	})
}

// buildPlaceIndex is the index fromMMDB builds from the database at path, or, when that database
// names no city and no subdivision and geoNamesDir is set, the index fromGeoNames builds from that
// folder. A database that names either keeps its own index whole: its names are the ones Lookup
// stores, which GeoNames' can only approach. GeoNames' files failing to read is the build's error,
// and its one log line (start): the database alone would resolve nothing anyway.
func buildPlaceIndex(path, geoNamesDir string, fromMMDB, fromGeoNames func(string) (*PlaceIndex, error)) (*PlaceIndex, error) {
	idx, err := fromMMDB(path)
	if err != nil || geoNamesDir == "" || len(idx.cities) > 0 || len(idx.regions) > 0 {
		return idx, err
	}
	gn, err := fromGeoNames(geoNamesDir)
	if err != nil {
		return nil, fmt.Errorf("geoip: %s names no city and no subdivision, and GEONAMES_DIR's files could not be read: %w", path, err)
	}
	return gn, nil
}

// WaitForPlaceIndex blocks until the background build has finished — with no timeout: the build is
// bounded by construction (a local file, a fixed number of networks, no network or database call),
// and "not built YET" must never read as "this id will never resolve" — then returns the index, or
// nil when there is none. It panics if StartPlaceIndexBuild was never called, which would otherwise
// block for ever.
func WaitForPlaceIndex() *PlaceIndex {
	return placeIndexState.wait()
}
