//go:build windows

package trusttunnel

import (
	"errors"

	"golang.org/x/sys/windows"
)

func retryEndpointPairBind(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES)
}

// A connected UDP socket can remain bound to a retired network path.
// Winsock then rejects every send on that socket with WSAEINVAL.
func staleEndpointUDP(err error) bool {
	return errors.Is(err, windows.WSAEINVAL)
}
