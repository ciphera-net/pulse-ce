package main

import (
	"encoding/csv"
	"fmt"
	"os"
	"sort"
	"strconv"

	"github.com/ciphera/pulse-backend/internal/pagedecay"
)

// fileHistory runs the backtest against an EXPORT of page_daily rather than a
// live connection, for three reasons:
//
//  1. Read-only BY CONSTRUCTION. A CSV cannot be written to, so nobody has to
//     take "there is no -apply flag" on trust.
//  2. Reproducible and archivable. The export goes in an internal note beside the
//     number it produced, so the gate's evidence can be re-run and argued with
//     months later.
//  3. It exercises the same internal/pagedecay code either way. The model is
//     where the predecessor's defect lived; the query is not.
//
// Format: six CSV columns — site id, domain, timezone (empty for UTC), date (YYYY-MM-DD), path,
// pageviews — ordered by domain, date, path. page_daily is a ClickHouse table only since the
// Postgres table was retired, so the rows come from
//
//	SELECT toString(site_id), toString(date), path, pageviews
//	  FROM pulse.page_daily FINAL WHERE deleted = 0
//	 SETTINGS do_not_merge_across_partitions_select_final = 1
//
// with each site's domain and timezone (empty string for UTC) joined in from Postgres `sites`.
type fileHistory struct {
	// site -> path -> day -> pageviews
	rows map[string]map[string]map[pagedecay.Day]float64
	// site -> sorted days on which the site has ANY row
	siteDays map[string][]pagedecay.Day
}

type fileSite struct {
	ID       string
	Domain   string
	Timezone string
	First    string
	Last     string
	Paths    []string
}

func loadFileHistory(path string) (*fileHistory, []fileSite, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	recs, err := r.ReadAll()
	if err != nil {
		return nil, nil, err
	}
	if len(recs) == 0 {
		return nil, nil, fmt.Errorf("%s is empty", path)
	}
	// 🔴 The header check is deliberately strict, and it is what refuses a file
	// that had `SET statement_timeout` echoed onto line 1 by psql — the trap
	// recorded in the 15-09 backtest's README.
	want := []string{"site_id", "domain", "timezone", "day", "path", "pageviews"}
	head := recs[0]
	if len(head) != len(want) {
		return nil, nil, fmt.Errorf("%s: header has %d columns, want %d (%v)", path, len(head), len(want), want)
	}
	for i := range want {
		if head[i] != want[i] {
			return nil, nil, fmt.Errorf("%s: column %d is %q, want %q — is line 1 a psql SET echo?", path, i+1, head[i], want[i])
		}
	}

	h := &fileHistory{
		rows:     map[string]map[string]map[pagedecay.Day]float64{},
		siteDays: map[string][]pagedecay.Day{},
	}
	meta := map[string]*fileSite{}
	seenDay := map[string]map[pagedecay.Day]bool{}
	seenPath := map[string]map[string]bool{}

	for i, rec := range recs[1:] {
		id, domain, tz, day, p, pvs := rec[0], rec[1], rec[2], pagedecay.Day(rec[3]), rec[4], rec[5]
		pv, err := strconv.ParseFloat(pvs, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("%s line %d: pageviews %q: %w", path, i+2, pvs, err)
		}
		if h.rows[id] == nil {
			h.rows[id] = map[string]map[pagedecay.Day]float64{}
			seenDay[id] = map[pagedecay.Day]bool{}
			seenPath[id] = map[string]bool{}
			meta[id] = &fileSite{ID: id, Domain: domain, Timezone: tz, First: string(day), Last: string(day)}
		}
		if h.rows[id][p] == nil {
			h.rows[id][p] = map[pagedecay.Day]float64{}
		}
		h.rows[id][p][day] = pv
		if !seenDay[id][day] {
			seenDay[id][day] = true
			h.siteDays[id] = append(h.siteDays[id], day)
		}
		if !seenPath[id][p] {
			seenPath[id][p] = true
			meta[id].Paths = append(meta[id].Paths, p)
		}
		if string(day) < meta[id].First {
			meta[id].First = string(day)
		}
		if string(day) > meta[id].Last {
			meta[id].Last = string(day)
		}
	}

	var sites []fileSite
	for id, m := range meta {
		sort.Slice(h.siteDays[id], func(a, b int) bool { return h.siteDays[id][a] < h.siteDays[id][b] })
		sort.Strings(m.Paths)
		sites = append(sites, *m)
	}
	sort.Slice(sites, func(a, b int) bool { return sites[a].Domain < sites[b].Domain })
	return h, sites, nil
}

func (h *fileHistory) PathSeries(siteID, path string, from, to pagedecay.Day) ([]pagedecay.DayCount, error) {
	var out []pagedecay.DayCount
	for _, d := range h.siteDays[siteID] {
		if d < from || d > to {
			continue
		}
		if v, ok := h.rows[siteID][path][d]; ok {
			out = append(out, pagedecay.DayCount{Day: d, Pageviews: v})
		}
	}
	return out, nil
}

func (h *fileHistory) SiteDays(siteID string, from, to pagedecay.Day) ([]pagedecay.Day, error) {
	var out []pagedecay.Day
	for _, d := range h.siteDays[siteID] {
		if d >= from && d <= to {
			out = append(out, d)
		}
	}
	return out, nil
}
