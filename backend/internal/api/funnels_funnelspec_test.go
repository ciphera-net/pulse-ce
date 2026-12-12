package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/funnelspec"
)

// * validateFunnelSteps is funnelspec.Validate, which cannot import this package. A page step's value
// * limit and the length wording are therefore written down on both sides, and these tests are what keeps
// * each pair equal: what POST /funnels answers must stay what it always answered.

// * A funnel's page-step value is limited to MaxPathLen, this package's path-length limit; funnelspec
// * states the same number as its own constant.
//
// MUTATION CHECK: change funnelspec.MaxPageStepValueLen (or MaxPathLen) by one and this fails.
func TestFunnelSpecPageValueLimitIsThePathLimit(t *testing.T) {
	if funnelspec.MaxPageStepValueLen != MaxPathLen {
		t.Errorf("funnelspec.MaxPageStepValueLen = %d but MaxPathLen = %d: a page step's value is limited to the path length",
			funnelspec.MaxPageStepValueLen, MaxPathLen)
	}
}

// * The fewest steps a funnel may be created or updated with is MinFunnelSteps here and funnelspec.MinSteps
// * there (the demo site's provisioning asks funnelspec, the handlers ask this package): one number under two
// * names, and a literal written beside either would let the two disagree without anything failing.
//
// MUTATION CHECK: give MinFunnelSteps a literal that differs from funnelspec.MinSteps (or change MinSteps) and this
// fails.
func TestFunnelSpecMinStepsIsMinFunnelSteps(t *testing.T) {
	if MinFunnelSteps != funnelspec.MinSteps {
		t.Errorf("MinFunnelSteps = %d but funnelspec.MinSteps = %d: create and update refuse a funnel by one number and provisioning by the other",
			MinFunnelSteps, funnelspec.MinSteps)
	}
}

// * The three length messages are MaxLength's, word for word: funnelspec spells the wording out, this
// * package's helper is what it was written from, and the API's callers have only ever seen MaxLength's.
//
// MUTATION CHECK: reword tooLong in funnelspec (or MaxLength here) and this fails.
func TestFunnelSpecLengthMessagesAreMaxLength(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	tests := []struct {
		name  string
		steps []database.FunnelStep
		value string
		limit int
		field string
	}{
		{
			"step name", []database.FunnelStep{{Order: 0, Name: long(MaxFunnelStepNameLen + 1), Value: "/", Type: "exact"}},
			long(MaxFunnelStepNameLen + 1), MaxFunnelStepNameLen, "steps[0].name",
		},
		{
			"page value", []database.FunnelStep{{Order: 0, Name: "S", Value: "/" + long(MaxPathLen), Type: "exact"}},
			"/" + long(MaxPathLen), MaxPathLen, "steps[0].value",
		},
		{
			"event value", []database.FunnelStep{{Order: 0, Name: "S", Value: long(MaxEventStepValueLen + 1), Category: "event"}},
			long(MaxEventStepValueLen + 1), MaxEventStepValueLen, "steps[0].value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := MaxLength(tt.value, tt.limit, tt.field)
			if want == "" {
				t.Fatalf("test setup: %q is not over %d", tt.name, tt.limit)
			}
			if got := validateFunnelSteps(tt.steps); got != want {
				t.Errorf("validateFunnelSteps = %q, want MaxLength's %q", got, want)
			}
		})
	}
}
