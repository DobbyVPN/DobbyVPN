//go:build windows

package mieru

import (
	"core/protocol"
	"core/routing"
	"errors"
	"golang.org/x/sys/windows"
	"net/netip"
	"strings"
)

func init() {
	labRoute = func(cfg *protocol.MieruConfig) func() pathKey {
		dst, err := netip.ParseAddr(cfg.Server)
		if err != nil || !strings.EqualFold(cfg.Transport, "udp") {
			return nil
		}
		return func() pathKey {
			r, err := routing.WindowsUnderlayForDestination(dst, 0)
			if err != nil || routing.ValidateWindowsUnderlay(r) != nil {
				return pathKey{}
			}
			source := routing.WindowsUnderlaySource(dst, r)
			if !source.IsValid() || source.IsUnspecified() {
				return pathKey{}
			}
			return pathKey{luid: r.LUID, gateway: r.NextHop, source: source}
		}
	}
	pathLost = func(err error) bool {
		return errors.Is(err, windows.WSAENETUNREACH) || errors.Is(err, windows.WSAENETDOWN)
	}
}
