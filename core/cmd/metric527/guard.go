package main

import "net/netip"

type routeFact struct {
	prefix             netip.Prefix
	own, local, onlink bool
	metric             uint32
	cost               func() uint64
}

// The decision returns only a fixed label. Never log the prefix or resolver.
func guard(base, lowest uint32, dns []netip.Addr, routes []routeFact) string {
	if lowest <= 1 || base != lowest {
		return "no-tie"
	}
	have := false
	halves := 0
	for _, r := range routes {
		p := r.prefix
		if r.own {
			if p.Bits() == 1 && r.metric == 0 && r.onlink {
				halves++
			} else if !r.local {
				if p.Bits() == 1 {
					return "unexpected-split-route"
				}
				return "extra-tunnel-route"
			}
			for _, s := range routes {
				if !s.own && s.prefix == p {
					cost := s.cost()
					if cost > uint64(r.metric) && cost-uint64(r.metric) <= 0xffffffff && competes(uint32(cost-uint64(r.metric)), 5, base) {
						if p.Addr().IsMulticast() {
							return "competing-multicast"
						}
						if p.Addr() == netip.MustParseAddr("255.255.255.255") {
							return "competing-broadcast"
						}
						if r.local {
							return "competing-local"
						}
						return "competing-split"
					}
				}
			}
		}
		for _, a := range dns {
			if a.Unmap().Is4() {
				have = true
				if p.Bits() > 1 && p.Contains(a.Unmap()) {
					return "specific-dns-route"
				}
			}
		}
	}
	if halves != 2 {
		return "missing-split"
	}
	if !have {
		return "no-ipv4-resolver"
	}
	return "eligible"
}
