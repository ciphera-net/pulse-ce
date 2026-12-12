//go:build !community

package whatsnew

import (
	"context"
	"strings"
	"testing"
)

// Notes read a document once and keep exactly what a fetched feed keeps (the same decode and clean), so Cloud's
// fixture pins them here; the Community Edition's hosts are pinned in edition_community_test.go.

func TestNotesKeepWhatTheFeedKeeps(t *testing.T) {
	n, err := NewNotes([]byte(goodFeed))
	if err != nil {
		t.Fatalf("NewNotes: %v", err)
	}
	posts, err := n.Posts(context.Background())
	if err != nil {
		t.Fatalf("Posts: %v", err)
	}
	var slugs []string
	for _, p := range posts {
		slugs = append(slugs, p.Slug)
	}
	if got, want := strings.Join(slugs, ","), "2026-11-02-pulse-week,2026-10-27-pulse-visitors-one-day,off-host-image"; got != want {
		t.Fatalf("posts = %s, want %s (newest first; off-host, bad-slug and undated posts dropped)", got, want)
	}
	if posts[2].Lead == nil || posts[2].Lead.Image != "" {
		t.Errorf("an off-host screenshot must be dropped from its lead, got %+v", posts[2].Lead)
	}
}

func TestNotesRefuseAnotherVersionOrABadDocument(t *testing.T) {
	for name, doc := range map[string]string{
		"another version": `{"version": 2, "posts": []}`,
		"no version":      `{"posts": []}`,
		"not JSON":        `<html>`,
	} {
		if _, err := NewNotes([]byte(doc)); err == nil {
			t.Errorf("%s: NewNotes accepted %q", name, doc)
		}
	}
}

func TestNotesAnswerACopyAndNeverNil(t *testing.T) {
	empty, err := NewNotes([]byte(`{"version": 1, "posts": []}`))
	if err != nil {
		t.Fatalf("NewNotes: %v", err)
	}
	if posts, _ := empty.Posts(context.Background()); posts == nil || len(posts) != 0 {
		t.Fatalf("no posts must be an empty list, not nil: %#v", posts)
	}
	n, err := NewNotes([]byte(goodFeed))
	if err != nil {
		t.Fatalf("NewNotes: %v", err)
	}
	first, _ := n.Posts(context.Background())
	first[0].Slug = "changed-by-a-caller"
	again, _ := n.Posts(context.Background())
	if again[0].Slug != "2026-11-02-pulse-week" {
		t.Errorf("a caller's change reached the notes: %q", again[0].Slug)
	}
}
