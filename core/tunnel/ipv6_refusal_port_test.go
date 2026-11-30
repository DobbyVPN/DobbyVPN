package tunnel

import (
	"context"
	"net/netip"
	"runtime"
	"testing"

	"core/iprange"
)

// An IPv6 DNS server listed in ExcludeIPs while the profile has no IPv6: on
// macOS DNS stays on the tunnel even to an excluded address, so a query to it
// is refused at once like any tunnelled IPv6 destination; other traffic to the
// same address keeps its direct route. Elsewhere the excluded address is
// direct for DNS as well.
func TestExcludedIPv6DNSServerIsRefusedWhereDNSStaysOnTheTunnel(t *testing.T) {
	resolver := netip.MustParseAddr("2620:fe::fe")
	excluded := iprange.New([]iprange.Range{iprange.PrefixRange(netip.PrefixFrom(resolver, 128))})
	policy, err := ResolveBypassPolicyWithResolver(context.Background(), excluded, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	policy = policy.WithIPv6Availability(func() bool { return true })
	if policy.RefusesIPv6(netip.AddrPortFrom(resolver, 443)) {
		t.Fatal("non-DNS traffic to an excluded address keeps its direct route")
	}
	dnsOnTunnel := runtime.GOOS == "darwin"
	if got := policy.RefusesIPv6(netip.AddrPortFrom(resolver, 53)); got != dnsOnTunnel {
		t.Fatalf("DNS to the excluded IPv6 server refused=%t, want %t on %s", got, dnsOnTunnel, runtime.GOOS)
	}
}
