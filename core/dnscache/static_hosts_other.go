//go:build (!linux || android) && (!darwin || ios)

package dnscache

import (
	"context"
	"net"
)

const platformStaticHostsEnabled = false

func platformStaticHostLookup(context.Context, string) ([]net.IPAddr, error) {
	return nil, nil
}
