package features

import (
	"math"
	"slices"
	"sort"

	"github.com/google/uuid"
)

// The operator's view of the betas (Warden's Switches and betas page, GET /internal/admin/switches, 30-11-2026): every
// beta Pulse's list names (betas.go), in the list's order, with its state and how many teams have it on now; and every
// flag Unleash opens to the teams with beta features on that the list does not name, the drift that once hid a beta
// from the dashboard's Beta tab. Read-only, like the switches: a beta is turned on for everyone in Unleash, and nothing
// here changes a flag.
//
// 🔑 THE SDK'S OWN ANSWER IS THE TRUTH. A state is never derived from the rules' wording: the SDK checks parent flags
// first, reads segments, draws shares by stickiness, and a copy of that logic here would drift from it. The rules are
// read for one thing only: whether the SDK's answer for a team is the same at every evaluation and the same as /me's
// (perTeam). When it is, the view asks the SDK through the AdminView (which counts no use) for two probe teams that do
// not exist (fresh random ids each read, one with beta features off and one with them on) and for every real team.

// BetaState is a beta's flag as the page shows it.
type BetaState string

const (
	// BetaUnknown: not known, never guessed. The view's copy of the rules has not loaded yet; or the teams could not be
	// read and neither probe has the flag on, so a flag on only for teams Unleash names cannot be told from one that is
	// off.
	BetaUnknown BetaState = "unknown"
	// BetaMissing: Unleash has no such flag, so the code reads it as off for every team.
	BetaMissing BetaState = "missing"
	// BetaOff: no team has it on: neither probe, and no real team.
	BetaOff BetaState = "off"
	// BetaEveryone: a team with beta features off that Unleash does not name (the plain probe) has it on.
	BetaEveryone BetaState = "everyone"
	// BetaOnly ("beta"): the plain probe does not have it on, but the opted-in probe or some real team does.
	BetaOnly BetaState = "beta"
	// BetaPartial: the SDK's answer for a team is not fixed (perTeam): a share below 100 %, a draw by a user, a session
	// or a random id, a strategy that reads the user, the request or the host, a field Pulse does not send for a team,
	// or a parent flag of that kind. Teams are not counted for it, and the probes are not asked.
	BetaPartial BetaState = "partial"
)

// Team is one team the betas are counted over, read from Postgres by the caller: its id and its beta-features switch
// (organizations.beta_features_enabled).
type Team struct {
	ID           string
	BetaFeatures bool
}

// Teams is every team. A nil *Teams is teams that could not be read: every count over them is then null.
type Teams struct {
	List []Team
}

// BetaView is one beta of the list.
type BetaView struct {
	Flag  string    `json:"flag"`
	Name  string    `json:"name"`
	State BetaState `json:"state"`
	// TeamsOn is how many teams have the beta on now, each team evaluated by the SDK with its own id and beta-features
	// switch, as GET /api/v1/me evaluates it. Null unless the answer is fixed per team (everyone, beta, off; 0 for a
	// flag Unleash does not have) and the teams were read.
	TeamsOn *int `json:"teams_on"`
	// RolloutPercent is the largest share below 100 % that a strategy of a partial flag rolls out to; null in every
	// other state, and for a partial flag that is partial for another reason.
	RolloutPercent *float64 `json:"rollout_percent"`
	// OptIn is true when the opted-in probe has the flag on and the plain probe does not: a team that switches beta
	// features on gets it. False for a partial flag, which the probes do not ask.
	OptIn bool `json:"opt_in"`
}

// UnlistedView is a flag the list does not name that Unleash opens to the teams with beta features on: the opted-in
// probe has it on and the plain probe does not, or it is partial and its rules read the beta-features field.
type UnlistedView struct {
	Flag           string    `json:"flag"`
	State          BetaState `json:"state"`
	TeamsOn        *int      `json:"teams_on"`
	RolloutPercent *float64  `json:"rollout_percent"`
}

