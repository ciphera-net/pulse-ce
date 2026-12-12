//go:build !community

package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"

	billingpkg "github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// GET /internal/admin/heard-from/weekly: how new teams heard about Pulse, for Warden's weekly page (ruling R168: weeks
// as rows, answers as columns, sign-ups and paying teams, read live from Pulse's database). For each ISO week of a
// team's creation, newest first, and each answer: the teams created that week that gave it, and how many of those pay
// today.
//
//   - A week is an ISO week in UTC: Monday 00:00 to the next Monday 00:00. The current week is partial.
//   - Paying is billing.ResolveEntitlement's basis "subscribed", the rule Warden's Billing page and team list label
//     paying teams with: a live Mollie subscription (active, trialing or past_due, with a subscription id). A grant is
//     not paying, and neither is a team with no billing row.
//   - The columns are the answers a team's owner can give (database.HeardFromAnswers: the eight channels, then
//     skipped), then not_answered (the question is open: asked, or due, and no click yet), then not_asked (the team is
//     older than the question, migration 317).
//   - Only teams that exist now are counted: a deleted team takes its row, and its answer, with it.
//
// Counts only. Nothing that names a team is read or sent: no id, no name, no slug, and never the words under "Other".
// Read-only, Cloud only (paying is billing's rule), and operator-only like everything under /internal/admin.

const (
	// heardFromDefaultWeeks and heardFromMaxWeeks bound ?weeks=: twelve weeks unless asked, a year at most.
	heardFromDefaultWeeks = 12
	heardFromMaxWeeks     = 52
	// heardFromNotAnswered is the column of a team whose question is open (heard_from IS NULL).
	heardFromNotAnswered = "not_answered"
	// heardFromWeekBasis and heardFromPayingBasis name what a week and "paying" are, so a reader never guesses.
	heardFromWeekBasis   = "iso_week_utc"
	heardFromPayingBasis = string(billingpkg.BasisSubscribed)
)

// heardFromColumns is every column of a week, in order: the answers, not_answered, not_asked.
func heardFromColumns() []string {
	return append(database.HeardFromAnswers(), heardFromNotAnswered, database.HeardFromNotAsked)
}

// heardFromCell is one answer's count in one week.
type heardFromCell struct {
	Answer string `json:"answer"`
	// Teams is the teams created in the week with this answer; Paying how many of them pay today.
	Teams  int `json:"teams"`
	Paying int `json:"paying"`
}

// heardFromWeek is one ISO week of team creations.
type heardFromWeek struct {
	// Week is the ISO week, "2026-W50".
	Week string `json:"week"`
	// Start and End are the week's Monday 00:00 UTC and the next Monday's, RFC 3339.
	Start string `json:"start"`
	End   string `json:"end"`
	// Partial marks the current week, counted so far.
	Partial bool `json:"partial"`
	// Teams and Paying are the week's totals, every column added up.
	Teams  int `json:"teams"`
	Paying int `json:"paying"`
	// Answers is every column of heardFromColumns, in its order, zero where no team gave that answer.
	Answers []heardFromCell `json:"answers"`
}

// heardFromWeeklyResponse is the route's answer.
type heardFromWeeklyResponse struct {
	// Answers is the column order every week's answers follow.
	Answers []string `json:"answers"`
	// Weeks runs newest first: the current week, then each week before it, as many as asked.
	Weeks       []heardFromWeek `json:"weeks"`
	WeekBasis   string          `json:"week_basis"`
	PayingBasis string          `json:"paying_basis"`
	CountedAt   string          `json:"counted_at"`
}

// heardFromWeeklySource is the one read the route makes; *database.Client satisfies it.
type heardFromWeeklySource interface {
	ListHeardFromTeams(ctx context.Context, from, to time.Time) ([]database.HeardFromTeam, error)
}

// isoWeekStart is the Monday 00:00 UTC that starts t's ISO week.
func isoWeekStart(t time.Time) time.Time {
	u := t.UTC()
	day := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	sinceMonday := (int(day.Weekday()) + 6) % 7
	return day.AddDate(0, 0, -sinceMonday)
}

