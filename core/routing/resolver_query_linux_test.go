//go:build linux && !android

package routing

import (
	"context"
	"net/netip"
	"testing"
)

func TestSharedResolverPermissionAlwaysFailsClosed(t *testing.T) {
	// This must reject before touching interfaces, user accounts or nftables.
	for _, server := range []string{"192.0.2.53:53", "[2001:db8::53]:853"} {
		release, err := OpenLinuxResolverQuery(context.Background(), -1, 1, []netip.AddrPort{netip.MustParseAddrPort(server)})
		if err == nil || release != nil {
			t.Fatalf("shared-service permission granted for %s", server)
		}
	}
}
