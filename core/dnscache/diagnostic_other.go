//go:build !linux

package dnscache

import "net"

func diagRetrans(net.Conn) int { return -1 }
