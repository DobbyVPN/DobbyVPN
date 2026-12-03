//go:build linux && !android

package routing

import (
	"context"
	"errors"
	"net/netip"
)

// OpenLinuxResolverQuery cannot isolate one application's query in the shared
// resolver service. It fails without creating any temporary traffic permission.
//
// Deprecated: use backend-owned bootstrap sockets for supported DNS policies.
func OpenLinuxResolverQuery(context.Context, int, int, []netip.AddrPort) (func() error, error) {
	return nil, errors.New("shared resolver bootstrap permissions are unsupported")
}
