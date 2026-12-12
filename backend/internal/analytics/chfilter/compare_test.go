package chfilter

// Live comparison tests (PULSE-236): for every (dimension, operator, values) case in
// filterMatrix, run the REAL Postgres filter compiler (database.BuildFilterClause /
// BuildFilterPredicate, driving an actual query against a local Postgres loaded with
// buildFixture's rows) side by side with chfilter.Compile driving the identical query shape
// against a local ClickHouse loaded with the SAME rows, and assert the two engines return the
// same set of event ids (row-level) or session ids (qualifying-session level, PULSE-229).
//
// Skipped entirely unless TEST_DATABASE_URL and TEST_CLICKHOUSE_HTTP_URL are both set — this is
// the live-engine gate called out separately from `go test -short ./...` in the stream's
// instructions, not part of the default (DB-less) test run.
//
//   TEST_DATABASE_URL:       postgres://postgres:postgres@127.0.0.1:5434/<db>?sslmode=disable
//   TEST_CLICKHOUSE_HTTP_URL: http://default:<password>@127.0.0.1:<port>/chfilter_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
)

// filterCase is one row of the operator x dimension x adversarial-value coverage table.
type filterCase struct {
	name      string
	dimension string
	operator  string
	values    []string
	// knownDivergence, when non-empty, names a MEASURED, understood reason "contains"/
	// "not_contains" can disagree between the two engines for this specific case — not a bug in
	// chfilter, a genuine difference in the two engines' own case-folding tables for non-ASCII
	// input. Such a case is still RUN and its result still logged in the coverage table, but a
	// real mismatch is reported as a documented divergence rather than failing the test, so this
	// known gap does not have to be re-discovered (or silently regressed past) every run. See the
	// "Filters" section of the PULSE-236 design doc for the full writeup.
	knownDivergence string
}

