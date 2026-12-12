package features

import (
	"math"
	"sort"
	"strconv"

	"github.com/Unleash/unleash-go-sdk/v6/api"
)

// FlagRule is one flag as the operator view's copy of the Unleash rules holds it (AdminView.Rules), reduced to what
// says whether the SDK's answer for a team can change from one evaluation to the next: the betas view reads it to
// decide whether a team count means anything (betas_view.go, perTeam). It never decides whether a flag is on; the
// SDK's own evaluation does that. No SDK type leaves this package.
type FlagRule struct {
	Name string
	// Enabled is the flag's switch in this environment.
	Enabled bool
	// Strategies is every strategy the rules give the flag, in Unleash's order. The SDK evaluates the strategies
	// Unleash sends and nothing else (a strategy switched off in Unleash is not sent).
	Strategies []StrategyRule
	// DependsOn is every parent flag the SDK checks before the strategies; empty, never nil, when there is none.
	DependsOn []DependencyRule
}

// StrategyRule is one strategy of a flag.
type StrategyRule struct {
	// Name is Unleash's name for the strategy: "default", "flexibleRollout", "userWithId" and so on.
	Name string
	// Fields names the context field of every constraint the SDK applies to the strategy, its segments' included, in
	// order (OrgIDField, BetaFeaturesField, "userId", ...); empty, never nil, when it has none.
	Fields []string
	// MissingSegment is true when it names a segment the rules do not hold. The SDK then answers the whole flag off and
	// reports an error.
	MissingSegment bool
	// Percent is the share of those its constraints let through that it turns on, from 0 to 100, as the SDK reads it:
	// the rollout of a flexibleRollout, the percentage of a gradualRollout strategy, 100 for every other strategy. A
	// share the SDK cannot read is 0, because the SDK then turns nobody on.
	Percent float64
	// Stickiness is what a flexibleRollout draws its share by: "default", "random", or a context field. Empty when the
	// strategy has none.
	Stickiness string
}

// DependencyRule is one parent flag.
type DependencyRule struct {
	Flag string
	// Variants is true when the dependency asks for some of the parent's variants, which the SDK draws by stickiness.
	Variants bool
}

// rulesOf reduces one fetch of the rules (features and segments together, as the SDK persists them) to FlagRules,
// sorted by name.
func rulesOf(resp *api.FeatureResponse) []FlagRule {
	if resp == nil {
		return []FlagRule{}
	}
	segments := make(map[int][]string, len(resp.Segments))
	for _, s := range resp.Segments {
		fields := make([]string, 0, len(s.Constraints))
		for _, c := range s.Constraints {
			fields = append(fields, c.ContextName)
		}
		segments[s.Id] = fields
	}
	out := make([]FlagRule, 0, len(resp.Features))
	for _, f := range resp.Features {
		r := FlagRule{Name: f.Name, Enabled: f.Enabled, Strategies: make([]StrategyRule, 0, len(f.Strategies)), DependsOn: []DependencyRule{}}
		for _, s := range f.Strategies {
			sr := StrategyRule{Name: s.Name, Fields: []string{}, Percent: strategyPercent(s.Name, s.Parameters)}
			if v, ok := s.Parameters["stickiness"].(string); ok {
				sr.Stickiness = v
			}
			for _, id := range s.Segments {
				fields, ok := segments[id]
				if !ok {
					sr.MissingSegment = true
					continue
				}
				sr.Fields = append(sr.Fields, fields...)
			}
			for _, c := range s.Constraints {
				sr.Fields = append(sr.Fields, c.ContextName)
			}
			r.Strategies = append(r.Strategies, sr)
		}
		if f.Dependencies != nil {
			for _, d := range *f.Dependencies {
				r.DependsOn = append(r.DependsOn, DependencyRule{Flag: d.Feature, Variants: d.Variants != nil && len(*d.Variants) > 0})
			}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// strategyPercent is the share a strategy turns on, read from the parameter the SDK reads for it.
func strategyPercent(name string, params api.ParameterMap) float64 {
	switch name {
	case "flexibleRollout":
		return percentParam(params, "rollout")
	case "gradualRolloutRandom", "gradualRolloutUserId", "gradualRolloutSessionId":
		return percentParam(params, "percentage")
	default:
		return 100
	}
}

// percentParam reads a share as the SDK does (a number, or a string holding one), held between 0 and 100: the SDK turns
// everyone on above 100 and nobody at or below 0. Absent or unreadable is 0, because the SDK then turns nobody on.
func percentParam(params api.ParameterMap, key string) float64 {
	var p float64
	switch v := params[key].(type) {
	case float64:
		p = v
	case int:
		p = float64(v)
	case int64:
		p = float64(v)
	case uint32:
		p = float64(v)
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0
		}
		p = f
	default:
		return 0
	}
	if math.IsNaN(p) {
		return 0
	}
	return math.Max(0, math.Min(100, p))
}
