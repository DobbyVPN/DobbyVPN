package outline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	socks5 "github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/bufferpool"
	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"

	"core/auth"
	"core/common"
	"core/dnscache"
	"core/log"
	"core/protocol"
	"core/tunnel/protected_dialer"
)

// Windows needs real server reachability to try the next DNS address family.
const forceTCPDNSForPlatform = runtime.GOOS == "android" || runtime.GOOS == "linux" ||
	runtime.GOOS == "darwin" || runtime.GOOS == "ios"

const (
	networkTCP = "tcp"
	nilString  = "<nil>"
)

// Share the library's normal TCP copy buffer size across device replacements.
var socksCopyBuffers = bufferpool.NewPool(32 * 1024)

type OutlineDevice struct {
	mu            sync.Mutex
	closeMu       sync.Mutex
	connections   map[*ownedConn]struct{}
	workers       sync.WaitGroup
	activeWorkers atomic.Int64
	ctx           context.Context
	cancel        context.CancelFunc
	closing       bool
	listener      net.Listener
	proxyAddr     string
	streamDialer  transport.StreamDialer
	packetDialer  transport.PacketDialer
	websocket     bool
	hasTCPPath    bool
	hasUDPPath    bool
	ipv6          ipv6Capability
	dnsRequests   chan struct{}
	legNotice     *common.NoticeBudget
}

func NewOutlineDevice(ctx context.Context, transportConfig string, dnsCache *dnscache.Cache) (*OutlineDevice, error) {
	if dnsCache == nil {
		return nil, errors.New("DNS cache is required")
	}
	providers := protected_dialer.NewOutlineProviders(ctx, dnsCache, registerPendingStreamConn)

	sd, err := configurl.New[transport.StreamDialer](ctx, providers, transportConfig)
	if err != nil {
		log.Errorf(Category, "outline client: failed to create stream dialer websocket=%v tcpPath=%v err=%v", strings.Contains(transportConfig, "ws:"), strings.Contains(transportConfig, "tcp_path="), err)
		return nil, err
	}

	pd, err := configurl.New[transport.PacketDialer](ctx, providers, transportConfig)
	if err != nil {
		log.Errorf(Category, "outline client: failed to create packet dialer websocket=%v udpPath=%v err=%v", strings.Contains(transportConfig, "ws:"), strings.Contains(transportConfig, "udp_path="), err)
		return nil, err
	}

	isWebSocket := strings.Contains(transportConfig, "ws:")
	hasTCPPath := strings.Contains(transportConfig, "tcp_path=")
	hasUDPPath := strings.Contains(transportConfig, "udp_path=")

	log.Debugf(Category,
		"outline client: transport summary len=%d websocket=%v tcpPath=%v udpPath=%v streamDialer=%T packetDialer=%T",
		len(transportConfig),
		isWebSocket,
		hasTCPPath,
		hasUDPPath,
		sd,
		pd,
	)
	ownerContext, cancel := context.WithCancel(ctx)
	od := &OutlineDevice{
		ctx: ownerContext, cancel: cancel, connections: make(map[*ownedConn]struct{}),
		streamDialer: sd,
		packetDialer: pd,
		websocket:    isWebSocket,
		hasTCPPath:   hasTCPPath,
		hasUDPPath:   hasUDPPath,
		dnsRequests:  make(chan struct{}, 64),
		legNotice:    common.NewNoticeBudget(proxyLegNoticeLimit),
	}

	username, password := auth.GenerateRandomAuth(), auth.GenerateRandomAuth()
	server := socks5.NewServer(
		socks5.WithBufferPool(socksCopyBuffers),
		socks5.WithGPool(od),
		socks5.WithResolver(od),
		socks5.WithCredential(socks5.StaticCredentials{username: password}),
		socks5.WithDial(od.handleDial),
		socks5.WithAssociateHandle(od.handleAssociate),
		socks5.WithLogger(socksLogger{device: od}),
	)

	lc := net.ListenConfig{}

	listener, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		return nil, err
	}

	od.listener = listener
	od.proxyAddr = protocol.LocalSOCKSAddr(username, password, listener.Addr().String())

	_ = od.Submit(func() {
		log.Debugf(Category, "SOCKS5 started on %s", od.proxyAddr)
		if err := server.Serve(ownedListener{Listener: listener, owner: od}); err != nil {
			if errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "use of closed network connection") {
				log.Debugf(Category, "SOCKS5 stopped on %s: closed", od.proxyAddr)
			} else {
				log.Errorf(Category, "SOCKS5 stopped unexpectedly on %s: %v", od.proxyAddr, err)
			}
		} else {
			log.Debugf(Category, "SOCKS5 stopped on %s: nil error", od.proxyAddr)
		}
	})

	return od, nil
}