// filterMatrix is every case compared at BOTH the row level and the qualifying-session level.
// Values are drawn from buildFixture's sessions so every case has a real chance to match
// something and exclude something — see fixture_test.go's per-session comments for why each
// value was chosen.
var filterMatrix = []filterCase{
	// page / path
	{"page is", "page", "is", []string{"/pricing"}, ""},
	{"page is multi", "page", "is", []string{"/pricing", "/about"}, ""},
	{"page is_not", "page", "is_not", []string{"/pricing"}, ""},
	{"page contains", "page", "contains", []string{"pricing"}, ""},
	{"page not_contains", "page", "not_contains", []string{"pricing"}, ""},

	// referrer
	{"referrer is", "referrer", "is", []string{"https://google.com"}, ""},
	{"referrer is_not", "referrer", "is_not", []string{"https://google.com"}, ""},
	{"referrer contains", "referrer", "contains", []string{"google"}, ""},
	{"referrer contains uppercase value", "referrer", "contains", []string{"GOOGLE"}, ""},
	{"referrer not_contains", "referrer", "not_contains", []string{"google"}, ""},
	{"referrer is empty string", "referrer", "is", []string{""}, ""},
	{"referrer is_not empty string", "referrer", "is_not", []string{""}, ""},

	// country
	{"country is", "country", "is", []string{"BE"}, ""},
	{"country is multi", "country", "is", []string{"BE", "US", "FR"}, ""},
	{"country is_not", "country", "is_not", []string{"BE"}, ""},
	{"country is_not multi", "country", "is_not", []string{"BE", "US"}, ""},
	{"country contains", "country", "contains", []string{"b"}, ""},
	{"country not_contains", "country", "not_contains", []string{"b"}, ""},
	{"country is empty string", "country", "is", []string{""}, ""},

	// city — unicode case folding (MÜNCHEN/münchen, İstanbul/istanbul/ISTANBUL)
	{"city is", "city", "is", []string{"Brussels"}, ""},
	{"city is_not", "city", "is_not", []string{"Brussels"}, ""},
	{"city contains accented lowercase", "city", "contains", []string{"münchen"}, ""},
	{"city contains accented uppercase", "city", "contains", []string{"MÜNCHEN"}, ""},
	// MEASURED divergence, not a chfilter bug: en_US.utf8 Postgres folds Turkish İ (U+0130) down
	// to plain ASCII 'i' (libc's locale-dependent towlower), so "istanbul"/"ISTANBUL"/"İstanbul"
	// are three names for the SAME ILIKE match there; ClickHouse's ilike does proper Unicode
	// case-folding (İ -> "i" + combining dot above, U+0307), which is NOT the ASCII 'i' the other
	// two values fold to — so only the dotted-I row matches a dotted-I search in ClickHouse,
	// while all three match each other in Postgres. Neither engine is "wrong"; they implement
	// case folding through unrelated tables (libc's ctype vs ClickHouse's own Unicode data), and
	// Postgres's own answer is itself locale-configuration-dependent (a C.UTF-8 or tr_TR Postgres
	// would not necessarily agree with en_US.utf8's answer either). See the "Filters" section of
	// the PULSE-236 design doc.
	{"city contains turkish lowercase", "city", "contains", []string{"istanbul"}, "Turkish İ case-folding: en_US.utf8 Postgres folds İ->i, ClickHouse folds İ->i+combining-dot"},
	{"city contains turkish uppercase", "city", "contains", []string{"ISTANBUL"}, "Turkish İ case-folding: en_US.utf8 Postgres folds İ->i, ClickHouse folds İ->i+combining-dot"},
	{"city contains turkish dotted-I", "city", "contains", []string{"İstanbul"}, "Turkish İ case-folding: en_US.utf8 Postgres folds İ->i, ClickHouse folds İ->i+combining-dot"},
	{"city not_contains turkish lowercase", "city", "not_contains", []string{"istanbul"}, "Turkish İ case-folding: en_US.utf8 Postgres folds İ->i, ClickHouse folds İ->i+combining-dot"},
	{"city contains CJK", "city", "contains", []string{"東京"}, ""},
	{"city is CJK", "city", "is", []string{"東京"}, ""},

	// region
	{"region is", "region", "is", []string{"Flanders"}, ""},
	{"region is_not", "region", "is_not", []string{"Flanders"}, ""},
	{"region contains", "region", "contains", []string{"fland"}, ""},
	{"region not_contains", "region", "not_contains", []string{"fland"}, ""},

	// browser — case sensitivity (is vs contains) and literal LIKE metacharacters
	{"browser is exact case", "browser", "is", []string{"Chrome"}, ""},
	{"browser is different case", "browser", "is", []string{"chrome"}, ""},
	{"browser is_not exact case", "browser", "is_not", []string{"Chrome"}, ""},
	{"browser contains case-insensitive", "browser", "contains", []string{"chrome"}, ""},
	{"browser contains case-insensitive upper", "browser", "contains", []string{"CHROME"}, ""},
	{"browser not_contains case-insensitive", "browser", "not_contains", []string{"chrome"}, ""},
	{"browser contains literal percent", "browser", "contains", []string{"100%"}, ""},
	{"browser contains bare percent wildcard", "browser", "contains", []string{"%"}, ""},
	{"browser contains bare underscore wildcard", "browser", "contains", []string{"_"}, ""},
	{"browser is multi", "browser", "is", []string{"Chrome", "Firefox"}, ""},

	// os
	{"os is", "os", "is", []string{"macOS"}, ""},
	{"os is_not", "os", "is_not", []string{"macOS"}, ""},
	{"os contains", "os", "contains", []string{"mac"}, ""},
	{"os not_contains", "os", "not_contains", []string{"mac"}, ""},

	// device (NOT NULL in production, Nullable in the fixture schema — see Compile's
	// doc comment on uniform NULL-safety regardless of real column nullability)
	{"device is", "device", "is", []string{"desktop"}, ""},
	{"device is_not", "device", "is_not", []string{"desktop"}, ""},
	{"device contains", "device", "contains", []string{"desk"}, ""},
	{"device not_contains", "device", "not_contains", []string{"desk"}, ""},
	{"device is multi", "device", "is", []string{"desktop", "mobile"}, ""},

	// screen_resolution
	{"screen_resolution is", "screen_resolution", "is", []string{"1920x1080"}, ""},
	{"screen_resolution is_not", "screen_resolution", "is_not", []string{"1920x1080"}, ""},
	{"screen_resolution contains", "screen_resolution", "contains", []string{"1920"}, ""},
	{"screen_resolution not_contains", "screen_resolution", "not_contains", []string{"1920"}, ""},

	// utm_source
	{"utm_source is", "utm_source", "is", []string{"newsletter"}, ""},
	{"utm_source is_not", "utm_source", "is_not", []string{"newsletter"}, ""},
	{"utm_source contains", "utm_source", "contains", []string{"news"}, ""},
	{"utm_source not_contains", "utm_source", "not_contains", []string{"news"}, ""},
	{"utm_source is empty string", "utm_source", "is", []string{""}, ""},

	// utm_medium
	{"utm_medium is", "utm_medium", "is", []string{"email"}, ""},
	{"utm_medium is_not", "utm_medium", "is_not", []string{"email"}, ""},
	{"utm_medium contains", "utm_medium", "contains", []string{"mail"}, ""},
	{"utm_medium not_contains", "utm_medium", "not_contains", []string{"mail"}, ""},

	// utm_campaign — underscore/hyphen literal, emoji
	{"utm_campaign is", "utm_campaign", "is", []string{"spring_sale"}, ""},
	{"utm_campaign contains", "utm_campaign", "contains", []string{"spring"}, ""},
	{"utm_campaign not_contains", "utm_campaign", "not_contains", []string{"spring"}, ""},
	{"utm_campaign contains literal underscore", "utm_campaign", "contains", []string{"launch_q4"}, ""},
	{"utm_campaign contains literal hyphen (not underscore wildcard)", "utm_campaign", "contains", []string{"launch-q4"}, ""},
	{"utm_campaign is emoji+text", "utm_campaign", "is", []string{"🚀 launch"}, ""},
	{"utm_campaign contains emoji", "utm_campaign", "contains", []string{"🚀"}, ""},

	// utm_term — quote/backslash adversarial value
	{"utm_term is", "utm_term", "is", []string{"shoes"}, ""},
	{"utm_term contains", "utm_term", "contains", []string{"shoe"}, ""},
	{"utm_term not_contains", "utm_term", "not_contains", []string{"shoe"}, ""},
	{"utm_term contains quote and backslash", "utm_term", "contains", []string{`O'Brien\special`}, ""},
	{"utm_term is quote and backslash", "utm_term", "is", []string{`O'Brien\special`}, ""},

	// utm_content
	{"utm_content is", "utm_content", "is", []string{"bannerA"}, ""},
	{"utm_content is_not", "utm_content", "is_not", []string{"bannerA"}, ""},
	{"utm_content contains", "utm_content", "contains", []string{"banner"}, ""},
	{"utm_content not_contains", "utm_content", "not_contains", []string{"banner"}, ""},

	// language
	{"language is", "language", "is", []string{"en-GB"}, ""},
	{"language is_not", "language", "is_not", []string{"en-GB"}, ""},
	{"language is multi", "language", "is", []string{"en-US", "en-GB"}, ""},
	{"language is_not multi", "language", "is_not", []string{"en-US", "en-GB"}, ""},
	{"language contains", "language", "contains", []string{"en"}, ""},
	{"language not_contains", "language", "not_contains", []string{"en"}, ""},
	{"language contains multi", "language", "contains", []string{"fr", "de"}, ""},

	// timezone
	{"timezone is", "timezone", "is", []string{"Europe/Brussels"}, ""},
	{"timezone is_not", "timezone", "is_not", []string{"Europe/Brussels"}, ""},
	{"timezone contains", "timezone", "contains", []string{"Europe"}, ""},
	{"timezone not_contains", "timezone", "not_contains", []string{"Europe"}, ""},

	// event_name
	{"event_name is pageview", "event_name", "is", []string{"pageview"}, ""},
	{"event_name is purchase", "event_name", "is", []string{"purchase"}, ""},
	{"event_name is_not pageview", "event_name", "is_not", []string{"pageview"}, ""},
	{"event_name contains", "event_name", "contains", []string{"view"}, ""},
	{"event_name not_contains", "event_name", "not_contains", []string{"view"}, ""},

	// channel (computed classifier expression, not a stored column)
	{"channel is Paid Search", "channel", "is", []string{"Paid Search"}, ""},
	{"channel is Organic Search", "channel", "is", []string{"Organic Search"}, ""},
	{"channel is AI", "channel", "is", []string{"AI"}, ""},
	{"channel is Direct", "channel", "is", []string{"Direct"}, ""},
	{"channel is Unknown", "channel", "is", []string{"Unknown"}, ""},
	{"channel is_not Unknown", "channel", "is_not", []string{"Unknown"}, ""},
	{"channel contains", "channel", "contains", []string{"Search"}, ""},
	{"channel not_contains", "channel", "not_contains", []string{"Search"}, ""},
}

