// Package featurestest provides a features.Flags (and the operator's features.AdminView) for tests
// that flip a beta, engage a kill switch, or hold the rules "not loaded yet". Like database/dbtesting
// and dataimport/dataimporttest, it is imported only from *_test.go files.
package featurestest

import (
	"context"
	"sort"
	"sync"

	"github.com/ciphera/pulse-backend/internal/features"
)

// Fake is a features.Flags over tables the test edits, and the operator's features.AdminView over the same tables. It
// answers as the Unleash-backed ones do: until the rules have loaded (SetReady(false)) every flag reads off and
// Disabled answers its fail mode; once they have, a flag is on for what the test set. The counting path (Enabled,
// EnabledFor) and the view's path (Evaluate) are recorded apart (Seen, Evaluated), so a test can prove which one a
// caller took. Safe for concurrent use.
type Fake struct {
	mu        sync.Mutex
	ready     bool
	loaded    chan struct{} // closed exactly while ready
	all       map[string]bool
	orgs      map[string]map[string]bool
	optIn     map[string]*features.OptIns // flag → the opted-in teams its betaFeatures strategy reads
	rules     map[string]features.FlagRule
	seen      []features.Subject
	evaluated []Evaluation
}

var (
	_ features.Flags     = (*Fake)(nil)
	_ features.AdminView = (*Fake)(nil)
)

// Evaluation is one call of the view's path (Evaluate).
type Evaluation struct {
	Flag         string
	OrgID        string
	BetaFeatures bool
}

// New returns a Fake whose rules have loaded and in which nothing is on.
func New() *Fake {
	f := &Fake{all: map[string]bool{}, orgs: map[string]map[string]bool{}, optIn: map[string]*features.OptIns{},
		rules: map[string]features.FlagRule{}, loaded: make(chan struct{})}
	f.SetReady(true)
	return f
}

// SetReady says whether the rules have loaded. Unlike the real client a test may take it back, to
// stand for a process that has just started.
func (f *Fake) SetReady(ready bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ready == f.ready {
		return
	}
	f.ready = ready
	if ready {
		close(f.loaded)
	} else {
		f.loaded = make(chan struct{})
	}
}

// Set turns flag on (or off) for everybody: how a kill switch is engaged, and a beta opened for all.
func (f *Fake) Set(flag string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.all[flag] = on
}

// SetFor turns flag on for exactly these organisations, replacing any earlier list: a beta.
func (f *Fake) SetFor(flag string, orgs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orgs[flag] = map[string]bool{}
	for _, o := range orgs {
		f.orgs[flag][o] = true
	}
}

// SetOptIn gives flag the opt-in strategy (betaFeatures IN [true]): on for every team in o at the
// moment it is evaluated, as the Unleash-backed Flags reads the OptIns it was built with. A nil o
// takes the strategy away.
func (f *Fake) SetOptIn(flag string, o *features.OptIns) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o == nil {
		delete(f.optIn, flag)
		return
	}
	f.optIn[flag] = o
}

// Seen returns the subject of every Enabled call so far, oldest first.
func (f *Fake) Seen() []features.Subject {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]features.Subject(nil), f.seen...)
}

func (f *Fake) on(flag string, s features.Subject) bool {
	if !f.ready {
		return false
	}
	return f.all[flag] || (s.OrganizationID != "" && (f.orgs[flag][s.OrganizationID] || f.optIn[flag].Has(s.OrganizationID)))
}

func (f *Fake) Enabled(flag string, s features.Subject) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, s)
	return f.on(flag, s)
}

func (f *Fake) EnabledFor(s features.Subject) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := map[string]bool{}
	for flag := range f.all {
		names[flag] = true
	}
	for flag := range f.orgs {
		names[flag] = true
	}
	for flag := range f.optIn {
		names[flag] = true
	}
	out := []string{}
	for flag := range names {
		if !features.IsKillSwitch(flag) && f.on(flag, s) {
			out = append(out, flag)
		}
	}
	sort.Strings(out)
	return out
}

func (f *Fake) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready
}

func (f *Fake) WaitReady(ctx context.Context) bool {
	f.mu.Lock()
	loaded, ready := f.loaded, f.ready
	f.mu.Unlock()
	if ready {
		return true
	}
	select {
	case <-loaded:
		return true
	case <-ctx.Done():
		return f.Ready()
	}
}

func (f *Fake) Disabled(flag string, failClosed bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ready {
		return failClosed
	}
	return f.on(flag, features.Subject{})
}

// Evaluate is the view's path: flag for a team with an explicit beta-features switch, as the Unleash-backed AdminView
// answers it. A SetOptIn strategy matches when betaFeatures is true, whatever set it was given (the view passes each
// team's switch itself). Recorded in Evaluated, never in Seen.
func (f *Fake) Evaluate(flag, orgID string, betaFeatures bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evaluated = append(f.evaluated, Evaluation{Flag: flag, OrgID: orgID, BetaFeatures: betaFeatures})
	if !f.ready {
		return false
	}
	_, optIn := f.optIn[flag]
	return f.all[flag] || (orgID != "" && (f.orgs[flag][orgID] || (betaFeatures && optIn)))
}

// Evaluated returns every call of the view's path so far, oldest first.
func (f *Fake) Evaluated() []Evaluation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Evaluation(nil), f.evaluated...)
}

// SetRule gives flag a rule the tables cannot express (a share, a stickiness, a parent flag), which Rules then reports
// in place of the one the tables make. Evaluation still follows the tables: the view does not evaluate a flag whose
// answer is not fixed per team, so a test of that case needs the rule only.
func (f *Fake) SetRule(r features.FlagRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules[r.Name] = r
}

// Rules answers as the Unleash-backed AdminView does, from the tables: nothing until the rules have loaded, then one
// rule per flag a table or SetRule names, sorted by name. Set(flag, true) is a strategy with no constraint (on for
// everybody), SetFor one constrained on the organisation, SetOptIn one constrained on the beta-features field; the
// flag is enabled when it has a strategy, and Set(flag, false) alone leaves it switched off.
func (f *Fake) Rules() []features.FlagRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []features.FlagRule{}
	if !f.ready {
		return out
	}
	names := map[string]bool{}
	for flag := range f.all {
		names[flag] = true
	}
	for flag := range f.orgs {
		names[flag] = true
	}
	for flag := range f.optIn {
		names[flag] = true
	}
	for flag := range f.rules {
		names[flag] = true
	}
	for flag := range names {
		if r, ok := f.rules[flag]; ok {
			out = append(out, r)
			continue
		}
		r := features.FlagRule{Name: flag, Strategies: []features.StrategyRule{}, DependsOn: []features.DependencyRule{}}
		if f.all[flag] {
			r.Strategies = append(r.Strategies, features.StrategyRule{Name: "default", Fields: []string{}, Percent: 100})
		}
		if _, ok := f.orgs[flag]; ok {
			r.Strategies = append(r.Strategies, features.StrategyRule{Name: "default", Fields: []string{features.OrgIDField}, Percent: 100})
		}
		if _, ok := f.optIn[flag]; ok {
			r.Strategies = append(r.Strategies, features.StrategyRule{Name: "default", Fields: []string{features.BetaFeaturesField}, Percent: 100})
		}
		r.Enabled = len(r.Strategies) > 0
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (f *Fake) Close() error { return nil }
