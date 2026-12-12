package edition

import (
	"strings"
	"testing"
)

// TestCheckEnv runs in both builds: `go test ./internal/edition/` checks Cloud, and
// `go test -tags community ./internal/edition/` checks the Community Edition (unit.yml runs both).
func TestCheckEnv(t *testing.T) {
	other := Community
	if Name == Community {
		other = Cloud
	}

	accepted := []string{Name, strings.ToUpper(Name), "  " + Name + " "}
	if Name == Cloud {
		// * An empty value is how every Cloud deployment runs today: it must keep meaning Cloud.
		accepted = append(accepted, "", "   ")
	}
	for _, v := range accepted {
		if err := CheckEnv(v); err != nil {
			t.Errorf("CheckEnv(%q) on the %s edition = %v, want nil", v, Name, err)
		}
	}

	refused := []string{other, "enterprise", "true"}
	if Name == Community {
		// * A Community Edition binary in a Cloud pod (no PULSE_EDITION at all) must stop at boot.
		refused = append(refused, "")
	}
	for _, v := range refused {
		if err := CheckEnv(v); err == nil {
			t.Errorf("CheckEnv(%q) on the %s edition = nil, want an error", v, Name)
		}
	}
}

func TestOneEditionAtATime(t *testing.T) {
	if IsCloud() == IsCommunity() {
		t.Fatalf("IsCloud() = %v and IsCommunity() = %v: exactly one must be true (Name = %q)", IsCloud(), IsCommunity(), Name)
	}
}
