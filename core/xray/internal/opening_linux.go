//go:build linux && !android

package internal

import (
	"context"
	"net"
	"sync/atomic"
	"time"

	"core/log"
	"core/xray/common"
	xctx "github.com/xtls/xray-core/common/ctx"
	"golang.org/x/sys/unix"
)

// Diagnostic branch only. These are encrypted socket I/O boundaries, not TLS
// records. No addresses, bytes, payload lengths or host names are collected.
type openingSocket struct {
	*ownedTCPConn
	start         time.Time
	connected     time.Time
	flow          uint32
	reads, writes ioMarks
	reported      atomic.Bool
}

type ioMarks struct {
	count atomic.Uint32
	at    [6]atomic.Int64
}

func (m *ioMarks) note(start time.Time) {
	if m.count.Load() >= uint32(len(m.at)) {
		return
	}
	if i := m.count.Add(1) - 1; i < uint32(len(m.at)) {
		m.at[i].Store(time.Since(start).Microseconds() + 1)
	}
}

func traceEndpointOpening(ctx context.Context, conn net.Conn, start time.Time) net.Conn {
	tcp, ok := conn.(*ownedTCPConn)
	if !ok || tcp == nil {
		return conn
	}
	return &openingSocket{ownedTCPConn: tcp, start: start, connected: time.Now(), flow: uint32(xctx.IDFromContext(ctx))}
}

func (c *openingSocket) Read(p []byte) (int, error) {
	n, err := c.TCPConn.Read(p)
	if n > 0 {
		c.reads.note(c.start)
	}
	return n, err
}

func (c *openingSocket) Write(p []byte) (int, error) {
	n, err := c.TCPConn.Write(p)
	if n > 0 {
		c.writes.note(c.start)
	}
	return n, err
}

func (c *openingSocket) fields() map[string]any {
	f := map[string]any{"xray_flow": c.flow, "start_ms": c.start.UnixMilli(), "connected_us": c.connected.Sub(c.start).Microseconds(), "tcp_info_available": false}
	for name, marks := range map[string]*ioMarks{"read": &c.reads, "write": &c.writes} {
		for i := range marks.at {
			if v := marks.at[i].Load(); v > 0 {
				f[name+string(rune('1'+i))+"_us"] = v - 1
			}
		}
	}
	if raw, err := c.TCPConn.SyscallConn(); err == nil {
		var info *unix.TCPInfo
		if e := raw.Control(func(fd uintptr) { info, err = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO) }); e == nil && err == nil && info != nil {
			f["tcp_info_available"] = true
			f["tcp_total_retransmits"] = info.Total_retrans
			f["tcp_rtt_us"] = info.Rtt
		}
	}
	return f
}

func (c *openingSocket) Close() error {
	if c.reported.CompareAndSwap(false, true) {
		owner := c.socket.owner
		budget := &owner.normalTraces
		if time.Since(c.start) >= time.Second {
			budget = &owner.slowTraces
		}
		if budget.Add(1) <= 64 {
			fields := c.fields()
			err := c.ownedTCPConn.Close()
			log.Info(common.Category, "endpoint socket timing", fields)
			return err
		}
	}
	return c.ownedTCPConn.Close()
}
