package database_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListOpenDownEpisodes: the outage the monitor-still-down reminder follows, for every monitor at once. MUST FAIL ON:
// a degraded-only, closed or disabled-monitor episode, or a deleted site's, listed as an open outage; or the start, or
// the workspace, read wrong.
func TestListOpenDownEpisodes(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, other := dbtesting.SeedOrg(t, db), dbtesting.SeedOrg(t, db)
	site, otherSite := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, other)
	monitor := func(siteID string) string {
		t.Helper()
		var id string
		if err := db.DB().QueryRow(`INSERT INTO uptime_monitors (site_id, name, url) VALUES ($1, 'm', 'https://example.com') RETURNING id`, siteID).Scan(&id); err != nil {
			t.Fatalf("seed monitor: %v", err)
		}
		return id
	}
	m, otherMonitor := monitor(site.ID), monitor(otherSite.ID)

	// ours reads this workspace's episodes only: the table holds whatever other tests left in it.
	ours := func(t *testing.T, org string) []database.OpenDownEpisode {
		t.Helper()
		all, err := db.ListOpenDownEpisodes(ctx)
		if err != nil {
			t.Fatalf("the open-episode read does not run against the schema: %v", err)
		}
		var mine []database.OpenDownEpisode
		for _, e := range all {
			if e.OrganizationID == org {
				mine = append(mine, e)
			}
		}
		return mine
	}

	if got := ours(t, org); len(got) != 0 {
		t.Fatalf("no episode yet: %+v", got)
	}
	start := time.Now().UTC().Add(-20 * time.Hour).Truncate(time.Microsecond)
	code, msg := 503, "request failed"
	if _, err := db.UpsertOpenUptimeIncident(ctx, m, start, "inconclusive", &code, &msg); err != nil {
		t.Fatal(err)
	}
	if got := ours(t, org); len(got) != 0 {
		t.Errorf("a couldn't-check episode had no down email to follow: %+v", got)
	}
	// The outage confirmed a minute later is its own episode, from that minute (23-11-2026).
	downAt := start.Add(time.Minute)
	if _, err := db.UpsertOpenUptimeIncident(ctx, m, downAt, "down", &code, &msg); err != nil {
		t.Fatal(err)
	}
	otherStart := start.Add(-time.Hour)
	if _, err := db.UpsertOpenUptimeIncident(ctx, otherMonitor, otherStart, "down", &code, &msg); err != nil {
		t.Fatal(err)
	}
	got := ours(t, org)
	if len(got) != 1 || got[0].OrganizationID != org || !got[0].StartedAt.Equal(downAt) {
		t.Fatalf("an open down episode: %+v, want one for this workspace started %s (where the outage was confirmed)", got, downAt)
	}
	if o := ours(t, other); len(o) != 1 || !o[0].StartedAt.Equal(otherStart) {
		t.Errorf("another workspace's episode is its own: %+v", o)
	}

	for name, sql := range map[string][2]string{
		"a disabled monitor": {`UPDATE uptime_monitors SET enabled = false WHERE id = $1`, `UPDATE uptime_monitors SET enabled = true WHERE id = $1`},
		"a deleted site": {`UPDATE sites SET deleted_at = NOW() WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`,
			`UPDATE sites SET deleted_at = NULL WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`},
	} {
		if _, err := db.DB().Exec(sql[0], m); err != nil {
			t.Fatal(err)
		}
		if got := ours(t, org); len(got) != 0 {
			t.Errorf("%s: %+v, want none", name, got)
		}
		if _, err := db.DB().Exec(sql[1], m); err != nil {
			t.Fatal(err)
		}
	}
	if got := ours(t, org); len(got) != 1 {
		t.Fatalf("restored: %+v, want the episode again", got)
	}
	if _, err := db.CloseUptimeIncident(ctx, m, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if got := ours(t, org); len(got) != 0 {
		t.Errorf("a recovered outage (episode closed): %+v, want none", got)
	}
}

