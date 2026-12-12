package pagedecaywatch

import (
	"os"
	"strings"
	"testing"
)

// jobSource returns job.go's source with COMMENTS STRIPPED.
//
// 🔴 THE STRIPPING IS NOT OPTIONAL. A source-text assertion matches the prose
// ABOUT a rule as readily as a violation of it, and this file's comments discuss
// the exact code shapes the tests forbid. On 16-09-2026 iris's Cerberus
// visibility guard went red on a doc comment that quoted SQL in markdown
// backticks — documenting the rule broke the rule's own test. This avoids that
// by construction.
//
// It also asserts the stripper did not eat the file, because a guard that reads
// an empty string passes everything.
func jobSource(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("job.go")
	if err != nil {
		t.Fatalf("read job.go: %v", err)
	}
	var b strings.Builder
	inBlock := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case inBlock:
			if strings.Contains(trimmed, "*/") {
				inBlock = false
			}
			continue
		case strings.HasPrefix(trimmed, "/*"):
			if !strings.Contains(trimmed, "*/") {
				inBlock = true
			}
			continue
		case strings.HasPrefix(trimmed, "//"):
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	out := b.String()
	// Guard on the guard: the stripper must leave real code behind, and must
	// have removed something.
	if !strings.Contains(out, "func (j *Job) RunOnce(") {
		t.Fatal("the comment stripper ate job.go — every source assertion would pass vacuously")
	}
	if strings.Contains(out, "THE SAME PAGE ON A LATER DAY IS NOT NEWS") {
		t.Fatal("the comment stripper removed nothing — source assertions would match prose")
	}
	return out
}
