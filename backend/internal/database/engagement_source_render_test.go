package database_test

import (
	"context"
	"database/sql"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestch"
)

// TestEverySourceConsumerExecutesInBothModes renders EVERY statement that composes the engagement
// fragment (chevents.Source) in BOTH read modes, puts it through the exact text splice the
// dashboard client sends (chdash.AppendMaxExecutionTime), and EXECUTES it on a real ClickHouse as
// the production-shaped pulse_dashboard user, every query parameter bound to a typed zero value.
//
// 🔴 WHY IT EXISTS (11-10-2026 21:49 UTC). The ingest cut turned CH_ENGAGEMENT_READ=join on in
// production for the first time, and every Cerberus read failed: code 62 (syntax error) and code 47
// (unknown identifier max_execution_time). Join mode renders a subquery carrying its own
// `SETTINGS join_algorithm = …`; the splice took that nested clause for the statement's trailing one
// and glued `, max_execution_time = N` onto the outer statement's last clause. The equivalence
// suites executed each statement's text directly, never through the splice, so CI was green.
//
// A builder added to this list is checked in both modes; a builder that composes chevents.Source
// and is NOT on this list is caught by TestEverySourceConsumerIsRendered (below).
//
// Mutation check: restore the old regex in chdash.hasTrailingTopLevelSettings
// (`(?is)\sSETTINGS\s+\S.*$` matched anywhere) and every Cerberus statement fails here in join mode.
func TestEverySourceConsumerExecutesInBothModes(t *testing.T) {
	addr := chAddr(t)
	ctx := context.Background()
	admin := chRawConnIn(t, "pulse")
	// The tables the fragment and the readers reach that the CDC snapshot does not create: the
	// engagement table (created by the ingest writer at boot) and the per-day state tables.
	w, err := ingestch.OpenWriter(ingestch.WriterConfig{Addr: []string{addr}, Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"), DialTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.ApplyTargetSchema(ctx, ingestch.TargetEngagement); err != nil {
		t.Fatal(err)
	}
	if err := daystate.ApplySchema(ctx, admin); err != nil {
		t.Fatal(err)
	}
	dash := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{addr},
		Auth: chdriver.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD")},
	})
	t.Cleanup(func() { _ = dash.Close() })

	for _, m := range []chevents.Mode{chevents.Columns, chevents.Join} {
		prev := chevents.Current()
		chevents.SetCurrent(m)
		for _, c := range sourceConsumers() {
			t.Run(m.String()+"/"+c.name, func(t *testing.T) {
				stmts := c.render(m)
				if m == chevents.Join && !strings.Contains(strings.Join(stmts, "\n"), chevents.EngagementTable) {
					t.Fatalf("%s rendered in join mode does not read %s: it is not composing chevents.Source", c.name, chevents.EngagementTable)
				}
				conn, err := dash.Conn(ctx) // one session: a setup sequence's temporary tables live in it
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				// The pool hands sessions back: drop this sequence's temporary tables before and after.
				var temps []string
				for _, s := range stmts {
					for _, m := range tempTable.FindAllStringSubmatch(s, -1) {
						temps = append(temps, m[1])
					}
				}
				dropTemps := func() {
					for _, tt := range temps {
						_, _ = conn.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS "+tt)
					}
				}
				dropTemps()
				defer dropTemps()
				for i, s := range stmts {
					q := s
					if c.spliced {
						q = chdash.AppendMaxExecutionTime(s, 30)
					}
					if err := execBound(ctx, conn, q); err != nil {
						t.Fatalf("statement %d of %s, %s mode: %v\n--- statement as sent ---\n%s", i+1, c.name, m, err, q)
					}
				}
			})
		}
		chevents.SetCurrent(prev)
	}
}

type sourceConsumer struct {
	name    string
	render  func(m chevents.Mode) []string
	spliced bool // run by chdash, which splices max_execution_time into the text
}

func one(f func(chevents.Mode) string) func(chevents.Mode) []string {
	return func(m chevents.Mode) []string { return []string{f(m)} }
}

