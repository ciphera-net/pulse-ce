package features_test

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// 🔴 A sending job may act only once the rules are known and neither the umbrella nor its own switch
// is engaged; the umbrella is named first, so the log says the broad reason.
func TestMaySend(t *testing.T) {
	own := features.InstallSilentNotifyDisabled
	for _, tc := range []struct {
		name            string
		ready           bool
		umbrella, owned bool
		ok              bool
		engaged         string
	}{
		{"rules not loaded", false, false, false, false, features.CustomerEmailDisabled},
		{"clear", true, false, false, true, ""},
		{"own switch", true, false, true, false, own},
		{"umbrella", true, true, false, false, features.CustomerEmailDisabled},
		{"both", true, true, true, false, features.CustomerEmailDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := featurestest.New()
			f.SetReady(tc.ready)
			f.Set(features.CustomerEmailDisabled, tc.umbrella)
			f.Set(own, tc.owned)
			ok, engaged := features.MaySend(f, own)
			if ok != tc.ok || engaged != tc.engaged {
				t.Fatalf("MaySend = %v, %q; want %v, %q", ok, engaged, tc.ok, tc.engaged)
			}
		})
	}
	// * Another job's switch does not stop this one.
	f := featurestest.New()
	f.Set(features.PageDecayWatchDisabled, true)
	if ok, _ := features.MaySend(f, own); !ok {
		t.Error("another job's switch stopped this one")
	}
	// * Without Unleash nothing sends.
	if ok, engaged := features.MaySend(features.Off(), own); ok || engaged != features.CustomerEmailDisabled {
		t.Errorf("Off: MaySend = %v, %q; want false and the umbrella", ok, engaged)
	}
}
