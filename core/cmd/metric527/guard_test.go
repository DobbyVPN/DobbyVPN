package main

import (
	"net/netip"
	"testing"
)

func TestGuard(t *testing.T) {
	p := netip.MustParsePrefix
	routes := []routeFact{{prefix: p("0.0.0.0/1"), own: true, onlink: true}, {prefix: p("128.0.0.0/1"), own: true, onlink: true}}
	dns := []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	if guard(5, 5, dns, routes) != "eligible" || guard(5, 10, dns, routes) != "no-tie" || guard(5, 5, nil, routes) != "no-ipv4-resolver" || guard(5, 5, dns, routes[:1]) != "missing-split" {
		t.Fatal("baseline")
	}
	for _, c := range []struct {
		reason string
		r      routeFact
	}{
		{"unexpected-split-route", routeFact{own: true, prefix: p("0.0.0.0/1"), metric: 1}},
		{"extra-tunnel-route", routeFact{own: true, prefix: p("192.0.2.123/32")}},
		{"specific-dns-route", routeFact{prefix: p("192.0.2.0/24")}},
		{"competing-split", routeFact{prefix: p("0.0.0.0/1"), cost: func() uint64 { return 5 }}},
	} {
		if got := guard(5, 5, dns, append(routes, c.r)); got != c.reason {
			t.Errorf("%s != %s", got, c.reason)
		}
	}
	for prefix, want := range map[string]string{"224.0.0.0/4": "competing-multicast", "255.255.255.255/32": "competing-broadcast", "192.0.2.18/32": "competing-local"} {
		set := append(routes, routeFact{own: true, local: true, prefix: p(prefix), metric: 256}, routeFact{prefix: p(prefix), cost: func() uint64 { return 261 }})
		if got := guard(5, 5, dns, set); got != want {
			t.Error(got)
		}
		set[3].cost = func() uint64 { return 266 }
		if guard(5, 5, dns, set) != "eligible" || guard(10, 10, dns, set) != want {
			t.Fatal("boundary", want)
		}
	}
}
