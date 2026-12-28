package protected_dialer

import (
	"golang.org/x/sys/unix"
	"net"
)

func diagRetrans(conn net.Conn) int {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return -1
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return -1
	}
	count := -1
	if raw.Control(func(fd uintptr) {
		info, e := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		if e == nil {
			count = int(info.Total_retrans)
		}
	}) != nil {
		return -1
	}
	return count
}
