package api

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The Search page's filter grammar (gsc_search_handlers.go reads it from a request). It stays in every edition,
// although the Search page is a paid feature of the self-hosted editions (Community Edition plan, the pre-launch batch
// of 10-12-2026): a saved filter set is checked with it (saved_filters.go, validSearchSet), and parsing a string reads
// no Search Console data.

// Search filter limits: the page has four kinds, each usually once; these bound the statement a request can build.
const (
	maxSearchFilters      = 10
	maxSearchFilterValues = 100
)

// searchDevices are Google's devices, the only values a device filter takes (compared in capitals).
var searchDevices = map[string]bool{"DESKTOP": true, "MOBILE": true, "TABLET": true}

// parseSearchFilterString is parseSearchFilters without the request: the filters, or the message of a 400. The
// grammar is the dashboard's (`v2:kind|operator|value;value,...`, values escaped in version 2, see
// unescapeFilterValue). The Search reads have their own parser because their kinds are not the dashboard's: the shared
// ParseFilters keeps refusing `keyword`, so no other read is ever handed a kind it cannot build. A country is Google's
// ISO 3166-1 alpha-3 code (the app converts it for display); a device is one of Google's three. "Match any" is
// refused: the Search reads join their filters with AND.
func parseSearchFilterString(raw string) ([]database.DimensionFilter, string) {
	if strings.HasPrefix(raw, filtersAnyPrefix) {
		return nil, errFilterAnyNotHere
	}
	isV2 := strings.HasPrefix(raw, filtersV2Prefix)
	raw = strings.TrimPrefix(raw, filtersV2Prefix)
	var filters []database.DimensionFilter
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		segments := strings.SplitN(part, "|", 3)
		if len(segments) != 3 {
			return nil, "Invalid filter format: expected dimension|operator|value"
		}
		kind, operator, valuesRaw := strings.TrimSpace(segments[0]), strings.TrimSpace(segments[1]), strings.TrimSpace(segments[2])
		if _, ok := database.SearchKinds[kind]; !ok {
			return nil, "The Search page filters by keyword, page, country and device, not by " + kind
		}
		if !database.ValidOperator(operator) {
			return nil, "Invalid filter operator: " + operator + ". Must be one of: is, is_not, contains, not_contains"
		}
		if (operator == "contains" || operator == "not_contains") && kind != "keyword" && kind != "page" {
			return nil, "A " + kind + " filter takes is or is_not"
		}
		if valuesRaw == "" {
			return nil, "Filter value cannot be empty"
		}
		values := strings.Split(valuesRaw, ";")
		if len(values) > maxSearchFilterValues {
			return nil, fmt.Sprintf("A filter takes at most %d values", maxSearchFilterValues)
		}
		for i, v := range values {
			v = strings.TrimSpace(v)
			if isV2 {
				v = unescapeFilterValue(v)
			}
			if v == "" {
				return nil, "Filter value cannot be empty"
			}
			switch kind {
			case "country":
				v = strings.ToLower(v)
				if !isAlpha3(v) {
					return nil, "A country filter takes Google's three-letter country codes, such as deu"
				}
			case "device":
				v = strings.ToUpper(v)
				if !searchDevices[v] {
					return nil, "A device filter takes desktop, mobile or tablet"
				}
			}
			values[i] = v
		}
		filters = append(filters, database.DimensionFilter{Dimension: kind, Operator: operator, Values: values})
		if len(filters) > maxSearchFilters {
			return nil, fmt.Sprintf("At most %d filters can be applied at once", maxSearchFilters)
		}
	}
	return filters, ""
}

func isAlpha3(v string) bool {
	if len(v) != 3 {
		return false
	}
	for _, r := range v {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}
