package main

import (
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// 🔴 BOOT FAILS LOUDLY, NEVER HANGS (Phase 4 design §4A.14, as built 12-10-2026).
//
// On 11-10-2026 the ingest cut's first production boot logged every worker start and the events
// lane, then nothing: main() had called a worker's blocking Start loop without `go`, so it never
// reached the engagement lane or the HTTP listener. /health was connection-refused, the liveness
// probe killed the pod ~80 s later, and every restart did the same with no line saying why.
//
// The watchdog turns any such stall, whatever its cause (a blocking call, a dependency that never
// answers, a lock), into one FATAL line naming the last boot stage reached, followed by every
// goroutine's stack, and exit 1, well inside the liveness probe's window (20 s initial delay, 3
// failures 20 s apart). main arms it first and disarms it once the listener is bound.

// bootDeadlineEnv overrides defaultBootDeadline (a Go duration, e.g. "60s").
const bootDeadlineEnv = "BOOT_DEADLINE"

// defaultBootDeadline is how long main may take from start to a bound HTTP listener. A healthy
// production boot takes a few seconds (the slow geoip place-name index builds in the background).
const defaultBootDeadline = 45 * time.Second

type bootWatchdog struct {
	stage    atomic.Value // string: the last stage main reached
	done     chan struct{}
	doneOnce sync.Once
}

// bootDeadline reads bootDeadlineEnv, falling back to defaultBootDeadline when it is unset or not
// a positive duration (a malformed override is reported, never silently honoured).
func bootDeadline() time.Duration {
	v := os.Getenv(bootDeadlineEnv)
	if v == "" {
		return defaultBootDeadline
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		slog.Warn("ignoring an invalid "+bootDeadlineEnv+"; using the default", "value", v, "default", defaultBootDeadline)
		return defaultBootDeadline
	}
	return d
}

// startBootWatchdog arms the watchdog. If Done is not called within deadline it calls fire with
// the last stage (production: logBootStallAndExit).
func startBootWatchdog(deadline time.Duration, fire func(stage string, deadline time.Duration)) *bootWatchdog {
	w := &bootWatchdog{done: make(chan struct{})}
	w.stage.Store("start")
	go func() {
		t := time.NewTimer(deadline)
		defer t.Stop()
		select {
		case <-w.done:
		case <-t.C:
			fire(w.Stage(), deadline)
		}
	}()
	return w
}

// SetStage records the boot stage main has reached.
func (w *bootWatchdog) SetStage(s string) { w.stage.Store(s) }

// Stage is the last stage recorded.
func (w *bootWatchdog) Stage() string { return w.stage.Load().(string) }

// Done disarms the watchdog: the listener is bound.
func (w *bootWatchdog) Done() { w.doneOnce.Do(func() { close(w.done) }) }

// logBootStallAndExit is the production fire: one FATAL line, every goroutine's stack (the blocked
// call is in it), exit 1.
func logBootStallAndExit(stage string, deadline time.Duration) {
	slog.Error("FATAL: boot did not reach the HTTP listener in time; every goroutine's stack follows",
		"deadline", deadline.String(), "last_stage", stage)
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	fmt.Fprintf(os.Stderr, "%s\n", buf[:n])
	os.Exit(1)
}
