package funnelspec

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * Validate is MOVED from internal/api (validateFunnelSteps) and its refusals are answered to API callers
// * word for word, so every message below is spelled out in full, not built from the limits: a reworded
// * message, a moved limit or a reordered check fails here and not in somebody's integration.

func pageStep(order int, value string) database.FunnelStep {
	return database.FunnelStep{Order: order, Name: "Step", Value: value, Type: "exact"}
}

func eventStep(order int, value string) database.FunnelStep {
	return database.FunnelStep{Order: order, Name: "Step", Value: value, Category: "event"}
}

func filter(key, op, value string) database.StepPropertyFilter {
	return database.StepPropertyFilter{Key: key, Operator: op, Value: value}
}

func withFilters(s database.FunnelStep, f ...database.StepPropertyFilter) database.FunnelStep {
	s.PropertyFilters = f
	return s
}

func rep(n int) string { return strings.Repeat("x", n) }

func TestMinStepsIsTwo(t *testing.T) {
	// * Create and update refuse a funnel under this many steps; changing it changes what they accept.
	if MinSteps != 2 {
		t.Errorf("MinSteps = %d, want 2", MinSteps)
	}
}

// * Validate does not enforce MinSteps: the preview accepts one step, and an empty list never reaches it
// * (the handlers refuse that first), so any count from none to the cap is fine here.
//
// MUTATION CHECK: make Validate return "needs at least MinSteps steps" for fewer than MinSteps and the
// one-step and empty cases fail.
func TestValidateLeavesTheMinimumToItsCallers(t *testing.T) {
	if msg := Validate(nil); msg != "" {
		t.Errorf("no steps: got %q, want valid (the caller checks the minimum)", msg)
	}
	if msg := Validate([]database.FunnelStep{pageStep(0, "/")}); msg != "" {
		t.Errorf("one step: got %q, want valid (the preview runs while the funnel is being composed)", msg)
	}
	var atCap []database.FunnelStep
	for i := 0; i < database.MaxFunnelSteps; i++ {
		atCap = append(atCap, pageStep(i, "/p"+strconv.Itoa(i)))
	}
	if msg := Validate(atCap); msg != "" {
		t.Errorf("%d steps (the cap): got %q, want valid", len(atCap), msg)
	}
}

