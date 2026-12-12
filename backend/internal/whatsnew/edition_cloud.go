//go:build !community

package whatsnew

import "net/http"

// Cloud's What's new reads the docs changelog (Feed). The Community Edition's values are in edition_community.go.
const (
	// ChangelogURL is the page the panel's "Read the full changelog" opens.
	ChangelogURL = "https://docs.ciphera.net/changelog/pulse"
	// The only hosts a post may point at. The feed is ours, but the panel renders these URLs as a link and an image
	// in the signed-in dashboard, so anything else is dropped here rather than trusted.
	postURLPrefix  = "https://docs.ciphera.net/"
	imageURLPrefix = "https://cdn.ciphera.net/docs/"
)

// ForEdition is where this build's What's new reads its posts: the docs feed at url, fetched with client.
func ForEdition(url string, client *http.Client) (Source, error) {
	return NewFeed(url, client), nil
}