type socksLogger struct {
	device *OutlineDevice
}

// recordProxyLegDial reports a failed dial through the proxy leg. A dial the
// device itself ended (context cancelled or connection closed) stays at debug
// and outside the budget, matching the tunnel's routine dial handling.
func (d *OutlineDevice) recordProxyLegDial(ctx context.Context, addr string, err error) {
	record := log.Debugf
	if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
		ok, exhaustedNow := d.legNotice.Take()
		if ok {
			record = log.Warnf
		}
		if exhaustedNow {
			log.Warnf(Category, "[SOCKS5 TCP] proxy leg diagnostics suppressed after %d records", proxyLegNoticeLimit)
		}
	}
	record(Category, "[SOCKS5 TCP] proxy leg end dst=%s class=dial direction=dial bytesUp=0 bytesDown=0 initiator=unknown leg=proxy reason=%s err=%v",
		addr, common.StreamErrorClass(err), err)
}

func (l socksLogger) Errorf(format string, args ...interface{}) {
	// The upstream logger has only Errorf and also uses it for normal UDP
	// association creation. Classify at this adapter, retaining the exact text.
	if format == "client want to used addr %v, listen addr: %s" {
		log.Debugf(Category, "[SOCKS5 internal] "+format, args...)
		return
	}
	msg := fmt.Sprintf(format, args...)
	if strings.Contains(msg, "chacha20poly1305: message authentication failed") && l.device != nil {
		log.Errorf(Category,
			"[SOCKS5 internal][auth_error websocket=%v tcpPath=%v udpPath=%v packetDialer=%T] %s",
			l.device.websocket,
			l.device.hasTCPPath,
			l.device.hasUDPPath,
			l.device.packetDialer,
			msg,
		)
		return
	}
	for _, arg := range args {
		if err, ok := arg.(error); ok && routineStreamEnd(err) {
			log.Debugf(Category, "[SOCKS5 internal] "+format, args...)
			return
		}
	}
	log.Warnf(Category, "[SOCKS5 internal] %s", msg)
}