// * Every refusal, with the exact message. One step is built to be valid except for the one thing named.
//
// MUTATION CHECK: delete any one `return` in Validate (or reword it) and the case of that name fails.
func TestValidateRefusals(t *testing.T) {
	var overCap []database.FunnelStep
	for i := 0; i < database.MaxFunnelSteps+1; i++ {
		overCap = append(overCap, pageStep(i, "/p"+strconv.Itoa(i)))
	}
	longName := pageStep(1, "/b")
	longName.Name = rep(MaxStepNameLen + 1)
	noValue := pageStep(1, "")
	badCategory := database.FunnelStep{Order: 1, Name: "S", Value: "/b", Category: "journey"}
	badPageType := database.FunnelStep{Order: 1, Name: "S", Value: "/b", Type: "prefix"}
	noPageType := database.FunnelStep{Order: 1, Name: "S", Value: "/b"}
	longPageValue := pageStep(1, "/"+rep(MaxPageStepValueLen))
	exactWithoutSlash := pageStep(1, "pricing")
	backReference := database.FunnelStep{Order: 1, Name: "S", Value: `^/(blog|news)/\1$`, Type: "regex"}
	lookAhead := database.FunnelStep{Order: 1, Name: "S", Value: `^/(?=pricing)`, Type: "regex"}
	pageWithFilters := withFilters(pageStep(1, "/b"), filter("plan", "is", "pro"))
	badEventType := database.FunnelStep{Order: 1, Name: "S", Value: "signup", Category: "event", Type: "contains"}
	longEventValue := eventStep(1, rep(MaxEventStepValueLen+1))

	var tooManyFilters []database.StepPropertyFilter
	for i := 0; i <= MaxPropertyFilters; i++ {
		tooManyFilters = append(tooManyFilters, filter("k"+strconv.Itoa(i), "is", "v"))
	}

	tests := []struct {
		name  string
		steps []database.FunnelStep
		want  string
	}{
		{"more steps than the cap", overCap, "a funnel has at most 8 steps"},
		{"first step out of order", []database.FunnelStep{pageStep(1, "/")}, "steps must have sequential order (0, 1, 2, ...)"},
		{"second step repeats an order", []database.FunnelStep{pageStep(0, "/"), pageStep(0, "/b")}, "steps must have sequential order (0, 1, 2, ...)"},
		{"step name over the limit", []database.FunnelStep{pageStep(0, "/"), longName}, "steps[1].name must be at most 100 characters"},
		{"step value missing", []database.FunnelStep{pageStep(0, "/"), noValue}, "steps[1].value is required"},
		{"unknown category", []database.FunnelStep{pageStep(0, "/"), badCategory}, "steps[1].category must be 'page' or 'event'"},
		{"page step with an unknown type", []database.FunnelStep{pageStep(0, "/"), badPageType}, "steps[].type must be one of: exact, contains, regex"},
		{"page step with no type", []database.FunnelStep{pageStep(0, "/"), noPageType}, "steps[].type must be one of: exact, contains, regex"},
		{"page value over the limit", []database.FunnelStep{pageStep(0, "/"), longPageValue}, "steps[1].value must be at most 2048 characters"},
		{"exact page value without a leading slash", []database.FunnelStep{pageStep(0, "/"), exactWithoutSlash}, "steps[1].value should be a path starting with / (e.g. /pricing)"},
		{"regex with a back-reference", []database.FunnelStep{pageStep(0, "/"), backReference}, "steps[1].value is not a valid regular expression"},
		{"regex with a look-ahead", []database.FunnelStep{pageStep(0, "/"), lookAhead}, "steps[1].value is not a valid regular expression"},
		{"page step with property filters", []database.FunnelStep{pageStep(0, "/"), pageWithFilters}, "steps[1]: property filters only apply to event steps"},
		{"event step that is not exact", []database.FunnelStep{pageStep(0, "/"), badEventType}, "steps[1]: event steps only support exact matching"},
		{"event value over the limit", []database.FunnelStep{pageStep(0, "/"), longEventValue}, "steps[1].value must be at most 200 characters"},
		{"more property filters than the limit", []database.FunnelStep{pageStep(0, "/"), withFilters(eventStep(1, "signup"), tooManyFilters...)}, "steps[1]: maximum 10 property filters allowed"},
		{"property filter without a key", []database.FunnelStep{pageStep(0, "/"), withFilters(eventStep(1, "signup"), filter("plan", "is", "pro"), filter("", "is", "x"))}, "steps[1].property_filters[1]: key is required"},
		{"property filter key over the limit", []database.FunnelStep{withFilters(eventStep(0, "signup"), filter(rep(MaxPropertyFilterKey+1), "is", "x"))}, "steps[0].property_filters[0]: key exceeds 200 characters"},
		{"property filter value over the limit", []database.FunnelStep{withFilters(eventStep(0, "signup"), filter("plan", "is", rep(MaxPropertyFilterVal+1)))}, "steps[0].property_filters[0]: value exceeds 2000 characters"},
		{"property filter with an unknown operator", []database.FunnelStep{withFilters(eventStep(0, "signup"), filter("plan", "starts_with", "p"))}, "steps[0].property_filters[0]: operator must be one of: is, is_not, contains, not_contains"},
		{"property filter with no operator", []database.FunnelStep{withFilters(eventStep(0, "signup"), filter("plan", "", "p"))}, "steps[0].property_filters[0]: operator must be one of: is, is_not, contains, not_contains"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Validate(tt.steps); got != tt.want {
				t.Errorf("Validate = %q, want %q", got, tt.want)
			}
		})
	}
}

