package database_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestBarryNotesStayWithTheirSite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	other := dbtesting.SeedSite(t, c, org)
	author := uuid.NewString()

	first, err := c.CreateBarryNote(ctx, site.ID, author, "Our launch was on 3 November.", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateBarryNote(ctx, site.ID, author, "/pricing is our main page.", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateBarryNote(ctx, site.ID, author, "A third note.", 2); !errors.Is(err, database.ErrBarryNotesFull) {
		t.Fatalf("third note at a cap of 2: %v", err)
	}
	notes, err := c.BarryNotes(ctx, site.ID)
	if err != nil || len(notes) != 2 || notes[0].ID != first.ID {
		t.Fatalf("notes: %v, %v", notes, err)
	}

	// * A note is reached only through its own site.
	if _, err := c.UpdateBarryNote(ctx, other.ID, first.ID, "hijacked"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("update through another site: %v", err)
	}
	if ok, err := c.DeleteBarryNote(ctx, other.ID, first.ID); ok || err != nil {
		t.Errorf("delete through another site: %v, %v", ok, err)
	}
	updated, err := c.UpdateBarryNote(ctx, site.ID, first.ID, "Our launch was on 4 November.")
	if err != nil || updated.Body != "Our launch was on 4 November." {
		t.Fatalf("update: %v, %v", updated, err)
	}
	if ok, err := c.DeleteBarryNote(ctx, site.ID, first.ID); !ok || err != nil {
		t.Errorf("delete: %v, %v", ok, err)
	}

	// * Erasing the author keeps the note and forgets who wrote it.
	if n, err := c.EraseBarryNoteAuthors(ctx, author); err != nil || n != 1 {
		t.Errorf("erase authors: %d, %v", n, err)
	}
	if notes, _ := c.BarryNotes(ctx, site.ID); len(notes) != 1 {
		t.Errorf("notes after the author's erasure: %d", len(notes))
	}
}

func TestBarryTurnsAreOnlyTheAskersOwn(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	alice, bob := uuid.NewString(), uuid.NewString()
	convo := uuid.NewString()
	answer := "56 visitors."

	for i, q := range []string{"How many visitors?", "And on phones?", "And last month?"} {
		turn := &database.BarryTurn{ConversationID: convo, SiteID: site.ID, UserID: alice, Question: q, Answer: &answer,
			Outcome: "answered", Steps: json.RawMessage(`[{"tool":"get_stats"}]`), Tokens: 4000 + i}
		if err := c.InsertBarryTurn(ctx, turn); err != nil {
			t.Fatal(err)
		}
		if turn.ID == "" {
			t.Fatal("no id returned")
		}
	}
	if err := c.InsertBarryTurn(ctx, &database.BarryTurn{ConversationID: uuid.NewString(), SiteID: site.ID, UserID: bob,
		Question: "Bob's question", Outcome: "error"}); err != nil {
		t.Fatal(err)
	}

	since := time.Now().Add(-30 * 24 * time.Hour)
	mine, err := c.BarryTurns(ctx, alice, site.ID, since, 50)
	if err != nil || len(mine) != 3 {
		t.Fatalf("alice's turns: %d, %v", len(mine), err)
	}
	for _, turn := range mine {
		if turn.Question == "Bob's question" {
			t.Fatal("another person's question was returned")
		}
	}
	// * The last two turns of the conversation, oldest first: the context a follow-up is asked in.
	last, err := c.BarryConversation(ctx, alice, site.ID, convo, since, 2)
	if err != nil || len(last) != 2 || last[0].Question != "And on phones?" || last[1].Question != "And last month?" {
		t.Fatalf("conversation: %+v, %v", last, err)
	}
	if got, _ := c.BarryConversation(ctx, bob, site.ID, convo, since, 10); len(got) != 0 {
		t.Errorf("bob read alice's conversation: %d turns", len(got))
	}

	if n, err := c.DeleteBarryConversation(ctx, bob, site.ID, convo); n != 0 || err != nil {
		t.Errorf("bob deleted alice's conversation: %d, %v", n, err)
	}
	if n, err := c.DeleteBarryConversation(ctx, alice, site.ID, convo); n != 3 || err != nil {
		t.Errorf("delete conversation: %d, %v", n, err)
	}
	if n, err := c.DeleteBarryTurnsByUserID(ctx, bob); n != 1 || err != nil {
		t.Errorf("delete by user: %d, %v", n, err)
	}
}

// * Round 8: a turn named before it is kept keeps that id, and reading it by id is only ever the asker's own.
func TestBarryTurnIsReadByItsIDOnlyByTheAsker(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	other := dbtesting.SeedSite(t, c, org)
	alice, bob := uuid.NewString(), uuid.NewString()
	named := uuid.NewString()
	answer := "56 visitors."

	turn := &database.BarryTurn{ID: named, ConversationID: uuid.NewString(), SiteID: site.ID, UserID: alice,
		Question: "How many visitors?", Answer: &answer, Outcome: "answered", FollowUps: []string{"And last month?"}}
	if err := c.InsertBarryTurn(ctx, turn); err != nil || turn.ID != named {
		t.Fatalf("insert: id %q, %v", turn.ID, err)
	}
	since := time.Now().Add(-time.Hour)
	got, err := c.BarryTurn(ctx, alice, site.ID, named, since)
	if err != nil || got == nil || got.ID != named || got.Answer == nil || *got.Answer != answer || !reflect.DeepEqual(got.FollowUps, turn.FollowUps) {
		t.Fatalf("read by id: %+v, %v", got, err)
	}
	late := time.Now().Add(time.Hour)
	for name, read := range map[string]func() (*database.BarryTurn, error){
		"another person":  func() (*database.BarryTurn, error) { return c.BarryTurn(ctx, bob, site.ID, named, since) },
		"another site":    func() (*database.BarryTurn, error) { return c.BarryTurn(ctx, alice, other.ID, named, since) },
		"past its window": func() (*database.BarryTurn, error) { return c.BarryTurn(ctx, alice, site.ID, named, late) },
		"not kept":        func() (*database.BarryTurn, error) { return c.BarryTurn(ctx, alice, site.ID, uuid.NewString(), since) },
	} {
		if got, err := read(); got != nil || err != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// A question Analyst declines is kept as a turn with the outcome off_topic, no answer and no steps (migration 303). The
// outcome CHECK refused it from 02-12-2026 until then, which the handler tests' fake store could not show.
func TestBarryTurnKeepsADeclinedQuestion(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	alice := uuid.NewString()

	turn := &database.BarryTurn{ID: uuid.NewString(), ConversationID: uuid.NewString(), SiteID: site.ID, UserID: alice,
		Question: "how do i set up for a date night", Outcome: "off_topic", Steps: json.RawMessage("[]"), Tokens: 301}
	if err := c.InsertBarryTurn(ctx, turn); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := c.BarryTurn(ctx, alice, site.ID, turn.ID, time.Now().Add(-time.Hour))
	if err != nil || got == nil || got.Outcome != "off_topic" || got.Answer != nil || got.FollowUps != nil || string(got.Steps) != "[]" {
		t.Fatalf("read back: %+v, %v", got, err)
	}
	// * The CHECK still refuses any other outcome.
	odd := &database.BarryTurn{ConversationID: uuid.NewString(), SiteID: site.ID, UserID: alice, Question: "?", Outcome: "declined"}
	if err := c.InsertBarryTurn(ctx, odd); err == nil {
		t.Error("an outcome outside the list was kept")
	}
}

func TestBarryTurnsKeepTheirFollowUps(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	user, convo := uuid.NewString(), uuid.NewString()
	answer := "56 visitors."
	want := []string{"Which pages grew most?", `Who reads the "Pricing" page?`}

	with := &database.BarryTurn{ConversationID: convo, SiteID: site.ID, UserID: user, Question: "How many visitors?",
		Answer: &answer, Outcome: "answered", FollowUps: want}
	without := &database.BarryTurn{ConversationID: convo, SiteID: site.ID, UserID: user, Question: "And yesterday?",
		Outcome: "error"}
	for _, turn := range []*database.BarryTurn{with, without} {
		if err := c.InsertBarryTurn(ctx, turn); err != nil {
			t.Fatal(err)
		}
	}
	since := time.Now().Add(-time.Hour)
	turns, err := c.BarryConversation(ctx, user, site.ID, convo, since, 10)
	if err != nil || len(turns) != 2 {
		t.Fatalf("conversation: %d turns, %v", len(turns), err)
	}
	if !reflect.DeepEqual(turns[0].FollowUps, want) || turns[1].FollowUps != nil {
		t.Errorf("follow-ups read back: %q and %q", turns[0].FollowUps, turns[1].FollowUps)
	}
	if listed, err := c.BarryTurns(ctx, user, site.ID, since, 10); err != nil || len(listed) != 2 || !reflect.DeepEqual(listed[1].FollowUps, want) {
		t.Errorf("history: %+v, %v", listed, err)
	}
	// * No follow-ups is NULL, never an empty array, and the column holds only arrays.
	var stored sql.NullString
	if err := c.DB().QueryRowContext(ctx, `SELECT follow_ups::text FROM barry_turns WHERE id = $1`, without.ID).Scan(&stored); err != nil || stored.Valid {
		t.Errorf("a turn without follow-ups stored %v, %v", stored, err)
	}
	if _, err := c.DB().ExecContext(ctx, `UPDATE barry_turns SET follow_ups = '{"q":1}' WHERE id = $1`, with.ID); err == nil {
		t.Error("the column took a JSON object")
	}
}

func TestBarryTurnsPurgeTakesOnlyOldOnes(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	user := uuid.NewString()
	for _, q := range []string{"old", "new"} {
		if err := c.InsertBarryTurn(ctx, &database.BarryTurn{ConversationID: uuid.NewString(), SiteID: site.ID, UserID: user,
			Question: q, Outcome: "answered"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DB().ExecContext(ctx, `UPDATE barry_turns SET created_at = now() - interval '31 days' WHERE question = 'old' AND user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	n, err := c.PurgeBarryTurnsBefore(ctx, time.Now().Add(-30*24*time.Hour), 100)
	if err != nil || n < 1 {
		t.Fatalf("purge: %d, %v", n, err)
	}
	left, err := c.BarryTurns(ctx, user, site.ID, time.Now().Add(-365*24*time.Hour), 10)
	if err != nil || len(left) != 1 || left[0].Question != "new" {
		t.Fatalf("left after purge: %+v, %v", left, err)
	}
}

func TestBarryAllowanceStopsAtTheLimit(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := uuid.NewString()
	month := database.BarryMonthStart(time.Date(2026, 11, 10, 23, 30, 0, 0, time.UTC))
	if !month.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("month start: %v", month)
	}

	for want := 1; want <= 2; want++ {
		used, ok, err := c.ReserveBarryQuestion(ctx, org, month, 2)
		if err != nil || !ok || used != want {
			t.Fatalf("reserve %d: used %d, ok %v, %v", want, used, ok, err)
		}
	}
	if used, ok, err := c.ReserveBarryQuestion(ctx, org, month, 2); ok || used != 2 || err != nil {
		t.Fatalf("past the limit: used %d, ok %v, %v", used, ok, err)
	}
	// * A question that failed on our side is given back.
	if err := c.ReleaseBarryQuestion(ctx, org, month); err != nil {
		t.Fatal(err)
	}
	if used, ok, err := c.ReserveBarryQuestion(ctx, org, month, 2); !ok || used != 2 || err != nil {
		t.Fatalf("after a release: used %d, ok %v, %v", used, ok, err)
	}
	// * Next month starts at zero.
	next := database.BarryMonthStart(month.AddDate(0, 1, 0))
	if used, err := c.BarryQuestionsUsed(ctx, org, next); used != 0 || err != nil {
		t.Errorf("next month: %d, %v", used, err)
	}
}

// * The memories switch (migration 271): undecided until someone decides, a Not now holds only an undecided site, a
// * decision clears it, and each site has its own.
func TestBarryMemorySettingsDecideAndHold(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	other := dbtesting.SeedSite(t, c, org)

	s, err := c.BarryMemorySettings(ctx, site.ID)
	if err != nil || s.Enabled != nil || s.OfferSnoozedUntil != nil {
		t.Fatalf("a new site: %+v, %v", s, err)
	}
	until := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if err := c.SnoozeBarryMemoryOffer(ctx, site.ID, until); err != nil {
		t.Fatal(err)
	}
	if s, _ = c.BarryMemorySettings(ctx, site.ID); s.Enabled != nil || s.OfferSnoozedUntil == nil || !s.OfferSnoozedUntil.Equal(until) {
		t.Fatalf("after Not now: %+v", s)
	}
	if err := c.SetBarryMemoriesEnabled(ctx, site.ID, true); err != nil {
		t.Fatal(err)
	}
	if s, _ = c.BarryMemorySettings(ctx, site.ID); s.Enabled == nil || !*s.Enabled || s.OfferSnoozedUntil != nil {
		t.Fatalf("after turning on: %+v", s)
	}
	// * A Not now from a page opened before the decision changes nothing.
	if err := c.SnoozeBarryMemoryOffer(ctx, site.ID, until); err != nil {
		t.Fatal(err)
	}
	if s, _ = c.BarryMemorySettings(ctx, site.ID); s.Enabled == nil || !*s.Enabled || s.OfferSnoozedUntil != nil {
		t.Fatalf("a late Not now: %+v", s)
	}
	if err := c.SetBarryMemoriesEnabled(ctx, site.ID, false); err != nil {
		t.Fatal(err)
	}
	if s, _ = c.BarryMemorySettings(ctx, site.ID); s.Enabled == nil || *s.Enabled {
		t.Fatalf("after turning off: %+v", s)
	}
	if s, _ = c.BarryMemorySettings(ctx, other.ID); s.Enabled != nil || s.OfferSnoozedUntil != nil {
		t.Fatalf("the other site moved: %+v", s)
	}
}
