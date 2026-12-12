package database

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
)

// An imported utm_medium is normalised so Pulse's ONE channel classifier reads it: every medium the
// normalisation table maps to must be a value channelCaseExpr names, or the table normalises into a
// channel nothing recognises.
func TestImportUTMMediumTargetsAreClassified(t *testing.T) {
	for _, target := range vocab.UTMMediumTargets() {
		if target != strings.ToLower(target) {
			t.Errorf("medium target %q: the classifier compares LOWER(utm_medium)", target)
		}
		named := strings.Contains(channelCaseExpr, "'"+target+"'") ||
			strings.Contains(target, "email") && strings.Contains(channelCaseExpr, "LIKE '%%email%%'")
		if !named {
			t.Errorf("medium target %q is not a value channelCaseExpr classifies", target)
		}
	}
}
