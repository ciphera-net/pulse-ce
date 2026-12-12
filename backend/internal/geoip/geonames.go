package geoip

// The place-name index built from GeoNames' own files (https://download.geonames.org/export/dump/, CC BY 4.0), for a
// server whose GeoIP database names no place by GeoNames id or ISO code. DB-IP's free IP to City Lite database, the
// one the Community Edition's image ships, carries English names only: walked by BuildPlaceIndex it gives an empty
// index, and an imported Plausible or Umami history would keep its countries and lose every region and city.
//
// 🔑 THE NAMES ARE THE ONES A DB-IP SERVER STORES, AS NEAR AS GEONAMES CAN GIVE THEM (measured 10-12-2026 against
// DB-IP Lite 2026-12, whose names come from GeoNames). A region is its first-level division's name from
// admin1CodesASCII.txt: DB-IP stores exactly that name for 99.1% of its networks. A city is its English name, chosen
// from GeoNames' English alternate names the way englishName says, then cleaned like every stored city name
// (CleanCityName): 99.0% of the networks GeoLite2 places in a cities500 city get a name DB-IP uses in that country,
// against 95.8% with GeoNames' own name ("New York City", "Köln", "Zürich" where DB-IP stores "New York", "Cologne",
// "Zurich"), and 98.9% with GeoLite2's own English names. Exact agreement cannot be had: DB-IP Lite carries no ids.
//
// The files, in the folder GEONAMES_DIR names (the Community Edition's image fills /app/geonames when it is built):
//
//   - cities500.zip: every populated place with 500 people or more, or the seat of a division. It holds the cities
//     of 75.9% of GeoLite2's city ids and 96.1% of its city networks; cities1000 holds 69.9% and 95.1%, cities5000
//     43.5% and 88.1%, cities15000 25.1% and 77.7% (GeoLite2-City of 10-12-2026, 75,767 ids, 4,271,489 networks).
//   - admin1CodesASCII.txt: the first-level divisions, keyed by GeoNames' own codes ("BE.VLG", "FR.11").
//   - alternateNamesV2-en.txt: the rows of alternateNamesV2.txt in English for the places in cities500.zip, cut from
//     the 205 MB original when the image is built.
//
// GeoNames keys a division by its own code, not by the ISO 3166-2 code Plausible and Umami export, so the bridge is
// iso3166-2.tsv, embedded below: made from Wikidata (CC0) by scripts/geonames-iso3166-2.py, its header says how. It
// names the division GeoLite2 names for 99.36% of GeoLite2's region networks (2,903 codes) and has no entry for
// 0.59%.

