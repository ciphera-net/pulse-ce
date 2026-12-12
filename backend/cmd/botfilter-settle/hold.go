package main

// -hold: the bot filter's manual hold. It holds the named visits of one site that no rule filters, under
// botfilter.ManualVerdictID(): no rule computes that id, so the end-of-visit loop never writes or releases the hold,
// and it stays until an operator gives the visit back on the Warden page (Cerberus page, "Count again"). It replaces
// cmd/cerberus-convict-sessions-ch, the previous filter's manual conviction (design
// an internal note §7, step 3).
//
// Read-only unless -apply. Each held visit is recorded first in botfilter_manual_holds (who, why; the first record
// stands), then held, with its days marked for the rebuild, so a run that fails halfway can simply be run again.
//
//	# dry run: which of the named visits it would hold
//	/app/botfilter-settle -hold -site <uuid> -operator <warden operator id> -note 'why' -sessions-file - < sessions.txt
//
//	# hold
//	/app/botfilter-settle -hold -site <uuid> -operator <warden operator id> -note 'why' -sessions-file - -apply < sessions.txt
//
// The list holds one session id per line; blank lines and lines starting with # are skipped, and a duplicate or a
// line with a space in it refuses the whole list (it is a pasting mistake, not a session). It reads the site's events
// over the last -window-days (default 7): more than 7 days is refused 13:00–20:30 UTC, the ingest peak.
//
// Exit codes: 0 = held, or nothing to do. 2 = a dry run with visits to hold, or refused. 1 = failed.

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
)

const (
	maxHoldSessions   = 500
	maxSessionIDLen   = 128
	maxNoteLen        = 500
	defaultHoldWindow = 7
	maxHoldWindow     = 30
	peakWindow        = 7
)

type holdOptions struct {
	hold                       *bool
	site, operator, note, list *string
	window                     *int
}

func holdFlags() holdOptions {
	return holdOptions{
		hold:     flag.Bool("hold", false, "place a manual hold on the named visits of one site instead of running a pass"),
		site:     flag.String("site", "", "-hold: the site id (uuid)"),
		operator: flag.String("operator", "", "-hold: your Warden operator id (uuid), recorded with the hold"),
		note:     flag.String("note", "", "-hold: why, recorded with the hold (1 to 500 characters)"),
		list:     flag.String("sessions-file", "", "-hold: file of session ids, one per line; '-' reads stdin"),
		window:   flag.Int("window-days", defaultHoldWindow, "-hold: how far back to look for the named visits, in days"),
	}
}

// loadSessions reads the list: one session id per line, blank lines and # comments skipped. A duplicate, a line
// with a space in it, an id over 128 characters or more than 500 ids refuse the whole list.
func loadSessions(r io.Reader) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case strings.ContainsAny(line, " \t"):
			return nil, fmt.Errorf("line %d holds a space: one session id per line", n)
		case len(line) > maxSessionIDLen:
			return nil, fmt.Errorf("line %d is longer than %d characters", n, maxSessionIDLen)
		case seen[line]:
			return nil, fmt.Errorf("line %d repeats a session id", n)
		}
		seen[line] = true
		out = append(out, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("the list names no session")
	}
	if len(out) > maxHoldSessions {
		return nil, fmt.Errorf("the list names %d sessions; at most %d", len(out), maxHoldSessions)
	}
	return out, nil
}

// validateHold checks the arguments before anything is opened.
func validateHold(site, operator, note string, window int, now time.Time) error {
	if _, err := uuid.Parse(site); err != nil {
		return errors.New("-site must be a site id (uuid)")
	}
	if _, err := uuid.Parse(operator); err != nil {
		return errors.New("-operator must be your Warden operator id (uuid)")
	}
	if n := len(strings.TrimSpace(note)); n == 0 || n > maxNoteLen {
		return fmt.Errorf("-note is required, at most %d characters", maxNoteLen)
	}
	if window < 1 || window > maxHoldWindow {
		return fmt.Errorf("-window-days must be between 1 and %d", maxHoldWindow)
	}
	if window > peakWindow && inPeak(now) {
		return fmt.Errorf("more than %d days of a site's events is not read 13:00-20:30 UTC (the ingest peak)", peakWindow)
	}
	return nil
}

func inPeak(now time.Time) bool {
	m := now.UTC().Hour()*60 + now.UTC().Minute()
	return m >= 13*60 && m < 20*60+30
}

func runHold(o holdOptions, apply bool, stdin io.Reader, stdout, stderr io.Writer, now time.Time) int {
	if *o.list == "" {
		fmt.Fprintln(stderr, "-sessions-file is required ('-' reads stdin)")
		return 2
	}
	if err := validateHold(*o.site, *o.operator, *o.note, *o.window, now); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	in := stdin
	if *o.list != "-" {
		f, err := os.Open(*o.list)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		defer f.Close()
		in = f
	}
	named, err := loadSessions(in)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	ch, db, code := open()
	if ch == nil {
		return code
	}
	defer ch.Close()
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	site := *o.site
	cdb := botfiltersettle.NewConsoleDB(db.GetDB)
	if s, err := cdb.Site(ctx, site); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	} else if s == nil {
		fmt.Fprintln(stderr, "no site with that id (or it is deleted)")
		return 2
	}
	settler := botfiltersettle.New(ch, nil, nil)
	found, missing, err := settler.PlanManual(ctx, site, named, now.AddDate(0, 0, -*o.window), now.Add(time.Minute))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	toHold := 0
	for _, t := range found {
		state := "would hold"
		switch {
		case t.HeldBy == botfiltersettle.HeldByHand:
			state = "already held by hand"
		case t.HeldBy == botfiltersettle.HeldByPrevious:
			state = "already held by the previous filter"
		case t.HeldBy != botfiltersettle.HeldByNobody:
			state = "already held by " + t.HeldBy
		default:
			toHold++
		}
		fmt.Fprintf(stdout, "%s  %s .. %s  %d events  %s\n", t.SessionID, t.First.Format(time.RFC3339), t.Last.Format(time.RFC3339), t.Events, state)
	}
	for _, m := range missing {
		fmt.Fprintf(stdout, "%s  no stored event in the last %d days: left alone\n", m, *o.window)
	}
	if toHold == 0 {
		fmt.Fprintf(stdout, "nothing to hold (%d named, %d found)\n", len(named), len(found))
		return 0
	}
	if !apply {
		fmt.Fprintf(stdout, "would hold %d visits; pass -apply to hold them\n", toHold)
		return 2
	}
	for _, t := range found {
		if t.HeldBy != botfiltersettle.HeldByNobody {
			continue
		}
		if _, err := cdb.RecordManualHold(ctx, site, t.SessionID, *o.operator, strings.TrimSpace(*o.note)); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	n, err := settler.WriteManual(ctx, site, found)
	if err != nil {
		fmt.Fprintf(stderr, "recorded, not held yet (running it again is safe): %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "held %d visits by hand; the day-state builder rebuilds their days\n", n)
	return 0
}
