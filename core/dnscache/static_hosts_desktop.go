//go:build (linux && !android) || (darwin && !ios)

package dnscache

import (
	"context"
	"net"
)

const (
	platformStaticHostsEnabled = true
	staticHostsPath            = "/etc/hosts"
)

func platformStaticHostLookup(ctx context.Context, host string) ([]net.IPAddr, error) {
	return lookupStaticHost(ctx, staticHostsPath, host)
}
