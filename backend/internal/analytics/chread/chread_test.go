package chread

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/config"
)

// unreachableClient is a *chdash.Client opened against an address nothing listens on, so
// Available() reads false without a real ClickHouse — mirrors how every other package in this
// codebase tests chdash.Client.Available() (chdash's own availability tests use the identical
// "Open, never Ping/StartAvailabilityProbe" shape to get a deterministic false).
func unreachableClient() *chdash.Client {
	return chdash.Open(chdash.Config{Addr: []string{"127.0.0.1:1"}})
}

func TestClient_ModeFor_NilReceiver(t *testing.T) {
	var c *Client
	if got := c.ModeFor("anything"); got != config.CHReadOff {
		t.Fatalf("nil *Client: ModeFor = %q, want %q", got, config.CHReadOff)
	}
}

func TestClient_ModeFor_ZeroValueConfig(t *testing.T) {
	c := NewClient(Config{})
	if got := c.ModeFor("example_surface"); got != config.CHReadOff {
		t.Fatalf("zero-value Config: ModeFor = %q, want %q", got, config.CHReadOff)
	}
}

func TestClient_ModeFor_KillSwitch(t *testing.T) {
	c := NewClient(Config{
		Client:     unreachableClient(),
		KillSwitch: true,
		Surfaces:   map[string]config.CHReadMode{"example_surface": config.CHReadOn},
	})
	if got := c.ModeFor("example_surface"); got != config.CHReadOff {
		t.Fatalf("kill switch set: ModeFor = %q, want %q (surface's own flag says on)", got, config.CHReadOff)
	}
}

func TestClient_ModeFor_NilClient(t *testing.T) {
	c := NewClient(Config{
		Client:   nil,
		Surfaces: map[string]config.CHReadMode{"example_surface": config.CHReadOn},
	})
	if got := c.ModeFor("example_surface"); got != config.CHReadOff {
		t.Fatalf("nil Client: ModeFor = %q, want %q", got, config.CHReadOff)
	}
}

func TestClient_ModeFor_UnknownSurfaceDefaultsOff(t *testing.T) {
	c := NewClient(Config{
		Client:   unreachableClient(),
		Surfaces: map[string]config.CHReadMode{"a4_stats": config.CHReadOn},
	})
	if got := c.ModeFor("never_heard_of_this"); got != config.CHReadOff {
		t.Fatalf("unknown surface: ModeFor = %q, want %q", got, config.CHReadOff)
	}
}

func TestClient_ModeFor_ConfiguredSurface(t *testing.T) {
	for _, mode := range []config.CHReadMode{config.CHReadOff, config.CHReadShadow, config.CHReadOn} {
		c := NewClient(Config{
			Client:   unreachableClient(),
			Surfaces: map[string]config.CHReadMode{"example_surface": mode},
		})
		if got := c.ModeFor("example_surface"); got != mode {
			t.Errorf("configured mode %q: ModeFor = %q", mode, got)
		}
	}
}

func TestClient_Available_NilReceiverAndNilClient(t *testing.T) {
	var nilClient *Client
	if nilClient.Available() {
		t.Error("nil *Client reported Available() == true")
	}
	c := NewClient(Config{})
	if c.Available() {
		t.Error("Config{} (nil chdash.Client) reported Available() == true")
	}
}

func TestClient_Available_UnreachableChdashClient(t *testing.T) {
	// unreachableClient() has never been probed (no StartAvailabilityProbe, no query) so
	// chdash.Client.Available() returns false — the default-false state the real boot sequence
	// is in until the first probe or query succeeds.
	c := NewClient(Config{Client: unreachableClient()})
	if c.Available() {
		t.Error("an un-probed chdash.Client reported Available() == true")
	}
}

func TestClient_CHClient(t *testing.T) {
	ch := unreachableClient()
	c := NewClient(Config{Client: ch})
	if got := c.CHClient(); got != ch {
		t.Fatalf("CHClient() returned a different pointer than the one the Client was built with")
	}
	var nilClient *Client
	if got := nilClient.CHClient(); got != nil {
		t.Fatalf("nil *Client: CHClient() = %v, want nil", got)
	}
}

func TestClient_ShadowSample_NilReceiverAndZeroValueConfig(t *testing.T) {
	var nilClient *Client
	if got := nilClient.ShadowSample(); got != 0 {
		t.Errorf("nil *Client: ShadowSample() = %v, want 0", got)
	}
	c := NewClient(Config{})
	if got := c.ShadowSample(); got != 0 {
		t.Errorf("Config{}: ShadowSample() = %v, want 0", got)
	}
}

func TestClient_ShadowSample_ConfiguredValue(t *testing.T) {
	c := NewClient(Config{ShadowSample: 0.25})
	if got := c.ShadowSample(); got != 0.25 {
		t.Errorf("ShadowSample() = %v, want 0.25", got)
	}
}

func TestSurfaceEnvVar(t *testing.T) {
	cases := map[string]string{
		"example_surface": "CH_READ_EXAMPLE_SURFACE",
		"a4_stats":        "CH_READ_A4_STATS",
		"X":               "CH_READ_X",
	}
	for surface, want := range cases {
		if got := SurfaceEnvVar(surface); got != want {
			t.Errorf("SurfaceEnvVar(%q) = %q, want %q", surface, got, want)
		}
	}
}

func TestResolveSurfaceMode(t *testing.T) {
	const surface = "example_surface_resolve_test"
	envVar := SurfaceEnvVar(surface)

	t.Run("unset defaults to off", func(t *testing.T) {
		t.Setenv(envVar, "")
		mode, err := ResolveSurfaceMode(surface)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mode != config.CHReadOff {
			t.Fatalf("mode = %q, want %q", mode, config.CHReadOff)
		}
	})

	t.Run("valid values parse", func(t *testing.T) {
		for _, want := range []config.CHReadMode{config.CHReadOff, config.CHReadShadow, config.CHReadOn} {
			t.Setenv(envVar, string(want))
			mode, err := ResolveSurfaceMode(surface)
			if err != nil {
				t.Fatalf("%q: unexpected error: %v", want, err)
			}
			if mode != want {
				t.Fatalf("%q: mode = %q", want, mode)
			}
		}
	})

	t.Run("invalid value errors and names the env var", func(t *testing.T) {
		t.Setenv(envVar, "ON")
		_, err := ResolveSurfaceMode(surface)
		if err == nil {
			t.Fatal("want an error for an invalid CH_READ_<SURFACE> value, got nil")
		}
		if got := err.Error(); !contains(got, envVar) {
			t.Fatalf("error %q does not name the env var %q", got, envVar)
		}
	})
}

func contains(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestEligible(t *testing.T) {
	cases := []struct {
		name string
		in   EligibilityInput
		want bool
	}{
		{"zero value is eligible", EligibilityInput{}, true},
		{"import span present is ineligible", EligibilityInput{HasImportSpan: true}, false},
		{"no import span, no interval", EligibilityInput{HasImportSpan: false}, true},
		{"hour interval eligible", EligibilityInput{Interval: "hour"}, true},
		{"day interval eligible", EligibilityInput{Interval: "day"}, true},
		{"minute interval eligible (PUL-16 Phase 2: the statement's minute arm)", EligibilityInput{Interval: "minute"}, true},
		{"week interval ineligible on the raw build", EligibilityInput{Interval: "week"}, false},
		{"import span present beats a valid interval", EligibilityInput{HasImportSpan: true, Interval: "day"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Eligible(tc.in); got != tc.want {
				t.Errorf("Eligible(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
