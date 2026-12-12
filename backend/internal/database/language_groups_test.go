package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PULSE-173: the Audience → Languages card's GROUPED view (option C of the language-flags
// options round). GetLanguageGroupStats groups by the PRIMARY language subtag, computed
// server-side directly over the underlying visits — visitors are not additive across locales
// (the sum-of-parts test below), and bounce/duration cannot be averaged without weighting.
//
// Design: an internal note §5.

// langGroupEvent seeds one pageview with a controllable raw `language` value and an optional
// `visitor_id` (empty string = NULL, matching a pre-rollout row). All pageviews in one test are
// single-page sessions unless a caller adds a second event on the same sessionID.
func langGroupEvent(t *testing.T, c *database.Client, siteID, sessionID, visitorID string, language *string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	var visitor interface{}
	if visitorID != "" {
		visitor = visitorID
	}
	var lang interface{}
	if language != nil {
		lang = *language
	}
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, timestamp, language, excluded)
		VALUES ($1, $2, $3, $4, 'pageview', '/', 'desktop', 'Edge', $5, $6, false)`,
		id, siteID, sessionID, visitor, ts, lang)
	if err != nil {
		t.Fatalf("insert language-group event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

func langPtr(s string) *string { return &s }

func groupByKey(rows []*database.LanguageGroupStat, key string) *database.LanguageGroupStat {
	for _, r := range rows {
		if r.Language == key {
			return r
		}
	}
	return nil
}

// TestLanguageGroupKeySQLMatchesGo proves LanguageGroupKeyExpr (the SQL the query composes) and
// LanguageGroupKey (the Go twin) agree, rather than trusting two hand-written forms to stay in
// sync — the exact failure class TestReasonClassSQLMatchesGo exists for elsewhere in this
// package.
func TestLanguageGroupKeySQLMatchesGo(t *testing.T) {
	c := dbtesting.OpenDB(t)

	cases := []struct {
		name string
		raw  interface{} // nil for SQL NULL
		gofn string      // the Go-side input LanguageGroupKey is given ("" for the NULL case)
	}{
		{"plain region-qualified", "en-US", "en-US"},
		{"another region", "en-GB", "en-GB"},
		{"bare", "en", "en"},
		{"mixed case", "EN-us", "EN-us"},
		{"posix modifier", "en-US@posix", "en-US@posix"},
		{"script subtag", "zh-Hans-CN", "zh-Hans-CN"},
		{"UN M49 region", "es-419", "es-419"},
		{"empty string", "", ""},
		{"posix with no primary subtag", "@posix", "@posix"},
		{"SQL NULL", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := database.LanguageGroupKey(tc.gofn)
			var got string
			err := c.DB().QueryRow(
				`SELECT `+database.LanguageGroupKeyExpr+` FROM (SELECT $1::text AS language) t`, tc.raw,
			).Scan(&got)
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if got != want {
				t.Errorf("SQL gave %q, Go gave %q for raw=%v", got, want, tc.raw)
			}
		})
	}
}

// TestLanguageMemberRegion pins the BCP47 region-subtag extraction used for flag_region: the
// region is the subtag right after the primary language (skipping one optional 4-letter script
// subtag), and anything else in that position means no region.
func TestLanguageMemberRegion(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"en-US", "US"},
		{"en-us", "US"},
		{"zh-Hans-CN", "CN"},
		{"en", ""},
		{"en-GB-oxendict", "GB"},
		{"es-419", "419"},
		{"en-US@posix", "US"},
		{"zh-Hans", ""}, // script only, no region
		{"", ""},
	}
	for _, tc := range cases {
		if got := database.LanguageMemberRegion(tc.raw); got != tc.want {
			t.Errorf("LanguageMemberRegion(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// TestLanguageGroupStatsGroupingKeys seeds one session per raw tag shape the audit named
// (region-qualified, bare, mixed case, POSIX, a script subtag, and NULL) and asserts each lands
// in the right group, with the group's own Members carrying the RAW stored tag verbatim (never
// normalised — LocaleCount / display formatting is the frontend's job).
func TestLanguageGroupStatsGroupingKeys(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	tags := []*string{
		langPtr("en-US"), langPtr("en-GB"), langPtr("en"), langPtr("EN-us"),
		langPtr("en-US@posix"), langPtr("zh-Hans-CN"), nil, langPtr("fr-FR"),
	}
	for i, tag := range tags {
		langGroupEvent(t, c, site.ID, uuid.New().String(), uuid.New().String(), tag, base.Add(time.Duration(i)*time.Minute))
	}

	ctx := context.Background()
	groups, err := c.GetLanguageGroupStats(ctx, site.ID, base.Add(-time.Hour), base.Add(time.Hour), 50, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}

	en := groupByKey(groups, "en")
	if en == nil {
		t.Fatal("no \"en\" group returned")
	}
	if en.Visitors != 5 || en.Pageviews != 5 {
		t.Errorf("en group: visitors=%d pageviews=%d, want 5/5 (en-US, en-GB, en, EN-us, en-US@posix)", en.Visitors, en.Pageviews)
	}
	wantMembers := map[string]bool{"en-US": true, "en-GB": true, "en": true, "EN-us": true, "en-US@posix": true}
	if len(en.Members) != len(wantMembers) {
		t.Errorf("en.Members = %v, want exactly %v", en.Members, wantMembers)
	}
	for _, m := range en.Members {
		if !wantMembers[m] {
			t.Errorf("en.Members contains unexpected raw tag %q", m)
		}
		delete(wantMembers, m)
	}
	if len(wantMembers) != 0 {
		t.Errorf("en.Members is missing raw tags: %v (case must be preserved verbatim — EN-us stays EN-us)", wantMembers)
	}
	if en.LocaleCount != 5 {
		t.Errorf("en.LocaleCount = %d, want 5", en.LocaleCount)
	}

	if zh := groupByKey(groups, "zh"); zh == nil || zh.Visitors != 1 || len(zh.Members) != 1 || zh.Members[0] != "zh-Hans-CN" {
		t.Errorf("zh group = %+v, want one member \"zh-Hans-CN\"", zh)
	}
	if fr := groupByKey(groups, "fr"); fr == nil || fr.Visitors != 1 {
		t.Errorf("fr group = %+v, want visitors=1", fr)
	}
	if unk := groupByKey(groups, "Unknown"); unk == nil || unk.Visitors != 1 {
		t.Errorf("Unknown group (the NULL-language row) = %+v, want visitors=1", unk)
	}
}

// TestLanguageGroupStatsUnknownGroupHasHonestMembers is the B2 regression test (PULSE-173
// review): a pageview whose stored `language` column is SQL NULL is a REAL member row of the
// Unknown group, not a defensive case to discard. Before the fix, GetLanguageGroupStats skipped
// any member-level row scanned with a NULL language — so a site with NULL-language pageviews
// reported an Unknown group with Visitors > 0 but Members == nil and LocaleCount == 0, which is
// dishonest: the group's own totals said people were there, and its membership said none were.
func TestLanguageGroupStatsUnknownGroupHasHonestMembers(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	// Two distinct visitors, both with no language recorded at all.
	langGroupEvent(t, c, site.ID, uuid.New().String(), uuid.New().String(), nil, base)
	langGroupEvent(t, c, site.ID, uuid.New().String(), uuid.New().String(), nil, base.Add(time.Minute))

	groups, err := c.GetLanguageGroupStats(context.Background(), site.ID, base.Add(-time.Hour), base.Add(time.Hour), 50, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}
	unk := groupByKey(groups, "Unknown")
	if unk == nil {
		t.Fatal("no \"Unknown\" group returned")
	}
	if unk.Visitors != 2 || unk.Pageviews != 2 {
		t.Fatalf("Unknown group = %+v, want visitors=2 pageviews=2", unk)
	}
	// The bug: Members/LocaleCount stayed empty even though Visitors > 0.
	if unk.LocaleCount != 1 {
		t.Errorf("Unknown.LocaleCount = %d, want 1 — the NULL-language rows are one real member, "+
			"labelled the same way GetLanguageStats labels a NULL language", unk.LocaleCount)
	}
	if len(unk.Members) != 1 || unk.Members[0] != "Unknown" {
		t.Errorf("Unknown.Members = %v, want [\"Unknown\"] — matching GetLanguageStats' "+
			"COALESCE(language, 'Unknown') label for the same rows", unk.Members)
	}
}

// TestLanguageGroupStatsVisitorDedupe is the property the whole feature exists for: a visitor
// seen under TWO different locales in the same group counts ONCE, not twice — summing the flat
// per-locale LanguageStat rows could never give this, because visitors are not additive across
// locales.
func TestLanguageGroupStatsVisitorDedupe(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	visitor := uuid.New().String()
	// Same person, two sessions, two different (same-group) locales.
	langGroupEvent(t, c, site.ID, uuid.New().String(), visitor, langPtr("en-US"), base)
	langGroupEvent(t, c, site.ID, uuid.New().String(), visitor, langPtr("en-GB"), base.Add(10*time.Minute))
	// A second, distinct person under a third locale in the SAME group.
	langGroupEvent(t, c, site.ID, uuid.New().String(), uuid.New().String(), langPtr("en"), base.Add(20*time.Minute))

	groups, err := c.GetLanguageGroupStats(context.Background(), site.ID, base.Add(-time.Hour), base.Add(time.Hour), 50, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}
	en := groupByKey(groups, "en")
	if en == nil {
		t.Fatal("no \"en\" group returned")
	}
	if en.Visitors != 2 {
		t.Errorf("en.Visitors = %d, want 2 (one visitor counted once across en-US/en-GB, plus the second person) — "+
			"a naive sum of the flat per-locale rows would give 3", en.Visitors)
	}
	if en.Pageviews != 3 {
		t.Errorf("en.Pageviews = %d, want 3 (pageviews are NOT deduplicated across locales)", en.Pageviews)
	}
	if en.LocaleCount != 3 {
		t.Errorf("en.LocaleCount = %d, want 3 distinct raw tags", en.LocaleCount)
	}
}

// TestLanguageGroupStatsMembersOrderAndFlagRegion pins Members ordering (visitors desc) and the
// flag_region selection rule: the region comes from the MOST-VISITED member that HAS a region,
// skipping a more-visited member that has none.
func TestLanguageGroupStatsMembersOrderAndFlagRegion(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	seedN := func(tag string, n int, at time.Time) {
		for i := 0; i < n; i++ {
			langGroupEvent(t, c, site.ID, uuid.New().String(), uuid.New().String(), langPtr(tag), at.Add(time.Duration(i)*time.Second))
		}
	}

	t.Run("most-visited member with a region wins", func(t *testing.T) {
		seedN("en-US", 3, base)
		seedN("en-GB", 2, base.Add(time.Minute))
		seedN("en", 1, base.Add(2*time.Minute))

		groups, err := c.GetLanguageGroupStats(context.Background(), site.ID, base.Add(-time.Hour), base.Add(time.Hour), 50, nil)
		if err != nil {
			t.Fatalf("GetLanguageGroupStats: %v", err)
		}
		en := groupByKey(groups, "en")
		if en == nil {
			t.Fatal("no \"en\" group returned")
		}
		wantOrder := []string{"en-US", "en-GB", "en"}
		if len(en.Members) != len(wantOrder) {
			t.Fatalf("en.Members = %v, want %v", en.Members, wantOrder)
		}
		for i, m := range wantOrder {
			if en.Members[i] != m {
				t.Errorf("en.Members[%d] = %q, want %q (order by visitors desc: 3,2,1)", i, en.Members[i], m)
			}
		}
		if en.FlagRegion == nil || *en.FlagRegion != "US" {
			t.Errorf("en.FlagRegion = %v, want \"US\" (from the most-visited member, en-US)", en.FlagRegion)
		}
	})

	t.Run("a bare-only group gives null flag_region", func(t *testing.T) {
		seedN("ja", 3, base.Add(10*time.Minute))
		groups, err := c.GetLanguageGroupStats(context.Background(), site.ID, base.Add(-time.Hour), base.Add(time.Hour), 50, nil)
		if err != nil {
			t.Fatalf("GetLanguageGroupStats: %v", err)
		}
		ja := groupByKey(groups, "ja")
		if ja == nil {
			t.Fatal("no \"ja\" group returned")
		}
		if ja.FlagRegion != nil {
			t.Errorf("ja.FlagRegion = %v, want nil (no member has a region)", *ja.FlagRegion)
		}
	})

	t.Run("the most-visited member without a region is skipped", func(t *testing.T) {
		seedN("de", 10, base.Add(20*time.Minute))   // bare, most visited
		seedN("de-AT", 2, base.Add(21*time.Minute)) // has a region, fewer visitors
		groups, err := c.GetLanguageGroupStats(context.Background(), site.ID, base.Add(-time.Hour), base.Add(time.Hour), 50, nil)
		if err != nil {
			t.Fatalf("GetLanguageGroupStats: %v", err)
		}
		de := groupByKey(groups, "de")
		if de == nil {
			t.Fatal("no \"de\" group returned")
		}
		if de.Members[0] != "de" {
			t.Fatalf("de.Members[0] = %q, want \"de\" (10 visitors, most visited)", de.Members[0])
		}
		if de.FlagRegion == nil || *de.FlagRegion != "AT" {
			t.Errorf("de.FlagRegion = %v, want \"AT\" — the most-visited member (\"de\") has no region and must be skipped", de.FlagRegion)
		}
	})
}

// TestLanguageGroupStatsFullListLimitAndOrder pins the ordering and limit applied to the grouped view:
// same shape as the flat one (visitors desc, pageviews desc), limited the same way.
func TestLanguageGroupStatsFullListLimitAndOrder(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	base := time.Now().Add(-2 * time.Hour)

	seedN := func(tag string, n int) {
		for i := 0; i < n; i++ {
			langGroupEvent(t, c, site.ID, uuid.New().String(), uuid.New().String(), langPtr(tag), base.Add(time.Duration(i)*time.Second))
		}
	}
	seedN("en", 5)
	seedN("nl", 3)
	seedN("fr", 1)

	groups, err := c.GetLanguageGroupStats(context.Background(), site.ID, base.Add(-time.Hour), base.Add(time.Hour), 2, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("len(groups) = %d, want 2 (limit)", len(groups))
	}
	if groups[0].Language != "en" || groups[1].Language != "nl" {
		t.Errorf("order = [%s, %s], want [en, nl] (visitors desc: 5, 3, dropping fr=1 to the limit)", groups[0].Language, groups[1].Language)
	}
}
