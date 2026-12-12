package database_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestDemoFenceNotifiersEveryJobListsThroughAFencedQuery pins the other half of the fences in
// demo_fence_notifiers_test.go: the tests there prove each query leaves the demo site out, and this proves each job
// still asks that query. A job that went back to its own SELECT FROM sites (a refactor, a new filter that is easier to
// write inline) would keep every query test green and judge the demo site again.
//
// It reads each job's source and fails when the file no longer calls the fenced method. It cannot see a job nobody has
// added yet; a new job that reads a site's data and tells somebody takes its sites from one of these queries or gets its
// own fence and its own line here. The four lifecycle emails are told by jobs/lifecycle_deliver.go, which asks the four
// lookups of lifecycle_messages.go (the hourly jobs it replaced on 05-11-2026 had a line each).
//
// MUTATION CHECK: rename the call in any one of the files below (ListBaselineSites in pagedecaywatch/job.go, say) and
// the test fails naming that file and method.
func TestDemoFenceNotifiersEveryJobListsThroughAFencedQuery(t *testing.T) {
	callers := []struct {
		file    string
		methods []string
	}{
		{"../pagedecaywatch/job.go", []string{"ListBaselineSites"}},
		{"../installsilent/job.go", []string{"ListStalledSites", "ListRecoveredInstallSilences"}},
		{"../installhealth/checker.go", []string{"ListStalledSites"}},
		{"../jobs/lifecycle_deliver.go", []string{"ListSiteLessOrgOwners", "GetOrgFirstData", "GetInstallNeverStarted", "GetOrgDormancy"}},
		{"../usagechecker/usage_checker.go", []string{"ListOrgsForUsageMonitoring"}},
		{"../jobs/weekly_summary_job.go", []string{"ListWeeklySummarySites"}},
		{"../jobs/monthly_summary_job.go", []string{"ListWeeklySummarySites"}},
		{"../jobs/yearly_summary_job.go", []string{"ListWeeklySummarySites"}},
		{"../jobs/daily_summary_job.go", []string{"ListWeeklySummarySites"}},
		{"../jobs/site_moments_job.go", []string{"ListWeeklySummarySites"}},
		// * It tells nobody itself, but the monitors it switches on email their team (monitoring_default_test.go holds
		// * its fence's test).
		{"../jobs/monitoring_default_job.go", []string{"ListMonitoringDefaultCandidates"}},
		// * The performance-report emails (performance_report_test.go holds its fence's test).
		{"../jobs/performance_report_job.go", []string{"ListPerformanceReportRuns"}},
	}
	for _, c := range callers {
		f, err := parser.ParseFile(token.NewFileSet(), c.file, nil, 0)
		if err != nil {
			t.Errorf("%s: %v", c.file, err)
			continue
		}
		called := map[string]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					called[sel.Sel.Name] = true
				}
			}
			return true
		})
		for _, m := range c.methods {
			if !called[m] {
				t.Errorf("%s no longer calls %s: it would pick its sites some other way and judge the demo site, whose data is generated and whose team's one member is a real account", c.file, m)
			}
		}
	}
}
