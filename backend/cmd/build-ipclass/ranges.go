package main

import (
	"encoding/binary"
	"math/bits"
	"net/netip"
	"sort"
)

// The hosting class is built as address RANGES, not prefixes: the inputs overlap (a provider's /16 and
// a /24 inside it from an ASN), and the exclusions (iCloud Private Relay, consumer VPN exits, Tor exits,
// mobile carriers) cut holes in them. Ranges subtract cleanly; the result is written back as the
// smallest set of prefixes that covers exactly the addresses left (toPrefixes).
//
// Addresses are 128-bit numbers with IPv4 mapped into ::ffff:0:0/96, the way internal/botfilter's
// network table reads them, so one set of arithmetic serves both families.

type u128 struct{ hi, lo uint64 }

func (a u128) less(b u128) bool { return a.hi < b.hi || (a.hi == b.hi && a.lo < b.lo) }

func (a u128) add1() u128 {
	lo, c := bits.Add64(a.lo, 1, 0)
	return u128{a.hi + c, lo}
}

func (a u128) sub1() u128 {
	lo, b := bits.Sub64(a.lo, 1, 0)
	return u128{a.hi - b, lo}
}

func toU128(a netip.Addr) u128 {
	b := a.As16()
	return u128{binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])}
}

func fromU128(v u128) netip.Addr {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], v.hi)
	binary.BigEndian.PutUint64(b[8:], v.lo)
	return netip.AddrFrom16(b)
}

// addrRange is an inclusive range of addresses.
type addrRange struct{ first, last u128 }

// prefixRange is the range of addresses p covers.
func prefixRange(p netip.Prefix) addrRange {
	p = p.Masked()
	n := p.Bits()
	if p.Addr().Is4() {
		n += 96
	}
	first := toU128(p.Addr())
	last := first
	host := 128 - n
	switch {
	case host >= 64:
		last.lo = ^uint64(0)
		if host > 64 {
			last.hi |= (uint64(1) << uint(host-64)) - 1
		}
	case host > 0:
		last.lo |= (uint64(1) << uint(host)) - 1
	}
	return addrRange{first, last}
}

// mergeRanges sorts the ranges and joins those that overlap or touch.
func mergeRanges(in []addrRange) []addrRange {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool { return in[i].first.less(in[j].first) })
	out := []addrRange{in[0]}
	for _, r := range in[1:] {
		last := &out[len(out)-1]
		// * r starts at most one past last's end: they touch or overlap.
		if last.last == (u128{^uint64(0), ^uint64(0)}) || !last.last.add1().less(r.first) {
			if last.last.less(r.last) {
				last.last = r.last
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// subtractRanges returns the addresses of base that no range of cut contains. Both must be merged
// (sorted, non-overlapping); so is the result.
func subtractRanges(base, cut []addrRange) []addrRange {
	var out []addrRange
	j := 0
	for _, b := range base {
		cur := b.first
		done := false
		// * Skip the cuts that end before this range begins.
		for j < len(cut) && cut[j].last.less(b.first) {
			j++
		}
		for k := j; k < len(cut) && !b.last.less(cut[k].first); k++ {
			c := cut[k]
			if cur.less(c.first) {
				out = append(out, addrRange{cur, c.first.sub1()})
			}
			if !c.last.less(b.last) {
				done = true
				break
			}
			if !c.last.less(cur) {
				cur = c.last.add1()
			}
		}
		if !done {
			out = append(out, addrRange{cur, b.last})
		}
	}
	return out
}

// toPrefixes writes a range as the smallest set of prefixes covering exactly its addresses: from the
// start, the largest aligned block that still ends inside the range, then the next.
func toPrefixes(r addrRange) []netip.Prefix {
	var out []netip.Prefix
	cur := r.first
	for {
		// * The block size is limited by cur's alignment (its trailing zero bits) and by what is left.
		size := 128
		if tz := tzU128(cur); tz < size {
			size = tz
		}
		for size > 0 && r.last.less(rangeEnd(cur, size)) {
			size--
		}
		addr := fromU128(cur)
		bitsLen := 128 - size
		if addr.Is4In6() && bitsLen >= 96 {
			out = append(out, netip.PrefixFrom(addr.Unmap(), bitsLen-96))
		} else {
			out = append(out, netip.PrefixFrom(addr, bitsLen))
		}
		end := rangeEnd(cur, size)
		if !end.less(r.last) {
			return out
		}
		cur = end.add1()
	}
}

// rangeEnd is the last address of the block of 2^size addresses starting at start.
func rangeEnd(start u128, size int) u128 {
	switch {
	case size == 0:
		return start
	case size >= 128:
		return u128{^uint64(0), ^uint64(0)}
	case size >= 64:
		return u128{start.hi | ((uint64(1) << uint(size-64)) - 1), ^uint64(0)}
	default:
		return u128{start.hi, start.lo | ((uint64(1) << uint(size)) - 1)}
	}
}

func tzU128(v u128) int {
	if v.lo != 0 {
		return bits.TrailingZeros64(v.lo)
	}
	if v.hi != 0 {
		return 64 + bits.TrailingZeros64(v.hi)
	}
	return 128
}

// hostingPrefixes is the hosting class as prefixes: every range of base, minus every range of cut.
func hostingPrefixes(base, cut []netip.Prefix) []netip.Prefix {
	toRanges := func(ps []netip.Prefix) []addrRange {
		rs := make([]addrRange, 0, len(ps))
		for _, p := range ps {
			rs = append(rs, prefixRange(p))
		}
		return mergeRanges(rs)
	}
	var out []netip.Prefix
	for _, r := range subtractRanges(toRanges(base), toRanges(cut)) {
		out = append(out, toPrefixes(r)...)
	}
	return out
}
