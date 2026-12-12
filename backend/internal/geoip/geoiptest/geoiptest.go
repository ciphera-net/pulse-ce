// Package geoiptest writes the geo fixtures the place-name tests of several packages share: a folder of GeoNames files
// and a GeoIP database that names countries only, the shape of DB-IP's free IP to City Lite file. Tests only.
//
// The GeoNames rows are real (GeoNames, https://www.geonames.org, CC BY 4.0), cut to a few places, so they meet the
// real ISO 3166-2 table internal/geoip embeds: BE-BRU is Brussels Capital because that table names GeoNames' division
// 2800867, which admin1CodesASCII.txt below calls so.
package geoiptest

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// The files of GeoNames' folder, as internal/geoip reads them.
const (
	CitiesFile  = "cities500.zip"
	Admin1File  = "admin1CodesASCII.txt"
	EnglishFile = "alternateNamesV2-en.txt"
)

// Cities are cities500.txt's rows for the fixture's places (19 tab-separated columns; the alternate-names column cut).
// What each tests is in internal/geoip's TestGeoNamesPlaceIndexHoldsExactlyTheFixture.
var Cities = []string{
	"2800866\tBrussels\tBrussels\t\t50.85045\t4.34878\tP\tPPLC\tBE\t\tBRU\tBRU\t21\t\t1019022\t\t28\tEurope/Brussels\t2024-05-03",
	"2797656\tGent\tGent\t\t51.05\t3.71667\tP\tPPL\tBE\t\tVLG\tVOV\t44\t44021\t265086\t\t10\tEurope/Brussels\t2023-02-19",
	"2886242\tKöln\tKoeln\t\t50.93333\t6.95\tP\tPPLA2\tDE\t\t07\t053\t05315\t05315000\t1024621\t\t58\tEurope/Berlin\t2026-05-06",
	"5128581\tNew York City\tNew York City\t\t40.71427\t-74.00597\tP\tPPL\tUS\t\tNY\t\t\t\t8804190\t10\t57\tAmerica/New_York\t2026-03-07",
	"5133273\tQueens\tQueens\t\t40.68149\t-73.83652\tP\tPPLA2\tUS\t\tNY\t081\t\t\t2316841\t12\t13\tAmerica/New_York\t2026-09-14",
	"498817\tSaint Petersburg\tSaint Petersburg\t\t59.93863\t30.31413\tP\tPPLA\tRU\t\t66\t\t\t\t5351935\t\t11\tEurope/Moscow\t2026-10-20",
	"2759798\tAmstelveen\tAmstelveen\t\t52.30083\t4.86389\tP\tPPL\tNL\t\t07\t0362\t\t\t79639\t\t0\tEurope/Amsterdam\t2017-10-17",
	"2766632\tSankt Josef (Weststeiermark)\tSankt Josef (Weststeiermark)\t\t46.90917\t15.33639\tP\tPPLA3\tAT\t\t06\t603\t60326\t\t710\t\t351\tEurope/Vienna\t2026-11-23",
	"2761369\tVienna\tVienna\t\t48.20849\t16.37208\tP\tPPLC\tAT\t\t09\t900\t\t\t1691468\t171\t193\tEurope/Vienna\t2025-11-01",
}

// Admin1 are admin1CodesASCII.txt's rows for the fixture's divisions (code, name, ASCII name, GeoNames id).
var Admin1 = []string{
	"BE.BRU\tBrussels Capital\tBrussels Capital\t2800867",
	"BE.VLG\tFlanders\tFlanders\t3337388",
	"BE.WAL\tWallonia\tWallonia\t3337387",
	"DE.07\tNorth Rhine-Westphalia\tNorth Rhine-Westphalia\t2861876",
	"NL.07\tNorth Holland\tNorth Holland\t2749879",
	"US.NY\tNew York\tNew York\t5128638",
	"AT.09\tVienna\tVienna\t2761367",
	"FR.11\tÎle-de-France\tIle-de-France\t3012874",
}

// English are alternateNamesV2.txt's English rows for the fixture's places (alternateNameId, geonameid, isolanguage,
// name, isPreferredName, isShortName, isColloquial, isHistoric, from, to).
var English = []string{
	"1593467\t2800866\ten\tBrussels\t1\t1\t\t\t\t",
	"11284782\t2800866\ten\tCity of Brussels\t\t\t\t\t\t",
	"1610028\t2797656\ten\tGhent\t\t\t\t\t\t",
	"1599780\t2886242\ten\tCologne\t1\t\t\t\t\t",
	"1554355\t5128581\ten\tBig Apple\t\t\t1\t\t\t",
	"1614284\t5128581\ten\tNew York City\t\t\t\t\t\t",
	"9138713\t5128581\ten\tNew York\t1\t1\t\t\t\t",
	"12663560\t5128581\ten\tThe Big Apple\t\t\t1\t\t\t",
	"13135555\t5133273\ten\tBorough of Queens\t\t\t\t\t\t",
	"16409446\t5133273\ten\tQueens\t\t\t\t\t\t",
	"19767901\t5133273\ten\tQueens County\t\t\t\t\t\t",
	"300633\t498817\ten\tLeningrad\t\t\t\t1\t1924\t1991",
	"300636\t498817\ten\tPetrograd\t\t\t\t1\t1914\t1924",
	"300637\t498817\ten\tPeterburg\t\t\t1\t\t\t",
	"1597204\t498817\ten\tSaint Petersburg\t\t\t\t\t\t",
	"2417767\t498817\ten\tSt. Petersburg\t\t\t\t\t\t",
	"13288312\t498817\ten\tSt Petersburg\t\t1\t\t\t\t",
	"1618015\t2759798\ten\tAmstelveen\t\t\t\t\t\t",
	"1649373\t2761369\ten\tVienna\t\t\t\t\t\t",
}

