package protected_dialer

import (
	"encoding/binary"
	"golang.org/x/sys/windows"
	"net"
)

func init() { tcpInfo527 = socketInfo527 }
func socketInfo527(c net.Conn) (int, int) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return -1, -1
	}
	raw, e := tc.SyscallConn()
	if e != nil {
		return -1, -1
	}
	// SIO_TCP_INFO, TCP_INFO_v0 from mstcpip.h. Missing data stays unknown.
	var version [4]byte
	var info [88]byte
	var n uint32
	err := raw.Control(func(fd uintptr) {
		e = windows.WSAIoctl(windows.Handle(fd), 0xd8000027, &version[0], 4, &info[0], 88, &n, nil, 0)
	})
	if err != nil || e != nil || n < 85 {
		return -1, -1
	}
	return int(info[84]), int(binary.LittleEndian.Uint32(info[20:24]))
}