// * The checks run in a fixed order, and the first failing one is the message: a step with every defect
// * at once is peeled one defect at a time, and the next message follows. Pins the ORDER, which no
// * isolated case can.
func TestValidateReportsTheFirstFailingCheck(t *testing.T) {
	// * A page step, wrong in every way a page step can be, in the order Validate looks.
	s := database.FunnelStep{
		Order:    3,
		Name:     rep(MaxStepNameLen + 1),
		Value:    "",
		Category: "journey",
		Type:     "prefix",
	}
	peel := func(want string) {
		t.Helper()
		if got := Validate([]database.FunnelStep{s}); got != want {
			t.Errorf("step %+v: got %q, want %q", s, got, want)
		}
	}
	peel("steps must have sequential order (0, 1, 2, ...)")
	s.Order = 0
	peel("steps[0].name must be at most 100 characters")
	s.Name = "S"
	peel("steps[0].value is required")
	s.Value = rep(MaxPageStepValueLen + 1)
	peel("steps[0].category must be 'page' or 'event'")
	s.Category = "page"
	peel("steps[].type must be one of: exact, contains, regex")
	s.Type = "exact"
	peel("steps[0].value must be at most 2048 characters")
	s.Value = "pricing"
	peel("steps[0].value should be a path starting with / (e.g. /pricing)")
	s.Type, s.Value = "regex", `^/(a)\1$`
	s.PropertyFilters = []database.StepPropertyFilter{filter("", "bogus", rep(MaxPropertyFilterVal+1))}
	peel("steps[0].value is not a valid regular expression")
	s.Value = "^/pricing$"
	peel("steps[0]: property filters only apply to event steps")
	s.PropertyFilters = nil
	peel("")

	// * And an event step, which has its own type and length checks in place of the page ones, and is
	// * the one kind of step whose property filters are checked one by one.
	e := database.FunnelStep{Order: 0, Name: "S", Value: rep(MaxEventStepValueLen + 1), Category: "event", Type: "regex"}
	peelEvent := func(want string) {
		t.Helper()
		if got := Validate([]database.FunnelStep{e}); got != want {
			t.Errorf("event step %+v: got %q, want %q", e, got, want)
		}
	}
	peelEvent("steps[0]: event steps only support exact matching")
	e.Type = "exact"
	peelEvent("steps[0].value must be at most 200 characters")
	e.Value = "signup"
	e.PropertyFilters = []database.StepPropertyFilter{filter("", "bogus", rep(MaxPropertyFilterVal+1))}
	peelEvent("steps[0].property_filters[0]: key is required")
	e.PropertyFilters[0].Key = rep(MaxPropertyFilterKey + 1)
	peelEvent("steps[0].property_filters[0]: key exceeds 200 characters")
	e.PropertyFilters[0].Key = "plan"
	peelEvent("steps[0].property_filters[0]: value exceeds 2000 characters")
	e.PropertyFilters[0].Value = "pro"
	peelEvent("steps[0].property_filters[0]: operator must be one of: is, is_not, contains, not_contains")
	e.PropertyFilters[0].Operator = "is"
	peelEvent("")

	// * The count is checked before any step is looked at.
	var many []database.FunnelStep
	for i := 0; i < database.MaxFunnelSteps+1; i++ {
		many = append(many, database.FunnelStep{Order: 99, Value: ""})
	}
	if got := Validate(many); got != "a funnel has at most 8 steps" {
		t.Errorf("over the cap with broken steps: got %q, want the count message first", got)
	}
}

// * At the limit is fine, one over is not: the boundaries of the six lengths and of the filter count.
//
// MUTATION CHECK: change any of the limits (or a `>` to `>=` in Validate) and the matching case fails.
func TestValidateLimitsAreInclusive(t *testing.T) {
	ok := func(name string, steps ...database.FunnelStep) {
		t.Helper()
		if got := Validate(steps); got != "" {
			t.Errorf("%s at the limit: got %q, want valid", name, got)
		}
	}
	over := func(name, want string, steps ...database.FunnelStep) {
		t.Helper()
		if got := Validate(steps); got != want {
			t.Errorf("%s one over the limit: got %q, want %q", name, got, want)
		}
	}

	named := pageStep(0, "/")
	named.Name = rep(100)
	ok("step name", named)
	named.Name = rep(101)
	over("step name", "steps[0].name must be at most 100 characters", named)

	ok("page value", pageStep(0, "/"+rep(2047)))
	over("page value", "steps[0].value must be at most 2048 characters", pageStep(0, "/"+rep(2048)))

	ok("event value", eventStep(0, rep(200)))
	over("event value", "steps[0].value must be at most 200 characters", eventStep(0, rep(201)))

	var filters []database.StepPropertyFilter
	for i := 0; i < 10; i++ {
		filters = append(filters, filter("k"+strconv.Itoa(i), "is", "v"))
	}
	ok("property filters", withFilters(eventStep(0, "signup"), filters...))
	over("property filters", "steps[0]: maximum 10 property filters allowed", withFilters(eventStep(0, "signup"), append(filters, filter("k10", "is", "v"))...))

	ok("filter key", withFilters(eventStep(0, "signup"), filter(rep(200), "is", "v")))
	over("filter key", "steps[0].property_filters[0]: key exceeds 200 characters", withFilters(eventStep(0, "signup"), filter(rep(201), "is", "v")))

	ok("filter value", withFilters(eventStep(0, "signup"), filter("k", "is", rep(2000))))
	over("filter value", "steps[0].property_filters[0]: value exceeds 2000 characters", withFilters(eventStep(0, "signup"), filter("k", "is", rep(2001))))

	var steps []database.FunnelStep
	for i := 0; i < database.MaxFunnelSteps; i++ {
		steps = append(steps, pageStep(i, "/p"+strconv.Itoa(i)))
	}
	ok("step count", steps...)
}

