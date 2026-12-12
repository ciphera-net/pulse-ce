// Package botfiltersettle applies the bot filter's end-of-visit rules (internal/botfilter) to stored
// visits and hides the filtered ones by writing a hold to pulse.conviction_holds, which every
// analytics read, the per-day state and billing already leave out.
//
// It is one loop. Every pass reads the visits of today and yesterday (UTC), judges the ones that have
// been quiet for 30 minutes, and writes only the difference with what is already held:
//
//   - the rules that read one visit's own facts do not wait for it to be over: a visit they filter is held
//     once quiet for 5 minutes (botfilter.CheckEarly, EarlyQuiet), and that hold is given back on the first
//     pass that no longer finds the visit filtered (it showed input, scrolled or sent an event);
//   - a filtered visit that is not held gets a hold whose verdict id names the rule
//     (botfilter.Rule.VerdictID), so the rule can be read back without a column for it;
//   - a visit this loop held that the rules no longer filter (it came back and scrolled) is released
//     with a tombstone;
//   - a hold written by the previous system (any other verdict id) is never touched;
//   - a visit an operator released (botfilter_releases) is never held, and a bot filter hold on it is
//     released on every pass, settled or not. The release is enforced here, level-triggered, so a pass
//     that raced the release cannot leave its hold behind.
//
// Each pass recomputes from stored events, so a crash, a duplicate pass or two replicas running at
// once change nothing. The same code re-judges history once (cmd/botfilter-settle -days 30).
package botfiltersettle

import (
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
)

// VisitRow is one stored visit: its keys, its first and last event, and the facts the rules read.
type VisitRow struct {
	SiteID, SessionID string
	First, Last       time.Time
	Visit             botfilter.Visit
	// Released is set when an operator gave the visit back (botfilter_releases): it counts, whatever
	// the rules say.
	Released bool
	// HasCity is set when an event of the visit has a city. Visit.NoCity is its negation on a site that keeps
	// cities, set once the site's setting is read.
	HasCity bool
}

// Hold is a live row of pulse.conviction_holds.
type Hold struct {
	SiteID, SessionID, VerdictID string
}

// Write is one change to pulse.conviction_holds: a hold under Rule's verdict id, or under Verdict when it is set (an
// operator's manual hold, botfilter.ManualVerdictID). Rule None with no Verdict is a release (a tombstone).
type Write struct {
	SiteID, SessionID string
	Rule              botfilter.Rule
	Verdict           string
	First, Last       time.Time
}

// Stats counts what one pass judged and changed.
type Stats struct {
	Visits   int                    // visits judged (quiet long enough)
	Waiting  int                    // visits not judged yet (an event within the quiet period)
	Filtered map[botfilter.Rule]int // judged visits the rules filter, by rule, whether or not already held
	Added    int                    // holds written (Early included)
	Early    int                    // of them, visits still in progress held by botfilter.CheckEarly
	Released int                    // holds released
	Exempt   int                    // judged visits an operator released, left counted
}

type key struct{ site, session string }

