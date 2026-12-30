package dnscache

import (
	"encoding/binary"
	"net"

	"golang.org/x/sys/windows"
)

// Read-only SIO_TCP_INFO, version 0 (mstcpip.h). A missing or truncated
// response must never be reported as zero SYN retransmissions.
func addSlowTCPInfo(conn *net.TCPConn, fields map[string]any) {
	const sioTCPInfo = 0xd8000027
	fields["tcp_info_available"] = false
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	var version [4]byte
	var info [88]byte
	var n uint32
	var queryErr error
	err = raw.Control(func(fd uintptr) {
		queryErr = windows.WSAIoctl(windows.Handle(fd), sioTCPInfo, &version[0], uint32(len(version)), &info[0], uint32(len(info)), &n, nil, 0)
	})
	if err != nil || queryErr != nil || n < uint32(len(info)) {
		return
	}
	fields["tcp_info_available"] = true
	fields["tcp_syn_retransmits"] = int(info[84])
	fields["tcp_rtt_us"] = binary.LittleEndian.Uint32(info[20:24])
}
