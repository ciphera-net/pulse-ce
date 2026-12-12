package botfiltersettle

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/botfilter"
)

// Console is the ClickHouse side of the operator page for the bot filter (Warden, design §7 phase 4b):
// what the end-of-visit rules hold, per site and rule; what the dashboards count; samples of held
// visits with their facts (never an address: none is stored); and the one action, a release.
type Console struct {
	ch  chdriver.Conn
	now func() time.Time
}

// NewConsole returns a Console on ch (the writer identity's pool: it reads pulse.events and the
// holds, and a release writes a tombstone and day-state markers).
func NewConsole(ch chdriver.Conn) *Console { return &Console{ch: ch, now: time.Now} }

// RuleCount is how many visits one end-of-visit rule holds on one site. Manual counts an operator's manual holds (Rule
// None); Rule None without it is the previous system's.
type RuleCount struct {
	SiteID string
	Rule   botfilter.Rule
	Manual bool
	Visits int64
}

// verdictIDs is every verdict id the bot filter writes, for the holds' verdict column: each rule's and the manual one.
func verdictIDs() []string {
	out := make([]string, 0, len(botfilter.Rules)+1)
	for _, r := range botfilter.Rules {
		out = append(out, r.VerdictID())
	}
	return append(out, botfilter.ManualVerdictID())
}

// HeldByRule counts the held visits per site and rule whose first event is in [from, to). Holds the
// previous system wrote (any other verdict id) are counted together under Rule None, so the page can
// show both while the two run side by side.
func (c *Console) HeldByRule(ctx context.Context, from, to time.Time) ([]RuleCount, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows, err := c.ch.Query(ctx, `
		SELECT toString(site_id) AS site, if(has({ids:Array(String)}, toString(verdict_id)), toString(verdict_id), '') AS rule_verdict,
		       toInt64(count())
		FROM pulse.conviction_holds FINAL
		WHERE _deleted = 0
		  AND first_at >= {from:DateTime64(6, 'UTC')} AND first_at < {to:DateTime64(6, 'UTC')}
		GROUP BY site, rule_verdict`,
		clickhouse.Named("ids", verdictIDs()), clickhouse.Named("from", from), clickhouse.Named("to", to))
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: held by rule: %w", err)
	}
	defer rows.Close()
	var out []RuleCount
	for rows.Next() {
		var rc RuleCount
		var verdict string
		if err := rows.Scan(&rc.SiteID, &verdict, &rc.Visits); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan held by rule: %w", err)
		}
		rc.Rule = botfilter.RuleForVerdictID(verdict)
		rc.Manual = verdict == botfilter.ManualVerdictID()
		out = append(out, rc)
	}
	return out, rows.Err()
}

// Counted is the visits the dashboards count per site in [from, to), for the given sites: sessions with a
// pageview in the window, minus every held session (the dashboards' own rule,
// internal/database/holds_visibility.go). It needs no engagement measure, so it reads the event rows
// alone (chevents Columns mode, which renders no join and applies no scope: the bounds are in the WHERE).
// Callers leave the demo site out: its synthetic traffic is most of a day's rows.
func (c *Console) Counted(ctx context.Context, sites []string, from, to time.Time) (map[string]int64, error) {
	out := map[string]int64{}
	if len(sites) == 0 {
		return out, nil
	}
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows, err := c.ch.Query(ctx, `
		SELECT toString(ev.site_id), toInt64(uniqExact(ev.session_id))
		FROM `+chevents.Source(chevents.Columns, "ev", chevents.Scope{})+`
		WHERE has({sites:Array(UUID)}, ev.site_id)
		  AND ev.timestamp >= {from:DateTime64(6, 'UTC')} AND ev.timestamp < {to:DateTime64(6, 'UTC')}
		  AND ev.event_name = 'pageview' AND ev._deleted = 0
		  AND (ev.site_id, ev.session_id) NOT IN (SELECT site_id, session_id FROM pulse.conviction_holds FINAL WHERE _deleted = 0)
		GROUP BY ev.site_id`,
		clickhouse.Named("sites", sites), clickhouse.Named("from", from), clickhouse.Named("to", to))
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: counted: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var site string
		var n int64
		if err := rows.Scan(&site, &n); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan counted: %w", err)
		}
		out[site] = n
	}
	return out, rows.Err()
}

// Sample is one held visit as the rules saw it. No address: none is stored.
type Sample struct {
	SessionID      string    `json:"session_id"`
	First          time.Time `json:"first_at"`
	Last           time.Time `json:"last_at"`
	Pageviews      int64     `json:"pageviews"`
	Events         int64     `json:"other_events"`
	EngagedSeconds float64   `json:"engaged_seconds"`
	MaxScroll      int64     `json:"max_scroll"`
	Browser        string    `json:"browser"`
	OS             string    `json:"os"`
	Device         string    `json:"device"`
	Screen         string    `json:"screen"`
	Language       string    `json:"language"`
	Timezone       string    `json:"timezone"`
	Country        string    `json:"country"`
	Paths          []string  `json:"paths"`
}

// HoldsOf picks whose holds Samples lists: one verdict id (a rule's, or an operator's manual hold), or, with
// Previous, every hold whose verdict is neither, which is the previous filter's (its verdicts are many and
// are not the bot filter's to name).
type HoldsOf struct {
	Verdict  string
	Previous bool
}

// ownVerdictIDs are the verdict ids the bot filter writes: every rule's and the manual one.
func ownVerdictIDs() []string {
	ids := make([]string, 0, len(botfilter.Rules)+1)
	for _, r := range botfilter.Rules {
		ids = append(ids, r.VerdictID())
	}
	return append(ids, botfilter.ManualVerdictID())
}

