package whatsnew

import "time"

// recentWindow is what counts as new for someone who never opened the panel: a brand-new account should see this
// week's changes marked, not every post the feed still holds.
const recentWindow = 14 * 24 * time.Hour

// MarkUnread sets Unread on each post and returns how many are unread.
//
// 🔑 A post is unread when its slug is not in seen: never by date. A weekly post is dated at the Monday its week
// starts and published a week later, so comparing dates (or a "last visit" timestamp with them) would miss a post
// published after a later-dated one. Someone who never opened the panel (opened false) has no set, so only posts
// dated within recentWindow of now count as new for them.
func MarkUnread(posts []Post, seen []string, opened bool, now time.Time) int {
	inSeen := make(map[string]bool, len(seen))
	for _, s := range seen {
		inSeen[s] = true
	}
	cutoff := now.Add(-recentWindow)
	unread := 0
	for i := range posts {
		if opened {
			posts[i].Unread = !inSeen[posts[i].Slug]
		} else {
			d, err := time.Parse(time.DateOnly, posts[i].Date)
			posts[i].Unread = err == nil && !d.Before(cutoff.Truncate(24*time.Hour))
		}
		if posts[i].Unread {
			unread++
		}
	}
	return unread
}

// Slugs returns the slugs of posts, in order: what a person has seen once the panel has shown them these posts.
func Slugs(posts []Post) []string {
	out := make([]string, 0, len(posts))
	for _, p := range posts {
		out = append(out, p.Slug)
	}
	return out
}
