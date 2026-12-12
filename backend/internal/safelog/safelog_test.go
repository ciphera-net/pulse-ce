package safelog

import "testing"

func TestScrub(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"email", "user signed up with alice@example.com", "user signed up with [REDACTED_EMAIL]"},
		{"ipv4", "request from 192.168.1.1", "request from [REDACTED_IP]"},
		{"ipv6 full", "request from 2001:0db8:85a3:0000:0000:8a2e:0370:7334", "request from [REDACTED_IP]"},
		{"jwt", "token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.abc123xyz", "token [REDACTED_JWT]"},
		{"no PII", "service started on port 8080", "service started on port 8080"},
		{"port in IPv4", "connected to 10.0.0.1:5432", "connected to [REDACTED_IP]:5432"},
		{"email at end", "sent to bob@company.co.uk", "sent to [REDACTED_EMAIL]"},
		{"multiple emails", "cc: a@x.com, b@y.com", "cc: [REDACTED_EMAIL], [REDACTED_EMAIL]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Scrub(c.in)
			if got != c.want {
				t.Errorf("Scrub(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestPrintf(t *testing.T) {
	// Smoke test — Printf shouldn't panic
	Printf("user %s logged in from %s", "alice@example.com", "192.168.1.1")
}
