package routing

import "net/netip"

func dnsOrder(got []netip.Addr, expected []string) string {
	if len(got) != len(expected) {
		return "different"
	}
	for i, a := range got {
		if a.Unmap().String() != expected[i] {
			return "different"
		}
	}
	return "match"
}

func order910(own, other uint64) string {
	if own == other {
		return "tie"
	}
	if own < other {
		return "owned"
	}
	return "other"
}
