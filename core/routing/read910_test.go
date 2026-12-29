package routing

import (
	"net/netip"
	"testing"
)

func TestRead910(t *testing.T) {
	a, b := netip.MustParseAddr("::ffff:192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	want := []string{"192.0.2.1", "192.0.2.2"}
	if dnsOrder([]netip.Addr{a, b}, want) != "match" || dnsOrder([]netip.Addr{b, a}, want) != "different" || dnsOrder(nil, want) != "different" {
		t.Fatal("normalization")
	}
	if order910(261, 261) != "tie" || order910(260, 261) != "owned" || order910(262, 261) != "other" {
		t.Fatal("route ranking")
	}
}
