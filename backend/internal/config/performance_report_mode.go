package config

import "fmt"

// PerformanceReportMode is PERFORMANCE_REPORT_MODE: what the performance-report job does with each report it builds
// (internal/jobs/performance_report_job.go).
type PerformanceReportMode string

const (
	// PerformanceReportShadow, the default: the job selects its runs and builds and checks every email, then logs and
	// counts each one, and sends nothing.
	PerformanceReportShadow PerformanceReportMode = "shadow"
	// PerformanceReportLive: the job hands each report to Iris (through Dittofeed's message path).
	PerformanceReportLive PerformanceReportMode = "live"
)

// Live reports whether the job sends.
func (m PerformanceReportMode) Live() bool { return m == PerformanceReportLive }

// ParsePerformanceReportMode strict-parses PERFORMANCE_REPORT_MODE: exactly "shadow" or "live", and empty (unset) means
// "shadow". Anything else is an error that stops the boot (Load), never a silent reading: a typo must not read as
// either mode.
func ParsePerformanceReportMode(raw string) (PerformanceReportMode, error) {
	switch PerformanceReportMode(raw) {
	case "":
		return PerformanceReportShadow, nil
	case PerformanceReportShadow, PerformanceReportLive:
		return PerformanceReportMode(raw), nil
	}
	return "", fmt.Errorf("FATAL: PERFORMANCE_REPORT_MODE must be exactly %q or %q, got %q",
		PerformanceReportShadow, PerformanceReportLive, raw)
}
