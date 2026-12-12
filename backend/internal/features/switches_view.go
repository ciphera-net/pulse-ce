package features

import "time"

// The operator's view of the kill switches and the betas (Warden's Switches and betas page, GET /internal/admin/switches,
// 30-11-2026): every switch in the registry's order, its state, how it fails, and the sentence saying what engaging it
// stops; then every beta in Pulse's list with its state and the teams that have it on, and the flags Unleash treats as
// betas that the list does not name (betas_view.go). Read-only: nothing here changes a flag. A switch is turned on or
// off, and a beta released, in Unleash, behind Teleport and its MFA.
//
// Everything here is read through the AdminView, the replica's second client of the same rules, which counts no use in
// Unleash (admin_view.go). Its copy refreshes every 15 s like the code's own, so a switch reads as the code acts on it
// within one refresh.

// SwitchState is a kill switch as the page shows it.
type SwitchState string

const (
	// SwitchEngaged: the switch is on, so what it guards is stopped.
	SwitchEngaged SwitchState = "engaged"
	// SwitchReleased: the switch is off, so what it guards runs.
	SwitchReleased SwitchState = "released"
	// SwitchUnknown: the rules have not loaded since this process started, so no switch can be read. Each one acts on
	// its fail mode meanwhile (SwitchView.FailsClosed); that is the code's caution, not Unleash's answer, so it is
	// never shown as engaged or released.
	SwitchUnknown SwitchState = "unknown"
)

// SwitchView is one kill switch.
type SwitchView struct {
	Flag  string      `json:"flag"`
	State SwitchState `json:"state"`
	// FailsClosed is how the code acts on the switch while the rules are not loaded: as engaged (true) or as released
	// (false). The registry's fail mode, the one every call site passes.
	FailsClosed bool `json:"fails_closed"`
	// Stops is the registry's sentence: what engaging the switch stops.
	Stops string `json:"stops"`
}

// SwitchCounts are the page's headline numbers. Engaged, Released and Unknown add up to Switches.
type SwitchCounts struct {
	Switches int `json:"switches"`
	Engaged  int `json:"engaged"`
	Released int `json:"released"`
	Unknown  int `json:"unknown"`
	// Betas is how many betas Pulse's list names (betas.json).
	Betas int `json:"betas"`
	// Teams is how many teams the betas were counted over, and TeamsWithBetaFeatures how many of them switched beta
	// features on (organizations.beta_features_enabled). Both null when the teams could not be read.
	Teams                 *int `json:"teams"`
	TeamsWithBetaFeatures *int `json:"teams_with_beta_features"`
	// Unlisted is how many flags are in Unlisted; null before the rules load, when no flag can be read.
	Unlisted *int `json:"unlisted"`
}

// SwitchesView is the page's answer.
type SwitchesView struct {
	Now time.Time `json:"now"`
	// RulesLoaded is false until the view's copy of the rules has loaded from Unleash once; every switch and every beta
	// then reads unknown.
	RulesLoaded bool         `json:"rules_loaded"`
	Counts      SwitchCounts `json:"counts"`
	// Switches is every kill switch, in the registry's order (the gauge's).
	Switches []SwitchView `json:"switches"`
	// Betas is every beta in Pulse's list, in the list's order.
	Betas []BetaView `json:"betas"`
	// Unlisted is every flag, by name, that Unleash gives a strategy constrained on BetaFeaturesField and the list does
	// not name. Empty before the rules load.
	Unlisted []UnlistedView `json:"unlisted"`
}

// ReadSwitches reads every kill switch and every beta of list (the handler passes Betas()) through a at now. A switch is
// read as the code that it guards reads it: Disabled with the switch's own fail mode. Before the rules have loaded that
// call answers the fail mode, which says what the code does and nothing about Unleash, so every switch is then unknown
// instead, and so is every beta. a may be nil (nothing to read: unknown too). teams is what the betas are counted over;
// nil when it could not be read.
func ReadSwitches(a AdminView, list []Beta, teams *Teams, now time.Time) SwitchesView {
	loaded := a != nil && a.Ready()
	v := SwitchesView{Now: now.UTC(), RulesLoaded: loaded, Switches: make([]SwitchView, 0, len(killSwitches))}
	for _, k := range killSwitches {
		s := SwitchView{Flag: k.Flag, State: SwitchUnknown, FailsClosed: k.FailClosed, Stops: k.Stops}
		if loaded {
			if a.Disabled(k.Flag, k.FailClosed) {
				s.State = SwitchEngaged
			} else {
				s.State = SwitchReleased
			}
		}
		switch s.State {
		case SwitchEngaged:
			v.Counts.Engaged++
		case SwitchReleased:
			v.Counts.Released++
		default:
			v.Counts.Unknown++
		}
		v.Switches = append(v.Switches, s)
	}
	v.Counts.Switches = len(v.Switches)
	readBetas(&v, a, loaded, list, teams)
	return v
}
