package botfiltersettle

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/botfilter"
)

// The manual hold (cmd/botfilter-settle -hold): an operator holds named visits that no rule filters, under
// botfilter.ManualVerdictID(). No rule computes that id, so the end-of-visit loop never writes or releases such a
// hold; it stays until an operator gives the visit back on the Warden page. It replaces
// cmd/cerberus-convict-sessions-ch, the previous filter's manual conviction, before that filter is deleted (design
// an internal note §7, step 3).

// Held names who holds a session in a ManualTarget.
const (
	HeldByNobody   = ""
	HeldByHand     = "manual"
	HeldByPrevious = "previous"
)

// ManualTarget is one named session as a manual hold sees it: its stored events in the window and the hold already
// on it, if any.
type ManualTarget struct {
	SessionID   string
	First, Last time.Time
	Events      int64
	// HeldBy is HeldByNobody when the session is not held, HeldByHand or HeldByPrevious, or the name of the rule
	// that holds it.
	HeldBy string
}

// SessionSpan is one session's stored events in a window.
type SessionSpan struct {
	First, Last time.Time
	Events      int64
}

// manualTargets joins what the reads found: a named session with no stored event in the window is missing, every
// other one is a target, with the hold already on it named. Pure, so the rules of the plan are tested without
// ClickHouse.
func manualTargets(named []string, spans map[string]SessionSpan, holds map[string]string) (found []ManualTarget, missing []string) {
	for _, s := range named {
		sp, ok := spans[s]
		if !ok {
			missing = append(missing, s)
			continue
		}
		t := ManualTarget{SessionID: s, First: sp.First, Last: sp.Last, Events: sp.Events}
		if v, held := holds[s]; held {
			switch r := botfilter.RuleForVerdictID(v); {
			case r != botfilter.None:
				t.HeldBy = string(r)
			case v == botfilter.ManualVerdictID():
				t.HeldBy = HeldByHand
			default:
				t.HeldBy = HeldByPrevious
			}
		}
		found = append(found, t)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].First.Before(found[j].First) })
	return found, missing
}

// PlanManual reads the named sessions of one site: their stored events in [from, to) and the live hold on each. The
// caller bounds the window: one site's rows over it are read.
func (s *Settler) PlanManual(ctx context.Context, siteID string, sessions []string, from, to time.Time) (found []ManualTarget, missing []string, err error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	spans := map[string]SessionSpan{}
	rows, err := s.ch.Query(ctx, `
		SELECT ev.session_id, min(ev.timestamp), max(ev.timestamp), toInt64(count())
		FROM `+chevents.Source(chevents.Columns, "ev", chevents.Scope{})+`
		WHERE ev.site_id = {site:UUID} AND has({sessions:Array(String)}, ev.session_id)
		  AND ev.timestamp >= {from:DateTime64(6, 'UTC')} AND ev.timestamp < {to:DateTime64(6, 'UTC')}
		  AND ev._deleted = 0
		GROUP BY ev.session_id`,
		clickhouse.Named("site", siteID), clickhouse.Named("sessions", sessions),
		clickhouse.Named("from", from.UTC()), clickhouse.Named("to", to.UTC()))
	if err != nil {
		return nil, nil, fmt.Errorf("botfiltersettle: manual hold: read sessions: %w", err)
	}
	for rows.Next() {
		var id string
		var sp SessionSpan
		if err := rows.Scan(&id, &sp.First, &sp.Last, &sp.Events); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("botfiltersettle: manual hold: scan session: %w", err)
		}
		sp.First, sp.Last = sp.First.UTC(), sp.Last.UTC()
		spans[id] = sp
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("botfiltersettle: manual hold: read sessions: %w", err)
	}
	rows.Close()

	holds := map[string]string{}
	hrows, err := s.ch.Query(ctx, `
		SELECT session_id, toString(verdict_id) FROM pulse.conviction_holds FINAL
		WHERE site_id = {site:UUID} AND has({sessions:Array(String)}, session_id) AND _deleted = 0`,
		clickhouse.Named("site", siteID), clickhouse.Named("sessions", sessions))
	if err != nil {
		return nil, nil, fmt.Errorf("botfiltersettle: manual hold: read holds: %w", err)
	}
	defer hrows.Close()
	for hrows.Next() {
		var id, verdict string
		if err := hrows.Scan(&id, &verdict); err != nil {
			return nil, nil, fmt.Errorf("botfiltersettle: manual hold: scan hold: %w", err)
		}
		holds[id] = verdict
	}
	if err := hrows.Err(); err != nil {
		return nil, nil, fmt.Errorf("botfiltersettle: manual hold: read holds: %w", err)
	}
	found, missing = manualTargets(sessions, spans, holds)
	return found, missing, nil
}

// WriteManual holds every target that is not held yet under the manual verdict and marks its days for the rebuild,
// as the loop's own writes do. It returns how many it held. Writing again is safe: a hold already there is replaced
// by an equal one at a higher version.
func (s *Settler) WriteManual(ctx context.Context, siteID string, targets []ManualTarget) (int, error) {
	var writes []Write
	for _, t := range targets {
		if t.HeldBy != HeldByNobody {
			continue
		}
		writes = append(writes, Write{SiteID: siteID, SessionID: t.SessionID, Verdict: botfilter.ManualVerdictID(), First: t.First, Last: t.Last})
	}
	if len(writes) == 0 {
		return 0, nil
	}
	if err := s.write(ctx, writes); err != nil {
		return 0, err
	}
	return len(writes), nil
}

// RecordManualHold remembers that operatorID held the session by hand, and why (botfilter_manual_holds). It reports
// false when the session already has a record: the first one stands.
func (c *ConsoleDB) RecordManualHold(ctx context.Context, siteID, sessionID, operatorID, note string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, consoleDBTimeout)
	defer cancel()
	res, err := c.db().ExecContext(ctx, `
		INSERT INTO botfilter_manual_holds (site_id, session_id, operator_id, note)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (site_id, session_id) DO NOTHING`, siteID, sessionID, operatorID, note)
	if err != nil {
		return false, fmt.Errorf("botfiltersettle: record manual hold: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("botfiltersettle: record manual hold: %w", err)
	}
	return n == 1, nil
}
