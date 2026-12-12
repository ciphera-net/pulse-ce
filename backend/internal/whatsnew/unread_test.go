package whatsnew

import (
	"testing"
	"time"
)

func posts(dates ...string) []Post {
	out := make([]Post, 0, len(dates))
	for i, d := range dates {
		out = append(out, Post{Slug: string(rune('a'+i)) + "-" + d, Date: d})
	}
	return out
}

// The case the rule exists for: a weekly post is dated at its week's Monday and published a week later. Someone who
// read a later-dated post before it was published must still see it as unread.
func TestMarkUnreadGoesBySlugNeverByDate(t *testing.T) {
	ps := []Post{
		{Slug: "2026-11-02-pulse-week", Date: "2026-11-02"},          // published 9 Nov, dated its week's Monday
		{Slug: "2026-11-07-pulse-prices-events", Date: "2026-11-07"}, // hand-written, read on 8 Nov
	}
	n := MarkUnread(ps, []string{"2026-11-07-pulse-prices-events"}, true, time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC))
	if n != 1 || !ps[0].Unread || ps[1].Unread {
		t.Fatalf("unread=%d week=%v handwritten=%v, want the week's post unread and the read one not", n, ps[0].Unread, ps[1].Unread)
	}
}

func TestMarkUnreadAnEmptySetMeansEverythingSinceIsNew(t *testing.T) {
	ps := posts("2026-01-05", "2026-11-02")
	if n := MarkUnread(ps, []string{}, true, time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)); n != 2 {
		t.Fatalf("unread=%d, want 2: someone who opened the panel while the feed was empty has seen none of these", n)
	}
}

func TestMarkUnreadNeverOpenedSeesOnlyTheLastFourteenDays(t *testing.T) {
	now := time.Date(2026, 11, 16, 15, 0, 0, 0, time.UTC)
	ps := posts("2026-11-01", "2026-11-02", "2026-11-09")
	n := MarkUnread(ps, nil, false, now)
	if n != 2 || ps[0].Unread || !ps[1].Unread || !ps[2].Unread {
		t.Fatalf("unread=%d %v %v %v, want 2 Nov and 9 Nov new (within 14 days of 16 Nov) and 1 Nov not",
			n, ps[0].Unread, ps[1].Unread, ps[2].Unread)
	}
}

func TestSlugsKeepsTheFeedOrder(t *testing.T) {
	got := Slugs([]Post{{Slug: "b"}, {Slug: "a"}})
	if len(got) != 2 || got[0] != "b" || got[1] != "a" {
		t.Fatalf("Slugs = %v, want [b a]", got)
	}
}
