// Command botfilter-replay runs the bot filter's rules over stored visits and prints, per site, what
// they would filter next to what is held today. It is how a rule change is checked before it ships:
// the same functions production runs, over the last N days of real visits.
//
// It reads the TSV that visits.sql produces (one row per visit) on stdin or from -in, and writes a
// table to stdout. It connects to nothing, which keeps it runnable anywhere and keeps production
// credentials out of it:
//
//	clickhouse-client --readonly 1 --param_days=30 --queries-file visits.sql > visits.tsv
//	botfilter-replay -in visits.tsv -sites sites.tsv
//
// -sites is optional: a TSV of `site_id<TAB>domain[<TAB>collect_geo_data]`, for names and for the one-page wait's "no
// city", which counts only on a site that keeps cities ("full"). A site without the third column is taken to keep
// them, as every site did when the wait shipped.
// -sample N prints up to N visits per rule among the ones counted today that the rules would filter,
// for a person to read. Its output is visitor-level data: keep it out of docs/.
// -verdicts PATH writes every visit's rule to a TSV, so two builds of the rules can be compared visit by visit
// (what a change gives back, what it newly holds). It is visitor-level data too.
package main

import (
	"bufio"
	"encoding/csv"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
)

type row struct {
	site, sid string
	// held is "held by the previous system": a hold whose verdict is a bot filter rule's is v2's own
	// and is left out, so the table compares v2 with what it replaces even after v2 has written holds.
	held        bool
	heldVerdict string
	visit       botfilter.Visit
	day         string
	// hasCity is the export's has_city; true when the export did not carry it, so the visit is never "no city".
	hasCity bool
}

