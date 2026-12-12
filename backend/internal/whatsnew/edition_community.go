//go:build community

package whatsnew

import (
	_ "embed"
	"fmt"
	"net/http"
)

// The Community Edition's What's new reads the release notes shipped in its image (communityNotes): the server fetches
// nothing from Ciphera but its daily check-in, which one setting turns off. A post links its release on the release
// repository and carries no picture, since a Community Edition dashboard loads nothing from a host its server does
// not serve. Cloud's values are in edition_cloud.go.
const (
	// ChangelogURL is the page the panel's "Read the full changelog" opens: every release and its notes.
	ChangelogURL   = "https://github.com/ciphera-net/pulse-ce/releases"
	postURLPrefix  = "https://github.com/ciphera-net/pulse-ce/releases/"
	imageURLPrefix = "" // no picture: clean drops every lead's screenshot
)

// communityNotes is the release notes document, in the docs feed's shape (version 1). A release adds its post here
// when it is cut (Community Edition plan, Phase 6); the first release ships it with no posts.
//
//go:embed community_notes.json
var communityNotes []byte

// ForEdition is where this build's What's new reads its posts: the release notes shipped in the image. url and client
// are Cloud's and go unused. A notes document that does not read is an error, so the server refuses to start rather
// than show a panel that says nothing is new.
func ForEdition(string, *http.Client) (Source, error) {
	notes, err := NewNotes(communityNotes)
	if err != nil {
		return nil, fmt.Errorf("whats new: the release notes shipped in the image: %w", err)
	}
	return notes, nil
}
