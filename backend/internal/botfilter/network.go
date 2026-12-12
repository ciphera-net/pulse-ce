package botfilter

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// span is an inclusive range of addresses, as 128-bit numbers (IPv4 is mapped into IPv6 space, so
// one table answers both families).
type span struct{ lo, hi [2]uint64 }

func less(a, b [2]uint64) bool { return a[0] < b[0] || (a[0] == b[0] && a[1] < b[1]) }

// addrKey is a's 128-bit number. As16 maps IPv4 into ::ffff:0:0/96, so both families share one table.
func addrKey(a netip.Addr) [2]uint64 {
	b := a.As16()
	return [2]uint64{binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])}
}

func prefixSpan(p netip.Prefix) span {
	p = p.Masked()
	bits := p.Bits()
	if p.Addr().Is4() {
		bits += 96
	}
	lo := addrKey(p.Addr())
	hi := lo
	host := 128 - bits
	// * Set the host bits of hi: the low 64 bits first, then the high word.
	if host >= 64 {
		hi[1] = ^uint64(0)
		if host > 64 {
			hi[0] |= (uint64(1) << uint(host-64)) - 1
		}
	} else if host > 0 {
		hi[1] |= (uint64(1) << uint(host)) - 1
	}
	return span{lo, hi}
}

// network is a sorted set of non-overlapping spans with a binary-search lookup.
type network struct {
	spans   []span
	builtAt time.Time
	source  string
}

// contains reports whether a is in the set. An invalid address is never in it.
func (n *network) contains(a netip.Addr) bool {
	if n == nil || !a.IsValid() {
		return false
	}
	k := addrKey(a)
	i := sort.Search(len(n.spans), func(i int) bool { return !less(n.spans[i].hi, k) })
	return i < len(n.spans) && !less(k, n.spans[i].lo)
}

// parseNetwork reads the network artefact: '# key: value' header lines (built_at is RFC3339), then
// 'prefix<TAB>class' lines. Only class "datacenter" is kept; other classes are ignored, so the file
// can carry more than this package reads.
func parseNetwork(r io.Reader, source string) (*network, error) {
	n := &network{source: source}
	var spans []span
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	line := 0
	for sc.Scan() {
		line++
		t := strings.TrimSpace(sc.Text())
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#") {
			k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(t, "#")), ":")
			if ok && strings.TrimSpace(k) == "built_at" {
				ts, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
				if err != nil {
					return nil, fmt.Errorf("line %d: built_at %q is not RFC3339", line, strings.TrimSpace(v))
				}
				n.builtAt = ts.UTC()
			}
			continue
		}
		prefix, class, _ := strings.Cut(t, "\t")
		if strings.TrimSpace(class) != "datacenter" {
			continue
		}
		p, err := netip.ParsePrefix(strings.TrimSpace(prefix))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		spans = append(spans, prefixSpan(p))
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	n.spans = mergeSpans(spans)
	return n, nil
}

// mergeSpans sorts spans and joins the ones that overlap or touch.
func mergeSpans(in []span) []span {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool { return less(in[i].lo, in[j].lo) })
	out := []span{in[0]}
	for _, s := range in[1:] {
		last := &out[len(out)-1]
		next := last.hi
		next[1]++
		if next[1] == 0 {
			next[0]++
		}
		if !less(next, s.lo) || !less(last.hi, s.lo) {
			if less(last.hi, s.hi) {
				last.hi = s.hi
			}
			continue
		}
		out = append(out, s)
	}
	return out
}
