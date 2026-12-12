package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/whatsnew"
)

// What's new in the dashboard (the workspace's an internal note, "Phase 2"): the
// changelog's latest Pulse posts, each marked unread or not for the signed-in person, behind the whats-new beta.
//
// 🔑 THE SERVER DECIDES "UNREAD". The posts come from the docs feed (internal/whatsnew) and the person's seen set from
// user_preferences (migration 265); the panel only draws the answer. Both routes sit on the team-scoped group, after
// ResolveTeam, because the beta is evaluated per team; what they read and write is the person's own, never the team's.

// whatsNewStore is the person's seen set (database.Client in production).
type whatsNewStore interface {
	GetWhatsNewSeen(ctx context.Context, userID string) (slugs []string, opened bool, err error)
	SetWhatsNewSeen(ctx context.Context, userID string, slugs []string) error
}

// whatsNewFeed is the changelog's Pulse posts (whatsnew.Feed in production).
type whatsNewFeed interface {
	Posts(ctx context.Context) ([]whatsnew.Post, error)
}

// whatsNewResponse is what both routes answer: the posts newest first, each with unread, and the count.
type whatsNewResponse struct {
	Posts        []whatsnew.Post `json:"posts"`
	UnreadCount  int             `json:"unread_count"`
	ChangelogURL string          `json:"changelog_url"`
}

// whatsNewFeedUnavailable is the body when the feed cannot be read and no good copy is cached. A 502, never an
// empty list: "nothing new" and "could not ask" are different answers, and the panel says which.
const whatsNewFeedUnavailable = "Could not read the changelog"

// GetWhatsNewHandler answers GET /api/v1/whats-new.
func GetWhatsNewHandler(store whatsNewStore, feed whatsNewFeed) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		posts, err := feed.Posts(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": whatsNewFeedUnavailable})
			return
		}
		seen, opened, err := store.GetWhatsNewSeen(c.Request.Context(), userID)
		if err != nil {
			// No silent failure: an unreadable seen set is not an empty one, and answering with every post unread
			// would light the dot for someone who has read them all.
			slog.Error("whats new: could not read the seen set", "user_id", userID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read what you have seen"})
			return
		}
		c.JSON(http.StatusOK, whatsNewAnswer(posts, seen, opened))
	}
}

// MarkWhatsNewSeenHandler answers POST /api/v1/whats-new/seen: the posts in the feed now are the ones this person has
// seen. It answers with the stored truth (every post read), so the panel never assumes its write landed.
func MarkWhatsNewSeenHandler(store whatsNewStore, feed whatsNewFeed) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		posts, err := feed.Posts(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": whatsNewFeedUnavailable})
			return
		}
		slugs := whatsnew.Slugs(posts)
		if err := store.SetWhatsNewSeen(c.Request.Context(), userID, slugs); err != nil {
			slog.Error("whats new: could not store the seen set", "user_id", userID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save what you have seen"})
			return
		}
		c.JSON(http.StatusOK, whatsNewAnswer(posts, slugs, true))
	}
}

func whatsNewAnswer(posts []whatsnew.Post, seen []string, opened bool) whatsNewResponse {
	if posts == nil {
		posts = []whatsnew.Post{}
	}
	n := whatsnew.MarkUnread(posts, seen, opened, time.Now())
	return whatsNewResponse{Posts: posts, UnreadCount: n, ChangelogURL: whatsnew.ChangelogURL}
}
