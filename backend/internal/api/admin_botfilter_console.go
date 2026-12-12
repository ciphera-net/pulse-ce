//go:build !community

package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
)

// The bot filter's operator page (Warden; Cerberus v2 design an internal note
// §7, phase 4b). Three routes:
//
//   - GET  /internal/admin/botfilter/overview: per site, the requests the request rules refused at ingest
//     (counted, never stored), the visits held at the end of the visit, both by rule, and the visits the
//     dashboards count; the end-of-visit loop's last pass; the network list in use.
//   - GET  /internal/admin/botfilter/sites/:id/samples: held visits of one site and rule, newest first, with
//     the facts the rules read. No address: none is stored.
//   - POST /internal/admin/botfilter/sites/:id/sessions/:session/release: give one held visit back.
//
// 🔴 OPERATOR-ONLY: counts by rule and the facts of held visits are internal taxonomy. Mounted only under
// /internal/admin (Warden, behind its own internal secret);
// TestAdminBotfilterConsole_IsMountedOnlyOnTheInternalAdminSurface pins each mount.

// botfilterManual is the key an operator's manual holds are counted and released under on this page; it is not a rule.
const botfilterManual = "manual"

// botfilterEarlier is the key the previous filter's holds are listed and released under, as the Settings page's
// counts name them; it is not a rule either.
const botfilterEarlier = "earlier"

const (
	botfilterDefaultDays   = 7
	botfilterMaxDays       = 90
	botfilterDefaultLimit  = 25
	botfilterMaxLimit      = 100
	botfilterMaxReasonLen  = 500
	botfilterMaxSessionLen = 128
)

// BotfilterConsoleDB is the Postgres half the routes read and write (*botfiltersettle.ConsoleDB).
type BotfilterConsoleDB interface {
	Sites(ctx context.Context) ([]botfiltersettle.ConsoleSite, error)
	Site(ctx context.Context, id string) (*botfiltersettle.ConsoleSite, error)
	IngestFiltered(ctx context.Context, from, to time.Time) (map[string]map[botfilter.Rule]int64, error)
	RecordRelease(ctx context.Context, siteID, sessionID, operatorID, reason string) (bool, error)
}

// BotfilterConsoleCH is the ClickHouse half (*botfiltersettle.Console).
type BotfilterConsoleCH interface {
	HeldByRule(ctx context.Context, from, to time.Time) ([]botfiltersettle.RuleCount, error)
	Counted(ctx context.Context, sites []string, from, to time.Time) (map[string]int64, error)
	Samples(ctx context.Context, siteID string, of botfiltersettle.HoldsOf, from, to time.Time, limit int) ([]botfiltersettle.Sample, error)
	HoldOf(ctx context.Context, siteID, sessionID string) (botfiltersettle.SessionHold, bool, error)
	Tombstone(ctx context.Context, h botfiltersettle.SessionHold) error
}

// BotfilterNetwork describes the network list in use (*botfilter.Lists).
type BotfilterNetwork interface {
	Network() botfilter.NetworkInfo
}

