//go:build !windows

package dnscache

import "net"

func addSlowTCPInfo(_ *net.TCPConn, _ map[string]any) {}
