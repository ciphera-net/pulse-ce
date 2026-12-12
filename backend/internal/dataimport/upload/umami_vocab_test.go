package upload

// Umami's own vocabulary (PULSE-115, M8; design §3.12m8). Kept in its own file, never inside
// pipeline_test.go, so a rebase onto M6's own tests never has to merge this milestone's additions
// into that file's content.

import (
	"fmt"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
)

// TestUmamiPlaceNamesResolveOrMiss is the M8-l sanity baseline the (other) regression below reads
// against: Umami's region resolves through the SAME place-name index Plausible's does (identical
// "COUNTRY-CODE" wire shape, M8 §5), and its city — already an English name, never a GeoNames id —
// only cleans, and never misses.
func TestUmamiPlaceNamesResolveOrMiss(t *testing.T) {
	s := scope(everything())
	s.Vocab = vocab.For(sourceid.Umami)
	cases := []struct {
		dimension, value, parent string
		wantValue                string
		wantMiss                 bool
	}{
		{"region", "BE-VOV", "BE", "Test Region VOV", false},
		{"region", "be-vov", "be", "Test Region VOV", false}, // * any case, like Plausible's
		{"region", "BE-ZZZ", "BE", "Unknown", true},          // * a real code the index does not hold
		{"city", "New York (borough)", "US", "New York", false},
		{"city", "Ghent", "BE", "Ghent", false},
		// * Umami's city is already a name: an unresolvable-looking string still cleans and stores,
		// * never a miss (M8-l: "city never misses").
		{"city", "Nowhereville", "US", "Nowhereville", false},
	}
	for i, c := range cases {
		r := dim(daySeq(i), c.dimension, c.value)
		r.Parent = str(c.parent)
		out, rf := Process(s, &BatchRows{Dimensions: []DimensionRow{r}})
		if rf != nil {
			t.Fatalf("%s %q: refused %+v", c.dimension, c.value, rf)
		}
		if len(out.Rows.Dimensions) != 1 {
			t.Fatalf("%s %q: skipped %v, want one row kept", c.dimension, c.value, out.Skipped)
		}
		got := out.Rows.Dimensions[0].Value
		missed := out.PlaceNameMisses[c.dimension] == 1
		if got != c.wantValue || missed != c.wantMiss {
			t.Errorf("%s %q under %q: stored %q, miss %v; want %q, miss %v",
				c.dimension, c.value, c.parent, got, missed, c.wantValue, c.wantMiss)
		}
	}
	// * M8-l's own text specifies TrimSpace on both hooks, and cityFn carries one; called through
	// * Process() above, stage 5's textclean.Clean already trims every value before either hook ever
	// * sees it, so a resolver missing its own trim is invisible there. Called directly, as here, it is
	// * not: a surrounding-space region code must resolve exactly like its trimmed form.
	v := vocab.For(sourceid.Umami)
	if name, ok := v.Region(" BE-VOV "); !ok || name != "Test Region VOV" {
		t.Errorf("Region(%q) = %q, %v; want %q, true (regionFn must trim like cityFn does)", " BE-VOV ", name, ok, "Test Region VOV")
	}
}

// TestUmamiCapBucketNeverReachesAResolver is the M8-m regression (verification #2, §0.2): the
// cardinality cap's sentinel value, database.DataImportOtherValue, is a BUCKET, not a region code or
// a city name, so it must never be handed to umami's regionFn/cityFn. Before M6's fix, the shared
// guard in pipeline.go excluded region/city from the check every other dimension already had, so
// "(other)" reached the resolver and came back a miss (a cardinality artifact masquerading as an
// honest pulse_data_import_place_name_miss_total increment). M8 does not touch pipeline.go — this
// proves the shared fix also holds when the table wired in is Umami's own, whose city is exactly the
// dimension a real site is most likely to push past the 1,000-value cap on a single day (§0.2).
//
// MUTATION CHECK: narrow the `value == database.DataImportOtherValue` guard in pipeline.go's
// normaliseDimension to skip city (e.g. `... && dimension != "city"`), and city's case goes red here —
// cityFn is nil-safe and unconditionally ok, so it would silently "resolve" (other) to the cleaned
// string "(other)" and fall into normalisePlace, which reattaches the row's real country. The stored
// VALUE assertion below would not by itself catch this (cityFn is a no-op on that string), but the
// same if also checks the row's PARENT, which flips from "" to "US" the moment normalisePlace runs —
// that is what trips the t.Fatalf, before the miss-count and skip assertions further down are ever
// reached.
func TestUmamiCapBucketNeverReachesAResolver(t *testing.T) {
	s := scope(everything())
	s.Vocab = vocab.For(sourceid.Umami)
	if s.Vocab == nil || !s.Vocab.PlaceNames {
		t.Fatal("vocab.For(sourceid.Umami) has no place-name resolver wired; the tests below prove nothing")
	}
	for i, dimension := range []string{"region", "city"} {
		r := dim(daySeq(i), dimension, database.DataImportOtherValue)
		r.Parent = str("US")
		out, rf := Process(s, &BatchRows{Dimensions: []DimensionRow{r}})
		if rf != nil {
			t.Fatalf("%s: refused %+v", dimension, rf)
		}
		if len(out.Rows.Dimensions) != 1 || out.Rows.Dimensions[0].Value != database.DataImportOtherValue ||
			out.Rows.Dimensions[0].Parent != "" {
			t.Fatalf("%s: (other) stored as %+v, want one row, value %q, parent \"\"",
				dimension, out.Rows.Dimensions, database.DataImportOtherValue)
		}
		if len(out.Skipped) != 0 {
			t.Errorf("%s: (other) was skipped as %v; the cap's bucket is not a value to drop", dimension, out.Skipped)
		}
		// * A resolver call on the literal string "(other)" would count a miss for region (no country
		// * prefix's "-" splits it: RegionName's own ok=false path) or, for city, would still be ok=true
		// * (CleanCityName never misses) but is the wrong assertion to rely on — the row's STORED value
		// * above is what would betray a call reaching cityFn, since it is nil-safe and always "resolves".
		if got := out.PlaceNameMisses[dimension]; got != 0 {
			t.Errorf("%s: (other) moved the miss tally by %d; the sentinel must never reach a resolver", dimension, got)
		}
	}
}

// daySeq spells a distinct February 2025 day per case index, inside scope(everything())'s step
// window, so unrelated cases in the same batch never collide on one (date, dimension, parent, value)
// key.
func daySeq(i int) string {
	return fmt.Sprintf("2025-02-%02d", i+1)
}
