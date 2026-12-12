package geoip

import (
	"archive/zip"
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/geoip/geoiptest"
)

// wantGeoNamesCities and wantGeoNamesRegions are the WHOLE index geoiptest's GeoNames folder must produce.
var (
	wantGeoNamesCities = map[uint]string{
		2800866: "Brussels",      // * preferred and short, the same as its own name
		2797656: "Ghent",         // * no preferred or short English name: its one English name, not its own "Gent"
		2886242: "Cologne",       // * the preferred English name over its own "Köln"
		5128581: "New York",      // * the preferred SHORT name over "New York City"; the colloquial "Big Apple" never
		5133273: "Queens",        // * its own name, one of its English names, over the first one ("Borough of Queens")
		498817:  "St Petersburg", // * its short English name; the historic "Leningrad" never
		2759798: "Amstelveen",    // * its own name, which is also its English name
		2766632: "Sankt Josef",   // * no English name: its own, cleaned like every stored city name (CleanCityName)
		2761369: "Vienna",
	}
	// * Only the codes of the embedded table whose division the fixture's admin1CodesASCII.txt holds.
	wantGeoNamesRegions = map[regionKey]string{
		{"AT", "9"}:   "Vienna", // * a city-region: the table reaches the state through the city Wikidata names
		{"BE", "BRU"}: "Brussels Capital",
		{"BE", "VLG"}: "Flanders",
		{"BE", "WAL"}: "Wallonia",
		{"DE", "NW"}:  "North Rhine-Westphalia",
		{"FR", "IDF"}: "Île-de-France", // * the UTF-8 name, as DB-IP stores it, never the ASCII one
		{"NL", "NH"}:  "North Holland",
		{"US", "NY"}:  "New York",
	}
)

func geoNamesFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := geoiptest.WriteGeoNames(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func countryOnlyMMDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "country-only.mmdb")
	if err := geoiptest.WriteCountryOnlyMMDB(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGeoNamesPlaceIndexHoldsExactlyTheFixture(t *testing.T) {
	dir := geoNamesFixture(t)
	idx, err := BuildGeoNamesPlaceIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(idx.cities, wantGeoNamesCities) {
		t.Errorf("cities = %v, want %v", idx.cities, wantGeoNamesCities)
	}
	if !reflect.DeepEqual(idx.regions, wantGeoNamesRegions) {
		t.Errorf("regions = %v, want %v", idx.regions, wantGeoNamesRegions)
	}
	if idx.geoNamesDir != dir {
		t.Errorf("geoNamesDir = %q, want %q", idx.geoNamesDir, dir)
	}
}

// Plausible's region codes and city ids, and Umami's region codes, through the resolvers the importers call.
func TestAGeoNamesIndexResolvesImportedPlaces(t *testing.T) {
	idx, err := BuildGeoNamesPlaceIndex(geoNamesFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for code, want := range map[string]string{"BE-BRU": "Brussels Capital", "be-vlg": "Flanders", "NL-NH": "North Holland", "AT-9": "Vienna"} {
		if got, ok := idx.RegionName(code); !ok || got != want {
			t.Errorf("RegionName(%q) = %q, %v; want %q", code, got, ok, want)
		}
	}
	for _, code := range []string{"FR-75", "BE-VOV", "DE-BE", "NL-07", "BE.VLG", "VLG"} {
		if got, ok := idx.RegionName(code); ok {
			t.Errorf("RegionName(%q) = %q, want a miss (a second-level code, a division not in the folder, GeoNames' own key)", code, got)
		}
	}
	for id, want := range map[string]string{"2800866": "Brussels", "2797656": "Ghent", "5128581": "New York"} {
		if got, ok := idx.CityName(id); !ok || got != want {
			t.Errorf("CityName(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
	for _, id := range []string{"2650444", "0", "2800867", "abc"} {
		if got, ok := idx.CityName(id); ok {
			t.Errorf("CityName(%q) = %q, want a miss (not a city of the folder)", id, got)
		}
	}
}

func TestEnglishName(t *testing.T) {
	c := func(id uint64, name string, preferred, short bool) englishCandidate {
		return englishCandidate{altID: id, name: name, preferred: preferred, short: short}
	}
	for _, tc := range []struct {
		own     string
		english []englishCandidate
		want    string
	}{
		{"Gent", nil, "Gent"},
		{"Gent", []englishCandidate{c(1, "Ghent", false, false)}, "Ghent"},
		{"Köln", []englishCandidate{c(1, "Koln", false, false), c(2, "Cologne", true, false)}, "Cologne"},
		{"New York City", []englishCandidate{c(1, "New York City", false, false), c(2, "NYC", true, false), c(3, "New York", true, true)}, "New York"},
		{"Saint Petersburg", []englishCandidate{c(1, "Saint Petersburg", false, false), c(2, "St Petersburg", false, true)}, "St Petersburg"},
		{"Queens", []englishCandidate{c(1, "Borough of Queens", false, false), c(2, "Queens", false, false)}, "Queens"},
		{"Zürich", []englishCandidate{c(1, "Zurich", false, false), c(2, "Zuerich", false, false)}, "Zurich"},
	} {
		if got := englishName(tc.own, tc.english); got != tc.want {
			t.Errorf("englishName(%q, %v) = %q, want %q", tc.own, tc.english, got, tc.want)
		}
	}
}

// The English names that may never name a place: colloquial, historic, or with a period of use.
func TestGeoNamesEnglishSkipsNamesNotInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "en.txt")
	rows := strings.Join([]string{
		"9\t1\ten\tBig Apple\t1\t1\t1\t\t\t",
		"8\t1\ten\tNew Amsterdam\t1\t1\t\t1\t\t",
		"7\t1\ten\tFort Orange\t1\t1\t\t\t1650\t",
		"6\t1\ten\tNieuw\t1\t1\t\t\t\t1664",
		"5\t1\tnl\tNieuw-Amsterdam\t1\t1\t\t\t\t",
		"4\t1\ten\t\t1\t1\t\t\t\t",
		"3\t1\ten\tNew York\t\t\t\t\t\t",
		"2\t2\ten\tSecond\t\t\t\t\t\t",
		"1\t2\ten\tFirst\t\t\t\t\t\t",
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readGeoNamesEnglish(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint][]englishCandidate{
		1: {{altID: 3, name: "New York"}},
		2: {{altID: 1, name: "First"}, {altID: 2, name: "Second"}}, // * alternateNameId order, not the file's
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %v, want %v", got, want)
	}
}

// A folder that cannot be read whole is an error, never a half index: a missing folder or file, a cities archive
// without its list, a row of the wrong shape, a list that names no region of the table.
func TestBuildGeoNamesPlaceIndexRefusesWhatItCannotReadWhole(t *testing.T) {
	broken := func(name string, edit func(dir string)) {
		t.Run(name, func(t *testing.T) {
			dir := geoNamesFixture(t)
			edit(dir)
			if idx, err := BuildGeoNamesPlaceIndex(dir); err == nil || idx != nil {
				t.Errorf("BuildGeoNamesPlaceIndex = %v, %v; want an error", idx, err)
			}
		})
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	broken("no folder", func(dir string) {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	})
	for _, f := range []string{GeoNamesCitiesFile, GeoNamesAdmin1File, GeoNamesEnglishFile} {
		broken("no "+f, func(dir string) {
			if err := os.Remove(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
		})
	}
	broken("an archive without cities500.txt", func(dir string) {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		if _, err := z.Create("cities1000.txt"); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(dir, GeoNamesCitiesFile), b.String())
	})
	broken("not an archive", func(dir string) { write(filepath.Join(dir, GeoNamesCitiesFile), geoiptest.Cities[0]+"\n") })
	broken("a division row of three columns", func(dir string) {
		write(filepath.Join(dir, GeoNamesAdmin1File), "BE.VLG\tFlanders\t3337388\n")
	})
	broken("an English row of nine columns", func(dir string) {
		write(filepath.Join(dir, GeoNamesEnglishFile), "1610028\t2797656\ten\tGhent\t\t\t\t\t\n")
	})
	broken("a division id that is not a number", func(dir string) {
		write(filepath.Join(dir, GeoNamesAdmin1File), "BE.VLG\tFlanders\tFlanders\tVLG\n")
	})
	broken("no division the table names", func(dir string) {
		write(filepath.Join(dir, GeoNamesAdmin1File), "ZZ.01\tNowhere\tNowhere\t1\n")
	})
}

func TestGeoNamesRegionsReadTheTable(t *testing.T) {
	divisions := map[uint]geoNamesDivision{
		1: {"BE", "Flanders"},
		2: {"NL", "North Holland"},
		3: {"DE", ""},
	}
	got, err := geoNamesRegions("# a comment\nBE-VLG\t1\nFR-IDF\t2\nDE-BY\t3\nAT-9\t4\n\n", divisions)
	if err != nil {
		t.Fatal(err)
	}
	// * FR-IDF names a division of another country, DE-BY one with no name, AT-9 one the folder lacks: all misses.
	if want := map[regionKey]string{{"BE", "VLG"}: "Flanders"}; !reflect.DeepEqual(got, want) {
		t.Errorf("regions = %v, want %v", got, want)
	}
	for _, table := range []string{"BE-VLG 1\n", "BEVLG\t1\n", "BEL-VLG\t1\n", "BE-\t1\n", "be-vlg\t1\n", "BE-VLG\t0\n", "BE-VLG\tx\n"} {
		if _, err := geoNamesRegions(table, divisions); err == nil {
			t.Errorf("table %q: want an error", table)
		}
	}
}

// The embedded table: one line per code, sorted, each code and each division once (a second-level code that reaches
// its region's division through a place, FR-75 Paris, is dropped by the generator), and as large as it was made.
func TestTheISO31662TableIsWhatItsGeneratorWrites(t *testing.T) {
	var codes []string
	divisions := map[uint]string{}
	declared := -1
	for _, line := range strings.Split(strings.TrimSuffix(iso31662, "\n"), "\n") {
		if rest, ok := strings.CutPrefix(line, "# (CC BY 4.0: admin1CodesASCII.txt and cities500.zip). "); ok {
			n, err := strconv.Atoi(strings.TrimSuffix(rest, " codes."))
			if err != nil {
				t.Fatalf("header %q", line)
			}
			declared = n
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		code, id, _ := strings.Cut(line, "\t")
		if prev, ok := divisions[uintOf(t, id)]; ok {
			t.Errorf("division %s is named by %s and %s", id, prev, code)
		}
		divisions[uintOf(t, id)] = code
		if len(codes) > 0 && code <= codes[len(codes)-1] {
			t.Errorf("%s follows %s: the table is not sorted, or holds a code twice", code, codes[len(codes)-1])
		}
		codes = append(codes, code)
	}
	if len(codes) < 3000 || len(codes) != declared {
		t.Errorf("%d codes, the header says %d (want at least 3,000)", len(codes), declared)
	}
	for code, want := range map[string]uint{"BE-VLG": 3337388, "FR-IDF": 3012874, "AT-9": 2761367, "PL-24": 3337497, "IT-72": 3181042} {
		if got := uintOf(t, idOf(code)); got != want {
			t.Errorf("%s names division %d, want %d", code, got, want)
		}
	}
	if idOf("FR-75") != "" {
		t.Error("FR-75, a department, must not name its region's division")
	}
	if _, err := geoNamesRegions(iso31662, nil); err != nil {
		t.Errorf("the embedded table does not parse: %v", err)
	}
}

func idOf(code string) string {
	for _, line := range strings.Split(iso31662, "\n") {
		if c, id, ok := strings.Cut(line, "\t"); ok && c == code {
			return id
		}
	}
	return ""
}

func uintOf(t *testing.T, s string) uint {
	t.Helper()
	if s == "" {
		return 0
	}
	n, err := strconv.ParseUint(s, 10, strconv.IntSize)
	if err != nil {
		t.Fatalf("%q is not a GeoNames id", s)
	}
	return uint(n)
}

// The country-only database is what DB-IP's Lite file is to the place-name index: countries, and no place named by a
// GeoNames id or an ISO code. Proven here so every test built on it stands on that shape.
func TestTheCountryOnlyDatabaseNamesCountriesOnly(t *testing.T) {
	path := countryOnlyMMDB(t)
	idx, err := BuildPlaceIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.cities) != 0 || len(idx.regions) != 0 {
		t.Fatalf("index %v %v, want empty", idx.cities, idx.regions)
	}
	Init(path)
	t.Cleanup(func() {
		Close()
		reader = nil
	})
	if got := Lookup("192.0.2.7"); got != (GeoResult{Country: geoiptest.CountryOnlyCountry}) {
		t.Errorf("Lookup = %+v, want the country only", got)
	}
	if got := Lookup("198.51.100.7"); got != (GeoResult{}) {
		t.Errorf("Lookup outside %s = %+v, want nothing", geoiptest.CountryOnlyNetwork, got)
	}
}

// 🔑 WHICH SOURCE THE INDEX COMES FROM. A database that names places keeps its own index whatever GEONAMES_DIR says
// (Pulse Cloud's GeoLite2, or an operator's own); GeoNames' folder is read only for a database that names none, the
// Community Edition's DB-IP Lite; and with no folder set the empty index stays, as before.
func TestBuildPlaceIndexReadsGeoNamesOnlyForADatabaseThatNamesNoPlace(t *testing.T) {
	dir := geoNamesFixture(t)
	countryOnly := countryOnlyMMDB(t)
	notRead := func(string) (*PlaceIndex, error) {
		t.Error("GeoNames' folder was read")
		return nil, errors.New("not to be read")
	}

	t.Run("a database with GeoNames ids keeps its own index", func(t *testing.T) {
		idx, err := buildPlaceIndex(fixturePath, dir, BuildPlaceIndex, notRead)
		if err != nil || !reflect.DeepEqual(idx.cities, wantCities) || !reflect.DeepEqual(idx.regions, wantRegions) || idx.geoNamesDir != "" {
			t.Fatalf("index %v, %v", idx, err)
		}
		if name, ok := idx.RegionName("BE-VOV"); !ok || name != "Test Region VOV" {
			t.Errorf("RegionName(BE-VOV) = %q, %v: the database's own index must resolve", name, ok)
		}
	})
	t.Run("a country-only database takes GeoNames' index", func(t *testing.T) {
		idx, err := buildPlaceIndex(countryOnly, dir, BuildPlaceIndex, BuildGeoNamesPlaceIndex)
		if err != nil || !reflect.DeepEqual(idx.cities, wantGeoNamesCities) || !reflect.DeepEqual(idx.regions, wantGeoNamesRegions) || idx.geoNamesDir != dir {
			t.Fatalf("index %v, %v", idx, err)
		}
	})
	t.Run("no folder set leaves the database's empty index", func(t *testing.T) {
		idx, err := buildPlaceIndex(countryOnly, "", BuildPlaceIndex, notRead)
		if err != nil || idx == nil || len(idx.cities)+len(idx.regions) != 0 {
			t.Fatalf("index %v, %v; want the empty index", idx, err)
		}
	})
	t.Run("a folder that cannot be read is the build's error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-folder")
		idx, err := buildPlaceIndex(countryOnly, missing, BuildPlaceIndex, BuildGeoNamesPlaceIndex)
		if idx != nil || err == nil || !strings.Contains(err.Error(), "GEONAMES_DIR") || !strings.Contains(err.Error(), missing) {
			t.Fatalf("index %v, error %v; want no index and an error naming GEONAMES_DIR and the folder", idx, err)
		}
	})
	t.Run("a database that fails is the error, and GeoNames is not read", func(t *testing.T) {
		if idx, err := buildPlaceIndex("testdata/no-such-file.mmdb", dir, BuildPlaceIndex, notRead); idx != nil || err == nil {
			t.Fatalf("index %v, error %v", idx, err)
		}
	})
}

// A missing GeoNames folder on a country-only database leaves today's behaviour (no region or city resolves, so
// imported rows store Unknown) and says so in ONE log line, naming the folder.
func TestAMissingGeoNamesFolderLogsOneLine(t *testing.T) {
	countryOnly := countryOnlyMMDB(t)
	missing := filepath.Join(t.TempDir(), "geonames")
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	b := newPlaceIndexBuild()
	b.start(countryOnly, func(path string) (*PlaceIndex, error) {
		return buildPlaceIndex(path, missing, BuildPlaceIndex, BuildGeoNamesPlaceIndex)
	})
	idx := b.wait()
	if name, ok := idx.RegionName("BE-VLG"); ok || idx != nil {
		t.Fatalf("index %v resolves BE-VLG to %q: want no index", idx, name)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want 1:\n%s", len(lines), logs.String())
	}
	for _, want := range []string{"level=ERROR", "will store Unknown", missing, "GEONAMES_DIR"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the log line lacks %q: %s", want, lines[0])
		}
	}
}

// The index built from the real files, when PULSE_GEONAMES_DIR names a folder of them (the image's /app/geonames, or
// a download): every file reads, and well-known places get the names DB-IP stores for them. On the files of
// 10-12-2026: 237,769 cities and 3,419 regions.
func TestTheRealGeoNamesFiles(t *testing.T) {
	dir := os.Getenv("PULSE_GEONAMES_DIR")
	if dir == "" {
		t.Skip("PULSE_GEONAMES_DIR names no folder of GeoNames files")
	}
	idx, err := BuildGeoNamesPlaceIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d cities, %d regions", dir, len(idx.cities), len(idx.regions))
	if len(idx.cities) < 200000 || len(idx.regions) < 3000 {
		t.Errorf("%d cities and %d regions: want at least 200,000 and 3,000", len(idx.cities), len(idx.regions))
	}
	for id, want := range map[string]string{"2797656": "Ghent", "2886242": "Cologne", "5128581": "New York", "2657896": "Zurich", "2800866": "Brussels"} {
		if got, ok := idx.CityName(id); !ok || got != want {
			t.Errorf("CityName(%s) = %q, %v; want %q", id, got, ok, want)
		}
	}
	for code, want := range map[string]string{"BE-VLG": "Flanders", "NL-NH": "North Holland", "PL-24": "Silesia", "FR-HDF": "Hauts-de-France", "GB-ENG": "England", "US-NJ": "New Jersey"} {
		if got, ok := idx.RegionName(code); !ok || got != want {
			t.Errorf("RegionName(%s) = %q, %v; want %q", code, got, ok, want)
		}
	}
}
