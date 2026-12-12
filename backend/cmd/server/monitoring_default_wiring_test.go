package main

import (
	"strings"
	"testing"
)

// TestMonitoringDefaultWiring_OneModeForTheJobAndTheRoute pins main.go's wiring of the monitoring-on-by-default beta.
// The job and GET /sites/:id/monitoring-default are both handed cfg.MonitoringDefaultMode, the one place the mode is
// decided, so the page never says a feature turns on by itself while the job runs in shadow; the route is mounted
// once, through MountMonitoringDefault (which closes it behind the beta); and the performance settings write is given
// the flags its daily rule reads. main() is not unit-invokable, so this reads the source, as
// routes_permission_guard_test.go does.
//
// MUTATION CHECK: hand the route config.MonitoringDefaultLive (or the job its own mode), or drop featureFlags from
// UpdatePerformanceConfigHandler, and a line goes red.
func TestMonitoringDefaultWiring_OneModeForTheJobAndTheRoute(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	text := string(src)
	for _, want := range []string{
		"jobs.MonitoringDefaultConfig{Mode: cfg.MonitoringDefaultMode}",
		"jobs.StartMonitoringDefault(workerCtx, monitoringDefault, featureFlags)",
		"api.MountMonitoringDefault(protected, featureFlags, db, cfg.MonitoringDefaultMode)",
	} {
		if n := strings.Count(text, want); n != 1 {
			t.Errorf("main.go has %q %d times, want once", want, n)
		}
	}
	// * The mode is read from the config and nowhere else: exactly the two hand-offs above.
	if n := strings.Count(text, "MonitoringDefaultMode"); n != 2 {
		t.Errorf("main.go names MonitoringDefaultMode %d times, want 2 (the job's config and the route)", n)
	}
	if n := strings.Count(text, `"/sites/:id/monitoring-default"`); n != 0 {
		t.Errorf("main.go mounts /sites/:id/monitoring-default itself %d times; MountMonitoringDefault is the one mount, behind the beta", n)
	}
	for _, prefixLine := range []string{
		`protected.PUT(prefix+"/config", requirePerm(permissions.PerformanceManage), api.UpdatePerformanceConfigHandler(db, featureFlags))`,
	} {
		if !strings.Contains(text, prefixLine) {
			t.Errorf("main.go no longer mounts the performance settings write with the flags its daily rule reads:\n  %s", prefixLine)
		}
	}
}
