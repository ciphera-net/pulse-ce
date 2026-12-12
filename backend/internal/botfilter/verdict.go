package botfilter

import (
	"crypto/sha1"
	"fmt"
)

// verdictNamespace is the UUIDv5 namespace of the per-rule verdict ids. It is fixed forever: changing
// it would orphan every stored hold's rule.
var verdictNamespace = [16]byte{0x6b, 0x1d, 0x0e, 0x2a, 0x9c, 0x44, 0x4f, 0x1b, 0x8e, 0x5a, 0x3d, 0x77, 0x21, 0xc0, 0x9f, 0x10}

// VerdictID is the fixed id a hold written by this rule carries, so the rule can be read back from
// a hold without a column for it: UUIDv5(verdictNamespace, "botfilter/"+rule), formatted the usual
// way. It is "" for None.
func (r Rule) VerdictID() string {
	if r == None {
		return ""
	}
	return verdictID(string(r))
}

// verdictID is UUIDv5(verdictNamespace, "botfilter/"+name), formatted the usual way.
func verdictID(name string) string {
	h := sha1.New()
	h.Write(verdictNamespace[:])
	h.Write([]byte("botfilter/" + name))
	var u [16]byte
	copy(u[:], h.Sum(nil))
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// manualName is the name behind ManualVerdictID. It is not a Rule and never becomes one.
const manualName = "manual"

// ManualVerdictID is the verdict id of a hold an operator placed by hand (cmd/botfilter-settle -hold), in the
// rules' namespace. No rule computes it, so the end-of-visit loop never writes it and never releases it: like a hold
// the previous system wrote, it stays until an operator gives the visit back.
func ManualVerdictID() string { return verdictID(manualName) }

// IsVerdictID reports whether id is one of this package's verdict ids: a rule's or the manual one. A hold with any
// other verdict id was written by the previous system.
func IsVerdictID(id string) bool {
	return id == ManualVerdictID() || RuleForVerdictID(id) != None
}

// RuleForVerdictID is the inverse of VerdictID: the rule whose holds carry id, or None when the id is
// not one of this package's (a hold written by the previous system).
func RuleForVerdictID(id string) Rule {
	for _, r := range Rules {
		if r.VerdictID() == id {
			return r
		}
	}
	return None
}
