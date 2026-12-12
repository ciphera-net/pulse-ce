// Package ipclass answers one question about a client IP — datacenter, mobile carrier,
// residential, or unknown — and then forgets the address.
//
// WHAT IT REPLACES AND WHY. The incumbent is a //go:embed of 2,530 CIDRs, linear-scanned per
// request, IPv4-only, refreshed by redeploying, and BOOLEAN — so everything unlisted is silently
// "residential", including the CGNAT pools that egress a customer's real audience. It is TRUE on
// 3 of 1,258 non-NULL rows in five months.
//
// Three changes, each with a reason:
//
//   - FOUR VALUES, NOT A BOOLEAN. `unknown` is not `residential`. The carrier list will be
//     incomplete at launch — realistically the top couple of hundred operators by observed
//     traffic, Pakistani, Indian and Gulf first — so an unlisted network has to land somewhere
//     that means nothing rather than somewhere that means "a person". That is what makes the
//     incomplete side the harmless side, by construction.
//   - LONGEST-PREFIX MATCH over netip.Prefix, not a linear scan over net.IPNet. It makes IPv6 a
//     non-issue and it makes the specific answer win: a mobile carrier's /20 inside a
//     transit /12 is the answer that matters.
//   - A REFRESHABLE ARTEFACT with an embedded last-known-good fallback, rather than a constant
//     that changes only when someone redeploys.
//
// SOVEREIGNTY, because this is the kind of dependency that quietly becomes a US service in the
// request path. The artefact is assembled AT BUILD TIME from RIPE NCC RIS BGP dumps and RIR
// delegated-extended statistics (Amsterdam, EU) plus providers' own published range files. It is
// a file, mounted into the pod. There is NO third-party lookup service in the request path, and
// MaxMind, IPinfo, IP2Location and every per-request IP-intelligence API are explicitly rejected.
// DB-IP's corporate jurisdiction is unverified and it is not to be used until somebody checks.
package ipclass

import (
	"bufio"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ciphera/pulse-backend/internal/cerberus/classify"
)

// FormatRev is the artefact format version. Bumped when the FILE SHAPE changes, never when its
// contents do — a loader that cannot tell those apart will happily read next year's format as this
// year's and produce confident nonsense.
const FormatRev = 1

// Table is an immutable prefix table. Swapped atomically; never mutated in place.
type Table struct {
	// entries are sorted by prefix length DESCENDING, so the first containing prefix is the
	// longest. Simple, allocation-free at lookup, and fast enough at this size — a binary trie
	// would be the right answer at 10x the entries and is not the right answer at 3k.
	entries []entry
	builtAt time.Time
	rev     int
}

type entry struct {
	prefix netip.Prefix
	class  classify.ASNClass
}

// Lookup returns the class of an address, and never stores it.
//
// An unparseable or empty address is `unknown`, not `residential`. There is a real temptation to
// treat "we could not tell" as "probably a person", and it is exactly wrong: the rules read this
// column, and a rule that sees `residential` believes something was established.
func (t *Table) Lookup(addr string) classify.ASNClass {
	if t == nil || len(t.entries) == 0 {
		return classify.ASNUnknown
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return classify.ASNUnknown
	}
	ip = ip.Unmap()
	for i := range t.entries {
		if t.entries[i].prefix.Contains(ip) {
			return t.entries[i].class
		}
	}
	return classify.ASNUnknown
}

// Len is the number of prefixes.
func (t *Table) Len() int {
	if t == nil {
		return 0
	}
	return len(t.entries)
}

// BuiltAt is when the artefact was assembled.
func (t *Table) BuiltAt() time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.builtAt
}

