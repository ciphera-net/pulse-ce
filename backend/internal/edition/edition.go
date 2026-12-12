// Package edition says which Pulse a binary is: Cloud, the hosted service Ciphera runs, or the Community Edition
// that anyone can run on their own server (an internal note, §2.2).
//
// 🔑 THE ANSWER IS FIXED WHEN THE BINARY IS BUILT, never read from the environment. A plain `go build` is Cloud;
// `go build -tags community` is the Community Edition. Cloud stays the default on purpose: the build that must never
// come out wrong is the one a forgotten flag produces.
//
// PULSE_EDITION is only a cross-check (CheckEnv): a deployment states which edition it expects, and a binary of the
// other edition refuses to start. Cloud's deployments set nothing, and an empty value means Cloud, so a Community
// Edition binary placed in a Cloud pod stops at boot, and a Cloud binary started by the Community Edition's compose
// file (which sets PULSE_EDITION=community) stops too.
package edition

import (
	"fmt"
	"strings"
)

const (
	// Cloud is the hosted service Ciphera runs.
	Cloud = "cloud"
	// Community is the self-hosted Community Edition.
	Community = "community"
)

// IsCommunity reports whether this binary is the Community Edition.
func IsCommunity() bool { return Name == Community }

// IsCloud reports whether this binary is Cloud.
func IsCloud() bool { return Name == Cloud }

// CheckEnv compares the edition a deployment asks for (the value of PULSE_EDITION) with the one compiled into this
// binary. An empty value means Cloud. It returns an error when the value is not an edition, or names the other one.
func CheckEnv(value string) error {
	want := strings.ToLower(strings.TrimSpace(value))
	if want == "" {
		want = Cloud
	}
	if want != Cloud && want != Community {
		return fmt.Errorf("FATAL: PULSE_EDITION must be %q or %q, got %q", Cloud, Community, value)
	}
	if want != Name {
		return fmt.Errorf("FATAL: PULSE_EDITION asks for the %s edition, but this binary is the %s edition "+
			"(the Community Edition is built with -tags community)", want, Name)
	}
	return nil
}
