package api

import "testing"

// The platform id is free text in the column and is echoed straight back into
// the install panel, so the shape is constrained here rather than trusted from
// the client. The registry itself is deliberately NOT allowlisted — a new
// platform must not need a backend deploy.
func TestValidFrameworkID(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{"registry id", "nextjs", true},
		{"with digits", "vue3", true},
		{"with dash", "ruby-on-rails", true},
		{"with underscore", "some_platform", true},
		{"with dot", "next.js", true},
		{"empty clears the selection", "", true},
		{"max length", string(make([]byte, 0, 40)) + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", true},

		{"too long", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", false},
		{"uppercase", "NextJS", false},
		{"space", "next js", false},
		{"path traversal", "../etc/passwd", false},
		{"html", "<script>", false},
		{"quote", `next"js`, false},
		{"sql-ish", "nextjs; DROP TABLE sites", false},
		{"unicode", "nextjsé", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validFrameworkID(tc.input); got != tc.want {
				t.Fatalf("validFrameworkID(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}