// TestListLifecycleTimerFacts: the upcoming view's facts are the feed's own for the three groups it reads (billing,
// integrations, open episodes), and are NOT the product group's: a goal the full read counts is not counted here. MUST
// FAIL ON: a divergence between the two reads (the view then forecasts from facts Dittofeed does not hold), or the
// product group running on the operator's path.
func TestListLifecycleTimerFacts(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })
	exec(`INSERT INTO organization_billing (organization_id, plan_id, subscription_status, billing_interval, billing_subscription_id,
			next_charge_on, card_expires_on, payment_failed_at, created_at, updated_at)
		VALUES ($1, 'business', 'active', 'year', 'sub_t', '2027-02-01', '2027-01-31', $2, NOW(), NOW())`, org, now.Add(-24*time.Hour))
	parked, quiet := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org)
	last := now.Add(-3 * time.Hour)
	exec(`INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens, status, retry_count, last_attempt_at)
		VALUES ($1, $2, 'a@example.com', 'sc-domain:a.example', '\x00', 'error', 5, $3)`, parked.ID, org, last)
	since := now.Add(-20 * 24 * time.Hour)
	exec(`INSERT INTO site_install_episodes (site_id, started_at) VALUES ($1, $2)`, quiet.ID, since)
	exec(`INSERT INTO goals (id, site_id, name, event_name) VALUES (gen_random_uuid(), $1, 'Signup', 'signup')`, parked.ID)

	full, err := db.ListSegmentFacts(ctx, now, 5)
	if err != nil {
		t.Fatalf("the full fact read does not run: %v", err)
	}
	timer, err := db.ListLifecycleTimerFacts(ctx, 5)
	if err != nil {
		t.Fatalf("the timer fact read does not run against the schema: %v", err)
	}
	f, tf := full[org], timer[org]
	if f == nil || tf == nil {
		t.Fatalf("the seeded workspace must have facts in both reads: full %v, timer %v", f, tf)
	}

	if f.Goals != 1 || tf.Goals != 0 {
		t.Errorf("goals: the full read counts %d (want 1), the timer read %d (want 0: the product group never runs here)", f.Goals, tf.Goals)
	}
	// Everything the view reads, field by field, equal to the feed's.
	for _, c := range []struct {
		name      string
		full, got any
	}{
		{"SubscriptionStatus", f.SubscriptionStatus, tf.SubscriptionStatus},
		{"BillingInterval", f.BillingInterval, tf.BillingInterval},
		{"Grant", f.Grant, tf.Grant},
		{"PlanEndsAt", f.PlanEndsAt, tf.PlanEndsAt},
		{"RenewsOn", f.RenewsOn, tf.RenewsOn},
		{"PaymentFailedAt", f.PaymentFailedAt, tf.PaymentFailedAt},
		{"CardExpiresBeforeRenewal", f.CardExpiresBeforeRenewal, tf.CardExpiresBeforeRenewal},
		{"OpenOfferAcceptBy", f.OpenOfferAcceptBy, tf.OpenOfferAcceptBy},
		{"GSCConnections", f.GSCConnections, tf.GSCConnections},
		{"GSCStopped", f.GSCStopped, tf.GSCStopped},
		{"GSCStoppedSince", f.GSCStoppedSince, tf.GSCStoppedSince},
		{"GSCReadyAt", f.GSCReadyAt, tf.GSCReadyAt},
		{"BingStopped", f.BingStopped, tf.BingStopped},
		{"BingStoppedSince", f.BingStoppedSince, tf.BingStoppedSince},
		{"BunnyStopped", f.BunnyStopped, tf.BunnyStopped},
		{"EventsRejectedOpen", f.EventsRejectedOpen, tf.EventsRejectedOpen},
		{"InstallQuietOpen", f.InstallQuietOpen, tf.InstallQuietOpen},
		{"InstallQuietSince", f.InstallQuietSince, tf.InstallQuietSince},
	} {
		if !reflect.DeepEqual(c.full, c.got) {
			t.Errorf("%s: the feed holds %v, the timer read says %v", c.name, c.full, c.got)
		}
	}
	// And the seeded facts are really there, so the comparison above is not two empty reads agreeing.
	if tf.SubscriptionStatus != "active" || tf.RenewsOn == nil || tf.CardExpiresBeforeRenewal == nil || tf.PaymentFailedAt == nil ||
		tf.GSCStopped != 1 || tf.GSCStoppedSince == nil || !tf.GSCStoppedSince.Equal(last) ||
		!tf.InstallQuietOpen || tf.InstallQuietSince == nil || !tf.InstallQuietSince.Equal(since) {
		t.Errorf("the timer read lost a seeded fact: %+v", tf)
	}
}

