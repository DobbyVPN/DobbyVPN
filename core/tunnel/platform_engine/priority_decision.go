package platform_engine

import "net/netip"

// No competing equal prefixes are allowed, even if current route costs differ.
// A later change of the other interface cost must not reverse the ordering.
type priorityRoute struct {
	prefix               netip.Prefix
	own, local, redirect bool
}

func mayPrioritize(base windowsMetric, lowest uint32, dns []netip.Addr, routes []priorityRoute) bool {
	if !base.automatic || lowest <= 1 || base.value < lowest || len(dns) != 2 {
		return false
	}
	seen := map[netip.Prefix]bool{}
	counts := map[netip.Prefix]int{}
	halves := 0
	for _, r := range routes {
		if !r.prefix.IsValid() || !r.prefix.Addr().Is4() {
			return false
		}
		counts[r.prefix]++
		if r.own {
			seen[r.prefix] = true
			switch {
			case r.redirect && r.prefix.Bits() == 1:
				halves++
			case !r.local:
				return false
			}
		}
		if r.prefix.Bits() > 1 && (r.prefix.Contains(dns[0]) || r.prefix.Contains(dns[1])) {
			return false
		}
	}
	for p := range seen {
		if counts[p] != 1 {
			return false
		}
	}
	return halves == 2
}
