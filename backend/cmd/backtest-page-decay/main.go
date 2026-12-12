// Command backtest-page-decay runs internal/pagedecay over stored page_daily
// history and reports what it WOULD have fired.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 THIS TOOL IS A GATE, NOT A DIAGNOSTIC. THE DETECTOR IS NOT ENABLED UNTIL
//
//	ITS NUMBER — AND ITS COVERAGE — ARE WRITTEN INTO THE DESIGN DOCUMENT.
//
// ══════════════════════════════════════════════════════════════════════════
// On 15-09-2026 it was decided to build BOTH the table and the detector,
// against the design's own recommendation to defer the detector, and recorded
// what that obliges: a shadow flag, absent by default, and §5.2's number in the
// document before anything is switched on, WITH ITS COVERAGE BESIDE IT.
//
// 🔑 THE COVERAGE IS NOT A FOOTNOTE. Phase 3's first backtest read
// "0 WOULD HAVE FIRED" while judging ZERO of 1,125 site-days — a measurement of
// nothing that reads exactly like a measurement of safety. So this tool prints
// judged and unwatched counts, broken down by reason, ABOVE the headline, and
// refuses to print a headline without them.
//
// ⚠️ It also counts, separately, how many firings have a peak window reaching
// before the 04-09-2026 PAGEVIEW BOUNDARY — the day the tracker stopped counting
// hidden loads and query-string rewrites as pageviews. That is a confound, not a
// gate (see pagedecay.PageviewBoundary for the arithmetic), and a number
// produced across it has to say so.
//
// It is READ-ONLY, always. There is no -apply, no flag that writes, and no code
// path here that produces a notification.
//
//	# every site, every path, from an export
//	./backtest-page-decay -file page-daily-export.csv
//
//	# one site, verbose: every firing path with its series
//	./backtest-page-decay -file export.csv -site <uuid> -v
//
//	# machine-readable, for pasting a table into the design doc
//	./backtest-page-decay -file export.csv -json
//
// Exit codes: 0 = ran. 1 = failed. It NEVER exits non-zero for finding firings —
// the whole point is to look at them, and a tool that fails the build when it
// finds one gets silenced on its first run.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/pagedecay"
)

const dayLayout = "2006-01-02"

// fired is one would-have-been alert with enough of its working to be judged by
// hand. The samples are carried because the acceptance rule is that firings are
// INSPECTED INDIVIDUALLY, right or wrong — impossible from a count.
type fired struct {
	Site       string    `json:"site"`
	Domain     string    `json:"domain"`
	Path       string    `json:"path"`
	Day        string    `json:"day"`
	Recent     float64   `json:"recent"`
	Baseline   float64   `json:"baseline"`
	Ratio      float64   `json:"ratio"`
	BaseFrom   string    `json:"baseline_from"`
	BaseTo     string    `json:"baseline_to"`
	BaseDays   int       `json:"baseline_site_days"`
	RecentDays int       `json:"recent_site_days"`
	CrossesPVB bool      `json:"crosses_pageview_boundary"`
	RecentSers []float64 `json:"recent_series"`
}

type siteReport struct {
	Site      string         `json:"site"`
	Domain    string         `json:"domain"`
	Timezone  string         `json:"timezone"`
	First     string         `json:"first_day"`
	Last      string         `json:"last_day"`
	Paths     int            `json:"paths"`
	Judged    int            `json:"paths_judged"`
	Unwatched map[string]int `json:"paths_unwatched_by_reason"`
	Fired     int            `json:"fired"`
}

type report struct {
	RanAt      string         `json:"ran_at"`
	Subject    string         `json:"subject_day"`
	Sites      []siteReport   `json:"sites"`
	TotalPaths int            `json:"paths_total"`
	Judged     int            `json:"paths_judged"`
	Unwatched  map[string]int `json:"paths_unwatched_by_reason"`
	Fired      int            `json:"fired_total"`
	CrossesPVB int            `json:"fired_crossing_pageview_boundary"`
	Firings    []fired        `json:"firings"`
}

