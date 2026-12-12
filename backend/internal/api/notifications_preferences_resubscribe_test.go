//go:build !community

// Re-subscribe: turning email back on in Pulse settings must also clear the
// unsubscribe held by relay.
//
// The two stores hold the same intent and neither can see the other. Relay
// suppresses by (email, category) when a recipient uses the RFC 8058 link;
// Iris stores one boolean per category and the settings page renders only that
// half. Without the clear, a person who unsubscribes and later switches email
// back on is unreachable forever from a screen that says the mail is on.
package api

import "testing"

// doc builds an irisPrefDoc from {category_id: email}. Written out rather than
// hand-rolling the anonymous struct at every call site.
func doc(cats map[string]bool) *irisPrefDoc {
	d := &irisPrefDoc{}
	for id, email := range cats {
		d.Categories = append(d.Categories, struct {
			CategoryID string `json:"category_id"`
			Email      bool   `json:"email"`
		}{CategoryID: id, Email: email})
	}
	return d
}

// TestReEnablesEmailBooleans_OnlyOnTheTransition.
//
// 🔑 THE SAFETY ARGUMENT IS THE WHOLE TEST. Clearing whenever the SAVED state
// merely contains an email-on category would resurrect mail a person
// deliberately stopped, on any unrelated save, from a screen that never
// mentions the unsubscribe. Only a move from off to on is an affirmative
// "I want this again".
//
// Both documents come from Iris — prev from the read before the write, next
// from the PUT's own re-read — so both sides are the STORED truth and a
// refused or partially applied write cannot look like a re-enable.
func TestReEnablesEmailBooleans_OnlyOnTheTransition(t *testing.T) {
	cases := []struct {
		name string
		prev map[string]bool
		next map[string]bool
		want bool
	}{
		{
			name: "false to true is a re-enable",
			prev: map[string]bool{"site": false},
			next: map[string]bool{"site": true},
			want: true,
		},
		{
			name: "a category absent from the previous document counts as not-emailed, so switching it on is a re-enable",
			prev: map[string]bool{},
			next: map[string]bool{"team": true},
			want: true,
		},
		{
			// The case that makes this a transition check rather than a state
			// check: nothing about email changed, so an unsubscribe must stand.
			name: "true to true is not a re-enable — email was already on",
			prev: map[string]bool{"site": true, "billing": true},
			next: map[string]bool{"site": true, "billing": true},
			want: false,
		},
		{
			name: "false to false is not a re-enable",
			prev: map[string]bool{"site": false},
			next: map[string]bool{"site": false},
			want: false,
		},
		{
			name: "true to false is not a re-enable",
			prev: map[string]bool{"site": true},
			next: map[string]bool{"site": false},
			want: false,
		},
		{
			name: "one category re-enabled among several unchanged still counts",
			prev: map[string]bool{"site": true, "team": false},
			next: map[string]bool{"site": true, "team": true},
			want: true,
		},
		{
			name: "turning one off while another stays on is not a re-enable",
			prev: map[string]bool{"site": true, "team": true},
			next: map[string]bool{"site": true, "team": false},
			want: false,
		},
		{
			name: "no categories at all",
			prev: map[string]bool{},
			next: map[string]bool{},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reEnablesEmailBooleans(doc(tc.prev), doc(tc.next)); got != tc.want {
				t.Errorf("reEnablesEmailBooleans = %v, want %v", got, tc.want)
			}
		})
	}
}