// * What is accepted: the shapes funnels really have, including the ones a stricter rule once refused.
func TestValidateAccepts(t *testing.T) {
	contains := database.FunnelStep{Order: 1, Name: "S", Value: "pricing", Type: "contains"}
	regex := database.FunnelStep{Order: 2, Name: "S", Value: "^/blog/[a-z-]+$", Type: "regex"}
	explicitPage := database.FunnelStep{Order: 3, Name: "S", Value: "/docs", Type: "exact", Category: "page"}
	eventNoType := eventStep(4, "signup")
	eventExact := database.FunnelStep{Order: 5, Name: "S", Value: "purchase", Category: "event", Type: "exact"}
	filtered := withFilters(eventStep(6, "purchase"),
		filter("plan", "is", "pro"), filter("plan", "is_not", "free"), filter("coupon", "contains", "SPRING"), filter("coupon", "not_contains", "TEST"))
	unnamed := database.FunnelStep{Order: 7, Value: "/", Type: "exact"}

	steps := []database.FunnelStep{pageStep(0, "/"), contains, regex, explicitPage, eventNoType, eventExact, filtered, unnamed}
	if got := Validate(steps); got != "" {
		t.Errorf("a funnel of every accepted step shape: got %q, want valid", got)
	}

	// * Duplicate steps are legal since 31-08-2026 (a revisit funnel completes its later step on a
	// * strictly later matching event); the rejection that used to live here is gone.
	if got := Validate([]database.FunnelStep{pageStep(0, "/"), pageStep(1, "/pricing"), pageStep(2, "/")}); got != "" {
		t.Errorf("revisit funnel: got %q, want valid", got)
	}
	if got := Validate([]database.FunnelStep{eventStep(0, "signup"), eventStep(1, "signup")}); got != "" {
		t.Errorf("duplicate event steps: got %q, want valid", got)
	}
}

// * A step with no category is a page step (older funnels stored none): it needs a page type, and an
// * exact one needs a path. An explicit "page" and an empty category are the same thing.
func TestValidateEmptyCategoryIsAPageStep(t *testing.T) {
	if got := Validate([]database.FunnelStep{{Order: 0, Name: "S", Value: "pricing", Type: "exact"}}); got != "steps[0].value should be a path starting with / (e.g. /pricing)" {
		t.Errorf("empty category, exact value without a slash: got %q", got)
	}
	if got := Validate([]database.FunnelStep{{Order: 0, Name: "S", Value: "/pricing", Type: ""}}); got != "steps[].type must be one of: exact, contains, regex" {
		t.Errorf("empty category, empty type: got %q", got)
	}
	if got := Validate([]database.FunnelStep{{Order: 0, Name: "S", Value: "pricing", Type: "contains"}}); got != "" {
		t.Errorf("empty category, contains without a slash: got %q, want valid", got)
	}
}