// WriteGeoNames writes the fixture's three GeoNames files into dir, which must exist.
func WriteGeoNames(dir string) error {
	var zipped bytes.Buffer
	z := zip.NewWriter(&zipped)
	w, err := z.Create("cities500.txt")
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(lines(Cities))); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return errors.Join(
		os.WriteFile(filepath.Join(dir, CitiesFile), zipped.Bytes(), 0o644),
		os.WriteFile(filepath.Join(dir, Admin1File), []byte(lines(Admin1)), 0o644),
		os.WriteFile(filepath.Join(dir, EnglishFile), []byte(lines(English)), 0o644),
	)
}

func lines(rows []string) string { return strings.Join(rows, "\n") + "\n" }

// CountryOnlyNetwork is the one network of WriteCountryOnlyMMDB's database, and CountryOnlyCountry its country.
const (
	CountryOnlyNetwork = "192.0.2.0/24"
	CountryOnlyCountry = "BE"
)

// WriteCountryOnlyMMDB writes a GeoIP database (MaxMind DB format 2.0, IPv4, typed "DBIP-City-Lite" so geoip2 opens it)
// whose one network, CountryOnlyNetwork, names its country and nothing else: no city, no subdivision, no GeoNames id.
// That is the shape DB-IP's free Lite file has for the place-name index, written here because no MMDB writer is
// vendored. The format: https://maxmind.github.io/MaxMind-DB/.
func WriteCountryOnlyMMDB(path string) error {
	// * The search tree: 24 nodes, one per bit of 192.0.2.0/24. Node i follows the network's bit i to node i+1 and
	// * sends the other bit to "no data" (node count); node 23's record points at the data, whose pointer value is
	// * node count + 16 (the separator) + its offset in the data section (0).
	const nodes = 24
	prefix := binary.BigEndian.Uint32([]byte{192, 0, 2, 0})
	var tree bytes.Buffer
	for i := 0; i < nodes; i++ {
		next := uint32(i + 1)
		if i == nodes-1 {
			next = nodes + 16
		}
		left, right := uint32(nodes), uint32(nodes)
		if prefix>>(31-i)&1 == 1 {
			right = next
		} else {
			left = next
		}
		tree.Write(uint24(left))
		tree.Write(uint24(right))
	}
	var out bytes.Buffer
	out.Write(tree.Bytes())
	out.Write(make([]byte, 16))
	out.Write(mmdbMap(mmdbPair("country", mmdbMap(mmdbPair("iso_code", mmdbString(CountryOnlyCountry))))))
	out.WriteString("\xAB\xCD\xEFMaxMind.com")
	out.Write(mmdbMap(
		mmdbPair("binary_format_major_version", mmdbUint(5, 2)),
		mmdbPair("binary_format_minor_version", mmdbUint(5, 0)),
		mmdbPair("build_epoch", mmdbUint(9, 1765324800)),
		mmdbPair("database_type", mmdbString("DBIP-City-Lite")),
		mmdbPair("description", mmdbMap(mmdbPair("en", mmdbString("A country-only test database")))),
		mmdbPair("ip_version", mmdbUint(5, 4)),
		mmdbPair("languages", mmdbArray(mmdbString("en"))),
		mmdbPair("node_count", mmdbUint(6, nodes)),
		mmdbPair("record_size", mmdbUint(5, 24)),
	))
	return os.WriteFile(path, out.Bytes(), 0o644)
}

func uint24(v uint32) []byte { return []byte{byte(v >> 16), byte(v >> 8), byte(v)} }

// The data section's encoding: a control byte of type (top 3 bits) and size (low 5 bits), an extended type in the
// next byte when the type is past 7. Every value here is short enough for the 5-bit size.
func mmdbControl(typ, size int) []byte {
	if typ <= 7 {
		return []byte{byte(typ<<5 | size)}
	}
	return []byte{byte(size), byte(typ - 7)}
}

func mmdbString(s string) []byte { return append(mmdbControl(2, len(s)), s...) }

// mmdbUint encodes an unsigned integer of the given type (5 uint16, 6 uint32, 9 uint64) in as few bytes as it needs.
func mmdbUint(typ int, v uint64) []byte {
	var b []byte
	for ; v > 0; v >>= 8 {
		b = append([]byte{byte(v)}, b...)
	}
	return append(mmdbControl(typ, len(b)), b...)
}

func mmdbPair(key string, value []byte) []byte { return append(mmdbString(key), value...) }

func mmdbMap(pairs ...[]byte) []byte {
	return append(mmdbControl(7, len(pairs)), bytes.Join(pairs, nil)...)
}

func mmdbArray(items ...[]byte) []byte {
	return append(mmdbControl(11, len(items)), bytes.Join(items, nil)...)
}