// current renders a builder that reads chevents.Current() (the caller sets the mode).
func current(f func() []string) func(chevents.Mode) []string {
	return func(chevents.Mode) []string { return f() }
}

// sourceConsumers is every statement builder composing chevents.Source. Keep it complete:
// TestEverySourceConsumerIsRendered fails on a builder file that composes it and is not here.
func sourceConsumers() []sourceConsumer {
	return []sourceConsumer{
		// Dashboard readers.
		{"VisitEventsCHSQL", one(database.VisitEventsCHSQL), true},
		{"VisitorRawVisitsByKeysCHSQL(n=2)", one(func(m chevents.Mode) string { return database.VisitorRawVisitsByKeysCHSQL(m, 2) }), true},
		{"JourneyDayCHSQL", one(database.JourneyDayCHSQL), true},
		{"VisitRollupDaySelectCH", one(database.VisitRollupDaySelectCH), true},
		// The Visitors page in beta (visitors_scoped_ch_sql.go): the scoped list, its total and strip, the unscoped
		// strip's raw part beside per-day state, and each listed visitor's day.
		{"VisitorScopedPageCHSQL", one(func(m chevents.Mode) string {
			return database.VisitorScopedPageCHSQL(m, "", database.VisitorOnlyConverted, "own_events", "DESC")
		}), true},
		{"VisitorScopedTotalCHSQL", one(func(m chevents.Mode) string {
			return database.VisitorScopedTotalCHSQL(m, "", database.VisitorOnlyWentOn)
		}), true},
		{"VisitorScopedSummaryCHSQL", one(func(m chevents.Mode) string { return database.VisitorScopedSummaryCHSQL(m, "") }), true},
		{"VisitorStateSummaryCHSQL(n=2)", one(func(m chevents.Mode) string {
			return database.VisitorStateSummaryCHSQL(m, 2, daystate.VisitStateUnion("ds_visit", "pageviews, duration", ""),
				daystate.VisitStateUnion("ds_goal", "visitors", "event_name IN {named:Array(String)}"))
		}), true},
		{"VisitorDaysByKeysCHSQL", one(database.VisitorDaysByKeysCHSQL), true},
		// The single-pass setup sequences (buildCHSrcSQL, then buildCHMarksSQL over it), one session each.
		{"TodaySinglePassClickHouseSetupSQL", current(database.TodaySinglePassClickHouseSetupSQL), true},
		{"UTMDimensionClickHouseSetupSQL", current(func() []string { return database.UTMDimensionClickHouseSetupSQL("") }), true},
		{"PagesTableClickHouseSetupSQL", current(func() []string { return database.PagesTableClickHouseSetupSQL("") }), true},
		// The Pages list's hours and scroll reads: ch_src, then the read over it.
		{"PagesListClickHouseSetupSQL+PageHoursClickHouseSQL", current(func() []string {
			return append(database.PagesListClickHouseSetupSQL(""), database.PageHoursClickHouseSQL)
		}), true},
		{"PagesListClickHouseSetupSQL+PageScrollClickHouseSQL", current(func() []string {
			stmts := database.PagesListClickHouseSetupSQL("")
			for _, by := range database.PageScrollDimensions {
				q, err := database.PageScrollClickHouseSQL(by)
				if err != nil {
					panic(err)
				}
				stmts = append(stmts, q)
			}
			return stmts
		}), true},
		// The per-day state builder's setup (cmd/pulse-daystate), sent as rendered.
		{"daystate.SetupSQL", current(daystate.SetupSQL), false},
	}
}

