package api

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDashboardCacheCarriesEveryResponseField is the guard the 02-09-2026
// campaigns bug was missing: DashboardCachedData is a hand-enumerated copy of
// DashboardResponse, so a field added to the response and not to the cache
// shape (or to the two conversion helpers) was silently STRIPPED on every
// cache hit — the first request served it, every request inside the TTL
// served it empty, and the flapping read as a data bug.
//
// The test fills EVERY field of DashboardResponse with a non-zero value by
// reflection, round-trips it through cachedFromResponse → responseFromCached,
// and fails on any field that came back zero. Adding a response field without
// carrying it through the cache now names the field here instead of shipping
// a sometimes-empty payload.
func TestDashboardCacheCarriesEveryResponseField(t *testing.T) {
	// Deliberately not cached, each with the reason (also documented on the
	// helpers): Site is rebuilt per request from the live row, DateRange and
	// Interval are recomputed from the request.
	exempt := map[string]string{
		"Site":      "rebuilt per request from the live site row",
		"DateRange": "recomputed from the request",
		"Interval":  "recomputed from the request (the bucket the server picked)",
	}

	resp := &DashboardResponse{}
	v := reflect.ValueOf(resp).Elem()
	tp := v.Type()
	for i := 0; i < tp.NumField(); i++ {
		if _, ok := exempt[tp.Field(i).Name]; ok {
			continue
		}
		f := v.Field(i)
		switch f.Kind() {
		case reflect.Slice:
			f.Set(reflect.Append(reflect.MakeSlice(f.Type(), 0, 1), reflect.New(f.Type().Elem()).Elem()))
		case reflect.Ptr:
			f.Set(reflect.New(f.Type().Elem()))
		case reflect.Int:
			f.SetInt(7)
		case reflect.Struct:
			// * A value struct (the imported-history provenance): non-zero in every field
			// * it has, so a helper that drops ANY of them leaves the whole value unequal.
			fillStruct(t, tp.Field(i).Name, f)
		case reflect.Map:
			// * A keyed map of value structs (the per-card provenance): one filled entry.
			if f.Type().Key().Kind() != reflect.String || f.Type().Elem().Kind() != reflect.Struct {
				t.Fatalf("field %s is a %s — teach this test how to fill it", tp.Field(i).Name, f.Type())
			}
			m := reflect.MakeMap(f.Type())
			entry := reflect.New(f.Type().Elem()).Elem()
			fillStruct(t, tp.Field(i).Name, entry)
			m.SetMapIndex(reflect.ValueOf("x"), entry)
			f.Set(m)
		default:
			t.Fatalf("field %s has kind %s — teach this test how to fill it", tp.Field(i).Name, f.Kind())
		}
	}

	site := &database.Site{ID: "11111111-1111-4111-8111-111111111111", Domain: "parity.example.com"}
	got := responseFromCached(site, cachedFromResponse(resp))

	gv := reflect.ValueOf(got).Elem()
	for i := 0; i < tp.NumField(); i++ {
		name := tp.Field(i).Name
		if _, ok := exempt[name]; ok {
			continue
		}
		k := gv.Field(i).Kind()
		if gv.Field(i).IsZero() || ((k == reflect.Struct || k == reflect.Map) && !reflect.DeepEqual(gv.Field(i).Interface(), v.Field(i).Interface())) {
			t.Errorf("DashboardResponse.%s DID NOT SURVIVE the cache round-trip — add it to "+
				"cache.DashboardCachedData AND both helpers (this is the exact shape of the "+
				"02-09-2026 campaigns bug)", name)
		}
	}
	if got.Site == nil {
		t.Error("Site must be rebuilt from the live row on the cache-hit path")
	}
}

// fillStruct sets every field of a value struct non-zero, so a helper that drops ANY of them
// leaves the whole value unequal.
func fillStruct(t *testing.T, name string, f reflect.Value) {
	t.Helper()
	for j := 0; j < f.NumField(); j++ {
		switch sf := f.Field(j); sf.Kind() {
		case reflect.Bool:
			sf.SetBool(true)
		case reflect.String:
			sf.SetString("x")
		case reflect.Ptr:
			// * A nullable string (the provenance's from/through/source/reason, M4-a): set.
			if sf.Type().Elem().Kind() != reflect.String {
				t.Fatalf("field %s.%s is a %s — teach this test how to fill it", name, f.Type().Field(j).Name, sf.Type())
			}
			x := reflect.New(sf.Type().Elem())
			x.Elem().SetString("x")
			sf.Set(x)
		default:
			t.Fatalf("field %s.%s has kind %s — teach this test how to fill it", name, f.Type().Field(j).Name, sf.Kind())
		}
	}
}

// TestDashboardHydrationHasExactlyOneImplementation is the half the round-trip
// test cannot see: the round-trip proves the HELPERS are complete, but the
// 02-09-2026 incident's second act was a THIRD call site that did not use
// them — the pre-singleflight fast path every warm-cache request takes, still
// carrying its own field list after the two singleflight copies were fixed.
// This scan refuses any hydrate outside responseFromCached: the only line in
// the handler source allowed to read `cached.Stats` is the helper itself.
func TestDashboardHydrationHasExactlyOneImplementation(t *testing.T) {
	src, err := os.ReadFile("stats.go")
	if err != nil {
		t.Fatalf("read stats.go: %v", err)
	}
	if n := strings.Count(string(src), "cached.Stats"); n != 1 {
		t.Fatalf("stats.go reads cached.Stats %d times, want exactly 1 (inside responseFromCached) — "+
			"a second hydrate site is how a cache-carried field gets stripped on one path and served on another", n)
	}
}
