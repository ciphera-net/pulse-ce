package main

import (
	"math/rand"
	"net/netip"
	"reflect"
	"testing"
)

func mustPrefixes(t *testing.T, ss ...string) []netip.Prefix {
	t.Helper()
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func strs(ps []netip.Prefix) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	return out
}

// The hosting class minus the exclusions, written back as the fewest prefixes.
func TestHostingPrefixesSubtract(t *testing.T) {
	cases := []struct {
		name      string
		base, cut []string
		want      []string
	}{
		{"nothing cut", []string{"10.0.0.0/8"}, nil, []string{"10.0.0.0/8"}},
		{"a /16 out of a /8", []string{"10.0.0.0/8"}, []string{"10.1.0.0/16"},
			[]string{"10.0.0.0/16", "10.2.0.0/15", "10.4.0.0/14", "10.8.0.0/13", "10.16.0.0/12", "10.32.0.0/11", "10.64.0.0/10", "10.128.0.0/9"}},
		{"the whole range cut", []string{"192.0.2.0/24"}, []string{"192.0.2.0/23"}, nil},
		{"one Tor exit out of a /29", []string{"192.0.2.0/29"}, []string{"192.0.2.5/32"},
			[]string{"192.0.2.0/30", "192.0.2.4/32", "192.0.2.6/31"}},
		{"overlapping inputs merge", []string{"192.0.2.0/24", "192.0.2.128/25", "192.0.3.0/24"}, nil, []string{"192.0.2.0/23"}},
		{"a cut outside changes nothing", []string{"192.0.2.0/24"}, []string{"198.51.100.0/24"}, []string{"192.0.2.0/24"}},
		{"IPv6", []string{"2001:db8::/32"}, []string{"2001:db8:8000::/33"}, []string{"2001:db8::/33"}},
		{"both families at once", []string{"2001:db8::/32", "192.0.2.0/24"}, []string{"192.0.2.0/25"},
			[]string{"192.0.2.128/25", "2001:db8::/32"}},
	}
	for _, tc := range cases {
		got := strs(hostingPrefixes(mustPrefixes(t, tc.base...), mustPrefixes(t, tc.cut...)))
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Property: for any address, it is in the output exactly when a base prefix contains it and no cut
// prefix does, and the output's prefixes never overlap.
func TestHostingPrefixesMembership(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	randPrefix := func() netip.Prefix {
		b := [4]byte{198, 18, byte(rng.Intn(4)), byte(rng.Intn(256))}
		return netip.PrefixFrom(netip.AddrFrom4(b), 20+rng.Intn(13)).Masked()
	}
	for round := 0; round < 200; round++ {
		var base, cut []netip.Prefix
		for i := 0; i < 1+rng.Intn(6); i++ {
			base = append(base, randPrefix())
		}
		for i := 0; i < rng.Intn(8); i++ {
			cut = append(cut, randPrefix())
		}
		out := hostingPrefixes(base, cut)
		for i := 0; i < len(out); i++ {
			for j := i + 1; j < len(out); j++ {
				if out[i].Overlaps(out[j]) {
					t.Fatalf("round %d: %s overlaps %s", round, out[i], out[j])
				}
			}
		}
		for a := 0; a < 1024; a++ {
			addr := netip.AddrFrom4([4]byte{198, 18, byte(a >> 8), byte(a)})
			in := func(ps []netip.Prefix) bool {
				for _, p := range ps {
					if p.Contains(addr) {
						return true
					}
				}
				return false
			}
			if want := in(base) && !in(cut); in(out) != want {
				t.Fatalf("round %d: %s in output %v, want %v (base %v, cut %v, out %v)", round, addr, in(out), want, base, cut, out)
			}
		}
	}
}
