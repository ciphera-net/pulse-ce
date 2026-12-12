package botfilter

// Rule names the reason a visit was filtered. The empty Rule means the visit counts.
//
// The names are stored with every filtered visit and shown to customers, so they are part of the
// contract: a rule may be added, but a name is never reused for a different check.
type Rule string

const (
	// None means no rule filtered the visit: it counts.
	None Rule = ""

	KnownBot            Rule = "known_bot"
	Automation          Rule = "automation"
	Datacenter          Rule = "datacenter"
	ImpossibleDevice    Rule = "impossible_device"
	NoSignOfLife        Rule = "no_sign_of_life"
	ClockMismatch       Rule = "clock_mismatch"
	RepeatedFingerprint Rule = "repeated_fingerprint"
	NoInputNavigation   Rule = "no_input_navigation"
	// SquareWindowForeignClock: a nearly square browser window on a computer together with a clock zone the
	// visitor's country does not use (CheckVisit). Two weak signals, each common enough alone.
	SquareWindowForeignClock Rule = "square_window_foreign_clock"
	// TallWindowNoInput: a browser window on a computer taller than a screen shows a person, except one
	// turned on its side, and no proof of a person's input (CheckVisit).
	TallWindowNoInput Rule = "tall_window_no_input"
)

// Rules lists every rule in the order they are evaluated. The first rule that matches is the one a
// filtered visit is stored with.
var Rules = []Rule{KnownBot, Automation, Datacenter, ImpossibleDevice, RepeatedFingerprint, NoSignOfLife, ClockMismatch, NoInputNavigation, SquareWindowForeignClock, TallWindowNoInput}

// Valid reports whether r is one of the rules above (None is not a rule).
func (r Rule) Valid() bool {
	for _, x := range Rules {
		if r == x {
			return true
		}
	}
	return false
}

// First returns the first rule that is not None, in the order given. Callers pass the request-time
// result, then the day result, then the visit result, which is the evaluation order of Rules.
func First(rules ...Rule) Rule {
	for _, r := range rules {
		if r != None {
			return r
		}
	}
	return None
}