// teamFields are the context fields that read the same at every evaluation for one team, whoever asks: the team, its
// beta-features switch, and what the process and the clock give every evaluation alike. Any other field (userId,
// sessionId, remoteAddress, a custom field Pulse does not send for a team) depends on the person or the request.
var teamFields = map[string]bool{OrgIDField: true, BetaFeaturesField: true, "appName": true, "environment": true, "currentTime": true}

// fullRolloutStickiness are the stickiness values with which a flexibleRollout at 100 % turns on every subject its
// constraints let through, with or without a user: "default" falls back to a random id when there is no user or
// session, "random" always draws one, and a team always has its id. With any other value (userId, sessionId, a field
// Pulse does not send) the SDK turns nobody on when the value is empty, which /me and the view do not agree on.
var fullRolloutStickiness = map[string]bool{"default": true, "random": true, OrgIDField: true}

// perTeam reports whether the SDK's answer for r is fixed for a team: the same at every evaluation, and the same with
// or without a user, so that a team count means something. Conservative: anything it does not know is not fixed. all
// holds every flag's rule, for the parent flags.
func perTeam(r *FlagRule, all map[string]*FlagRule) bool {
	if !r.Enabled {
		return true // off for everyone, whatever else the rules say
	}
	for _, d := range r.DependsOn {
		if d.Variants {
			return false
		}
		// A parent Unleash does not have, or one with parents of its own, fails the dependency for everyone.
		if p := all[d.Flag]; p != nil && len(p.DependsOn) == 0 && !strategiesPerTeam(p) {
			return false
		}
	}
	return strategiesPerTeam(r)
}

func strategiesPerTeam(r *FlagRule) bool {
	if !r.Enabled {
		return true
	}
	for _, s := range r.Strategies {
		if !strategyPerTeam(s) {
			return false
		}
	}
	return true
}

func strategyPerTeam(s StrategyRule) bool {
	switch s.Name {
	case "default":
	case "flexibleRollout":
		if s.Percent <= 0 {
			return true // turns nobody on
		}
		if s.Percent < 100 || !fullRolloutStickiness[s.Stickiness] {
			return false
		}
	default:
		// userWithId, the gradualRollout strategies, remoteAddress, applicationHostname, and any strategy this check
		// does not know: each reads the user, the session, a random draw, the request or the host.
		return false
	}
	if s.MissingSegment {
		return false
	}
	for _, f := range s.Fields {
		if !teamFields[f] {
			return false
		}
	}
	return true
}

// partialShare is the largest share between 0 and 100 % (both excluded) a strategy of r rolls out to, or nil.
func partialShare(r *FlagRule) *float64 {
	share := 0.0
	for _, s := range r.Strategies {
		if s.Percent > 0 && s.Percent < 100 {
			share = math.Max(share, s.Percent)
		}
	}
	if share == 0 {
		return nil
	}
	return &share
}

// readsBetaFeatures reports whether a strategy of r, or of a parent flag, reads the beta-features field.
func readsBetaFeatures(r *FlagRule, all map[string]*FlagRule) bool {
	rules := []*FlagRule{r}
	for _, d := range r.DependsOn {
		if p := all[d.Flag]; p != nil {
			rules = append(rules, p)
		}
	}
	for _, x := range rules {
		for _, s := range x.Strategies {
			if s.Stickiness == BetaFeaturesField || slices.Contains(s.Fields, BetaFeaturesField) {
				return true
			}
		}
	}
	return false
}

// probes are two teams that do not exist, drawn afresh for each read so that no constraint can name them: plain has
// beta features off, opted has them on.
type probes struct{ plain, opted string }

func newProbes() probes { return probes{plain: uuid.NewString(), opted: uuid.NewString()} }

// reading is one flag as the view reads it.
type reading struct {
	state   BetaState
	teamsOn *int
	share   *float64
	optIn   bool
}

