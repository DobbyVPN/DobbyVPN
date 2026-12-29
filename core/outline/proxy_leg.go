package outline

import (
	"net"
	"sync/atomic"

	"core/common"
	"core/log"
	"core/tunnel/protected_dialer"
)

// proxyLegNoticeLimit bounds the proxy-leg records one device emits before
// they drop to debug.
const proxyLegNoticeLimit = 20

// proxyLegConn observes the proxy-side leg of one SOCKS stream so a server
// reset or timeout is recorded with its destination, direction, bytes and
// reason. Read and Write forward the result untouched.
type proxyLegConn struct {
	timing *protected_dialer.Timing
	net.Conn
	dst     string
	noticed *common.NoticeBudget
	first   atomic.Bool
	up      atomic.Int64
	down    atomic.Int64
}

func (c *proxyLegConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.timing.First(true, n, err)
	if n > 0 {
		c.down.Add(int64(n))
	}
	c.noticeError("read", err)
	return n, err
}

func (c *proxyLegConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.timing.First(false, n, err)
	if n > 0 {
		c.up.Add(int64(n))
	}
	c.noticeError("write", err)
	return n, err
}

// CloseRead and CloseWrite keep the transport's half-close contract through
// the wrapper: the SOCKS relay type-asserts the interface on the connection it
// returns, and an embedded-only wrapper would silently answer it with ErrUnsupported.
func (c *proxyLegConn) CloseRead() error {
	if reader, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return reader.CloseRead()
	}
	return nil
}

func (c *proxyLegConn) CloseWrite() error {
	if writer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return writer.CloseWrite()
	}
	return nil
}

func (c *proxyLegConn) noticeError(direction string, err error) {
	if err == nil {
		return
	}
	class := common.StreamErrorClass(err)
	if class == common.StreamClassFin || class == common.StreamClassClosed {
		return
	}
	if !c.first.CompareAndSwap(false, true) {
		return
	}
	ok, exhaustedNow := c.noticed.Take()
	record := log.Warnf
	if !ok {
		record = log.Debugf
	}
	record(Category, "[SOCKS5 TCP] proxy leg end dst=%s class=%s direction=%s bytesUp=%d bytesDown=%d initiator=upstream leg=proxy reason=%s err=%v",
		c.dst, class, direction, c.up.Load(), c.down.Load(), class, err)
	if exhaustedNow {
		log.Warnf(Category, "[SOCKS5 TCP] proxy leg diagnostics suppressed after %d records", proxyLegNoticeLimit)
	}
}

// routineStreamEnd reports a stream end the structured proxy-leg or tunnel
// records already cover, so the dependency's own line can stay at debug.
func routineStreamEnd(err error) bool {
	switch common.StreamErrorClass(err) {
	case common.StreamClassFin, common.StreamClassRST, common.StreamClassTimeout, common.StreamClassClosed:
		return true
	}
	return false
}

// routineUDPFailure keeps UDP failure classification unchanged: resets and
// closed sockets are routine; timeouts are not.
func routineUDPFailure(err error) bool {
	switch common.StreamErrorClass(err) {
	case common.StreamClassRST, common.StreamClassClosed:
		return true
	}
	return false
}