// --- environment -------------------------------------------------------------------------------

func liveTestEnv(t *testing.T) (pgDSN, chBaseURL string) {
	t.Helper()
	pgDSN = os.Getenv("TEST_DATABASE_URL")
	chBaseURL = os.Getenv("TEST_CLICKHOUSE_HTTP_URL")
	if pgDSN == "" || chBaseURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_CLICKHOUSE_HTTP_URL must both be set; skipping live Postgres/ClickHouse comparison")
	}
	return pgDSN, chBaseURL
}

// --- ClickHouse HTTP helpers (test-only; chfilter itself has no ClickHouse client dependency) --

func chPost(t *testing.T, baseURL, body string) string {
	t.Helper()
	resp, err := http.Post(baseURL, "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatalf("clickhouse POST: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clickhouse POST failed (%d): %s\n--- body ---\n%s", resp.StatusCode, b, body)
	}
	return string(b)
}

func chQuery(t *testing.T, baseURL, query string) string {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse TEST_CLICKHOUSE_HTTP_URL: %v", err)
	}
	q := u.Query()
	q.Set("query", query)
	u.RawQuery = q.Encode()
	resp, err := http.Get(u.String())
	if err != nil {
		t.Fatalf("clickhouse GET: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clickhouse query failed (%d): %s\n--- query ---\n%s", resp.StatusCode, b, query)
	}
	return string(b)
}