func main() {
	in := flag.String("in", "-", "visits TSV from visits.sql ('-' for stdin)")
	sitesPath := flag.String("sites", "", "optional TSV of site_id<TAB>domain, for names")
	sample := flag.Int("sample", 0, "print up to N counted-today visits per rule that would be filtered")
	minVisits := flag.Int("min", 15, "leave out sites with fewer stored visits than this from the per-site table")
	focusPath := flag.String("focus", "", "optional file of hold verdict ids, one per line (e.g. every verdict of one of the previous system's rules): prints how many of the visits they hold v2 filters, and by which rule")
	verdictsPath := flag.String("verdicts", "", "optional output: a TSV of every visit's site, session, first event, hold verdict id and the rule the rules give it (empty when it counts)")
	flag.Parse()

	r := io.Reader(os.Stdin)
	if *in != "-" {
		f, err := os.Open(*in)
		if err != nil {
			fail(err)
		}
		defer f.Close()
		r = f
	}
	rows, err := read(r)
	if err != nil {
		fail(err)
	}
	names, geo := map[string]string{}, map[string]string{}
	if *sitesPath != "" {
		names, geo, err = readSites(*sitesPath)
		if err != nil {
			fail(err)
		}
	}
	markNoCity(rows, geo)

	// * repeated_fingerprint is judged per site and UTC day, exactly as the settle loop does.
	byDay := map[string][]int{}
	for i, x := range rows {
		k := x.site + "|" + x.day
		byDay[k] = append(byDay[k], i)
	}
	verdicts := make([]botfilter.Rule, len(rows))
	for _, idx := range byDay {
		visits := make([]botfilter.Visit, len(idx))
		for j, i := range idx {
			visits[j] = rows[i].visit
		}
		day := botfilter.CheckDay(visits)
		for j, i := range idx {
			verdicts[i] = botfilter.CheckStoredVisit(rows[i].visit, day[j])
		}
	}

	if *verdictsPath != "" {
		if err := writeVerdicts(*verdictsPath, rows, verdicts); err != nil {
			fail(err)
		}
	}

	type siteStats struct {
		stored, held, filtered, both, newCatches, heldOnly int
		byRule                                             map[botfilter.Rule]int
	}
	stats := map[string]*siteStats{}
	samples := map[botfilter.Rule][]row{}
	total := &siteStats{byRule: map[botfilter.Rule]int{}}
	for i, x := range rows {
		s := stats[x.site]
		if s == nil {
			s = &siteStats{byRule: map[botfilter.Rule]int{}}
			stats[x.site] = s
		}
		v := verdicts[i]
		for _, t := range []*siteStats{s, total} {
			t.stored++
			if x.held {
				t.held++
			}
			if v != botfilter.None {
				t.filtered++
				if x.held {
					t.both++
				} else {
					t.newCatches++
					t.byRule[v]++
				}
			} else if x.held {
				t.heldOnly++
			}
		}
		if !x.held && v != botfilter.None && len(samples[v]) < *sample {
			samples[v] = append(samples[v], x)
		}
	}

	sites := make([]string, 0, len(stats))
	for k := range stats {
		sites = append(sites, k)
	}
	sort.Slice(sites, func(a, b int) bool {
		return stats[sites[a]].stored-stats[sites[a]].held > stats[sites[b]].stored-stats[sites[b]].held
	})

	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	fmt.Fprintf(w, "%-30s %8s %8s %8s %8s %8s %8s\n", "site", "counted", "removed", "share", "held", "held+v2", "after")
	fmt.Fprintf(w, "%-30s %8s %8s %8s %8s %8s %8s\n", "", "today", "by v2", "", "today", "both", "switch")
	line := func(name string, s *siteStats) {
		counted := s.stored - s.held
		share := 0.0
		if counted > 0 {
			share = 100 * float64(s.newCatches) / float64(counted)
		}
		fmt.Fprintf(w, "%-30s %8d %8d %7.1f%% %8d %8d %8d\n", trunc(name, 30), counted, s.newCatches, share, s.held, s.both, counted-s.newCatches)
	}
	for _, k := range sites {
		if stats[k].stored < *minVisits {
			continue
		}
		name := names[k]
		if name == "" {
			name = k
		}
		line(name, stats[k])
	}
	line("ALL SITES", total)
	fmt.Fprintf(w, "\ncounted today, removed by v2, per rule:\n")
	for _, rule := range botfilter.Rules {
		if n := total.byRule[rule]; n > 0 {
			fmt.Fprintf(w, "  %-22s %6d\n", rule, n)
		}
	}
	held := total.held
	if held > 0 {
		fmt.Fprintf(w, "\nheld today: %d; v2 also filters %d (%.1f%%); held only by today's system: %d\n",
			held, total.both, 100*float64(total.both)/float64(held), total.heldOnly)
	}
	if *focusPath != "" {
		ids, err := readLines(*focusPath)
		if err != nil {
			fail(err)
		}
		var n, filtered int
		byRule := map[botfilter.Rule]int{}
		for i, x := range rows {
			if !ids[x.heldVerdict] {
				continue
			}
			n++
			if v := verdicts[i]; v != botfilter.None {
				filtered++
				byRule[v]++
			}
		}
		fmt.Fprintf(w, "\nfocus (%d verdict ids): %d held visits; v2 filters %d, keeps %d\n", len(ids), n, filtered, n-filtered)
		for _, rule := range botfilter.Rules {
			if c := byRule[rule]; c > 0 {
				fmt.Fprintf(w, "  %-22s %6d\n", rule, c)
			}
		}
	}
	if *sample > 0 {
		for _, rule := range botfilter.Rules {
			for _, x := range samples[rule] {
				d := x.visit.Device
				fmt.Fprintf(w, "%-20s %s %s pv=%d ev=%d eng=%.0f scr=%d %s %s/%s %s %dx%d %s %s [%s]\n",
					rule, trunc(names[x.site], 18), x.visit.Start.Format("01-02 15:04"), x.visit.Pageviews, x.visit.Events,
					x.visit.EngagedSeconds, x.visit.MaxScroll, d.Country, d.Browser, d.OS, d.Type, d.ViewportW, d.ViewportH, d.Language, d.Timezone,
					x.visit.Channel)
			}
		}
	}
}

