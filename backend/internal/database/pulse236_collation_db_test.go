package database_test

// ══════════════════════════════════════════════════════════════════════════════════════════
// PULSE-236 — collation-exactness adversarial regression test.
// ══════════════════════════════════════════════════════════════════════════════════════════
//
// Problem: every ranked dashboard card breaks a primary-count tie with a bare text column and
// then truncates with LIMIT/rn<=N. Postgres's database collation is en_US.utf8 (locale rules:
// punctuation and case ignored at the first comparison level); the ClickHouse engine compares
// String columns as raw bytes. When a tie group straddles the limit boundary, the two engines
// can keep a DIFFERENT member. Decision: both engines break text ties in BYTE order -- Postgres
// gets an explicit `COLLATE "C"` on every such tie-break key.
//
// This fixture seeds a six-way tie (identical visitors AND pageviews on every referrer) whose
// en_US.utf8 order differs from byte order on all three axes the review named: mixed case
// ("Zebra" vs "apple" -- en_US compares base letters case-insensitively, so "apple" < "Zebra";
// byte order compares the raw code units, where 'Z' 0x5A < 'a' 0x61, so "Zebra" < "apple"),
// punctuation (three paths differing only in "-" vs "_" vs no separator), and a non-ASCII value
// (a leading U+00DC encodes to a UTF-8 lead byte of 0xC3, which outranks every ASCII byte).
//
// Go's own `<` operator on strings is already a byte-wise comparison (identical to Postgres's
// COLLATE "C" and to ClickHouse's native String comparison), so the "expected" slice below is
// computed with a plain Go sort -- no engine-specific logic, no hand-maintained literal order.

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestPulse236ReferrerTieBreakOrdersByByteNotLocale seeds a six-way visitors/pageviews tie on
// the "referrer" dimension and asserts GetTopReferrers truncates it at the byte-order boundary.
//
// Before the COLLATE "C" fix (internal/database/imported.go's breakdown.query, which
// dimensionRatesBreakdown's GetTopReferrers call composes), the appended tie-break used
// Postgres's DEFAULT collation (en_US.utf8) -- locale rules that disagree with byte order on
// every one of this fixture's six values, so LIMIT=3 kept a different three-member slice, in a
// different order, than the byte-order truth. After the fix, the kept slice and its order are
// byte-exact.
func TestPulse236ReferrerTieBreakOrdersByByteNotLocale(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset int) time.Time { return today.Add(time.Duration(offset) * time.Hour) }

	// Six referrers, each exactly one visitor and one pageview -- a genuine, total tie on
	// GetTopReferrers' own ranking (`visitors DESC, pageviews DESC`).
	values := []string{"Zebra", "apple", "/a-b", "/ab", "/a_c", "Ümlaut"}
	for i, v := range values {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: "p236-s" + v, visitorID: "p236-v" + v, path: "/landing",
			referrer: v, ts: at(i + 1),
		})
	}

	// The byte-order truth, computed with Go's own (byte-wise) string comparison -- no hand
	// literal, no engine-specific logic. Every candidate ties on visitors/pageviews, so this sort
	// is the WHOLE ranking.
	expectedAll := append([]string(nil), values...)
	sort.Strings(expectedAll)
	wantTop3 := expectedAll[:3]

	got, err := c.GetTopReferrers(context.Background(), siteID, today, end, 3, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("fixture sanity: limit=3 over a 6-way tie must return exactly 3 rows, got %d: %+v", len(got), got)
	}
	gotTop3 := make([]string, len(got))
	for i, r := range got {
		gotTop3[i] = r.Referrer
		if r.Pageviews != 1 || r.Visitors != 1 {
			t.Fatalf("fixture sanity: every referrer must tie at pageviews=1 visitors=1, got %+v", r)
		}
	}

	for i := range wantTop3 {
		if gotTop3[i] != wantTop3[i] {
			t.Errorf("GetTopReferrers tie-break at the limit boundary is not byte-order: position %d got %q want %q (full got=%v want=%v, full byte-order ranking=%v)",
				i, gotTop3[i], wantTop3[i], gotTop3, wantTop3, expectedAll)
			return
		}
	}
}
