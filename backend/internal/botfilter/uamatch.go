package botfilter

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
)

// patternSet matches a user agent against ~1,500 crawler patterns in microseconds.
//
// WHY NOT ONE BIG REGEXP. Go's regexp has no lazy DFA: an alternation of 1,500 patterns runs on the
// NFA simulation and costs about 3 ms per user agent, on every ingest request. Nine in ten patterns
// are plain text, and nearly every other one requires some plain text to appear. So each pattern is
// indexed by a 3-byte window of a literal it requires; one pass over the user agent finds the few
// candidates whose literal is present, and only those are verified. Patterns with no required
// literal go to one small regexp that always runs.
type patternSet struct {
	index  map[[3]byte][]candidate
	always *regexp.Regexp // patterns with no usable required literal; nil when there are none
}

type candidate struct {
	literal string         // the required literal, which starts at the indexed window
	re      *regexp.Regexp // nil when the pattern IS the literal
}

func compilePatterns(patterns []string) (*patternSet, error) {
	ps := &patternSet{index: map[[3]byte][]candidate{}}
	var rest []string
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", p, err)
		}
		parsed, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", p, err)
		}
		parsed = parsed.Simplify()
		if lit, ok := pureLiteral(parsed); ok && len(lit) >= 3 {
			ps.add(candidate{literal: lit})
			continue
		}
		if lit := requiredLiteral(parsed); len(lit) >= 3 {
			ps.add(candidate{literal: lit, re: re})
			continue
		}
		rest = append(rest, "(?:"+p+")")
	}
	if len(rest) > 0 {
		re, err := regexp.Compile(strings.Join(rest, "|"))
		if err != nil {
			return nil, err
		}
		ps.always = re
	}
	return ps, nil
}

func (ps *patternSet) add(c candidate) {
	var k [3]byte
	copy(k[:], c.literal[:3])
	ps.index[k] = append(ps.index[k], c)
}

// match reports whether any pattern matches s.
func (ps *patternSet) match(s string) bool {
	var k [3]byte
	for i := 0; i+3 <= len(s); i++ {
		copy(k[:], s[i:i+3])
		for _, c := range ps.index[k] {
			if !strings.HasPrefix(s[i:], c.literal) {
				continue
			}
			if c.re == nil || c.re.MatchString(s) {
				return true
			}
		}
	}
	return ps.always != nil && ps.always.MatchString(s)
}

// pureLiteral reports whether r matches exactly one case-sensitive string, and returns it.
func pureLiteral(r *syntax.Regexp) (string, bool) {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 {
			return "", false
		}
		return string(r.Rune), true
	case syntax.OpConcat:
		var b strings.Builder
		for _, s := range r.Sub {
			lit, ok := pureLiteral(s)
			if !ok {
				return "", false
			}
			b.WriteString(lit)
		}
		return b.String(), true
	case syntax.OpCapture:
		return pureLiteral(r.Sub[0])
	}
	return "", false
}

// requiredLiteral returns the longest case-sensitive literal that every match of r must contain, or
// "" when there is none it can prove. Only the top-level concatenation is examined: a literal inside
// an alternation, a repetition or an optional part is not required.
func requiredLiteral(r *syntax.Regexp) string {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 {
			return ""
		}
		return string(r.Rune)
	case syntax.OpCapture:
		return requiredLiteral(r.Sub[0])
	case syntax.OpConcat:
		best := ""
		var run strings.Builder
		flush := func() {
			if run.Len() > len(best) {
				best = run.String()
			}
			run.Reset()
		}
		for _, s := range r.Sub {
			if lit, ok := pureLiteral(s); ok {
				run.WriteString(lit)
				continue
			}
			flush()
			if lit := requiredLiteral(s); len(lit) > len(best) {
				best = lit
			}
		}
		flush()
		return best
	case syntax.OpPlus:
		return requiredLiteral(r.Sub[0])
	}
	return ""
}