// heardFromRange is the half-open range the route counts: the Monday weeks-1 weeks before now's ISO week, to the Monday
// after it.
func heardFromRange(now time.Time, weeks int) (from, to time.Time) {
	current := isoWeekStart(now)
	return current.AddDate(0, 0, -7*(weeks-1)), current.AddDate(0, 0, 7)
}

// heardFromPaying reports whether a team pays today: billing's own rule, called rather than restated.
func heardFromPaying(t database.HeardFromTeam) bool {
	in := billingpkg.EntitlementInput{HasBillingRow: false}
	if t.HasBillingRow {
		in = billingpkg.EntitlementInputForRow(t.SubscriptionStatus, t.PageviewLimit, t.SubscriptionID)
	}
	return billingpkg.ResolveEntitlement(in).Basis == billingpkg.BasisSubscribed
}

// countHeardFrom counts teams into weeks newest first, every week of the range present and every column of every
// week, zero where nothing was counted. A team outside the range or with an outcome the columns do not know is an
// error, never dropped: both would make the totals lie.
func countHeardFrom(now time.Time, weeks int, teams []database.HeardFromTeam) (*heardFromWeeklyResponse, error) {
	now = now.UTC()
	columns := heardFromColumns()
	current := isoWeekStart(now)
	out := &heardFromWeeklyResponse{
		Answers:     columns,
		Weeks:       make([]heardFromWeek, 0, weeks),
		WeekBasis:   heardFromWeekBasis,
		PayingBasis: heardFromPayingBasis,
		CountedAt:   now.Format(time.RFC3339),
	}
	// A week's row by its Monday, in Unix seconds: a time.Time key would also compare its location and clock reading.
	index := make(map[int64]int, weeks)
	for i := range weeks {
		start := current.AddDate(0, 0, -7*i)
		year, week := start.ISOWeek()
		cells := make([]heardFromCell, len(columns))
		for j, col := range columns {
			cells[j] = heardFromCell{Answer: col}
		}
		index[start.Unix()] = i
		out.Weeks = append(out.Weeks, heardFromWeek{
			Week:    fmt.Sprintf("%d-W%02d", year, week),
			Start:   start.Format(time.RFC3339),
			End:     start.AddDate(0, 0, 7).Format(time.RFC3339),
			Partial: i == 0,
			Answers: cells,
		})
	}
	for _, t := range teams {
		w, ok := index[isoWeekStart(t.CreatedAt).Unix()]
		if !ok {
			return nil, fmt.Errorf("a team created at %s is outside the %d weeks counted", t.CreatedAt.UTC().Format(time.RFC3339), weeks)
		}
		column := heardFromNotAnswered
		if t.HeardFrom != nil {
			column = *t.HeardFrom
		}
		j := slices.Index(columns, column)
		if j < 0 || column == heardFromNotAnswered && t.HeardFrom != nil {
			return nil, fmt.Errorf("a team's answer %q is not one of the columns", column)
		}
		week := &out.Weeks[w]
		week.Teams++
		week.Answers[j].Teams++
		if heardFromPaying(t) {
			week.Paying++
			week.Answers[j].Paying++
		}
	}
	return out, nil
}

// heardFromWeekly reads the teams of the weeks asked for and counts them.
func heardFromWeekly(ctx context.Context, src heardFromWeeklySource, weeks int, now time.Time) (*heardFromWeeklyResponse, error) {
	from, to := heardFromRange(now, weeks)
	teams, err := src.ListHeardFromTeams(ctx, from, to)
	if err != nil {
		return nil, err
	}
	return countHeardFrom(now, weeks, teams)
}

// AdminHeardFromWeeklyHandler serves GET /internal/admin/heard-from/weekly?weeks=N (1 to 52, 12 when absent; anything
// else is a 400). A read that fails is a 500 with a sentence, never a partial count. Warden is the only caller.
func AdminHeardFromWeeklyHandler(src heardFromWeeklySource) gin.HandlerFunc {
	return func(c *gin.Context) {
		weeks, ok := ParseLimit(c, "weeks", heardFromDefaultWeeks, 1, heardFromMaxWeeks)
		if !ok {
			return
		}
		out, err := heardFromWeekly(c.Request.Context(), src, weeks, time.Now())
		if err != nil {
			slog.Error("heard from weekly: could not count the teams", "component", "admin", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the weekly numbers could not be read"})
			return
		}
		c.JSON(http.StatusOK, out)
	}
}
