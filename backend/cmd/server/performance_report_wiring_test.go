package main

import (
	"regexp"
	"strings"
	"testing"
)

// TestPerformanceReportWiring_StartedOnlyWithItsFloor pins main.go's wiring of the performance-report emails: the job is
// built and started only inside jobFloor's ok branch, with the floor jobFloor parsed (a missing or non-RFC3339
// PERFORMANCE_REPORT_NOT_BEFORE starts nothing: jobFloor's own refusals are TestJobFloorRefusesAMissingOrUnparsableFloor),
// with the mode the config parsed, the flags that carry its kill switch and the beta, and FRONTEND_URL for its links
// (the dashboard; PULSE_APP_URL is the API host). main() is not unit-invokable, so this reads the source, as
// routes_permission_guard_test.go does.
//
// MUTATION CHECKS: start the job outside the ok branch, hand it a zero NotBefore, cfg.PulseAppURL for its links, or
// features.Off() for its flags, and a line goes red.
func TestPerformanceReportWiring_StartedOnlyWithItsFloor(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	text := string(src)
	guarded := regexp.MustCompile(`if performanceReportsFloor, ok := jobFloor\("performance reports", "PERFORMANCE_REPORT_NOT_BEFORE", cfg\.PerformanceReportNotBefore\); ok \{\s*` +
		`performanceReports := jobs\.NewPerformanceReportJob\(db, distLock,\s*` +
		`jobs\.PerformanceReportConfig\{Mode: cfg\.PerformanceReportMode, NotBefore: performanceReportsFloor, FrontendURL: cfg\.FrontendURL\}, time\.Now\)\s*` +
		`jobs\.StartPerformanceReports\(workerCtx, performanceReports, featureFlags\)\s*\}`)
	if !guarded.MatchString(text) {
		t.Error("main.go does not build and start the performance-report job only inside jobFloor's ok branch, with the parsed floor, the config's mode, FRONTEND_URL and the feature flags")
	}
	for want, n := range map[string]int{
		"jobs.NewPerformanceReportJob(":   1,
		"jobs.StartPerformanceReports(":   1,
		"cfg.PerformanceReportMode":       1,
		"cfg.PerformanceReportNotBefore":  1,
		"PERFORMANCE_REPORT_NOT_BEFORE\"": 1,
	} {
		if got := strings.Count(text, want); got != n {
			t.Errorf("main.go has %q %d times, want %d (the one guarded wiring)", want, got, n)
		}
	}
}