// * A regex step is checked as the reads run it: ClickHouse's match() is RE2, and so is Go's regexp. The
// * Postgres check this replaced accepted the first list (ARE runs them, match() refuses them, so the
// * funnel was stored and every read of it failed) and refused a named group, which match() runs.
//
// MUTATION CHECK: drop the regexp.Compile check from Validate and every pattern in the refused list is
// accepted.
func TestValidateChecksRegexStepsAsRE2(t *testing.T) {
	regexStep := func(pattern string) []database.FunnelStep {
		return []database.FunnelStep{pageStep(0, "/"), {Order: 1, Name: "S", Value: pattern, Type: "regex"}}
	}
	for _, pattern := range []string{
		`^/(blog|news)/\1$`,  // a back-reference
		`^/(?=pricing)`,      // a look-ahead
		`^/(?!admin)`,        // a negative look-ahead
		`(?<=/docs)/install`, // a look-behind
		`^/pricing++$`,       // a possessive quantifier
		`^/(pricing$`,        // an unclosed group
	} {
		if got := Validate(regexStep(pattern)); got != "steps[1].value is not a valid regular expression" {
			t.Errorf("%q: got %q, want the regex refusal naming steps[1]", pattern, got)
		}
	}
	for _, pattern := range []string{
		`^/blog/(?P<slug>[a-z-]+)$`, // a named group
		`^/docs/\d+/?$`,
		`(?i)^/Pricing`,
		`checkout`,
	} {
		if got := Validate(regexStep(pattern)); got != "" {
			t.Errorf("%q: got %q, want valid", pattern, got)
		}
	}
}

// * The editor checks the trimmed text but sends what was typed: a pasted "/pricing " was stored and an
// * exact step never matched. Normalize trims every value, filter key and filter value before
// * Validate, so a padded value is stored as the path it names and an all-space one is refused as empty.
// * The step's name is a label and keeps its spaces; spaces inside a value are left alone.
//
// MUTATION CHECK: drop the TrimSpace of a step's value (or of a filter's key or value) in Normalize and
// the matching assertion fails.
func TestNormalizeTrimsValuesAndPropertyFilters(t *testing.T) {
	steps := []database.FunnelStep{
		{Order: 0, Name: " Home ", Value: " /pricing\t", Type: "exact"},
		withFilters(eventStep(1, "\nsign up "), filter("  plan ", "is", " pro team ")),
	}
	Normalize(steps)
	if steps[0].Value != "/pricing" || steps[1].Value != "sign up" {
		t.Errorf("values = %q, %q, want %q, %q", steps[0].Value, steps[1].Value, "/pricing", "sign up")
	}
	if pf := steps[1].PropertyFilters[0]; pf.Key != "plan" || pf.Value != "pro team" || pf.Operator != "is" {
		t.Errorf("property filter = %+v, want key %q and value %q", pf, "plan", "pro team")
	}
	if steps[0].Name != " Home " {
		t.Errorf("name = %q, want it left as typed", steps[0].Name)
	}
	if got := Validate(steps); got != "" {
		t.Errorf("the trimmed funnel: got %q, want valid", got)
	}

	blank := []database.FunnelStep{pageStep(0, "/"), pageStep(1, "   ")}
	Normalize(blank)
	if got := Validate(blank); got != "steps[1].value is required" {
		t.Errorf("an all-space value: got %q, want it refused as empty", got)
	}
}

// The order of a funnel's steps is their place in the list (16-12-2026). The dashboard's editor sends its steps
// without an order, and only the preview numbered them, so every save from that editor was refused "steps must have
// sequential order" while its preview of the same steps passed. Normalize numbers them, for create, update and the
// preview alike.
//
// MUTATION CHECK: drop the `steps[i].Order = i` line from Normalize and this test fails.
func TestNormalizeNumbersStepsByTheirPlace(t *testing.T) {
	// The editor's body, as the dashboard sends it: no "order" on any step.
	body := `[{"name":"Pricing","category":"page","type":"exact","value":"/pricing"},` +
		`{"name":"Signed up","category":"event","type":"exact","value":"signup"},` +
		`{"name":"Docs","type":"contains","value":"/docs/"}]`
	var sent []database.FunnelStep
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	if Validate(sent) == "" {
		t.Fatal("the body passed Validate before Normalize: this test no longer shows the fault it guards")
	}
	Normalize(sent)
	for i, s := range sent {
		if s.Order != i {
			t.Errorf("step %d: order %d, want %d", i, s.Order, i)
		}
	}
	if got := Validate(sent); got != "" {
		t.Errorf("Validate after Normalize: %q, want the steps accepted", got)
	}

	// Orders that disagree with the list give way to it: the list is the order.
	carried := []database.FunnelStep{pageStep(7, "/b"), pageStep(7, "/a")}
	Normalize(carried)
	if carried[0].Order != 0 || carried[1].Order != 1 || carried[0].Value != "/b" {
		t.Errorf("carried steps %+v, want /b at 0 and /a at 1", carried)
	}
}
