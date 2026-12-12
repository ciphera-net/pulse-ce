package database

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ciphera/pulse-backend/internal/pagedecay"
)

// * The decay detector's ONLY read path. internal/pagedecay deliberately knows
// * nothing about storage — it takes a History interface so its whole suite
// * runs with no Docker — and this file is the one implementation of it.
// *
// * 🔑 IT READS page_daily AND NOTHING ELSE. That is the rule the whole phase
// * exists to establish: a page's peak read from raw `events` silently means
// * "peak within whatever retention has not yet destroyed", because events are
// * purged per-site on data_retention_months AND by whole-month partition drop.
// * The rollup is the only place where "what this page used to do" has a stable
// * meaning, so the detector may not reach outside it — not even for the site's
// * own day coverage, which SiteDays derives from page_daily itself.
// *
// * page_daily is a ClickHouse table only (pulse.page_daily) since the Postgres
// * table was retired (an internal note).
// *
// * ⚠️ The dependency points THIS way on purpose: database imports pagedecay for
// * its types; pagedecay imports nothing at all.

// ─── one site's whole window, read once (PUL-17 Phase 2: CH_READ_PAGE_DECAY) ─────────────────
//
// The watcher used to ask per path: the candidate list once, then for each of up to 500
// candidates pagedecay.Evaluate called SiteDays twice and PathSeries twice — up to 2,001
// statements per site per hourly pass. LoadPageDecaySite reads the window ONCE — the candidates,
// the site's measured days and every candidate's series — in three ClickHouse statements over
// pulse.page_daily (PageDailyCHDecay*SQL), and the pass judges from memory
// (PageDecaySite.History). Evaluate asks only for sub-ranges of [From, To] and only for
// candidates, which the snapshot answers exactly as per-call reads would (the in-memory filter is
// unit-tested against the per-call semantics). One snapshot per site is also one consistent view.

// PageDecaySite is one site's page_daily window as the decay watcher reads it.
type PageDecaySite struct {
	From, To pagedecay.Day
	// Candidates are ListDecayCandidatePaths' answer: paths with a row in [From, To], most
	// pageviews first, ties in byte order, at most the limit asked.
	Candidates []string
	// SiteDays are SiteDays(From, To): the days holding any row, oldest first.
	SiteDays []pagedecay.Day
	// Series maps each candidate to PathSeries(candidate, From, To): its rows, oldest first.
	// 🔴 Absent days stay absent — a zero is pagedecay's decision (fill, against SiteDays).
	Series map[string][]pagedecay.DayCount
}

// normalize makes an empty snapshot's collections non-nil, so the two engines' answers compare
// equal (and shadow-compare equal) whether or not a driver returned a nil slice for "nothing".
func (s *PageDecaySite) normalize() *PageDecaySite {
	if s.Candidates == nil {
		s.Candidates = []string{}
	}
	if s.SiteDays == nil {
		s.SiteDays = []pagedecay.Day{}
	}
	if s.Series == nil {
		s.Series = map[string][]pagedecay.DayCount{}
	}
	for p, ser := range s.Series {
		if ser == nil {
			s.Series[p] = []pagedecay.DayCount{}
		}
	}
	return s
}

// PageDecayCHArm reads one site's PageDecaySite from ClickHouse (PageDailyCHDecay*SQL). Installed
// at boot (SetPageDecayCHArm).
type PageDecayCHArm func(ctx context.Context, siteID string, from, to pagedecay.Day, limit int) (*PageDecaySite, error)

var (
	pageDecayCHArmMu sync.RWMutex
	pageDecayCHArm   PageDecayCHArm
)

// SetPageDecayCHArm installs the watcher's ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetPageDecayCHArm(a PageDecayCHArm) {
	pageDecayCHArmMu.Lock()
	pageDecayCHArm = a
	pageDecayCHArmMu.Unlock()
}

func currentPageDecayCHArm() PageDecayCHArm {
	pageDecayCHArmMu.RLock()
	defer pageDecayCHArmMu.RUnlock()
	return pageDecayCHArm
}

var errPageDecayCHUnconfigured = errors.New("page_decay: no ClickHouse arm installed")

// LoadPageDecaySite reads one site's decay window [from, to]: ClickHouse's pulse.page_daily, with
// ctx tagged CHPageDecaySurface and CH_READ_PAGE_DECAY on. There is no Postgres page_daily, so the
// router's Postgres leaf is an error (ErrPageDailyNotOnPostgres), never an empty window (which the
// watcher would judge as a site with no history). Every window is eligible (the rollup is native
// traffic only), so nothing is counted ineligible.
func (c *Client) LoadPageDecaySite(ctx context.Context, siteID string, from, to pagedecay.Day, limit int) (*PageDecaySite, error) {
	return routeRead(ctx,
		func(context.Context) (*PageDecaySite, error) { return nil, ErrPageDailyNotOnPostgres },
		func(ctx context.Context) (*PageDecaySite, error) {
			arm := currentPageDecayCHArm()
			if arm == nil {
				return nil, errPageDecayCHUnconfigured
			}
			s, err := arm(ctx, siteID, from, to, limit)
			if err != nil {
				return nil, err
			}
			s.From, s.To = from, to
			return s.normalize(), nil
		})
}

// History answers pagedecay.History from the snapshot: a range inside [From, To] for a candidate
// (or for the site's days) is filtered from memory; anything else — a path that is not a
// candidate, or a range reaching outside the window — is asked of fallback, or refused when
// fallback is nil, so the snapshot can never answer a question it did not read. The watcher only
// asks the first kind and passes nil.
func (s *PageDecaySite) History(fallback pagedecay.History) pagedecay.History {
	return pageDecaySiteHistory{s: s, fallback: fallback}
}

type pageDecaySiteHistory struct {
	s        *PageDecaySite
	fallback pagedecay.History
}

func (h pageDecaySiteHistory) covers(from, to pagedecay.Day) bool {
	return from >= h.s.From && to <= h.s.To
}

func (h pageDecaySiteHistory) PathSeries(siteID, path string, from, to pagedecay.Day) ([]pagedecay.DayCount, error) {
	ser, isCandidate := h.s.Series[path]
	if !isCandidate || !h.covers(from, to) {
		if h.fallback == nil {
			return nil, fmt.Errorf("pagedecay: %s [%s..%s] is outside the loaded window [%s..%s]", path, from, to, h.s.From, h.s.To)
		}
		return h.fallback.PathSeries(siteID, path, from, to)
	}
	var out []pagedecay.DayCount
	for _, d := range ser {
		if d.Day >= from && d.Day <= to {
			out = append(out, d)
		}
	}
	return out, nil
}

func (h pageDecaySiteHistory) SiteDays(siteID string, from, to pagedecay.Day) ([]pagedecay.Day, error) {
	if !h.covers(from, to) {
		if h.fallback == nil {
			return nil, fmt.Errorf("pagedecay: site days [%s..%s] are outside the loaded window [%s..%s]", from, to, h.s.From, h.s.To)
		}
		return h.fallback.SiteDays(siteID, from, to)
	}
	var out []pagedecay.Day
	for _, d := range h.s.SiteDays {
		if d >= from && d <= to {
			out = append(out, d)
		}
	}
	return out, nil
}
