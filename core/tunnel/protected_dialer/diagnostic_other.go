//go:build !linux

package protected_dialer

import "net"

func diagRetrans(net.Conn) int { return -1 }
