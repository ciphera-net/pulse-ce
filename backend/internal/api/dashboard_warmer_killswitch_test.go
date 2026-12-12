package api

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// 🔴 While dashboard-warmer-disabled is engaged a tick runs no pass. The warmer has no cache, no
// database and no lock here, so a tick that ran its pass would panic. The switch fails OPEN: before
// the rules load the pass runs (pinned through the panic it then hits).
func TestDashboardWarmerTickFollowsItsKillSwitch(t *testing.T) {
	w := NewDashboardWarmer(nil, nil, nil)
	flags := featurestest.New()
	flags.Set(features.DashboardWarmerDisabled, true)
	var paused *bool
	w.tick(context.Background(), flags, &paused)
	if paused == nil || !*paused {
		t.Fatal("the tick did not record the paused state")
	}

	notReady := featurestest.New()
	notReady.Set(features.DashboardWarmerDisabled, true)
	notReady.SetReady(false)
	ran := func() (ran bool) {
		defer func() {
			if recover() != nil {
				ran = true
			}
		}()
		w.tick(context.Background(), notReady, &paused)
		return false
	}()
	if !ran {
		t.Error("before the rules loaded the warmer did not run its pass: the switch must fail open")
	}
}

// Run without the flags is a wiring mistake: the warmer could not be stopped.
func TestDashboardWarmerRunRefusesNilFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Run started without the feature flags")
		}
	}()
	NewDashboardWarmer(nil, nil, nil).Run(context.Background(), nil)
}
