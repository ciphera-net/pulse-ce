//go:build community

package whatsnew

import (
	"context"
	"strings"
	"testing"
)

// The Community Edition's What's new (edition_community.go): the release notes shipped in the image, read with no
// fetch; a post may only link a release on the release repository, and no post carries a picture.

func TestCommunityWhatsNewReadsTheNotesInTheImage(t *testing.T) {
	if ChangelogURL != "https://github.com/ciphera-net/pulse-ce/releases" {
		t.Errorf("ChangelogURL = %q, want the release repository's releases", ChangelogURL)
	}
	// nil client: a fetch would panic, so this also proves the edition's source never fetches.
	src, err := ForEdition("https://docs.ciphera.net/changelog/feed/pulse.json", nil)
	if err != nil {
		t.Fatalf("the notes shipped in the image do not read: %v", err)
	}
	if _, ok := src.(*Notes); !ok {
		t.Fatalf("source = %T, want *Notes", src)
	}
	posts, err := src.Posts(context.Background())
	if err != nil || posts == nil {
		t.Fatalf("Posts = %#v, %v; want a list (empty or not) and no error", posts, err)
	}
	for _, p := range posts {
		if !strings.HasPrefix(p.URL, postURLPrefix) {
			t.Errorf("post %s links %s, off the release repository", p.Slug, p.URL)
		}
		if p.Lead != nil && p.Lead.Image != "" {
			t.Errorf("post %s carries a picture (%s)", p.Slug, p.Lead.Image)
		}
	}
}

func TestCommunityNotesKeepOnlyReleasesAndNoPictures(t *testing.T) {
	n, err := NewNotes([]byte(`{
  "version": 1,
  "posts": [
    {"slug": "v1-1-0", "url": "https://github.com/ciphera-net/pulse-ce/releases/tag/v1.1.0", "title": "Pulse 1.1.0",
     "date": "2027-01-04", "lead": {"type": "new", "text": "A release.", "image": "https://cdn.ciphera.net/docs/x.png"}, "changes": []},
    {"slug": "docs-post", "url": "https://docs.ciphera.net/changelog/2026-11-02-pulse-week", "title": "Cloud's week",
     "date": "2026-11-02", "lead": {"type": "new", "text": "A Cloud post."}, "changes": []},
    {"slug": "elsewhere", "url": "https://example.com/releases/tag/v9", "title": "Elsewhere",
     "date": "2027-01-05", "lead": {"type": "new", "text": "Off host."}, "changes": []}
  ]
}`))
	if err != nil {
		t.Fatalf("NewNotes: %v", err)
	}
	posts, _ := n.Posts(context.Background())
	if len(posts) != 1 || posts[0].Slug != "v1-1-0" {
		t.Fatalf("posts = %+v, want only the release (a docs post and an off-host post dropped)", posts)
	}
	if posts[0].Lead == nil || posts[0].Lead.Image != "" || posts[0].Lead.Text != "A release." {
		t.Errorf("the release's lead must keep its text and lose its picture: %+v", posts[0].Lead)
	}
}
