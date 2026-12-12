package database

import "fmt"

// CHJSONTextExpr is ClickHouse's twin of Postgres's `properties->>key` for the mirrored
// `properties` column (Postgres's own jsonb::text rendering, copied verbatim by CDC), with the key
// bound as the named String parameter keyParam (e.g. "pk1" → {pk1:String}). It returns exactly
// what `->>` returns for every JSON value shape:
//
//   - properties NULL, or the key absent at the top level → SQL NULL;
//   - JSON null → SQL NULL;
//   - a string → the unquoted, unescaped string (JSONExtractString);
//   - anything else (number, bool, array, object) → its own JSON text, byte for byte as jsonb
//     renders it: trim(simpleJSONExtractRaw(...)) started AFTER every textual false match of
//     `"key":` nested inside an earlier top-level sibling.
//
// The non-string branch and its false-match skip are the event-properties surface's measured
// expression (internal/analytics/chdash/event_properties.go, eventPropertyValuesCHQuery — its
// comment records why JSONExtractRaw would reformat numbers and nested spacing, and the nested
// sibling-key collision this skip exists for); this generator states it once for callers that
// need it per key (funnel event steps, several property filters per step). The NULL/absent guard
// is the one thing that query never needed, because it reads only rows where JSONHas holds.
func CHJSONTextExpr(keyParam string) string {
	k := fmt.Sprintf("{%s:String}", keyParam)
	pattern := fmt.Sprintf(`concat('"', %s, '":')`, k)
	pairs := `JSONExtractKeysAndValuesRaw(assumeNotNull(properties))`
	target := fmt.Sprintf(`arrayFirstIndex(p -> p.1 = %s, %s)`, k, pairs)
	falseMatches := fmt.Sprintf(`arraySum(arrayMap(i -> if(i < %s, countSubstrings((%s)[i].2, %s), 0), arrayEnumerate(%s)))`,
		target, pairs, pattern, pairs)
	start := fmt.Sprintf(`arrayFold((acc, x) -> (position(assumeNotNull(properties), %[1]s, acc.2), position(assumeNotNull(properties), %[1]s, acc.2) + 1), range(1::UInt64, %[2]s + 2), (0::UInt64, 1::UInt64)).1`,
		pattern, falseMatches)
	return fmt.Sprintf(`if(properties IS NULL OR NOT JSONHas(assumeNotNull(properties), %[1]s), NULL,
		CASE JSONType(assumeNotNull(properties), %[1]s)
			WHEN 'Null' THEN NULL
			WHEN 'String' THEN toNullable(JSONExtractString(assumeNotNull(properties), %[1]s))
			ELSE toNullable(trim(simpleJSONExtractRaw(substring(assumeNotNull(properties), %[2]s), %[1]s)))
		END)`, k, start)
}
