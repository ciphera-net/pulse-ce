package database_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// lockTimeoutGrandfatheredThrough is the last migration written before this rule existed. Applied
// migrations are history and are never edited; every later one is checked.
const lockTimeoutGrandfatheredThrough = 227

var (
	sqlLineComment  = regexp.MustCompile(`--[^\n]*`)
	sqlBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	setLockTimeout  = regexp.MustCompile(`(?i)\bSET\s+(LOCAL\s+)?lock_timeout\b`)
	// Statements that take a lock another session can be holding: on the table they name, and for
	// a foreign key also on the REFERENCED table (dropping or adding one locks both).
	lockTakingDDL = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bDROP\s+TABLE\b`),
		regexp.MustCompile(`(?i)\bALTER\s+TABLE\b`),
		regexp.MustCompile(`(?i)\bTRUNCATE\b`),
		regexp.MustCompile(`(?i)\bLOCK\s+TABLE\b`),
		regexp.MustCompile(`(?is)\bCREATE\s+TABLE\b[^;]*\bREFERENCES\b`),
	}
	// CREATE/DROP INDEX, exempt when CONCURRENTLY (group 2) follows: Go's regexp has no lookahead.
	indexDDL = regexp.MustCompile(`(?i)\b(CREATE\s+(?:UNIQUE\s+)?INDEX|DROP\s+INDEX)\s+(CONCURRENTLY\b)?`)
)

// firstUnboundedLock returns the first lock-taking DDL statement in sql that is not preceded by a
// SET lock_timeout, or "" when there is none.
func firstUnboundedLock(sql string) string {
	sql = sqlBlockComment.ReplaceAllString(sql, "")
	sql = sqlLineComment.ReplaceAllString(sql, "")
	timeoutAt := -1
	if loc := setLockTimeout.FindStringIndex(sql); loc != nil {
		timeoutAt = loc[0]
	}
	first, firstAt := "", len(sql)
	consider := func(start, end int) {
		if start < firstAt {
			first, firstAt = strings.Join(strings.Fields(sql[start:min(end+40, len(sql))]), " "), start
		}
	}
	for _, re := range lockTakingDDL {
		if loc := re.FindStringIndex(sql); loc != nil {
			consider(loc[0], loc[1])
		}
	}
	for _, m := range indexDDL.FindAllStringSubmatchIndex(sql, -1) {
		if m[4] < 0 { // no CONCURRENTLY
			consider(m[0], m[1])
			break
		}
	}
	if first == "" || (timeoutAt >= 0 && timeoutAt < firstAt) {
		return ""
	}
	return first
}

// TestNewMigrationsBoundTheirLocks (PULSE-325, pulse-backend#1048). On 06-10-2026 migration 227
// dropped a 1.2 MB table nobody read, and production served ~700 HTTP 5xx: dropping a table with a
// foreign key takes ACCESS EXCLUSIVE on the REFERENCED table (`sites`), the DROP waited 103 s for a
// transaction holding a lock there, and every query on `sites`, readers included, queued behind its
// request until pulse-backend's pool was exhausted. The repository's convention, `SET lock_timeout`
// before such DDL (153, 199, 214), would have bounded that to the timeout: the migrate init
// container fails and is retried while the old pods serve (maxUnavailable 0). 227 did not follow
// it, and a CI database has no concurrent transactions, so nothing failed. This makes the
// convention a check.
//
// A migration with no lock-taking DDL needs nothing. CREATE/DROP INDEX CONCURRENTLY is exempt (it
// does not take the blocking lock, and cannot run in the migrator's transaction anyway).
func TestNewMigrationsBoundTheirLocks(t *testing.T) {
	files, err := filepath.Glob("../../migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 200 {
		t.Fatalf("found %d migrations: the glob is not looking at migrations/, and the test would pass vacuously", len(files))
	}
	leading := regexp.MustCompile(`^(\d+)`)
	checked := 0
	var offenders []string
	for _, f := range files {
		m := leading.FindStringSubmatch(filepath.Base(f))
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n <= lockTimeoutGrandfatheredThrough {
			continue
		}
		checked++
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if stmt := firstUnboundedLock(string(b)); stmt != "" {
			offenders = append(offenders, filepath.Base(f)+": "+stmt)
		}
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Errorf("%s\n\tadd `SET lock_timeout = '5s';` before it (see migration 214), or the DDL can queue every query on the tables it locks", o)
	}
	t.Logf("%d migration(s) after %d checked", checked, lockTimeoutGrandfatheredThrough)
}

// The detector itself, so the rule above cannot pass vacuously: the real migration 227, which
// caused the incident, is flagged; the convention's own shape is not.
func TestFirstUnboundedLockDetectsTheIncident(t *testing.T) {
	b, err := os.ReadFile("../../migrations/227_drop_daily_stats.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := firstUnboundedLock(string(b)); !strings.HasPrefix(got, "DROP TABLE") {
		t.Errorf("migration 227 (the incident) not flagged: got %q", got)
	}
	for name, tc := range map[string]struct {
		sql     string
		flagged bool
	}{
		"drop without timeout":            {"DROP TABLE IF EXISTS x;", true},
		"drop after timeout":              {"SET lock_timeout = '5s';\nDROP TABLE IF EXISTS x;", false},
		"timeout after the drop":          {"DROP TABLE x;\nSET lock_timeout = '5s';", true},
		"set local":                       {"SET LOCAL lock_timeout = '2s'; ALTER TABLE x ADD COLUMN y int;", false},
		"alter without timeout":           {"ALTER TABLE sites ADD COLUMN y int;", true},
		"create table with a foreign key": {"CREATE TABLE t (site_id uuid REFERENCES sites(id));", true},
		"create table without a key":      {"CREATE TABLE t (id int PRIMARY KEY);", false},
		"index":                           {"CREATE INDEX idx_x ON x (y);", true},
		"unique index if not exists":      {"CREATE UNIQUE INDEX IF NOT EXISTS idx_x ON x (y);", true},
		"index concurrently":              {"CREATE INDEX CONCURRENTLY idx_x ON x (y);", false},
		"index named conc":                {"CREATE INDEX conc_idx ON x (y);", true},
		"drop index concurrently":         {"DROP INDEX CONCURRENTLY IF EXISTS idx_x;", false},
		"drop index":                      {"DROP INDEX IF EXISTS idx_x;", true},
		"truncate":                        {"TRUNCATE x;", true},
		"only in a comment":               {"-- DROP TABLE x;\n/* ALTER TABLE y */ SELECT 1;", false},
		"plain data change":               {"UPDATE x SET y = 1;", false},
	} {
		if got := firstUnboundedLock(tc.sql) != ""; got != tc.flagged {
			t.Errorf("%s: flagged = %v, want %v", name, got, tc.flagged)
		}
	}
}