// Parse reads the artefact format:
//
//	# format_rev: 1
//	# built_at: 2026-08-10T00:00:00Z
//	1.2.3.0/24	datacenter
//	2001:db8::/32	mobile_carrier
//
// A documented, sorted, versioned `prefix<TAB>class` file with a header. Deliberately plain text:
// it diffs, it greps, and an adopter can produce one without running our build.
func Parse(r io.Reader) (*Table, error) {
	t := &Table{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "#") {
			if err := t.parseHeader(text); err != nil {
				return nil, fmt.Errorf("line %d: %w", line, err)
			}
			continue
		}
		fields := strings.Fields(text)
		if len(fields) != 2 {
			return nil, fmt.Errorf("line %d: expected `prefix<TAB>class`, got %q", line, text)
		}
		p, err := netip.ParsePrefix(fields[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		class := classify.ASNClass(fields[1])
		if !class.Valid() {
			return nil, fmt.Errorf("line %d: %q is not a network class", line, fields[1])
		}
		// * `unknown` in the FILE would be a prefix asserting that nothing is known about it,
		// * which is not a fact anyone can establish. Absence already means unknown.
		if class == classify.ASNUnknown {
			return nil, fmt.Errorf("line %d: `unknown` is the absence of an entry, not an entry", line)
		}
		t.entries = append(t.entries, entry{prefix: p.Masked(), class: class})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if t.rev != FormatRev {
		return nil, fmt.Errorf("artefact declares format_rev %d, this build reads %d", t.rev, FormatRev)
	}
	if len(t.entries) == 0 {
		return nil, fmt.Errorf("artefact contains no prefixes — a table that classifies nothing would silently mark the whole internet `unknown`")
	}

	// * Longest prefix first. Both families sort together: Contains already rejects a v4 address
	// * against a v6 prefix, so mixing them costs correctness nothing and keeps one slice.
	sort.SliceStable(t.entries, func(i, j int) bool {
		return t.entries[i].prefix.Bits() > t.entries[j].prefix.Bits()
	})
	return t, nil
}

func (t *Table) parseHeader(line string) error {
	body := strings.TrimSpace(strings.TrimPrefix(line, "#"))
	k, v, ok := strings.Cut(body, ":")
	if !ok {
		return nil // an ordinary comment
	}
	k, v = strings.TrimSpace(k), strings.TrimSpace(v)
	switch k {
	case "format_rev":
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("format_rev %q is not a number", v)
		}
		t.rev = n
	case "built_at":
		ts, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return fmt.Errorf("built_at %q is not RFC3339", v)
		}
		t.builtAt = ts
	}
	return nil
}

// ParseFile reads an artefact from disk.
func ParseFile(path string) (*Table, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

// --- the live table -------------------------------------------------------

var current atomic.Pointer[Table]

// Current returns the table in force. It is never nil after Init; before Init it returns an empty
// table whose Lookup answers `unknown` for everything, which is the safe answer rather than the
// convenient one.
func Current() *Table {
	if t := current.Load(); t != nil {
		return t
	}
	return &Table{}
}

// Swap installs a new table. The pointer swap is atomic and readers never see a half-built table,
// which is why the table is immutable rather than mutated in place under a lock.
func Swap(t *Table) { current.Store(t) }

// LoadResult is what an attempted load did, for the caller to log and count.
type LoadResult struct {
	Table   *Table
	Source  string
	Entries int
	BuiltAt time.Time
	// Rejected is set when a candidate artefact parsed but was refused. The previous table stays
	// in force. This is the field that distinguishes "we kept the old data on purpose" from "the
	// load silently did nothing".
	Rejected string
}

// LoadFrom parses `path` and installs it if it is acceptable, keeping the current table if not.
//
// 🔑 A SHRINK IS A REJECTION, NOT A WARNING. A truncated fetch produces a valid, parseable, much
// smaller artefact — and installing it would reclassify most of the internet as `unknown`,
// silently, with every downstream rule reading the result as "nothing established". More than a
// 20% drop against the table in force is refused; the previous table stays, and the caller counts
// it. There is no version of "load whatever we got" that is safe here.
func LoadFrom(path string) (LoadResult, error) {
	t, err := ParseFile(path)
	if err != nil {
		return LoadResult{Source: path}, err
	}
	res := LoadResult{Table: t, Source: path, Entries: t.Len(), BuiltAt: t.BuiltAt()}

	if prev := current.Load(); prev != nil && prev.Len() > 0 {
		if float64(t.Len()) < 0.8*float64(prev.Len()) {
			res.Rejected = fmt.Sprintf("candidate has %d prefixes against %d in force (>20%% drop) — refusing to install a probably-truncated table",
				t.Len(), prev.Len())
			res.Table = prev
			return res, nil
		}
	}
	Swap(t)
	return res, nil
}

// writeStringFile is a tiny helper used by the tests to build artefacts on disk. It lives here
// rather than in the test so that the file-writing path and the file-reading path share a package
// and cannot drift on line endings.
func writeStringFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}