func read(r io.Reader) ([]row, error) {
	cr := csv.NewReader(r)
	cr.Comma = '\t'
	cr.LazyQuotes = true
	cr.FieldsPerRecord = -1
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}
	col := map[string]int{}
	for i, h := range header {
		col[h] = i
	}
	for _, need := range []string{"site", "sid", "held", "first_ts", "pvs", "other_ev", "eng_s", "max_scroll", "cc", "br", "os", "dev", "scr_res", "lang", "tz", "dc"} {
		if _, ok := col[need]; !ok {
			return nil, fmt.Errorf("input has no column %q: produce it with visits.sql", need)
		}
	}
	var out []row
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		get := func(k string) string {
			v := rec[col[k]]
			if v == `\N` {
				return ""
			}
			return v
		}
		optional := func(k string) string {
			if _, ok := col[k]; !ok {
				return ""
			}
			return get(k)
		}
		start, err := time.Parse("2006-01-02 15:04:05", trunc(get("first_ts"), 19))
		if err != nil {
			return nil, fmt.Errorf("first_ts %q: %w", get("first_ts"), err)
		}
		w, h := viewport(get("scr_res"))
		out = append(out, row{
			site: get("site"),
			sid:  get("sid"),
			held: get("held") == "1",
			day:  start.Format("2006-01-02"),
			visit: botfilter.Visit{
				Device: botfilter.Device{
					Browser: get("br"), OS: get("os"), Type: get("dev"), ViewportW: w, ViewportH: h,
					Language: get("lang"), Timezone: get("tz"), Country: get("cc"),
				},
				Start:          start.UTC(),
				Pageviews:      atoi(get("pvs")),
				Events:         atoi(get("other_ev")),
				EngagedSeconds: atof(get("eng_s")),
				MaxScroll:      atoi(get("max_scroll")),
				Datacenter:     get("dc") == "true" || get("dc") == "1",
				// * Optional (rule 8): an export made before visits.sql carried them cannot tell a
				// * visit's input, so it reads as seen and rule 8 never filters on it (an unknown is
				// * never "no input", on the silent-pages path either).
				InputSeen:     optional("input_seen") != "0",
				InputReported: optional("input_reported") == "1",
				// * Optional (the one-page wait): an export made before visits.sql carried it leaves the
				// * arrival unknown, and the one-page wait never filters on an unknown arrival.
				Channel: optional("channel"),
				// * Optional too: without it the browser counts as listing several languages.
				SeveralLanguages: optional("several_languages") != "0",
			},
			hasCity:     optional("has_city") != "0",
			heldVerdict: optional("held_verdict"),
		})
		if last := &out[len(out)-1]; last.held && botfilter.RuleForVerdictID(last.heldVerdict) != botfilter.None {
			last.held = false
		}
	}
	return out, nil
}

// writeVerdicts writes one line per visit: its site, session, first event, the verdict id of its hold today (empty
// when it counts) and the rule the rules give it (empty when they let it count). Two builds' files, diffed on site
// and session, show what a rule change gives back and what it newly holds.
func writeVerdicts(path string, rows []row, verdicts []botfilter.Rule) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	fmt.Fprintln(w, "site\tsid\tfirst_ts\theld_verdict\trule")
	for i, x := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", x.site, x.sid, x.visit.Start.Format("2006-01-02 15:04:05"), x.heldVerdict, verdicts[i])
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// markNoCity sets each visit's NoCity from the export's has_city and its site's collect_geo_data (geo): "no city"
// counts only on a site that keeps cities ("full"), and a site the sites file gives no setting for is taken to
// keep them.
func markNoCity(rows []row, geo map[string]string) {
	for i := range rows {
		setting, given := geo[rows[i].site]
		rows[i].visit.NoCity = !rows[i].hasCity && (!given || setting == "full")
	}
}

func readLines(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			out[l] = true
		}
	}
	return out, sc.Err()
}

func readSites(path string) (map[string]string, map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	names, geo := map[string]string{}, map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(sc.Text(), "\t")
		if len(parts) >= 2 {
			names[parts[0]] = parts[1]
		}
		if len(parts) >= 3 {
			geo[parts[0]] = strings.TrimSpace(parts[2])
		}
	}
	return names, geo, sc.Err()
}

func viewport(s string) (int, int) {
	w, h, ok := strings.Cut(s, "x")
	if !ok {
		return 0, 0
	}
	return atoi(w), atoi(h)
}

func atoi(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		f, ferr := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if ferr != nil {
			return 0
		}
		return int(f)
	}
	return n
}

func atof(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "botfilter-replay:", err)
	os.Exit(1)
}
