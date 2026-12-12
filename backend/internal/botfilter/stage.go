package botfilter

// A rule judges at one of two moments, or both:
//
//   - as a request arrives (CheckRequest): a request it filters is counted and never stored, so it belongs to no
//     visit and is counted as a page view;
//   - once a stored visit is over (CheckVisit, CheckDay, and CheckStoredVisit for visits stored before
//     CheckRequest ran on them): the visit is held, and counted as a visit. The rules that read one visit's
//     own facts (EarlyRules) also hold it while it is still in progress (CheckEarly).
//
// The two units are never added together. The Settings page's counts by rule ask a rule for each.

// RequestRules are the rules CheckRequest applies, in its order.
var RequestRules = []Rule{KnownBot, Automation, Datacenter, ImpossibleDevice}

// EarlyRules are the rules CheckEarly can return, in CheckVisit's order: a hold under one of them may be written
// before the visit is over, and is given back as soon as the visit no longer matches it.
var EarlyRules = []Rule{NoSignOfLife, ClockMismatch, NoInputNavigation, SquareWindowForeignClock, TallWindowNoInput}

// Early reports whether r is one of EarlyRules.
func (r Rule) Early() bool {
	for _, x := range EarlyRules {
		if r == x {
			return true
		}
	}
	return false
}

// AtArrival reports whether r judges a request as it arrives.
func (r Rule) AtArrival() bool {
	for _, x := range RequestRules {
		if r == x {
			return true
		}
	}
	return false
}

// AfterVisit reports whether r can hold a stored visit once it is over. Every rule can, except the two that read
// the user agent, which is not stored (CheckStoredVisit says so).
func (r Rule) AfterVisit() bool {
	return r.Valid() && r != KnownBot && r != Automation
}