// Plan decides one pass's writes. A visit whose last event is at or after settledBefore is not judged
// yet, with one exception: botfilter.CheckEarly (the rules that read one visit's own facts) holds a visit
// still in progress once its last event is before earlyBefore, and a hold under one of those rules is given
// back on the first pass that no longer finds the visit filtered, settled or not. repeated_fingerprint is
// computed per site and UTC day over the judged visits only: a visit still in progress can still show
// life. A judged visit held under one of the early rules is rewritten under the rule the whole visit
// matches first, when that is another (one row per session: the newer write replaces the older).
func Plan(visits []VisitRow, holds []Hold, settledBefore, earlyBefore time.Time) ([]Write, Stats) {
	st := Stats{Filtered: map[botfilter.Rule]int{}}
	held := make(map[key]string, len(holds))
	for _, h := range holds {
		held[key{h.SiteID, h.SessionID}] = h.VerdictID
	}

	type dayKey struct{ site, day string }
	days := map[dayKey][]int{}
	var giveBack, early []Write
	for i, v := range visits {
		// * A released visit loses any bot filter hold at once, settled or not: a pass that judged it
		// * before the release was recorded may have written its hold after the release's tombstone.
		if v.Released {
			if verdict, isHeld := held[key{v.SiteID, v.SessionID}]; isHeld && botfilter.RuleForVerdictID(verdict) != botfilter.None {
				giveBack = append(giveBack, Write{SiteID: v.SiteID, SessionID: v.SessionID, Rule: botfilter.None, First: v.First, Last: v.Last})
				st.Released++
			}
		}
		if !v.Last.Before(settledBefore) {
			st.Waiting++
			if !v.Released {
				// * The rules that do not wait for the visit to be over (botfilter.CheckEarly): held once quiet since
				// * earlyBefore, given back as soon as the visit no longer matches any of them (a click, a key, a touch,
				// * a scroll or an event came), so a person they held counts again on the next pass, not after another
				// * wait. A hold under one of them that a settled pass wrote is given back the same way when the visitor
				// * returns and shows life. Holds under any other verdict (repeated_fingerprint, the previous system's,
				// * the manual one) wait for the visit to settle.
				verdict, isHeld := held[key{v.SiteID, v.SessionID}]
				now := botfilter.CheckEarly(v.Visit)
				switch {
				case now != botfilter.None && !isHeld && v.Last.Before(earlyBefore):
					early = append(early, Write{SiteID: v.SiteID, SessionID: v.SessionID, Rule: now, First: v.First, Last: v.Last})
					st.Added++
					st.Early++
				case now == botfilter.None && isHeld && botfilter.RuleForVerdictID(verdict).Early():
					early = append(early, Write{SiteID: v.SiteID, SessionID: v.SessionID, Rule: botfilter.None, First: v.First, Last: v.Last})
					st.Released++
				}
			}
			continue
		}
		k := dayKey{v.SiteID, v.First.UTC().Format("2006-01-02")}
		days[k] = append(days[k], i)
	}

	// * Deterministic order, so a dry run and the pass that follows it write in the same order.
	order := make([]dayKey, 0, len(days))
	for k := range days {
		order = append(order, k)
	}
	sort.Slice(order, func(a, b int) bool {
		if order[a].site != order[b].site {
			return order[a].site < order[b].site
		}
		return order[a].day < order[b].day
	})

	var writes []Write
	for _, dk := range order {
		idx := days[dk]
		vs := make([]botfilter.Visit, len(idx))
		for j, i := range idx {
			vs[j] = visits[i].Visit
		}
		dayRules := botfilter.CheckDay(vs)
		for j, i := range idx {
			v := visits[i]
			st.Visits++
			if v.Released {
				// * Still part of the day above, so giving one visit back never changes the verdict on
				// * the others that share its fingerprint; its own hold was handled before the wait.
				st.Exempt++
				continue
			}
			rule := botfilter.CheckStoredVisit(v.Visit, dayRules[j])
			if rule != botfilter.None {
				st.Filtered[rule]++
			}
			verdict, isHeld := held[key{v.SiteID, v.SessionID}]
			ours := botfilter.RuleForVerdictID(verdict)
			switch {
			case rule != botfilter.None && !isHeld:
				writes = append(writes, Write{SiteID: v.SiteID, SessionID: v.SessionID, Rule: rule, First: v.First, Last: v.Last})
				st.Added++
			case rule != botfilter.None && isHeld && ours.Early() && rule != ours:
				// * Held early (CheckEarly) while the whole visit matches another rule first (repeated_fingerprint, the
				// * stored network class, or another early rule once the visit grew): stored with that rule, as a hold
				// * written now would be. Only the early rules' holds are rewritten, so a day rule's group that grows and
				// * shrinks rewrites nothing.
				writes = append(writes, Write{SiteID: v.SiteID, SessionID: v.SessionID, Rule: rule, First: v.First, Last: v.Last})
				st.Added++
			case rule == botfilter.None && isHeld && ours != botfilter.None:
				writes = append(writes, Write{SiteID: v.SiteID, SessionID: v.SessionID, Rule: botfilter.None, First: v.First, Last: v.Last})
				st.Released++
			}
		}
	}
	bySession := func(ws []Write) {
		sort.Slice(ws, func(a, b int) bool {
			if ws[a].SiteID != ws[b].SiteID {
				return ws[a].SiteID < ws[b].SiteID
			}
			return ws[a].SessionID < ws[b].SessionID
		})
	}
	bySession(early)
	bySession(giveBack)
	return append(append(writes, early...), giveBack...), st
}