// chLiteral renders v as a ClickHouse string literal. Test-harness-only: it stands in for a real
// driver's parameter binding so the SQL chfilter.Compile returns (with "?" placeholders) can be
// run against ClickHouse's plain HTTP query interface without pulling a ClickHouse client
// dependency into this stream. Production callers bind args through an actual driver; this
// function exists only so the test can submit the exact text Compile produced, with args
// substituted the way a driver would place them.
func chLiteral(v any) string {
	s, ok := v.(string)
	if !ok {
		panic(fmt.Sprintf("chLiteral: unsupported arg type %T", v))
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// inlineArgs substitutes each "?" in query, in order, with args[i] rendered as a ClickHouse
// string literal. See chLiteral's doc comment for why this exists only in the test harness.
func inlineArgs(query string, args []any) string {
	var b strings.Builder
	ai := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteString(chLiteral(args[ai]))
			ai++
			continue
		}
		b.WriteByte(query[i])
	}
	if ai != len(args) {
		panic(fmt.Sprintf("inlineArgs: consumed %d of %d args in query %q", ai, len(args), query))
	}
	return b.String()
}

// parseJSONEachRowIDs parses a "FORMAT JSONEachRow" response of {"id":"..."} rows into a sorted
// slice of ids — used by every row-level and session-level comparison below so both sides are
// reduced to the same comparable shape regardless of which engine produced them.
func parseJSONEachRowIDs(t *testing.T, body, field string) []string {
	t.Helper()
	var ids []string
	dec := json.NewDecoder(strings.NewReader(body))
	for {
		var row map[string]any
		if err := dec.Decode(&row); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode ClickHouse JSONEachRow line: %v (body so far: %s)", err, body)
		}
		v, ok := row[field]
		if !ok {
			t.Fatalf("row missing field %q: %v", field, row)
		}
		ids = append(ids, fmt.Sprint(v))
	}
	sort.Strings(ids)
	return ids
}

