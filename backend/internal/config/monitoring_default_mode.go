package config

import "fmt"

// MonitoringDefaultMode is MONITORING_DEFAULT_MODE: what the monitoring-on-by-default job does
// (internal/jobs/monitoring_default_job.go). Config.MonitoringDefaultMode is the one place it is decided: the job and
// the dashboard's read of it (GET /sites/:id/monitoring-default) are both handed that value, so the dashboard never
// says a feature turns on by itself while the job would switch nothing on.
type MonitoringDefaultMode string

const (
	// MonitoringDefaultShadow, the default: the job selects its sites and checks their homepages, then logs and counts
	// what it would switch on, and writes nothing.
	MonitoringDefaultShadow MonitoringDefaultMode = "shadow"
	// MonitoringDefaultLive: the job switches uptime monitoring and weekly performance checks on.
	MonitoringDefaultLive MonitoringDefaultMode = "live"
)

// Live reports whether the job switches anything on.
func (m MonitoringDefaultMode) Live() bool { return m == MonitoringDefaultLive }

// ParseMonitoringDefaultMode strict-parses MONITORING_DEFAULT_MODE: exactly "shadow" or "live", and empty (unset) means
// "shadow". Anything else is an error that stops the boot (Load), never a silent reading: a typo must not read as
// either mode.
func ParseMonitoringDefaultMode(raw string) (MonitoringDefaultMode, error) {
	switch MonitoringDefaultMode(raw) {
	case "":
		return MonitoringDefaultShadow, nil
	case MonitoringDefaultShadow, MonitoringDefaultLive:
		return MonitoringDefaultMode(raw), nil
	}
	return "", fmt.Errorf("FATAL: MONITORING_DEFAULT_MODE must be exactly %q or %q, got %q",
		MonitoringDefaultShadow, MonitoringDefaultLive, raw)
}