import (
	"archive/zip"
	"bufio"
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The files BuildGeoNamesPlaceIndex reads from its folder, by the names GeoNames publishes them under (the English
// names' file is cut from alternateNamesV2.txt, in its format).
const (
	GeoNamesCitiesFile  = "cities500.zip"
	GeoNamesAdmin1File  = "admin1CodesASCII.txt"
	GeoNamesEnglishFile = "alternateNamesV2-en.txt"

	geoNamesCitiesEntry = "cities500.txt"
)

// iso31662 is the ISO 3166-2 code of each first-level division, then its GeoNames id: "BE-VLG\t3337388".
//
//go:embed iso3166-2.tsv
var iso31662 string

// geoNamesMaxLine bounds one line of a GeoNames file. The longest in cities500.txt is 3,654 bytes (10-12-2026), most of
// it the alternate-names column; a line past this is not a GeoNames row, and the read fails instead of cutting it.
const geoNamesMaxLine = 1 << 20

// BuildGeoNamesPlaceIndex builds the place-name index from GeoNames' files in dir. Any file missing, a row of the
// wrong shape, or a folder that names no city or no region is an error: a half-read list would resolve some imported
// places and silently store the rest as Unknown. With cities500 it takes ~0.5 s and ~87 MB of short-lived allocation,
// and the built index holds ~16.5 MB (237,769 cities, 3,419 regions; measured 10-12-2026 on an Apple M-series
// laptop); StartPlaceIndexBuild runs it in the background.
func BuildGeoNamesPlaceIndex(dir string) (*PlaceIndex, error) {
	if info, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("geoip: GeoNames' folder: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("geoip: GeoNames' folder %s is a file", dir)
	}
	english, err := readGeoNamesEnglish(filepath.Join(dir, GeoNamesEnglishFile))
	if err != nil {
		return nil, err
	}
	cities, err := readGeoNamesCities(filepath.Join(dir, GeoNamesCitiesFile), english)
	if err != nil {
		return nil, err
	}
	divisions, err := readGeoNamesAdmin1(filepath.Join(dir, GeoNamesAdmin1File))
	if err != nil {
		return nil, err
	}
	regions, err := geoNamesRegions(iso31662, divisions)
	if err != nil {
		return nil, err
	}
	if len(cities) == 0 || len(regions) == 0 {
		return nil, fmt.Errorf("geoip: GeoNames' files in %s name %d cities and %d regions", dir, len(cities), len(regions))
	}
	return &PlaceIndex{cities: cities, regions: regions, geoNamesDir: dir}, nil
}

// englishCandidate is one English alternate name of a place, as alternateNamesV2.txt gives it.
type englishCandidate struct {
	altID            uint64
	name             string
	preferred, short bool
}

// readGeoNamesEnglish reads the English alternate names that may name a place today: not colloquial, not historic,
// and with no period of use ("from" or "to"), per place, in alternateNameId order (the file's own order is not that).
func readGeoNamesEnglish(path string) (map[uint][]englishCandidate, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("geoip: GeoNames' English names: %w", err)
	}
	defer f.Close()
	out := map[uint][]englishCandidate{}
	err = eachGeoNamesRow(f, path, 10, func(cols []string) error {
		// alternateNameId, geonameid, isolanguage, alternate name, isPreferredName, isShortName, isColloquial,
		// isHistoric, from, to.
		if cols[2] != "en" || cols[3] == "" || cols[6] == "1" || cols[7] == "1" || cols[8] != "" || cols[9] != "" {
			return nil
		}
		altID, err := strconv.ParseUint(cols[0], 10, 64)
		if err != nil {
			return fmt.Errorf("alternateNameId %q", cols[0])
		}
		id, err := geoNamesID(cols[1])
		if err != nil {
			return err
		}
		out[id] = append(out[id], englishCandidate{altID: altID, name: strings.Clone(cols[3]), preferred: cols[4] == "1", short: cols[5] == "1"})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, c := range out {
		slices.SortFunc(c, func(a, b englishCandidate) int { return cmp.Compare(a.altID, b.altID) })
	}
	return out, nil
}

// englishName is the name a place is stored under: its preferred English name (a short one first, as "New York" is
// for New York City), else its short English name ("St Petersburg"), else its own name when that is one of its
// English names ("Queens", not "Borough of Queens"), else its first English name ("Ghent" for "Gent"), else its own
// name. Each step was measured against DB-IP's names (see the top of this file).
func englishName(own string, english []englishCandidate) string {
	var preferred, short *englishCandidate
	for i := range english {
		c := &english[i]
		if c.preferred && (preferred == nil || c.short && !preferred.short) {
			preferred = c
		}
		if c.short && short == nil {
			short = c
		}
	}
	switch {
	case preferred != nil:
		return preferred.name
	case short != nil:
		return short.name
	}
	for _, c := range english {
		if c.name == own {
			return own
		}
	}
	if len(english) > 0 {
		return english[0].name
	}
	return own
}

// readGeoNamesCities reads cities500.zip: GeoNames id → the name Lookup's own rules would store (englishName, then
// CleanCityName). A place whose name cleans to nothing is left out, so it resolves as a miss.
func readGeoNamesCities(path string, english map[uint][]englishCandidate) (map[uint]string, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("geoip: GeoNames' cities: %w", err)
	}
	defer z.Close()
	var entry *zip.File
	for _, f := range z.File {
		if f.Name == geoNamesCitiesEntry {
			entry = f
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("geoip: GeoNames' cities: %s holds no %s", path, geoNamesCitiesEntry)
	}
	r, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("geoip: GeoNames' cities: %w", err)
	}
	defer r.Close()
	out := map[uint]string{}
	err = eachGeoNamesRow(r, path, 19, func(cols []string) error {
		// geonameid, name, asciiname, alternatenames, latitude, longitude, feature class, feature code, country code,
		// cc2, admin1 code, admin2, admin3, admin4, population, elevation, dem, timezone, modification date.
		id, err := geoNamesID(cols[0])
		if err != nil {
			return err
		}
		if name := CleanCityName(englishName(cols[1], english[id])); name != "" {
			out[id] = strings.Clone(name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// geoNamesDivision is one first-level division of admin1CodesASCII.txt.
type geoNamesDivision struct{ country, name string }

// readGeoNamesAdmin1 reads admin1CodesASCII.txt: the GeoNames id of each first-level division → its country and name.
func readGeoNamesAdmin1(path string) (map[uint]geoNamesDivision, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("geoip: GeoNames' regions: %w", err)
	}
	defer f.Close()
	out := map[uint]geoNamesDivision{}
	err = eachGeoNamesRow(f, path, 4, func(cols []string) error {
		// "BE.VLG", name, ASCII name, geonameid.
		country, _, ok := strings.Cut(cols[0], ".")
		if !ok || len(country) != 2 {
			return fmt.Errorf("code %q", cols[0])
		}
		id, err := geoNamesID(cols[3])
		if err != nil {
			return err
		}
		out[id] = geoNamesDivision{country: country, name: strings.Clone(cols[1])}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// geoNamesRegions names each ISO 3166-2 code of the table by its GeoNames division. A code whose division GeoNames no
// longer has, or has under another country, is left out (a miss), never named by a guess.
func geoNamesRegions(table string, divisions map[uint]geoNamesDivision) (map[regionKey]string, error) {
	out := map[regionKey]string{}
	for n, line := range strings.Split(table, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		code, id, ok := strings.Cut(line, "\t")
		country, sub, okCode := strings.Cut(code, "-")
		if !ok || !okCode || len(country) != 2 || sub == "" || strings.ToUpper(code) != code {
			return nil, fmt.Errorf("geoip: iso3166-2.tsv line %d: %q", n+1, line)
		}
		gid, err := geoNamesID(id)
		if err != nil {
			return nil, fmt.Errorf("geoip: iso3166-2.tsv line %d: %w", n+1, err)
		}
		if d, found := divisions[gid]; found && d.country == country && d.name != "" {
			out[regionKey{country, sub}] = d.name
		}
	}
	return out, nil
}

// eachGeoNamesRow calls row with each line of a GeoNames file split on tabs, and stops at the first line that does not
// have exactly cols columns or that row refuses: GeoNames' files have no quoting, so a tab never sits inside a value.
// The columns share their line's memory and one slice serves every line, so row clones what it keeps (a cities file
// is 238,000 lines: a fresh slice per line was 40% of the build's allocation).
func eachGeoNamesRow(r io.Reader, path string, cols int, row func([]string) error) error {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 64<<10), geoNamesMaxLine)
	fields := make([]string, 0, cols)
	for n := 1; s.Scan(); n++ {
		fields = fields[:0]
		for line := s.Text(); ; {
			value, rest, more := strings.Cut(line, "\t")
			fields = append(fields, value)
			if !more {
				break
			}
			line = rest
		}
		if len(fields) != cols {
			return fmt.Errorf("geoip: %s line %d has %d columns, want %d", path, n, len(fields), cols)
		}
		if err := row(fields); err != nil {
			return fmt.Errorf("geoip: %s line %d: %w", path, n, err)
		}
	}
	if err := s.Err(); err != nil {
		return fmt.Errorf("geoip: read %s: %w", path, err)
	}
	return nil
}

// geoNamesID parses a GeoNames id: an unsigned decimal integer, never 0.
func geoNamesID(s string) (uint, error) {
	id, err := strconv.ParseUint(s, 10, strconv.IntSize)
	if err != nil || id == 0 {
		return 0, errors.New("geonameid " + strconv.Quote(s))
	}
	return uint(id), nil
}
