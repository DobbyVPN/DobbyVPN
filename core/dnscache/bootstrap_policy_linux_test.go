//go:build linux && !android

package dnscache

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxBootstrapRejectsSharedResolverPolicies(t *testing.T) {
	for _, test := range []struct {
		name   string
		native bool
		server linuxDNSServer
	}{
		{name: "validation", native: true},
		{name: "encryption", native: true},
		{name: "tls-port", server: linuxDNSServer{Port: 853}},
		{name: "tls-name", server: linuxDNSServer{Name: "dns.example"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, address := range []string{"192.0.2.53", "2001:db8::53"} {
				ip := netip.MustParseAddr(address)
				family := unix.AF_INET
				if ip.Is6() {
					family = unix.AF_INET6
				}
				server := test.server
				server.Family = int32(family)
				server.Address = ip.AsSlice()
				link := linuxDNSLink{native: test.native}
				if err := link.setServers([]linuxDNSServer{server}); err != nil {
					t.Fatal(err)
				}
				resolve, err := linuxBootstrapResolver(link, 1)
				if err == nil || resolve != nil {
					t.Fatalf("unsupported policy authorized a resolver: %v", err)
				}
			}
		})
	}
	link := linuxDNSLink{servers: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.53:53")}}
	if resolve, err := linuxBootstrapResolver(link, 1); err != nil || resolve == nil {
		t.Fatalf("plain policy unavailable: %v", err)
	}
}

func TestUnsupportedLinuxPolicyCannotUseRememberedEndpoint(t *testing.T) {
	cache := New()
	defer cache.Close()
	native := false
	queries := 0
	cache.SetResolverSource(func(context.Context) (string, Resolver, error) {
		link := linuxDNSLink{native: native}
		_, err := linuxBootstrapResolver(link, 1)
		if err != nil {
			return "", nil, err
		}
		return "plain", func(context.Context, string) ([]net.IPAddr, error) {
			queries++
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}, nil
		}, nil
	})
	if _, err := cache.ResolveServerAddresses(context.Background(), "endpoint.example"); err != nil {
		t.Fatal(err)
	}
	native = true
	if addresses, err := cache.ResolveServerAddresses(context.Background(), "endpoint.example"); err == nil || len(addresses) != 0 {
		t.Fatalf("unsupported policy used remembered answer: %v %v", addresses, err)
	}
	if queries != 1 {
		t.Fatal("unsupported policy emitted a query")
	}
}