func queryPostgresIDs(t *testing.T, db *sql.DB, query string, args []any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("postgres query: %v\n--- query ---\n%s", err, query)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("postgres scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("postgres rows: %v", err)
	}
	sort.Strings(ids)
	return ids
}

// --- fixture loaders -----------------------------------------------------------------------------

// loadPostgresFixture is idempotent (ON CONFLICT DO NOTHING for the site/verdict, a DELETE of any
// prior run's events for siteID before inserting) so the two comparison tests in this file — row-
// level and qualifying-session — can each load the SAME fixture into the SAME persistent test
// database without colliding on siteID's primary key.
func loadPostgresFixture(t *testing.T, db *sql.DB, siteID string, rows []fixtureEvent) {
	t.Helper()
	var userID = "00000000-0000-0000-0000-00000000f1a0"
	if _, err := db.Exec(`INSERT INTO sites (id, user_id, domain, name, slug) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO NOTHING`,
		siteID, userID, "chfilter-fixture.example", "chfilter fixture", "chfilter-fixture"); err != nil {
		t.Fatalf("insert fixture site: %v", err)
	}

	const verdictID = "00000000-0000-0000-0000-0000000beef1"
	now := time.Now().UTC()

	// `events` is RANGE partitioned by month (migration 037) and a fresh CI database has no
	// partition for `fixtureBaseTime`'s month until something creates one — every other
	// DB-backed test in this codebase that writes to `events` calls production's own
	// create_monthly_partition(months_ahead) first; this package never had to until it ran
	// somewhere with an empty database; see PULSE-236's CI wiring. fixtureBaseTime is a FIXED
	// calendar date (never "now"-relative), so the offset is computed from it rather than
	// hardcoded — correct whichever month this test happens to run in, not just the one it was
	// written in.
	monthsAhead := (fixtureBaseTime.Year()-now.Year())*12 + int(fixtureBaseTime.Month()) - int(now.Month())
	if _, err := db.Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
		t.Fatalf("create fixture month partition (months_ahead=%d): %v", monthsAhead, err)
	}
	if _, err := db.Exec(`INSERT INTO cerberus_verdicts
			(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, enforce_to, expires_at)
		VALUES ($1, 'session', 'chfilter-fixture-conviction', $2, 'enforcing', 'conclusive', $3, $3, $3, NULL, $4)
		ON CONFLICT (id) DO NOTHING`,
		verdictID, siteID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("insert fixture verdict: %v", err)
	}

	if _, err := db.Exec(`DELETE FROM events WHERE site_id = $1`, siteID); err != nil {
		t.Fatalf("clear prior fixture events: %v", err)
	}

	insertSQL := database.EventInsertSQL("events", nil, database.OwnerIngest)
	for _, fe := range rows {
		args := database.EventBindArgs(fe.ev, nil, database.OwnerIngest)
		if _, err := db.Exec(insertSQL, args...); err != nil {
			t.Fatalf("insert fixture event %s: %v", fe.ev.ID, err)
		}
		if fe.convicted {
			if _, err := db.Exec(`UPDATE events SET cerberus_verdict_id = $1 WHERE id = $2`, verdictID, fe.ev.ID); err != nil {
				t.Fatalf("convict fixture event %s: %v", fe.ev.ID, err)
			}
		}
	}
}