// ── The Limited Use boundary, as a static check (no database) ──
//
// Nothing an operator can reach may name data_imports or the imported_* tables in its SQL (design
// an internal note §3.9; internal/api/data_import_limited_use_test.go walks the
// internalAdmin handlers of that package). The upcoming view reads through jobs, a package that walk does not
// follow, so this walks the database side itself: every function reachable BY NAME from each read the view makes,
// through this package's non-test files, with the string literals and the package-level constants they name.

var timerFactsLimitedUse = regexp.MustCompile(`\b(data_imports|data_import_revocations|imported_(daily|monthly|acquisition|dimensions))\b`)

type timerFactsPackage struct {
	funcs  map[string][]*ast.FuncDecl
	consts map[string]string
}

func readTimerFactsPackage(t *testing.T) timerFactsPackage {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	pkg := timerFactsPackage{funcs: map[string][]*ast.FuncDecl{}, consts: map[string]string{}}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				pkg.funcs[d.Name.Name] = append(pkg.funcs[d.Name.Name], d)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					var lits strings.Builder
					for _, v := range vs.Values {
						ast.Inspect(v, func(n ast.Node) bool {
							if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
								lits.WriteString(lit.Value)
							}
							return true
						})
					}
					for _, id := range vs.Names {
						pkg.consts[id.Name] += lits.String()
					}
				}
			}
		}
	}
	return pkg
}

// namesImportTable returns every function reachable by name from root whose own SQL names a Limited Use table, as a path.
func (p timerFactsPackage) namesImportTable(root string) []string {
	var hits []string
	seen := map[string]bool{}
	var visit func(name, via string)
	visit = func(name, via string) {
		if seen[name] {
			return
		}
		seen[name] = true
		for _, fn := range p.funcs[name] {
			if fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind == token.STRING && timerFactsLimitedUse.MatchString(x.Value) {
						hits = append(hits, via+name)
					}
				case *ast.Ident:
					if v, ok := p.consts[x.Name]; ok && timerFactsLimitedUse.MatchString(v) {
						hits = append(hits, via+name+" -> const "+x.Name)
					}
					if _, ok := p.funcs[x.Name]; ok && x.Name != name {
						visit(x.Name, via+name+" -> ")
					}
				}
				return true
			})
		}
	}
	visit(root, "")
	sort.Strings(hits)
	return hits
}

// TestLifecycleUpcomingReadsNameNoImportTable MUST FAIL ON: a query naming an imported-data table reachable from any
// read the upcoming view makes (someone adds the product group to ListLifecycleTimerFacts, or a helper it shares starts
// naming data_imports, or the view starts calling a read that does).
func TestLifecycleUpcomingReadsNameNoImportTable(t *testing.T) {
	pkg := readTimerFactsPackage(t)

	// Controls: the walk must see the product group through ListSegmentFacts, or a clean answer for the view's reads
	// proves nothing; and it must see the three groups the timer facts do run.
	if hits := pkg.namesImportTable("ListSegmentFacts"); len(hits) == 0 {
		t.Fatal("control: ListSegmentFacts runs the product group, which reads data_imports, yet the walk found nothing")
	}
	if hits := pkg.namesImportTable("productFactQuery"); len(hits) == 0 {
		t.Fatal("control: productFactQuery names data_imports, yet the walk found nothing")
	}
	for _, fn := range []string{"billingFactQuery", "integrationFactQuery", "episodeFactQuery", "runSegmentFactQueries"} {
		if len(pkg.funcs[fn]) == 0 {
			t.Fatalf("control: %s is not in the package any more; the walk would be checking nothing", fn)
		}
	}

	// Every read internal/jobs/lifecycle_upcoming.go makes through the database, and the weekly summary's two.
	for _, root := range []string{
		"ListLifecycleFeedWorkspaces", "ListLifecycleTimerFacts", "ListLifecycleFeedState", "ListOpenDownEpisodes",
		"ListDueReportSchedules", "GetOrganizationsByIDs", "ListWeeklySummarySites", "ListWeeklySummaries",
	} {
		if len(pkg.funcs[root]) == 0 {
			t.Fatalf("%s is not in the package; the view's list of reads is stale", root)
		}
		if hits := pkg.namesImportTable(root); len(hits) > 0 {
			t.Errorf("%s, which the operator's upcoming view calls, reaches an imported-data table (Limited Use, design §3.9):\n  %s",
				root, strings.Join(hits, "\n  "))
		}
	}
}
