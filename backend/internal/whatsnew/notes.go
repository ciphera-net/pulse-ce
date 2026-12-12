package whatsnew

import "context"

// Notes is a fixed list of posts, read once from a document in the feed's shape: the Community Edition's release
// notes, shipped in its image. It never fetches, so once built it never fails.
type Notes struct {
	posts []Post
}

// NewNotes reads a notes document, keeping what clean allows, as a fetched feed is kept. A document that does not
// decode, or has another version, is an error.
func NewNotes(doc []byte) (*Notes, error) {
	posts, err := decode(doc)
	if err != nil {
		return nil, err
	}
	return &Notes{posts: posts}, nil
}

// Posts returns the posts, newest first: a copy, and never nil (no posts is an empty list, which the panel shows as
// "no posts yet", not as a failure).
func (n *Notes) Posts(context.Context) ([]Post, error) {
	return append([]Post{}, n.posts...), nil
}