func loadClickHouseFixture(t *testing.T, chBaseURL, siteID string, rows []fixtureEvent) {
	t.Helper()
	chPost(t, chBaseURL, "TRUNCATE TABLE chfilter_test.events")

	const verdictID = "00000000-0000-0000-0000-0000000beef1"
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, fe := range rows {
		e := fe.ev
		row := map[string]any{
			"id":                  e.ID,
			"site_id":             e.SiteID,
			"session_id":          e.SessionID,
			"visitor_id":          e.VisitorID,
			"event_name":          e.EventName,
			"path":                e.Path,
			"referrer":            e.Referrer,
			"country":             e.Country,
			"city":                e.City,
			"region":              e.Region,
			"device_type":         e.DeviceType,
			"screen_resolution":   e.ScreenResolution,
			"browser":             e.Browser,
			"os":                  e.OS,
			"timestamp":           e.Timestamp.UTC().Format("2006-01-02 15:04:05.000000"),
			"utm_source":          e.UTMSource,
			"utm_medium":          e.UTMMedium,
			"utm_campaign":        e.UTMCampaign,
			"utm_term":            e.UTMTerm,
			"utm_content":         e.UTMContent,
			"language":            e.Language,
			"timezone":            e.Timezone,
			"excluded":            boolToUInt8(e.Excluded),
			"cerberus_verdict_id": (*string)(nil),
			"_version":            1,
			"_deleted":            0,
		}
		if fe.convicted {
			v := verdictID
			row["cerberus_verdict_id"] = &v
		}
		if err := enc.Encode(row); err != nil {
			t.Fatalf("encode fixture row %s: %v", e.ID, err)
		}
	}
	chPost(t, chBaseURL, "INSERT INTO chfilter_test.events FORMAT JSONEachRow\n"+buf.String())
}

