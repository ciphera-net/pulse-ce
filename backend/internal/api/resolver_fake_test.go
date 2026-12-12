package api

import (
	"context"
	"net"
	"net/netip"
)

// ssResolver is a fake DNS resolver: each host answers the addresses listed for it, an unlisted host is not found.
type ssResolver map[string][]string

func (r ssResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	addrs, ok := r[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	out := []netip.Addr{}
	for _, a := range addrs {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}