func main() {
	var (
		file     = flag.String("file", "", "backtest an EXPORT of page_daily (required; see filehistory.go)")
		siteFlag = flag.String("site", "", "one site id (default: every site)")
		day      = flag.String("to", "", "the subject day, YYYY-MM-DD — the last CLOSED day of the recent window (default: yesterday UTC)")
		asJSON   = flag.Bool("json", false, "emit the whole report as JSON")
		verbose  = flag.Bool("v", false, "print every firing, not only the top 20")
		topN     = flag.Int("top", 20, "how many firings to print in full")
	)
	flag.Parse()

	if *file == "" {
		fail("-file is required. This tool reads an export, never a live database — read-only by construction.")
	}
	hist, sites, err := loadFileHistory(*file)
	if err != nil {
		fail("%v", err)
	}
	subject := *day
	if subject == "" {
		subject = time.Now().UTC().AddDate(0, 0, -1).Format(dayLayout)
	}
	// `now` is the day AFTER the subject, at noon, so every site's subject day
	// has closed on its own clock regardless of offset. Stated rather than left
	// to chance: passing time.Now() would make the run's result depend on the
	// hour it was run at, for sites east of UTC.
	subjT, err := time.Parse(dayLayout, subject)
	if err != nil {
		fail("-to %q is not YYYY-MM-DD", subject)
	}
	now := subjT.AddDate(0, 0, 2)

	rep := report{
		RanAt:     time.Now().UTC().Format(time.RFC3339),
		Subject:   subject,
		Unwatched: map[string]int{},
	}

	for _, s := range sites {
		if *siteFlag != "" && s.ID != *siteFlag {
			continue
		}
		sr := siteReport{Site: s.ID, Domain: s.Domain, Timezone: s.Timezone,
			First: s.First, Last: s.Last, Paths: len(s.Paths), Unwatched: map[string]int{}}

		for _, p := range s.Paths {
			v, err := pagedecay.Evaluate(hist, pagedecay.Site{ID: s.ID, Timezone: s.Timezone}, p, pagedecay.Day(subject), now)
			if err != nil {
				fail("site %s path %s: %v", s.Domain, p, err)
			}
			if v.State != pagedecay.Watched {
				sr.Unwatched[v.Reason]++
				rep.Unwatched[v.Reason]++
				continue
			}
			sr.Judged++
			rep.Judged++
			if !v.Fires() {
				continue
			}
			sr.Fired++
			rep.Fired++
			crosses := v.Crosses(pagedecay.PageviewBoundary)
			if crosses {
				rep.CrossesPVB++
			}
			series, _ := hist.PathSeries(s.ID, p, pagedecay.Day(addDays(subject, -13)), pagedecay.Day(subject))
			vals := make([]float64, 0, len(series))
			for _, d := range series {
				vals = append(vals, d.Pageviews)
			}
			ratio := 0.0
			if v.Baseline > 0 {
				ratio = v.Recent / v.Baseline
			}
			rep.Firings = append(rep.Firings, fired{
				Site: s.ID, Domain: s.Domain, Path: p, Day: subject,
				Recent: v.Recent, Baseline: v.Baseline, Ratio: ratio,
				BaseFrom: string(v.BaselineFrom), BaseTo: string(v.BaselineTo),
				BaseDays: v.BaselineDays, RecentDays: v.RecentDays,
				CrossesPVB: crosses, RecentSers: vals,
			})
		}
		rep.TotalPaths += sr.Paths
		rep.Sites = append(rep.Sites, sr)
	}

	sort.Slice(rep.Firings, func(a, b int) bool { return rep.Firings[a].Ratio < rep.Firings[b].Ratio })

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return
	}
	printReport(rep, *topN, *verbose, *file)
}

func printReport(rep report, topN int, verbose bool, file string) {
	fmt.Printf("source: %s (export-backed, read-only by construction)\n", file)
	fmt.Printf("backtest-page-decay — %s   subject day %s\n\n", rep.RanAt, rep.Subject)

	fmt.Printf("%-34s %-18s %7s %7s %9s %7s  %s\n", "SITE", "TZ", "PATHS", "JUDGED", "UNWATCHED", "FIRED", "SPAN")
	for _, s := range rep.Sites {
		un := 0
		for _, n := range s.Unwatched {
			un += n
		}
		fmt.Printf("%-34s %-18s %7d %7d %9d %7d  %s..%s\n",
			trunc(s.Domain, 34), trunc(s.Timezone, 18), s.Paths, s.Judged, un, s.Fired, s.First, s.Last)
	}

	// 🔴 COVERAGE FIRST, ALWAYS. A headline printed above its denominator is how
	// "0 would have fired" gets read as safety when it is a measurement of
	// nothing.
	unTotal := 0
	for _, n := range rep.Unwatched {
		unTotal += n
	}
	fmt.Printf("\npaths total        %d\n", rep.TotalPaths)
	fmt.Printf("paths judged       %d\n", rep.Judged)
	fmt.Printf("paths unwatched    %d\n", unTotal)
	for _, k := range sortedKeys(rep.Unwatched) {
		fmt.Printf("    %-20s %d\n", k, rep.Unwatched[k])
	}

	pct := 0.0
	if rep.Judged > 0 {
		pct = 100 * float64(rep.Fired) / float64(rep.Judged)
	}
	fmt.Printf("\nWOULD HAVE FIRED   %d", rep.Fired)
	if rep.Judged > 0 {
		fmt.Printf("   (%.3f%% of judged paths)", pct)
	} else {
		fmt.Printf("   ⚠️  OF ZERO JUDGED PATHS — this number measures nothing")
	}
	fmt.Println()
	if rep.Fired > 0 {
		fmt.Printf("    of which the baseline window reaches before the %s pageview boundary: %d\n",
			pagedecay.PageviewBoundary, rep.CrossesPVB)
		fmt.Println("    ⚠️  a confound to weigh, not a bound to trust: the only step-down measured")
		fmt.Println("       in this estate is 32%, on ONE site (pulse.ciphera.net's ?metric= rewrites).")
		fmt.Println("       At that size recent ≈ 0.68 × baseline against a threshold of 0.40, so the")
		fmt.Println("       instrument change alone cannot fire — but a heavier SPA is not excluded.")
	}

	if len(rep.Firings) == 0 {
		return
	}
	n := topN
	if verbose || n > len(rep.Firings) {
		n = len(rep.Firings)
	}
	fmt.Printf("\nfirings (deepest first) — EVERY ONE OF THESE MUST BE JUDGED BY HAND:\n")
	fmt.Printf("%-26s %-34s %8s %10s %7s %6s  %s\n", "DOMAIN", "PATH", "RECENT", "BASELINE", "RATIO", "XPVB", "RECENT SERIES")
	for _, f := range rep.Firings[:n] {
		x := ""
		if f.CrossesPVB {
			x = "yes"
		}
		fmt.Printf("%-26s %-34s %8.1f %10.1f %7.2f %6s  %v\n",
			trunc(f.Domain, 26), trunc(f.Path, 34), f.Recent, f.Baseline, f.Ratio, x, f.RecentSers)
	}
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func addDays(d string, n int) string {
	t, err := time.Parse(dayLayout, d)
	if err != nil {
		return d
	}
	return t.AddDate(0, 0, n).Format(dayLayout)
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "backtest-page-decay: "+format+"\n", args...)
	os.Exit(1)
}
