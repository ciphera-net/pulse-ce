//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListHeardFromTeams_ReadsTheRangeWithItsBillingRow: on a test database, teams created at instants of 2003 that no
// other test uses. The read returns each team created in [from, to) once, with its outcome and its billing row's three
// fields (a team with none reads HasBillingRow false and empty fields); a team created at `to` or before `from` is not
// read.
//
// MUST FAIL ON: an open bound that is closed or the other way round; a team with no billing row left out (an inner
// join) or read twice; the outcome or a billing field read from the wrong column.
func TestListHeardFromTeams_ReadsTheRangeWithItsBillingRow(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	from := time.Date(2003, 2, 3, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)
	at := func(d time.Duration) time.Time { return from.Add(d) }

	type seed struct {
		created time.Time
		answer  *string
		billing *[2]string // a row with pageview_limit 100000: its status and subscription id; nil is no row
	}
	other, skipped := database.HeardFromOther, database.HeardFromSkipped
	seeds := []seed{
		{at(0), &other, &[2]string{"active", "sub-" + uuid.New().String()[:8]}},
		{at(3*24*time.Hour + 1234567*time.Microsecond), &skipped, nil},
		{at(7*24*time.Hour - time.Microsecond), nil, &[2]string{"trialing", ""}},
		{to, &other, nil},                       // the next week: not read
		{from.Add(-time.Microsecond), nil, nil}, // the week before: not read
	}
	for i, s := range seeds {
		id := uuid.New().String()
		var heardAt any
		if s.answer != nil {
			heardAt = s.created
		}
		if _, err := c.DB().ExecContext(ctx, `
			INSERT INTO organizations (id, name, slug, created_at, updated_at, heard_from, heard_from_at)
			VALUES ($1, 'Weekly read', $2, $3, $3, $4, $5)`, id, id, s.created, s.answer, heardAt); err != nil {
			t.Fatalf("seed team %d: %v", i, err)
		}
		t.Cleanup(func() {
			_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, id)
			_, _ = c.DB().Exec(`DELETE FROM organizations WHERE id = $1`, id)
		})
		if s.billing != nil {
			if _, err := c.DB().ExecContext(ctx, `
				INSERT INTO organization_billing (organization_id, plan_id, pageview_limit, subscription_status, billing_subscription_id)
				VALUES ($1, 'business', 100000, $2, $3)`, id, s.billing[0], s.billing[1]); err != nil {
				t.Fatalf("seed the billing row of team %d: %v", i, err)
			}
		}
	}

	rows, err := c.ListHeardFromTeams(ctx, from, to)
	if err != nil {
		t.Fatal(err)
	}
	// Keyed by the instant in microseconds, Postgres's precision: no two seeds share one.
	byCreated := map[int64][]database.HeardFromTeam{}
	for _, r := range rows {
		byCreated[r.CreatedAt.UnixMicro()] = append(byCreated[r.CreatedAt.UnixMicro()], r)
	}
	for i, s := range seeds[:3] {
		got := byCreated[s.created.UnixMicro()]
		if len(got) != 1 {
			t.Fatalf("team %d (created %s) read %d times, want once", i, s.created.Format(time.RFC3339Nano), len(got))
		}
		r := got[0]
		if (r.HeardFrom == nil) != (s.answer == nil) || (r.HeardFrom != nil && *r.HeardFrom != *s.answer) {
			t.Errorf("team %d: outcome %v, want %v", i, r.HeardFrom, s.answer)
		}
		if s.billing == nil {
			if r.HasBillingRow || r.SubscriptionStatus != "" || r.PageviewLimit != 0 || r.SubscriptionID != "" {
				t.Errorf("team %d has no billing row but reads %+v", i, r)
			}
			continue
		}
		if !r.HasBillingRow || r.SubscriptionStatus != s.billing[0] || r.PageviewLimit != 100000 || r.SubscriptionID != s.billing[1] {
			t.Errorf("team %d reads billing %+v, want (%s, 100000, %q)", i, r, s.billing[0], s.billing[1])
		}
	}
	for _, s := range seeds[3:] {
		if got := byCreated[s.created.UnixMicro()]; len(got) != 0 {
			t.Errorf("a team created at %s, outside [%s, %s), was read", s.created.Format(time.RFC3339Nano), from, to)
		}
	}
}