// AuditLogWriter writes the site's organization's audit row (*database.Client).
type AuditLogWriter interface {
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// BotfilterConsole is what the routes use. CH is nil on a replica with no ClickHouse writer identity, and
// Status nil without Redis: the overview then reports what it can and says what it could not read.
type BotfilterConsole struct {
	DB     BotfilterConsoleDB
	CH     BotfilterConsoleCH
	Status botfiltersettle.StatusStore
	Lists  BotfilterNetwork
	Audit  AuditLogWriter
	Now    func() time.Time
}

func (bc *BotfilterConsole) now() time.Time {
	if bc.Now != nil {
		return bc.Now().UTC()
	}
	return time.Now().UTC()
}

// botfilterWindow reads `days` (default 7, at most 90) and returns the rolling window it names, from the
// start of the hour `days` days ago to now. The server owns the range and echoes it.
func (bc *BotfilterConsole) botfilterWindow(c *gin.Context) (time.Time, time.Time, bool) {
	days, ok := ParseLimit(c, "days", botfilterDefaultDays, 1, botfilterMaxDays)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	to := bc.now()
	return to.Add(-time.Duration(days) * 24 * time.Hour).Truncate(time.Hour), to, true
}

type botfilterRuleInfo struct {
	Rule       string `json:"rule"`
	AtIngest   bool   `json:"at_ingest"`
	AtVisitEnd bool   `json:"at_visit_end"`
}

type botfilterSiteRow struct {
	botfiltersettle.ConsoleSite
	// CountedVisits is what the dashboards count: visits with a pageview, minus every held visit.
	CountedVisits int64 `json:"counted_visits"`
	// IngestRequests are REQUESTS (events), by rule: a refused visit is never stored, so it is never
	// grouped into a visit.
	IngestRequests map[string]int64 `json:"ingest_requests"`
	// HeldVisits are visits, by rule, whose first event is in the window.
	HeldVisits map[string]int64 `json:"held_visits"`
	// HeldByPrevious is the visits the previous filter still holds (listed and released as "earlier").
	HeldByPrevious int64 `json:"held_by_previous"`
}

type botfilterLoopInfo struct {
	IntervalSeconds int                         `json:"interval_seconds"`
	QuietSeconds    int                         `json:"quiet_seconds"`
	Last            *botfiltersettle.PassReport `json:"last"`
	LastSuccess     *botfiltersettle.PassReport `json:"last_success"`
	// SinceSuccessSeconds is the time since the newest successful pass; null when none is recorded.
	SinceSuccessSeconds *float64 `json:"since_success_seconds"`
}

type botfilterNetworkInfo struct {
	Source     string     `json:"source"`
	BuiltAt    *time.Time `json:"built_at"`
	AgeSeconds *float64   `json:"age_seconds"`
	Ranges     int        `json:"ranges"`
}

type botfilterOverview struct {
	From    time.Time            `json:"from"`
	To      time.Time            `json:"to"`
	Rules   []botfilterRuleInfo  `json:"rules"`
	Sites   []botfilterSiteRow   `json:"sites"`
	Loop    botfilterLoopInfo    `json:"loop"`
	Network botfilterNetworkInfo `json:"network"`
	// Unavailable names the parts this replica could not read ("visits", "loop", "network"), so the page
	// shows them as unknown instead of zero.
	Unavailable []string `json:"unavailable"`
}

// assembleBotfilterOverview joins the parts into one row per site. A site with no count in a part
// reads 0 in it: the part was read, and that site had nothing.
func assembleBotfilterOverview(sites []botfiltersettle.ConsoleSite, ingest map[string]map[botfilter.Rule]int64,
	held []botfiltersettle.RuleCount, counted map[string]int64) []botfilterSiteRow {
	rows := make([]botfilterSiteRow, 0, len(sites))
	index := make(map[string]int, len(sites))
	for _, s := range sites {
		index[s.ID] = len(rows)
		rows = append(rows, botfilterSiteRow{ConsoleSite: s, CountedVisits: counted[s.ID],
			IngestRequests: map[string]int64{}, HeldVisits: map[string]int64{}})
	}
	for site, byRule := range ingest {
		i, ok := index[site]
		if !ok {
			continue // a deleted site
		}
		for r, n := range byRule {
			rows[i].IngestRequests[string(r)] += n
		}
	}
	for _, h := range held {
		i, ok := index[h.SiteID]
		if !ok {
			continue
		}
		switch {
		case h.Manual:
			rows[i].HeldVisits[botfilterManual] += h.Visits
		case h.Rule == botfilter.None:
			rows[i].HeldByPrevious += h.Visits
		default:
			rows[i].HeldVisits[string(h.Rule)] += h.Visits
		}
	}
	return rows
}

// AdminBotfilterOverviewHandler is the page's first read.
func AdminBotfilterOverviewHandler(bc *BotfilterConsole) gin.HandlerFunc {
	return func(c *gin.Context) {
		from, to, ok := bc.botfilterWindow(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		sites, err := bc.DB.Sites(ctx)
		if err != nil {
			slog.Error("botfilter console: sites", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read sites"})
			return
		}
		ingest, err := bc.DB.IngestFiltered(ctx, from, to)
		if err != nil {
			slog.Error("botfilter console: ingest counts", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the ingest counts"})
			return
		}
		out := botfilterOverview{From: from, To: to, Unavailable: []string{}}
		var held []botfiltersettle.RuleCount
		var counted map[string]int64
		if bc.CH == nil {
			out.Unavailable = append(out.Unavailable, "visits")
		} else {
			if held, err = bc.CH.HeldByRule(ctx, from, to); err != nil {
				slog.Error("botfilter console: held by rule", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the held visits"})
				return
			}
			live := make([]string, 0, len(sites))
			for _, s := range sites {
				if !s.Demo {
					live = append(live, s.ID)
				}
			}
			if counted, err = bc.CH.Counted(ctx, live, from, to); err != nil {
				slog.Error("botfilter console: counted visits", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the counted visits"})
				return
			}
		}
		out.Sites = assembleBotfilterOverview(sites, ingest, held, counted)
		for _, r := range botfilter.Rules {
			out.Rules = append(out.Rules, botfilterRuleInfo{Rule: string(r), AtIngest: r.AtArrival(), AtVisitEnd: r.AfterVisit()})
		}
		// * An operator's manual holds (cmd/botfilter-settle -hold) are listed after the rules: no rule computes them.
		out.Rules = append(out.Rules, botfilterRuleInfo{Rule: botfilterManual, AtVisitEnd: true})

		out.Loop = botfilterLoopInfo{IntervalSeconds: int(botfiltersettle.Interval.Seconds()), QuietSeconds: int(botfiltersettle.Quiet.Seconds())}
		if bc.Status == nil {
			out.Unavailable = append(out.Unavailable, "loop")
		} else if st, err := bc.Status.Read(ctx); err != nil {
			// * The page still answers: the loop's state is the one part an operator can also read from
			// * BotfilterSettleStalled, so a Redis fault must not take the counts away.
			slog.Warn("botfilter console: loop status", "error", err)
			out.Unavailable = append(out.Unavailable, "loop")
		} else {
			out.Loop.Last, out.Loop.LastSuccess = st.Last, st.LastSuccess
			if st.LastSuccess != nil {
				s := to.Sub(st.LastSuccess.At).Seconds()
				out.Loop.SinceSuccessSeconds = &s
			}
		}

		if bc.Lists == nil {
			out.Unavailable = append(out.Unavailable, "network")
		} else {
			info := bc.Lists.Network()
			out.Network = botfilterNetworkInfo{Source: info.Source, Ranges: info.Spans}
			if !info.BuiltAt.IsZero() {
				built := info.BuiltAt.UTC()
				age := to.Sub(built).Seconds()
				out.Network.BuiltAt, out.Network.AgeSeconds = &built, &age
			}
		}
		c.JSON(http.StatusOK, out)
	}
}

// AdminBotfilterSamplesHandler lists held visits of one site and rule.
func AdminBotfilterSamplesHandler(bc *BotfilterConsole) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		// * The rules that hold a visit at its end, the manual holds, which no rule computes, and the previous
		// * filter's holds, whose many verdicts are not the bot filter's to name.
		rule := c.Query("rule")
		var of botfiltersettle.HoldsOf
		switch rule {
		case botfilterManual:
			of.Verdict = botfilter.ManualVerdictID()
		case botfilterEarlier:
			of.Previous = true
		default:
			r := botfilter.Rule(rule)
			if !r.AfterVisit() {
				BadRequest(c, "rule must be one of the rules that hold a visit at its end, manual or earlier")
				return
			}
			of.Verdict = r.VerdictID()
		}
		from, to, ok := bc.botfilterWindow(c)
		if !ok {
			return
		}
		limit, ok := ParseLimit(c, "limit", botfilterDefaultLimit, 1, botfilterMaxLimit)
		if !ok {
			return
		}
		if bc.CH == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "This replica cannot read the held visits"})
			return
		}
		samples, err := bc.CH.Samples(c.Request.Context(), siteID, of, from, to, limit)
		if err != nil {
			slog.Error("botfilter console: samples", "error", err, "siteID", siteID, "rule", rule)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the held visits"})
			return
		}
		if samples == nil {
			samples = []botfiltersettle.Sample{}
		}
		c.JSON(http.StatusOK, gin.H{"site_id": siteID, "rule": rule, "from": from, "to": to, "visits": samples})
	}
}

type botfilterReleaseRequest struct {
	Reason string `json:"reason"`
}

// AdminBotfilterReleaseHandler gives one held visit back: it counts again on every dashboard, and the
// loop never holds it again.
//
// Order:
//  1. the ACTOR first, before anything is read or written (GrantPlanHandler's rule: the audit row is
//     best-effort, so an unattributable call must not get as far as a change);
//  2. the visit must be held, by anyone: a rule, an operator, or the previous filter (since the holds mirror
//     is gone nothing writes the previous filter's back, and this page is the only way left to release one);
//  3. the release is RECORDED before the hold is taken off, because the loop recomputes its holds every
//     five minutes: a tombstone alone comes back on the next pass, and a record alone is enforced by that
//     pass anyway (the loop takes a bot filter hold off a released visit);
//  4. the tombstone and the day markers, then the audit row in the site's organization (the team's own log).
func AdminBotfilterReleaseHandler(bc *BotfilterConsole) gin.HandlerFunc {
	return func(c *gin.Context) {
		actorID, ok := adminActor(c)
		if !ok {
			return
		}
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		sessionID := strings.TrimSpace(c.Param("session"))
		if sessionID == "" || len(sessionID) > botfilterMaxSessionLen {
			BadRequest(c, "session must be a session id")
			return
		}
		var req botfilterReleaseRequest
		if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
			BadRequest(c, "a reason is required: an unexplained release reads like a bug later")
			return
		}
		reason := strings.TrimSpace(req.Reason)
		if len([]rune(reason)) > botfilterMaxReasonLen {
			BadRequest(c, "reason must be at most 500 characters")
			return
		}
		if bc.CH == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "This replica cannot reach the held visits"})
			return
		}
		ctx := c.Request.Context()

		site, err := bc.DB.Site(ctx, siteID)
		if err != nil {
			slog.Error("botfilter console: release site lookup", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "No site with that id"})
			return
		}
		hold, found, err := bc.CH.HoldOf(ctx, siteID, sessionID)
		if err != nil {
			slog.Error("botfilter console: release hold lookup", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the hold"})
			return
		}
		if !found {
			c.JSON(http.StatusNotFound, gin.H{"error": "That visit is not held"})
			return
		}
		rule := string(hold.Rule)
		switch {
		case hold.Manual:
			rule = botfilterManual
		case hold.Rule == botfilter.None:
			rule = botfilterEarlier
		}

		recorded, err := bc.DB.RecordRelease(ctx, siteID, sessionID, actorID, reason)
		if err != nil {
			slog.Error("botfilter console: record release", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to record the release; nothing was changed"})
			return
		}
		if err := bc.CH.Tombstone(ctx, hold); err != nil {
			// * The release IS recorded: the loop takes the hold off within five minutes for a visit of
			// * the last two days, and a retry is safe for any visit (the record stands, the tombstone is
			// * written again). Say so, so the operator does not conclude nothing happened.
			slog.Error("botfilter console: release recorded, hold not removed", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "The release is recorded but the hold was not removed yet; retrying is safe"})
			return
		}

		// * The row the team sees in its own audit log, under the action the previous system's revoke already
		// * used ("Reversed traffic verdict (by Ciphera)" on the dashboard): a release reverses the bot
		// * filter's verdict on one visit, so the team's vocabulary does not change with the engine. The
		// * payload is what a site owner can read: the site, the rule, the reason and when the visit started.
		if site.OrgID != "" && bc.Audit != nil {
			payload := map[string]any{"site_id": siteID, "rule": rule, "reason": reason, "visit_started_at": hold.First}
			if err := bc.Audit.InsertAuditLog(ctx, site.OrgID, &actorID, nil, "admin_verdict_revoked", "cerberus_verdict", payload); err != nil {
				slog.Error("botfilter console: audit write failed after release", "error", err, "siteID", siteID)
			}
		}
		slog.Info("bot filter visit released by operator", "site_id", siteID, "rule", hold.Rule,
			"already_released", !recorded, "actor_id", actorID, "component", "admin_audit")
		c.JSON(http.StatusOK, gin.H{"site_id": siteID, "session_id": sessionID, "rule": rule, "released": true})
	}
}