func (d *OutlineDevice) handleDial(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := d.dialContext(ctx)
	defer cancel()

	start := time.Now()

	host, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)
	if host == "" || port == 0 {
		log.Warnf(Category, "[SOCKS5 DIAL WARN] network=%s addr=%s parsedHost=%s parsedPort=%d", network, addr, host, port)
	}

	switch network {

	case networkTCP:
		scope := newPendingStreamConnScope(ctx)
		ctx = context.WithValue(ctx, streamConnScopeContextKey{}, scope)
		defer scope.discard()

		trace := protected_dialer.NewTiming()
		ctx = protected_dialer.WithOutlineTiming(ctx, trace)
		conn, err := d.streamDialer.DialStream(ctx, addr)
		trace.Mark("outline_stream")
		if err == nil && !scope.handoff() {
			_ = conn.Close()
			err = ctx.Err()
			if err == nil {
				err = net.ErrClosed
			}
			err = fmt.Errorf("stream dial completed after its pending connection was canceled: %w", err)
		}
		if err != nil {
			writeLog := log.Errorf
			if errors.Is(ctx.Err(), context.Canceled) {
				writeLog = log.Debugf
			}
			// The protected dialer logs each actual transport endpoint. A
			// composable transport does not have one immutable server address.
			writeLog(Category, "[SOCKS5 TCP] dial ended dst=%s elapsed=%s ctxErr=%v cause=%s err=%v", addr, time.Since(start), ctx.Err(), contextCause(ctx), err)
			d.recordProxyLegDial(ctx, addr, err)
			return nil, fmt.Errorf("StreamDialer failed for %s: %w", addr, err)
		}

		return d.track(&proxyLegConn{timing: trace, Conn: conn, dst: addr, noticed: d.legNotice})

	case "udp":
		// Some platform resolvers did not receive replies through otherwise
		// healthy Outline UDP transports in qualification, while their TCP retry
		// path was reliable. Keep the standards-compliant fallback scoped by OS.
		if forceTCPDNSForPlatform && port == 53 {
			log.Debugf(Category, "[SOCKS5 DNS] returning truncated DNS addr=%s", addr)

			return d.track(newTruncatedDNSConn())
		}
		scope := newPendingStreamConnScope(ctx)
		ctx = context.WithValue(ctx, streamConnScopeContextKey{}, scope)
		defer scope.discard()

		conn, err := d.packetDialer.DialPacket(ctx, addr)
		if err == nil && !scope.handoff() {
			_ = conn.Close()
			err = ctx.Err()
			if err == nil {
				err = net.ErrClosed
			}
		}
		if err != nil {
			writeLog := log.Errorf
			if errors.Is(ctx.Err(), context.Canceled) {
				writeLog = log.Debugf
			}
			writeLog(Category, "[SOCKS5 UDP] dial ended dst=%s elapsed=%s ctxErr=%v cause=%s err=%v", addr, time.Since(start), ctx.Err(), contextCause(ctx), err)
			return nil, fmt.Errorf("PacketDialer failed for %s: %w", addr, err)
		}

		return d.track(conn)
	}

	err := fmt.Errorf("unsupported network %s", network)
	log.Errorf(Category, "[SOCKS5 ERROR] dst=%s elapsed=%s err=%v", addr, time.Since(start), err)
	return nil, err
}

func contextCause(ctx context.Context) string {
	if ctx == nil {
		return nilString
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause.Error()
	}
	return nilString
}

type truncatedDNSConn struct {
	mu      sync.Mutex
	ready   *sync.Cond
	pending []byte
	readErr error
	closed  bool
}

func newTruncatedDNSConn() net.Conn {
	c := &truncatedDNSConn{}
	c.ready = sync.NewCond(&c.mu)
	return c
}

func (c *truncatedDNSConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.pending) == 0 && c.readErr == nil && !c.closed {
		c.ready.Wait()
	}
	if c.readErr != nil {
		err := c.readErr
		c.readErr = nil
		return 0, err
	}
	if len(c.pending) == 0 && c.closed {
		return 0, io.EOF
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	if len(c.pending) == 0 {
		c.ready.Broadcast()
	}
	return n, nil
}

func (c *truncatedDNSConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.pending) != 0 && !c.closed {
		c.ready.Wait()
	}
	if c.closed {
		return 0, net.ErrClosed
	}
	if len(b) < 12 {
		c.readErr = errors.New("invalid dns packet")
		c.ready.Broadcast()
		return len(b), nil
	}
	c.pending = append(c.pending[:0], b...)
	// Return one synthetic DNS response for this request. The SOCKS UDP relay
	// reads until EOF/error, so replaying the same response on every Read would
	// create an unbounded local packet-feedback loop.
	c.pending[2] |= 0x80 // response
	c.pending[2] |= 0x02 // truncated: retry using TCP
	c.pending[6] = 0
	c.pending[7] = 0
	c.ready.Broadcast()
	return len(b), nil
}

func (c *truncatedDNSConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.pending = nil
	c.ready.Broadcast()
	c.mu.Unlock()
	return nil
}
func (c *truncatedDNSConn) LocalAddr() net.Addr                { return nil }
func (c *truncatedDNSConn) RemoteAddr() net.Addr               { return nil }
func (c *truncatedDNSConn) SetDeadline(t time.Time) error      { return nil }
func (c *truncatedDNSConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *truncatedDNSConn) SetWriteDeadline(t time.Time) error { return nil }

// Open implements protocol.ProtocolDevice. The SOCKS5 server is already started
// by NewOutlineDevice, so this is a no-op.
func (d *OutlineDevice) Open() error {
	if d == nil {
		return errors.New("outline device is not initialized")
	}
	return nil
}

func (d *OutlineDevice) GetProxyAddr() string {
	if d == nil {
		return ""
	}
	return d.proxyAddr
}
