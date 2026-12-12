package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

func pageStep(order int, value string) database.FunnelStep {
	return database.FunnelStep{Order: order, Name: "Step", Value: value, Type: "exact"}
}

// Duplicate steps are LEGAL since 31-08-2026 (decision): the engine
// matches per-step booleans, so a revisit funnel (/ → /pricing → /) completes
// its later duplicate step on a strictly-later matching event. The old
// first-match-wins CASE made duplicates structurally dead, which is why
// validation used to reject them. The step-count overflow must still be a
// validation message (the handler's 400), never a 500 from deep inside
// CreateFunnel.
func TestValidateFunnelStepsAllowsRevisitsRejectsOverflow(t *testing.T) {
	// Revisit funnel: the exact shape the August audit said users would want.
	if msg := validateFunnelSteps([]database.FunnelStep{
		pageStep(0, "/"), pageStep(1, "/pricing"), pageStep(2, "/"),
	}); msg != "" {
		t.Errorf("revisit funnel must be allowed, got %q", msg)
	}

	// Bare duplicate event steps are legal now too.
	ev := func(order int, filters ...database.StepPropertyFilter) database.FunnelStep {
		return database.FunnelStep{Order: order, Name: "E", Value: "signup", Category: "event", PropertyFilters: filters}
	}
	if msg := validateFunnelSteps([]database.FunnelStep{ev(0), ev(1)}); msg != "" {
		t.Errorf("duplicate event steps must be allowed, got %q", msg)
	}

	// Over the cap → a validation message, not a DB error.
	var many []database.FunnelStep
	for i := 0; i < database.MaxFunnelSteps+1; i++ {
		many = append(many, pageStep(i, "/p"+strings.Repeat("x", i)))
	}
	if msg := validateFunnelSteps(many); !strings.Contains(msg, "at most") {
		t.Errorf("step overflow: got %q, want an 'at most' rejection", msg)
	}
}

// An exact page step matches the stored path verbatim, and stored paths
// always start with '/'. "pricing" as an exact step can never match anything
// — it used to be storable and read zero forever.
func TestValidateFunnelStepsExactPathNeedsLeadingSlash(t *testing.T) {
	if msg := validateFunnelSteps([]database.FunnelStep{
		pageStep(0, "/"), pageStep(1, "pricing"),
	}); !strings.Contains(msg, "starting with /") {
		t.Errorf("exact step without leading slash: got %q, want a 'starting with /' rejection", msg)
	}

	// contains/regex are pattern matches, not verbatim paths — no slash rule.
	contains := database.FunnelStep{Order: 1, Name: "S", Value: "pricing", Type: "contains"}
	if msg := validateFunnelSteps([]database.FunnelStep{pageStep(0, "/"), contains}); msg != "" {
		t.Errorf("contains step without a slash must be allowed, got %q", msg)
	}
}

// Event step values are length-bounded (only bounded — the charset must stay
// as permissive as the ingest pipeline's, or a funnel could not reference a
// legally-stored event).
func TestValidateFunnelStepsEventValueLengthCap(t *testing.T) {
	long := database.FunnelStep{Order: 1, Name: "E", Value: strings.Repeat("x", MaxEventStepValueLen+1), Category: "event"}
	if msg := validateFunnelSteps([]database.FunnelStep{pageStep(0, "/"), long}); msg == "" {
		t.Error("over-long event value must be rejected")
	}
	ok := database.FunnelStep{Order: 1, Name: "E", Value: "outbound_link", Category: "event"}
	if msg := validateFunnelSteps([]database.FunnelStep{pageStep(0, "/"), ok}); msg != "" {
		t.Errorf("normal event value must be allowed, got %q", msg)
	}
}