// readFlag reads one flag through v. r is nil when Unleash has no such flag.
func readFlag(v AdminView, flag string, r *FlagRule, all map[string]*FlagRule, p probes, teams *Teams) reading {
	if r == nil {
		// The SDK's answer for a flag it does not have is the fallback, off, for every team: certain without asking.
		out := reading{state: BetaMissing}
		if teams != nil {
			zero := 0
			out.teamsOn = &zero
		}
		return out
	}
	if !perTeam(r, all) {
		return reading{state: BetaPartial, share: partialShare(r)}
	}
	plainOn, optedOn := probe(v, flag, p)
	out := settle(v, flag, plainOn, optedOn, teams)
	if out.state == BetaUnknown && !r.Enabled {
		out.state = BetaOff // switched off in this environment: off for every team, which needs no team to tell
	}
	return out
}

// probe asks the SDK whether each probe team has flag on.
func probe(v AdminView, flag string, p probes) (plainOn, optedOn bool) {
	return v.Evaluate(flag, p.plain, false), v.Evaluate(flag, p.opted, true)
}

// settle reads a flag whose answer is fixed per team from its probes and the real teams.
func settle(v AdminView, flag string, plainOn, optedOn bool, teams *Teams) reading {
	out := reading{optIn: optedOn && !plainOn}
	realOn := false
	if teams != nil {
		n := 0
		for _, t := range teams.List {
			if v.Evaluate(flag, t.ID, t.BetaFeatures) {
				n++
			}
		}
		out.teamsOn = &n
		realOn = n > 0
	}
	switch {
	case plainOn:
		out.state = BetaEveryone
	case optedOn || realOn:
		out.state = BetaOnly
	case teams == nil:
		out.state = BetaUnknown
	default:
		out.state = BetaOff
	}
	return out
}

// readBetas fills v's betas, unlisted flags and their counts. loaded says whether the view's rules have loaded.
func readBetas(out *SwitchesView, v AdminView, loaded bool, list []Beta, teams *Teams) {
	var rules []FlagRule
	all := map[string]*FlagRule{}
	if loaded {
		rules = v.Rules()
		for i := range rules {
			all[rules[i].Name] = &rules[i]
		}
	}
	p := newProbes()
	listed := make(map[string]bool, len(list))
	out.Betas = make([]BetaView, 0, len(list))
	for _, b := range list {
		listed[b.Flag] = true
		row := BetaView{Flag: b.Flag, Name: b.Name, State: BetaUnknown}
		if loaded {
			got := readFlag(v, b.Flag, all[b.Flag], all, p, teams)
			row.State, row.TeamsOn, row.RolloutPercent, row.OptIn = got.state, got.teamsOn, got.share, got.optIn
		}
		out.Betas = append(out.Betas, row)
	}

	// Unlisted: a flag the SDK opens to the opted-in probe and not to the plain one (so a segment, a parent flag or an
	// inverted constraint counts as the SDK reads it), or a partial flag whose rules read the beta-features field.
	// Teams are counted only for the flags that qualify.
	out.Unlisted = []UnlistedView{}
	for i := range rules {
		r := &rules[i]
		if listed[r.Name] || IsKillSwitch(r.Name) {
			continue
		}
		if !perTeam(r, all) {
			if readsBetaFeatures(r, all) {
				out.Unlisted = append(out.Unlisted, UnlistedView{Flag: r.Name, State: BetaPartial, RolloutPercent: partialShare(r)})
			}
			continue
		}
		plainOn, optedOn := probe(v, r.Name, p)
		if plainOn || !optedOn {
			continue
		}
		got := settle(v, r.Name, plainOn, optedOn, teams)
		out.Unlisted = append(out.Unlisted, UnlistedView{Flag: r.Name, State: got.state, TeamsOn: got.teamsOn})
	}
	sort.Slice(out.Unlisted, func(i, j int) bool { return out.Unlisted[i].Flag < out.Unlisted[j].Flag })

	out.Counts.Betas = len(out.Betas)
	if teams != nil {
		n, opted := len(teams.List), 0
		for _, t := range teams.List {
			if t.BetaFeatures {
				opted++
			}
		}
		out.Counts.Teams, out.Counts.TeamsWithBetaFeatures = &n, &opted
	}
	if loaded {
		n := len(out.Unlisted)
		out.Counts.Unlisted = &n
	}
}
