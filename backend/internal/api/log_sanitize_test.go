package api

import "testing"

// * gin.LogFormatterParams.Path carries the raw query string, and the public
// * share-link flow accepts ?password=… — so anything not redacted here lands in
// * stdout and then Loki for the full retention window.
func TestSanitizeLogPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "path without a query is untouched",
			in:   "/api/v1/sites/abc/dashboard",
			want: "/api/v1/sites/abc/dashboard",
		},
		{
			name: "the share-link password never survives",
			in:   "/api/v1/public/sites/abc/dashboard?password=hunter2",
			want: "/api/v1/public/sites/abc/dashboard?password=[REDACTED]",
		},
		{
			name: "parameter names are kept, every value is redacted",
			in:   "/api/v1/sites/abc/stats?period=7d&interval=day&password=hunter2",
			want: "/api/v1/sites/abc/stats?period=[REDACTED]&interval=[REDACTED]&password=[REDACTED]",
		},
		{
			name: "a value containing = is fully redacted, not partially",
			in:   "/x?token=abc=def=ghi",
			want: "/x?token=[REDACTED]",
		},
		{
			name: "valueless flags have nothing to leak",
			in:   "/x?debug&verbose",
			want: "/x?debug&verbose",
		},
		{
			name: "empty query is dropped rather than left dangling",
			in:   "/x?",
			want: "/x",
		},
		{
			name: "empty value still redacts so the shape is uniform",
			in:   "/x?password=",
			want: "/x?password=[REDACTED]",
		},
		{
			name: "a second ? belongs to the value, not the path",
			in:   "/x?redirect=/y?z=1",
			want: "/x?redirect=[REDACTED]",
		},
		{
			name: "empty path",
			in:   "",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeLogPath(tc.in); got != tc.want {
				t.Errorf("sanitizeLogPath(%q)\n  got  %q\n  want %q", tc.in, got, tc.want)
			}
		})
	}
}

// * Belt-and-braces: whatever the parsing rules, a known secret value must never
// * appear in the output. Catches a future refactor that preserves the table above
// * by accident but reintroduces the leak through a new code path.
func TestSanitizeLogPath_NeverEmitsASecretValue(t *testing.T) {
	const secret = "sup3r-s3cret-value"
	inputs := []string{
		"/a?password=" + secret,
		"/a?x=1&password=" + secret,
		"/a?password=" + secret + "&x=1",
		"/a?PASSWORD=" + secret,
		"/a?api_key=" + secret,
		"/a?nested=/b?password=" + secret,
	}
	for _, in := range inputs {
		got := sanitizeLogPath(in)
		if contains(got, secret) {
			t.Errorf("sanitizeLogPath(%q) = %q — leaked the secret value", in, got)
		}
	}
}

func contains(haystack, needle string) bool {
	if len(needle) == 0 || len(haystack) < len(needle) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
