//go:build windows && nrptprototype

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
			return pathKey{r.LUID, r.NextHop}
		}
	}
	pathLost = func(err error) bool {
		return errors.Is(err, windows.WSAENETUNREACH) || errors.Is(err, windows.WSAENETDOWN)
	}
}