func boolToUInt8(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- the comparisons -----------------------------------------------------------------------------

const fixtureSiteID = "00000000-0000-0000-0000-00000000c4f1"

func TestFilterMatrixRowLevelMatchesPostgres(t *testing.T) {
	pgDSN, chBaseURL := liveTestEnv(t)
	pgDB, err := sql.Open("postgres", pgDSN)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer pgDB.Close()

	rows := buildFixture(fixtureSiteID)
	loadPostgresFixture(t, pgDB, fixtureSiteID, rows)
	loadClickHouseFixture(t, chBaseURL, fixtureSiteID, rows)

	var coverage []string
	for _, tc := range filterMatrix {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			filters := []database.DimensionFilter{{Dimension: tc.dimension, Operator: tc.operator, Values: tc.values}}

			pgClause, pgArgs := database.BuildFilterClause(filters, 2)
			pgQuery := `SELECT id FROM events WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + pgClause + ` ORDER BY id`
			pgIDs := queryPostgresIDs(t, pgDB, pgQuery, append([]any{fixtureSiteID}, pgArgs...))

			chWhere, chArgs, _, err := Compile(filters, "Europe/Brussels")
			if err != nil {
				t.Fatalf("chfilter.Compile: %v", err)
			}
			chQueryText := `SELECT id FROM chfilter_test.events FINAL WHERE site_id = ? AND _deleted = 0 AND excluded = 0 AND cerberus_verdict_id IS NULL` + chWhere + ` ORDER BY id FORMAT JSONEachRow`
			chQueryText = inlineArgs(chQueryText, append([]any{fixtureSiteID}, chArgs...))
			chIDs := parseJSONEachRowIDs(t, chQuery(t, chBaseURL, chQueryText), "id")

			status := "MATCH"
			if !equalStrings(pgIDs, chIDs) {
				switch {
				case tc.knownDivergence != "":
					status = "DIVERGE (known: " + tc.knownDivergence + ")"
					t.Logf("documented divergence for %s %s %v (%s):\n  postgres  (%d): %v\n  clickhouse(%d): %v",
						tc.dimension, tc.operator, tc.values, tc.knownDivergence, len(pgIDs), pgIDs, len(chIDs), chIDs)
				default:
					status = "DIVERGE"
					t.Errorf("row-level mismatch for %s %s %v:\n  postgres  (%d): %v\n  clickhouse(%d): %v",
						tc.dimension, tc.operator, tc.values, len(pgIDs), pgIDs, len(chIDs), chIDs)
				}
			}
			coverage = append(coverage, fmt.Sprintf("%-55s %-8s %-6s postgres=%d clickhouse=%d %s",
				tc.name, tc.operator, tc.dimension, len(pgIDs), len(chIDs), status))
		})
	}
	t.Logf("row-level coverage (%d cases):\n%s", len(coverage), strings.Join(coverage, "\n"))
}

// TestFilterMatrixQualifyingSessionMatchesPostgres is the PULSE-229 half: the SAME filterMatrix,
// but compared as "which SESSIONS qualify" (bool_or(predicate) OVER (PARTITION BY session_id) in
// Postgres, max(sessionScope) OVER (PARTITION BY session_id) in ClickHouse) rather than "which
// ROWS match". s7/s8 in the fixture exist specifically so this can differ from the row-level
// result for the same filter.
func TestFilterMatrixQualifyingSessionMatchesPostgres(t *testing.T) {
	pgDSN, chBaseURL := liveTestEnv(t)
	pgDB, err := sql.Open("postgres", pgDSN)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer pgDB.Close()

	rows := buildFixture(fixtureSiteID)
	loadPostgresFixture(t, pgDB, fixtureSiteID, rows)
	loadClickHouseFixture(t, chBaseURL, fixtureSiteID, rows)

	var coverage []string
	for _, tc := range filterMatrix {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			filters := []database.DimensionFilter{{Dimension: tc.dimension, Operator: tc.operator, Values: tc.values}}

			pgPredicate, pgArgs := database.BuildFilterPredicate(filters, 2)
			pgQuery := `
				SELECT DISTINCT session_id FROM (
					SELECT session_id, bool_or(` + pgPredicate + `) OVER (PARTITION BY session_id) AS q
					FROM events
					WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL
				) sub WHERE q ORDER BY session_id`
			pgSessions := queryPostgresIDs(t, pgDB, pgQuery, append([]any{fixtureSiteID}, pgArgs...))

			_, chArgs, chScope, err := Compile(filters, "Europe/Brussels")
			if err != nil {
				t.Fatalf("chfilter.Compile: %v", err)
			}
			chQueryText := `
				SELECT DISTINCT session_id AS id FROM (
					SELECT session_id, max(` + chScope + `) OVER (PARTITION BY session_id) AS q
					FROM chfilter_test.events FINAL
					WHERE site_id = ? AND _deleted = 0 AND excluded = 0 AND cerberus_verdict_id IS NULL
				) WHERE q = 1 ORDER BY session_id FORMAT JSONEachRow`
			// chScope's "?" placeholders are textually FIRST (inside the SELECT list's window
			// expression), site_id's second (in the WHERE clause) — "?" is positional, so args
			// must be given in that same left-to-right order, unlike the row-level query above
			// where site_id's "?" happens to come first in the text.
			chQueryText = inlineArgs(chQueryText, append(append([]any{}, chArgs...), fixtureSiteID))
			chSessions := parseJSONEachRowIDs(t, chQuery(t, chBaseURL, chQueryText), "id")

			status := "MATCH"
			if !equalStrings(pgSessions, chSessions) {
				switch {
				case tc.knownDivergence != "":
					status = "DIVERGE (known: " + tc.knownDivergence + ")"
					t.Logf("documented divergence for %s %s %v (%s):\n  postgres  (%d): %v\n  clickhouse(%d): %v",
						tc.dimension, tc.operator, tc.values, tc.knownDivergence, len(pgSessions), pgSessions, len(chSessions), chSessions)
				default:
					status = "DIVERGE"
					t.Errorf("qualifying-session mismatch for %s %s %v:\n  postgres  (%d): %v\n  clickhouse(%d): %v",
						tc.dimension, tc.operator, tc.values, len(pgSessions), pgSessions, len(chSessions), chSessions)
				}
			}
			coverage = append(coverage, fmt.Sprintf("%-55s %-8s %-6s postgres=%d clickhouse=%d %s",
				tc.name, tc.operator, tc.dimension, len(pgSessions), len(chSessions), status))
		})
	}
	t.Logf("qualifying-session coverage (%d cases):\n%s", len(coverage), strings.Join(coverage, "\n"))
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