// Samples lists up to limit visits of one site held under verdict (a rule's verdict id, or the manual one), newest
// first, with the facts the rules read and the visit's first pages. (The parameter is samples_n: one named `limit` collides with the
// setting of that name on ClickHouse 25.8, as internal/database/page_daily_ch.go records.)
func (c *Console) Samples(ctx context.Context, siteID string, of HoldsOf, from, to time.Time, limit int) ([]Sample, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	byVerdict := "toString(verdict_id) = {verdict:String}"
	if of.Previous {
		byVerdict = "NOT has({ours:Array(String)}, toString(verdict_id))"
	}
	rows, err := c.ch.Query(ctx, `
		WITH held AS (
			SELECT session_id FROM pulse.conviction_holds FINAL
			WHERE site_id = {site:UUID} AND _deleted = 0 AND `+byVerdict+`
			  AND first_at >= {from:DateTime64(6, 'UTC')} AND first_at < {to:DateTime64(6, 'UTC')}
			ORDER BY first_at DESC LIMIT {samples_n:UInt32}
		)
		SELECT ev.session_id, min(ev.timestamp), max(ev.timestamp),
		       toInt64(countIf(ev.event_name = 'pageview')), toInt64(countIf(ev.event_name != 'pageview')),
		       toFloat64(sum(ifNull(ev.engaged_duration, 0))), toInt64(max(ifNull(ev.scroll_depth, 0))),
		       ifNull(any(ev.browser), ''), ifNull(any(ev.os), ''), anyIf(ev.device_type, ev.device_type != ''),
		       ifNull(any(ev.screen_resolution), ''), ifNull(any(ev.language), ''), ifNull(any(ev.timezone), ''),
		       ifNull(any(ev.country), ''), arraySlice(arrayMap(x -> x.2, arraySort(x -> x.1, groupArray((ev.timestamp, ev.path)))), 1, 5)
		FROM `+chevents.Source(chevents.Join, "ev", chevents.Scope{
		Sites: "site_id = {site:UUID}",
		Time:  chevents.HalfOpen("{from:DateTime64(6, 'UTC')} - INTERVAL 2 HOUR", "{to:DateTime64(6, 'UTC')} + INTERVAL 26 HOUR"),
	})+`
		WHERE ev._deleted = 0 AND ev.session_id IN held
		GROUP BY ev.session_id
		ORDER BY min(ev.timestamp) DESC`,
		clickhouse.Named("site", siteID), clickhouse.Named("verdict", of.Verdict), clickhouse.Named("ours", ownVerdictIDs()),
		clickhouse.Named("from", from), clickhouse.Named("to", to), clickhouse.Named("samples_n", uint32(limit)))
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: samples: %w", err)
	}
	defer rows.Close()
	var out []Sample
	for rows.Next() {
		var s Sample
		if err := rows.Scan(&s.SessionID, &s.First, &s.Last, &s.Pageviews, &s.Events, &s.EngagedSeconds, &s.MaxScroll,
			&s.Browser, &s.OS, &s.Device, &s.Screen, &s.Language, &s.Timezone, &s.Country, &s.Paths); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan sample: %w", err)
		}
		s.First, s.Last = s.First.UTC(), s.Last.UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

// SessionHold is the live hold on one session.
type SessionHold struct {
	SiteID, SessionID string
	// Rule is the bot filter rule that holds it, or None when an operator's manual hold or the previous system's
	// verdict does (Manual tells them apart).
	Rule        botfilter.Rule
	Manual      bool
	VerdictID   string
	First, Last time.Time
}

// HoldOf reads the live hold on one session; found is false when the session is not held.
func (c *Console) HoldOf(ctx context.Context, siteID, sessionID string) (h SessionHold, found bool, err error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows, err := c.ch.Query(ctx, `
		SELECT toString(verdict_id), first_at, last_at FROM pulse.conviction_holds FINAL
		WHERE site_id = {site:UUID} AND session_id = {session:String} AND _deleted = 0`,
		clickhouse.Named("site", siteID), clickhouse.Named("session", sessionID))
	if err != nil {
		return SessionHold{}, false, fmt.Errorf("botfiltersettle: read hold: %w", err)
	}
	defer rows.Close()
	h = SessionHold{SiteID: siteID, SessionID: sessionID}
	for rows.Next() {
		if err := rows.Scan(&h.VerdictID, &h.First, &h.Last); err != nil {
			return SessionHold{}, false, fmt.Errorf("botfiltersettle: scan hold: %w", err)
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return SessionHold{}, false, fmt.Errorf("botfiltersettle: read hold: %w", err)
	}
	h.First, h.Last = h.First.UTC(), h.Last.UTC()
	h.Rule = botfilter.RuleForVerdictID(h.VerdictID)
	h.Manual = h.VerdictID == botfilter.ManualVerdictID()
	return h, found, nil
}

// Tombstone takes the hold off one session, whoever wrote it (a rule, an operator's manual hold, or the previous
// filter), and marks its days for the rebuild, so the session counts again on every dashboard. The caller has
// recorded the release first (ConsoleDB.RecordRelease): without that record the loop holds the session again on
// its next pass. The previous filter's holds can be given back here since the holds mirror is gone: until then
// it wrote them back from Postgres within the hour.
func (c *Console) Tombstone(ctx context.Context, h SessionHold) error {
	s := &Settler{ch: c.ch, now: c.now}
	return s.write(ctx, []Write{{SiteID: h.SiteID, SessionID: h.SessionID, Rule: botfilter.None, First: h.First, Last: h.Last}})
}