// TestEverySourceConsumerIsRendered: every non-test file composing chevents.Source in
// internal/database or internal/analytics/daystate has its builders on sourceConsumers' list, so a
// new reader cannot skip TestEverySourceConsumerExecutesInBothModes. It checks by file: each file
// that calls chevents.Source must define at least one builder the list names.
func TestEverySourceConsumerIsRendered(t *testing.T) {
	listed := map[string]bool{}
	for _, c := range sourceConsumers() {
		name := c.name
		if i := strings.IndexAny(name, "("); i >= 0 {
			name = name[:i]
		}
		listed[strings.TrimPrefix(name, "daystate.")] = true
	}
	// The builders reached through another listed builder (the single-pass and day-state stages).
	listed["buildCHSrcSQL"], listed["buildCHMarksSQL"], listed["buildMarksSQL"], listed["insertVisitSQL"] = true, true, true, true
	funcDecl := regexp.MustCompile(`(?m)^func (?:\([^)]*\) )?(\w+)\(`)
	for _, dir := range []string{".", "../analytics/daystate"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			n := e.Name()
			if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
				continue
			}
			b, err := os.ReadFile(dir + "/" + n)
			if err != nil {
				t.Fatal(err)
			}
			src := string(b)
			if !strings.Contains(src, "chevents.Source(") {
				continue
			}
			found := false
			for _, fm := range funcDecl.FindAllStringSubmatch(src, -1) {
				if listed[fm[1]] {
					found = true
				}
			}
			if !found {
				t.Errorf("%s/%s composes chevents.Source but none of its builders is on sourceConsumers' list: add it, so both modes are executed", dir, n)
			}
		}
	}
	if t.Failed() {
		t.Log("insertVisitSQL (day-state INSERT … SELECT) is exercised by internal/analytics/daystate's own join-mode suite")
	}
}

// tempTable names a statement's CREATE TEMPORARY TABLE.
var tempTable = regexp.MustCompile(`(?i)CREATE\s+TEMPORARY\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(\w+)`)

// chParam matches a server-side query parameter, {name:Type}.
var chParam = regexp.MustCompile(`\{(\w+):([^{}]+)\}`)

// execBound runs q with every query parameter bound to a typed zero value: an empty array, the nil
// UUID, a fixed instant, 0, "" ("UTC" for a time-zone parameter). The statement runs for real (and reads nothing), so the
// server parses AND analyses it — code 62 and code 47 both surface here.
func execBound(ctx context.Context, conn *sql.Conn, q string) error {
	seen := map[string]bool{}
	var args []any
	for _, m := range chParam.FindAllStringSubmatch(q, -1) {
		name, typ := m[1], strings.TrimSpace(m[2])
		if seen[name] {
			continue
		}
		seen[name] = true
		args = append(args, chdriver.Named(name, zeroFor(name, typ)))
	}
	if head := strings.ToUpper(strings.TrimSpace(q)); strings.HasPrefix(head, "CREATE") || strings.HasPrefix(head, "INSERT") {
		_, err := conn.ExecContext(ctx, q, args...)
		return err
	}
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

func zeroFor(name, typ string) any {
	t := strings.TrimSuffix(strings.TrimPrefix(typ, "Nullable("), ")")
	switch {
	case strings.HasPrefix(typ, "Array("):
		return []string{}
	case t == "UUID":
		return "00000000-0000-0000-0000-000000000000"
	case strings.HasPrefix(t, "DateTime"), t == "Date", t == "Date32":
		// * An instant no fixture uses. This test proves each statement EXECUTES in both modes; it
		// * must not depend on what other tests left in the shared pulse.events. It bound
		// * 2026-10-01 00:00 until 14-10-2026, inside the fixture period: the cerberus seed throws by
		// * design on any row whose device string is outside its ranked universe (empty here), so a
		// * row another test left at that instant failed the seed's subtest on one run and not the next.
		return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	case strings.HasPrefix(t, "UInt"), strings.HasPrefix(t, "Int"):
		return 0
	case strings.HasPrefix(t, "Float"):
		return 0.0
	case t == "Bool":
		return false
	}
	if n := strings.ToLower(name); strings.Contains(n, "tz") || strings.Contains(n, "timezone") {
		return "UTC" // a time-zone argument must name a zone
	}
	return "" // String, LowCardinality(String), FixedString
}
