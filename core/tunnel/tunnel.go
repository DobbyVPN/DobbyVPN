package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/proxy"
	"github.com/xjasonlyu/tun2socks/v2/proxy/proto"
	stackTunnel "github.com/xjasonlyu/tun2socks/v2/tunnel"
	"github.com/xjasonlyu/tun2socks/v2/tunnel/statistic"

	"core/common"
	"core/diagnostics"
	"core/dnscache"
	"core/log"
	"core/tunnel/platform_engine"
	"core/tunnel/protected_dialer"
)

var (
	engineMu              sync.Mutex
	activeEngine          *Engine
	activeFlowDiagnostics atomic.Pointer[DobbyProxy]
	stopOperationSequence atomic.Uint64
)

// ErrEngineBusy means another session currently owns tun2socks.  tun2socks
// itself is process-global, so replacing an owner here would disconnect an
// unrelated VPN session.
var ErrEngineBusy = fmt.Errorf("tun2socks engine is busy")

// Engine is the ownership handle for one tun2socks session.  Stop only tears
// down the engine if this handle still owns it, and is safe to call repeatedly.
//
// The underlying tun2socks package is process-global.  This handle makes that
// limitation explicit at the Dobby boundary instead of allowing a later start
// or stop request to affect a different lifecycle generation.
type Engine struct {
	mu                sync.RWMutex
	stopped           bool
	stopErr           error
	ifaceName         string
	proxy             *DobbyProxy
	router            *switchingProxy
	attempt           uint64
	networkSession    string
	networkGeneration uint64
	pressure          FlowPressure
	physicalRevision  uint64
	session           sessionTraffic

	// stopPlatform exists so ownership bookkeeping can be tested without a
	// real TUN device. Production handles use platform_engine.EngineStop.
	stopPlatform      func(context.Context) error
	stopAfter         func(time.Duration, func()) func() bool
	captureStopStacks func() ([]byte, bool, error)
}

const (
	udpAssociationIdleTimeout = 10 * time.Second
	flowProtocolTCP           = "tcp"
	flowProtocolUDP           = "udp"
	routeVPN                  = "VPN"
	routeDirect               = "DIRECT"
	initiatorApp              = "app"
	initiatorEngine           = "engine"
	initiatorUpstream         = "upstream"
	initiatorUnknown          = "unknown"
)

type DobbyProxy struct {
	vpn        proxy.Proxy
	direct     proxy.Proxy
	bypass     *BypassPolicy
	flows      flowOwner
	generation uint64
	udpRelay   *stackTunnel.Tunnel
	pendingUDP sync.Map // udpFlowKey -> *trackedUDPOrigin, pending handoff only

	activeTCP atomic.Int64
	activeUDP atomic.Int64
	peakTCP   atomic.Int64
	peakUDP   atomic.Int64

	tcpDialAttempt atomic.Uint64
	udpDialAttempt atomic.Uint64
	dnsTraces      atomic.Uint64
	udpIdleTimeout atomic.Uint64
	udpOrigins     atomic.Int32
	udpRefused     atomic.Uint64
	reclaiming     atomic.Bool
	session        *sessionTraffic
	notice         *common.NoticeBudget
}

type flowIdentity struct {
	generation uint64
	attempt    uint64
	protocol   string
	family     string
	route      string
	dest       string
}

func (id flowIdentity) String() string {
	return fmt.Sprintf("generation=%d protocol=%s attempt=%d family=%s route=%s dest=%s", id.generation, id.protocol, id.attempt, id.family, id.route, id.dest)
}

func logicalFamily(metadata *M.Metadata) string {
	ip := metadata.DstIP.Unmap()
	if ip.Is4() {
		return "ipv4"
	}
	if ip.Is6() {
		return "ipv6"
	}
	return initiatorUnknown
}

func (t *trafficCounter) observeRead(n int, err error, started time.Time, identity flowIdentity) {
	if elapsed, first := t.recordRead(n, started); first {
		log.Debugf(Category, "[Router] first downstream response %s bytes=%d elapsed=%s", identity, n, elapsed)
	}
	if err != nil && t.readError.CompareAndSwap(false, true) {
		log.Debugf(Category, "[Router] read terminal error %s err=%v", identity, err)
	}
}

func (t *trafficCounter) observeWrite(n int, err error, identity flowIdentity) {
	t.recordWrite(n)
	if err != nil && t.writeError.CompareAndSwap(false, true) {
		log.Debugf(Category, "[Router] write terminal error %s err=%v", identity, err)
	}
}

type tcpDNSClock struct {
	start       time.Time
	read, write sync.Once
}

func (c *trackedConn) traceDNSIO(stage string, began time.Time, n int, err error) {
	log.Infof(Category, "[Router] TCP DNS generation=%d attempt=%d stage=%s start_us=%d elapsed_us=%d bytes=%d error=%t", c.generation, c.attempt, stage, began.Sub(c.dnsClock.start).Microseconds(), time.Since(c.dnsClock.start).Microseconds(), n, err != nil)
}

// Diagnostic-only, bounded to initial VPN flows. Never retain packet data.
type httpsClock struct {
	start                          time.Time
	read, write, readEnd, writeEnd sync.Once
}

// Only classify the beginning of the first read. A short read is inconclusive.
func responsePrefix(b []byte) string {
	if len(b) < 5 {
		return "short"
	}
	if string(b[:5]) == "HTTP/" {
		return "http_prefix"
	}
	if b[1] != 3 || b[2] > 4 {
		return "unknown"
	}
	switch b[0] {
	case 20:
		return "tls_ccs_prefix"
	case 21:
		return "tls_alert_prefix"
	case 22:
		return "tls_handshake_prefix"
	case 23:
		return "tls_data_prefix"
	}
	return "unknown"
}

func (c *trackedConn) traceHTTPS(stage string, began time.Time, n int, err error, prefix string) {
	class := "ok"
	if err != nil {
		class = common.StreamErrorClass(err)
	}
	log.Infof(Category, "[Router] HTTPS generation=%d attempt=%d stage=%s start_us=%d elapsed_us=%d bytes=%d result=%s prefix=%s", c.generation, c.attempt, stage, began.Sub(c.https.start).Microseconds(), time.Since(c.https.start).Microseconds(), n, class, prefix)
}

type trackedConn struct {
	https     *httpsClock
	dnsClock  *tcpDNSClock
	tracePort uint16
	net.Conn
	route      string
	dest       string
	generation uint64
	attempt    uint64
	family     string
	started    time.Time
	release    func() int64
	mu         sync.Mutex
	closed     bool
	owner      *flowOwner
	closeErr   error
	traffic    trafficCounter
	lastIO     atomic.Int64
	terminal   atomic.Uint32
	notice     *common.NoticeBudget
}

const (
	streamNoticeBytes = 1 << 20 // a clean stream this large is worth a note
	streamNoticeLimit = 20      // noteworthy records one generation may emit

	// Explicit values: the zero value must mean "no observation", even though
	// this const block also holds the non-zero notice sizes.
	terminalNone     uint32 = 0
	terminalAppFin   uint32 = 1
	terminalUpstream uint32 = 2 // followed by an index into terminalClasses
)

// terminalClasses maps an upstream observation to its compact terminal code.
var terminalClasses = []string{common.StreamClassFin, common.StreamClassRST, common.StreamClassTimeout, common.StreamClassClosed, common.StreamClassError}

const (
	terminalClassFin = iota
	terminalClassRST
	terminalClassTimeout
	terminalClassClosed
	terminalClassError
)

func terminalUpstreamCode(class string) uint32 {
	switch class {
	case common.StreamClassFin:
		return terminalUpstream + terminalClassFin
	case common.StreamClassRST:
		return terminalUpstream + terminalClassRST
	case common.StreamClassTimeout:
		return terminalUpstream + terminalClassTimeout
	case common.StreamClassClosed:
		return terminalUpstream + terminalClassClosed
	default:
		return terminalUpstream + terminalClassError
	}
}

// noteTerminal records the first meaningful stream ending without allocating
// on the error path. An engine seal attributes socket teardown errors to the
// engine; a peer reset or timeout is never replaced by later close events.
func (c *trackedConn) noteTerminal(err error) {
	if err == nil {
		return
	}
	class := common.StreamErrorClass(err)
	if class == common.StreamClassClosed {
		return
	}
	c.noteUpstreamEnd(class)
}

func (c *trackedConn) noteUpstreamEnd(class string) {
	next := terminalUpstreamCode(class)
	for {
		current := c.terminal.Load()
		if current >= terminalUpstream || (current == terminalAppFin && class == common.StreamClassFin) {
			return
		}
		if c.terminal.CompareAndSwap(current, next) {
			return
		}
	}
}

func (c *trackedConn) noteAppFin() {
	c.terminal.CompareAndSwap(terminalNone, terminalAppFin)
}

func (c *trackedConn) ending() (initiator, class string) {
	if current := c.terminal.Load(); current >= terminalUpstream {
		return initiatorUpstream, terminalClasses[current-terminalUpstream]
	} else if current == terminalAppFin {
		return initiatorApp, common.StreamClassFin
	}
	if c.owner != nil && c.owner.isSealed() {
		return initiatorEngine, common.StreamClassClosed
	}
	// No read, write or half-close observation explains this close.
	return initiatorUnknown, common.StreamClassClosed
}

func (c *trackedConn) leg() string {
	if c.route == routeDirect {
		return "direct"
	}
	return "local_socks"
}

func (c *trackedConn) identity() flowIdentity {
	return flowIdentity{c.generation, c.attempt, flowProtocolTCP, c.family, c.route, c.dest}
}

func (c *trackedConn) Read(b []byte) (int, error) {
	var began time.Time
	if c.dnsClock != nil || c.https != nil {
		began = time.Now()
	}
	n, err := c.Conn.Read(b)
	if d := c.dnsClock; d != nil {
		d.read.Do(func() { c.traceDNSIO("first_read", began, n, err) })
	}
	if h := c.https; h != nil {
		if n > 0 {
			h.read.Do(func() { c.traceHTTPS("first_read", began, n, err, responsePrefix(b[:n])) })
		}
		if err != nil {
			h.readEnd.Do(func() { c.traceHTTPS("end_read", began, n, err, "none") })
		}
	}
	if n > 0 && runtime.GOOS == iosPlatform {
		c.lastIO.Store(time.Since(flowClock).Nanoseconds())
	}
	c.traffic.observeRead(n, err, c.started, c.identity())
	c.noteTerminal(err)
	return n, err
}

func (c *trackedConn) Write(b []byte) (int, error) {
	var began time.Time
	if c.dnsClock != nil || c.https != nil {
		began = time.Now()
	}
	n, err := c.Conn.Write(b)
	if d := c.dnsClock; d != nil {
		d.write.Do(func() { c.traceDNSIO("first_write", began, n, err) })
	}
	if h := c.https; h != nil {
		if n > 0 {
			h.write.Do(func() { c.traceHTTPS("first_write", began, n, err, "none") })
		}
		if err != nil {
			h.writeEnd.Do(func() { c.traceHTTPS("end_write", began, n, err, "none") })
		}
	}
	if n > 0 && runtime.GOOS == iosPlatform {
		c.lastIO.Store(time.Since(flowClock).Nanoseconds())
	}
	c.traffic.observeWrite(n, err, c.identity())
	c.noteTerminal(err)
	return n, err
}

func (c *trackedConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	log.Debugf(Category, "[Router] TCP close begin %s", c.identity())
	initiator, class := c.ending()
	c.closeErr = c.Conn.Close()
	if c.closeErr != nil && !errors.Is(c.closeErr, net.ErrClosed) {
		if c.owner != nil {
			c.owner.release(c, c.closeErr)
		}
		log.Errorf(Category, "[Router] TCP close failed %s lifetime=%s %s initiator=%s class=%s leg=%s err=%v", c.identity(), time.Since(c.started), c.traffic.summary(), initiator, class, c.leg(), c.closeErr)
		return c.closeErr
	}
	c.closed, c.closeErr = true, nil
	active := c.release()
	if c.owner != nil {
		c.owner.release(c, nil)
	}
	// A small FIN on the local SOCKS leg can accompany a failed TLS
	// handshake. Retain its counters even when the close is debug-only.
	if c.tracePort != 0 {
		log.Infof(Category, "[Router] TCP 443 generation=%d attempt=%d source_port=%d stage=closed lifetime_us=%d %s initiator=%s class=%s", c.generation, c.attempt, c.tracePort, time.Since(c.started).Microseconds(), c.traffic.summary(), initiator, class)
	}
	record := func(logf func(string, string, ...any)) {
		logf(Category, "[Router] TCP closed %s lifetime=%s %s initiator=%s class=%s leg=%s activeTCP=%d", c.identity(), time.Since(c.started), c.traffic.summary(), initiator, class, c.leg(), active)
	}
	switch class {
	case common.StreamClassRST, common.StreamClassTimeout, common.StreamClassError:
		if ok, exhaustedNow := c.notice.Take(); ok {
			record(log.Infof)
		} else {
			record(log.Debugf)
			if exhaustedNow {
				log.Infof(Category, "[Router] stream diagnostics suppressed after %d records generation=%d", streamNoticeLimit, c.generation)
			}
		}
	case "fin", "closed":
		if c.traffic.total() >= streamNoticeBytes {
			record(log.Infof)
		} else {
			record(log.Debugf)
		}
	default:
		record(log.Debugf)
	}
	return nil
}

func (c *trackedConn) CloseRead() error {
	if conn, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return conn.CloseRead()
	}
	return errors.ErrUnsupported
}

func (c *trackedConn) CloseWrite() error {
	if conn, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		if err := conn.CloseWrite(); err != nil {
			return err
		}
		c.noteAppFin()
		return nil
	}
	return errors.ErrUnsupported
}

// Log only stage boundaries on a bounded number of VPN DNS associations.
// Never record payloads, query names, server addresses or raw errors here.
type dnsTrace struct {
	dialLog             time.Duration
	generation, attempt uint64
	port                uint16
	start               time.Time
	read, write         sync.Once
}

func (d *dnsTrace) record(stage string, n int, err error) {
	log.Infof(Category, "[Router] UDP DNS generation=%d attempt=%d source_port=%d stage=%s elapsed_us=%d bytes=%d error=%t", d.generation, d.attempt, d.port, stage, time.Since(d.start).Microseconds(), n, err != nil)
}

type trackedPacketConn struct {
	dns *dnsTrace
	net.PacketConn
	route      string
	dest       string
	generation uint64
	attempt    uint64
	family     string
	traffic    trafficCounter
	started    time.Time
	release    func() int64
	mu         sync.Mutex
	closed     bool
	closeErr   error
}

func (c *trackedPacketConn) identity() flowIdentity {
	return flowIdentity{c.generation, c.attempt, flowProtocolUDP, c.family, c.route, c.dest}
}

func (c *trackedPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, address, err := c.PacketConn.ReadFrom(b)
	if c.dns != nil && (n > 0 || err != nil) {
		c.dns.read.Do(func() { c.dns.record("first_read", n, err) })
	}
	c.traffic.observeRead(n, err, c.started, c.identity())
	return n, address, err
}

func (c *trackedPacketConn) WriteTo(b []byte, address net.Addr) (int, error) {
	var started time.Time
	if c.dns != nil {
		started = time.Now()
	}
	n, err := c.PacketConn.WriteTo(b, address)
	if d := c.dns; d != nil {
		d.write.Do(func() {
			log.Infof(Category, "[Router] UDP DNS generation=%d attempt=%d source_port=%d stage=first_write elapsed_us=%d bytes=%d error=%t dial_log_us=%d write_start_us=%d write_duration_us=%d", d.generation, d.attempt, d.port, time.Since(d.start).Microseconds(), n, err != nil, d.dialLog.Microseconds(), started.Sub(d.start).Microseconds(), time.Since(started).Microseconds())
		})
	}
	c.traffic.observeWrite(n, err, c.identity())
	return n, err
}

func (c *trackedPacketConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	log.Debugf(Category, "[Router] UDP close begin %s", c.identity())
	c.closeErr = c.PacketConn.Close()
	if c.closeErr != nil && !errors.Is(c.closeErr, net.ErrClosed) {
		log.Errorf(Category, "[Router] UDP close failed %s lifetime=%s %s err=%v", c.identity(), time.Since(c.started), c.traffic.summary(), c.closeErr)
		return c.closeErr
	}
	c.closed, c.closeErr = true, nil
	active := c.release()
	log.Debugf(Category, "[Router] UDP closed %s lifetime=%s %s activeUDP=%d", c.identity(), time.Since(c.started), c.traffic.summary(), active)
	return nil
}

type idlePacketConn struct {
	net.PacketConn
	timeout       time.Duration
	timer         *time.Timer
	route         string
	dest          string
	identity      flowIdentity
	onIdleTimeout func() uint64
	mu            sync.Mutex
	lastTouch     time.Time
	lastReset     time.Time
	closed        bool
	closeErr      error
	owner         *flowOwner
}

func newIdlePacketConn(conn net.PacketConn, timeout time.Duration, identity flowIdentity, onIdleTimeout func() uint64, owner *flowOwner) *idlePacketConn {
	c := &idlePacketConn{
		PacketConn:    conn,
		timeout:       timeout,
		route:         identity.route,
		dest:          identity.dest,
		identity:      identity,
		onIdleTimeout: onIdleTimeout,
		owner:         owner,
		lastTouch:     time.Now(),
	}
	c.timer = time.AfterFunc(timeout, c.closeAfterIdleTimeout)
	return c
}

func (c *idlePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := c.PacketConn.ReadFrom(b)
	if n > 0 {
		c.touch()
	}
	return n, addr, err
}

func (c *idlePacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := c.PacketConn.WriteTo(b, addr)
	if n > 0 {
		c.touch()
	}
	return n, err
}

func (c *idlePacketConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeLocked()
}

func (c *idlePacketConn) closeLocked() error {
	if c.closed && c.closeErr == nil {
		return nil
	}
	c.closed = true
	c.timer.Stop()
	c.closeErr = c.PacketConn.Close()
	if c.owner != nil {
		c.owner.release(c, c.closeErr)
	}
	return c.closeErr
}

func (c *idlePacketConn) closeAfterIdleTimeout() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true

	var count uint64
	if c.onIdleTimeout != nil {
		count = c.onIdleTimeout()
	}
	log.Debugf(Category, "[Router] UDP idle timeout %s timeout=%s count=%d", c.identity, c.timeout, count)
	c.closeErr = c.PacketConn.Close()
	if c.owner != nil {
		c.owner.release(c, c.closeErr)
	}
}

func (c *idlePacketConn) touch() {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		if runtime.GOOS == iosPlatform {
			c.lastTouch = now
		}
		if now.Sub(c.lastReset) > time.Second {
			c.lastTouch, c.lastReset = now, now
			c.timer.Reset(c.timeout)
		}
	}
}

func (p *DobbyProxy) DialContext(ctx context.Context, metadata *M.Metadata) (net.Conn, error) {
	start := time.Now()
	dest := metadata.DestinationAddress()
	attempt := p.tcpDialAttempt.Add(1)

	route, px := routeVPN, p.vpn
	if p.bypass.IsBypass(metadata) {
		route, px = routeDirect, p.direct
	}
	log.Debugf(Category, "[Router] TCP dial begin %s stats={%s}", flowIdentity{p.generation, attempt, flowProtocolTCP, logicalFamily(metadata), route, dest}, p.flowStats())
	return p.dialTCPRoute(ctx, metadata, route, px, attempt, dest, start)
}

func (p *DobbyProxy) dialTCPRoute(ctx context.Context, metadata *M.Metadata, route string, px proxy.Proxy, attempt uint64, dest string, start time.Time) (net.Conn, error) {
	if err := p.flows.beginDial(); err != nil {
		log.Debugf(Category, "[Router] TCP dial error %s elapsed=%s err=%v", flowIdentity{p.generation, attempt, flowProtocolTCP, logicalFamily(metadata), route, dest}, time.Since(start), err)
		return nil, err
	}
	defer p.flows.endDial()
	ctx, finish := p.flows.pendingTCPContext(ctx)
	defer finish()
	active := p.activeTCP.Add(1)
	release := func() int64 { return p.activeTCP.Add(-1) }
	updatePeakInt64(&p.peakTCP, active)
	traceHTTPS := route == routeVPN && metadata.DstPort == 443 && attempt <= 128 && runtime.GOOS == "windows"
	traceDNS := route == routeVPN && metadata.DstPort == 53 && attempt <= 128
	conn, err := px.DialContext(ctx, metadata)
	if traceHTTPS {
		localPort := 0
		if err == nil && conn != nil {
			if addr, ok := conn.LocalAddr().(*net.TCPAddr); ok && addr.IP.IsLoopback() {
				localPort = addr.Port
			}
		}
		log.Infof(Category, "[Router] HTTPS generation=%d attempt=%d stage=dial start_ms=%d elapsed_us=%d error=%t loopback_port=%d", p.generation, attempt, start.UnixMilli(), time.Since(start).Microseconds(), err != nil, localPort)
	}
	if traceDNS {
		log.Infof(Category, "[Router] TCP DNS generation=%d attempt=%d stage=dial elapsed_us=%d error=%t", p.generation, attempt, time.Since(start).Microseconds(), err != nil)
	}
	if err != nil {
		release()
		p.recordDialError(ctx, err, flowIdentity{p.generation, attempt, flowProtocolTCP, logicalFamily(metadata), route, dest}, time.Since(start))
		return nil, err
	}
	log.Debugf(Category, "[Router] TCP dial OK %s elapsed=%s local=%s remote=%s stats={%s}", flowIdentity{p.generation, attempt, flowProtocolTCP, logicalFamily(metadata), route, dest}, time.Since(start), conn.LocalAddr(), conn.RemoteAddr(), p.flowStats())
	tracked := &trackedConn{Conn: conn, release: release, route: route, dest: dest, generation: p.generation, attempt: attempt, family: logicalFamily(metadata), started: time.Now(), owner: &p.flows, notice: p.notice}
	if traceHTTPS {
		tracked.https = &httpsClock{start: start}
	}
	if traceDNS {
		tracked.dnsClock = &tcpDNSClock{start: start}
	}
	if route == routeVPN && metadata.DstPort == 443 && metadata.SrcPort != 0 && attempt <= 8 {
		tracked.tracePort = metadata.SrcPort
		log.Infof(Category, "[Router] TCP 443 generation=%d attempt=%d source_port=%d stage=connected dial_us=%d", p.generation, attempt, metadata.SrcPort, time.Since(start).Microseconds())
	}
	tracked.traffic.totals = p.session
	if !p.flows.track(tracked) {
		closeErr := tracked.Close()
		log.Debugf(Category, "[Router] late TCP dial closed %s elapsed=%s err=%v", tracked.identity(), time.Since(start), closeErr)
		return nil, errors.Join(net.ErrClosed, closeErr)
	}
	return tracked, nil
}

// recordDialError classifies a failed local SOCKS establishment. Routine
// cancellations stay at debug; other failures use the generation budget.
func (p *DobbyProxy) recordDialError(ctx context.Context, err error, identity flowIdentity, elapsed time.Duration) {
	class := "dial"
	var dialErr *socksDialError
	if errors.As(err, &dialErr) {
		class = dialErr.stage
	}
	routine := p.flows.isSealed() || ctx.Err() != nil || errors.Is(err, net.ErrClosed)
	initiator := initiatorUnknown
	if routine {
		initiator = initiatorEngine
	}
	message := fmt.Sprintf("[Router] TCP dial error %s elapsed=%s stats={%s} class=%s initiator=%s bytesUp=0 bytesDown=0 err=%v",
		identity, elapsed, p.flowStats(), class, initiator, err)
	if routine {
		log.Debugf(Category, "%s", message)
		return
	}
	ok, exhaustedNow := p.notice.Take()
	if ok {
		log.Infof(Category, "%s", message)
	} else {
		log.Debugf(Category, "%s", message)
	}
	if exhaustedNow {
		log.Infof(Category, "[Router] stream diagnostics suppressed after %d records generation=%d", streamNoticeLimit, p.generation)
	}
}

func (p *DobbyProxy) DialUDP(metadata *M.Metadata) (net.PacketConn, error) {
	start := time.Now()
	dest := metadata.DestinationAddress()
	attempt := p.udpDialAttempt.Add(1)

	route, px := routeVPN, p.vpn
	if p.bypass.IsBypass(metadata) {
		route, px = routeDirect, p.direct
	}
	log.Debugf(Category, "[Router] UDP dial begin %s stats={%s}", flowIdentity{p.generation, attempt, flowProtocolUDP, logicalFamily(metadata), route, dest}, p.flowStats())
	return p.dialUDPRoute(metadata, route, px, attempt, dest, start)
}

func (p *DobbyProxy) dialUDPRoute(metadata *M.Metadata, route string, px proxy.Proxy, attempt uint64, dest string, start time.Time) (net.PacketConn, error) {
	value, _ := p.pendingUDP.LoadAndDelete(udpFlowKey{metadata.SourceAddrPort(), metadata.DestinationAddrPort()})
	origin, _ := value.(*trackedUDPOrigin)
	if err := p.flows.beginDial(); err != nil {
		log.Debugf(Category, "[Router] UDP dial error %s elapsed=%s err=%v", flowIdentity{p.generation, attempt, flowProtocolUDP, logicalFamily(metadata), route, dest}, time.Since(start), err)
		return nil, err
	}
	defer p.flows.endDial()
	active := p.activeUDP.Add(1)
	release := func() int64 { return p.activeUDP.Add(-1) }
	updatePeakInt64(&p.peakUDP, active)
	var trace *dnsTrace
	if route == routeVPN && metadata.DstPort == 53 && p.dnsTraces.Add(1) <= 64 {
		trace = &dnsTrace{generation: p.generation, attempt: attempt, port: metadata.SrcPort, start: start}
	}
	conn, err := px.DialUDP(metadata)
	if trace != nil {
		beforeLog := time.Now()
		trace.record("dial", 0, err)
		trace.dialLog = time.Since(beforeLog)
	}
	if err != nil {
		release()
		log.Debugf(Category, "[Router] UDP dial error %s elapsed=%s stats={%s} err=%v", flowIdentity{p.generation, attempt, flowProtocolUDP, logicalFamily(metadata), route, dest}, time.Since(start), p.flowStats(), err)
		return nil, err
	}
	log.Debugf(Category, "[Router] UDP dial OK %s elapsed=%s local=%s stats={%s}", flowIdentity{p.generation, attempt, flowProtocolUDP, logicalFamily(metadata), route, dest}, time.Since(start), conn.LocalAddr(), p.flowStats())
	tracked := &trackedPacketConn{dns: trace, PacketConn: conn, release: release, route: route, dest: dest, generation: p.generation, attempt: attempt, family: logicalFamily(metadata), started: time.Now()}
	tracked.traffic.totals = p.session
	owned := newIdlePacketConn(tracked, udpAssociationIdleTimeout, tracked.identity(), func() uint64 {
		// Retire the input endpoint before the outbound socket. Otherwise the
		// next packet on the same tuple can be consumed by a dead relay.
		var closeErr error
		if origin != nil {
			closeErr = origin.Close()
		}
		if trace != nil {
			log.Infof(Category, "[Router] UDP DNS generation=%d attempt=%d stage=idle_origin_close matched=%t error=%t", p.generation, attempt, origin != nil, closeErr != nil)
		}
		return p.udpIdleTimeout.Add(1)
	}, &p.flows)
	owned.mu.Lock()
	accepted := !owned.closed && p.flows.track(owned)
	owned.mu.Unlock()
	if !accepted {
		closeErr := owned.Close()
		log.Debugf(Category, "[Router] late UDP dial closed %s elapsed=%s err=%v", tracked.identity(), time.Since(start), closeErr)
		return nil, errors.Join(net.ErrClosed, closeErr)
	}
	return owned, nil
}

func (p *DobbyProxy) Addr() string {
	return p.vpn.Addr()
}

func (p *DobbyProxy) Proto() proto.Proto {
	return p.vpn.Proto()
}

// StartOwnedEngine starts tun2socks and returns the handle which exclusively
// owns the resulting process-global engine. A second start is rejected rather
// than stopping or reconfiguring the current session.
func StartOwnedEngine(cfg platform_engine.EngineConfig) (*Engine, error) {
	engineMu.Lock()
	defer engineMu.Unlock()

	if activeEngine != nil {
		return nil, ErrEngineBusy
	}
	handle, _, err := startOwnedEngineLocked(cfg)
	return handle, err
}

// startOwnedEngineLocked reports whether the platform engine accepted its
// configuration. Once accepted, that platform engine exclusively owns every
// resource embedded in cfg, including an fd-backed device, and its stop path
// releases those resources on both later startup failure and normal shutdown.
// Before acceptance, ownership remains with the caller.
func startOwnedEngineLocked(cfg platform_engine.EngineConfig) (*Engine, bool, error) {
	handle := &Engine{
		stopPlatform: platform_engine.EngineStop, router: newSwitchingProxy(),
		networkSession: cfg.NetworkSession, networkGeneration: cfg.NetworkGeneration,
	}
	handle.session.session, handle.session.networkGeneration = cfg.NetworkSession, cfg.NetworkGeneration
	activeEngine = handle
	handle.logProcessResources("start")
	// Install the stable router before the descriptor can receive packets.
	// No transport exists until an attempt has passed its readiness check.
	handle.router.startTCPRelay()
	if accepted, err := platform_engine.StartPlatformEngine(cfg, handle.router); err != nil {
		if accepted {
			return handle, true, err
		}
		handle.router.close()
		activeEngine = nil
		handle.logProcessResources("rejected")
		return nil, false, err
	}
	handle.ifaceName = platform_engine.InterfaceName()
	log.Infof(Category, "[Engine] network owner active interface=%s", handle.ifaceName)
	handle.session.start()
	return handle, true, nil
}

// Attach admits packets only to a verified protocol attempt. A prior failed
// detach retains its flows and prevents another target from being installed.
func (e *Engine) Attach(ctx context.Context, generation uint64, address string, cache *dnscache.Cache, bypass *BypassPolicy) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || e.router == nil {
		return net.ErrClosed
	}
	if e.proxy != nil {
		return errors.New("previous attempt still owns flows")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cache == nil || bypass == nil {
		return errors.New("attempt resolver and bypass policy are required")
	}
	endpoint, err := url.Parse("socks5://" + address)
	if err != nil {
		return err
	}
	password, _ := endpoint.User.Password()
	outbound, err := proxy.NewSocks5(endpoint.Host, endpoint.User.Username(), password)
	if err != nil {
		return err
	}
	wrapper := &DobbyProxy{vpn: outbound, direct: &protected_dialer.ProtectedDirectProxy{Proxy: proxy.NewDirect(), DNSCache: cache, OwnerContext: ctx}, bypass: bypass, generation: generation, session: &e.session, notice: common.NewNoticeBudget(streamNoticeLimit)}
	wrapper.vpn, err = newSocksTCPProxy(outbound, endpoint, &wrapper.flows)
	if err != nil {
		return err
	}
	// Bind the UDP dispatcher to this attempt. An admitted flow keeps its
	// target even if dispatch runs after replacement of the active attempt.
	wrapper.udpRelay = stackTunnel.New(wrapper, statistic.DefaultManager)
	wrapper.udpRelay.ProcessAsync()
	e.proxy, e.attempt = wrapper, generation
	activeFlowDiagnostics.Store(wrapper)
	e.router.set(wrapper)
	log.Infof(Category, "[Engine] transport attached generation=%d interface=%s", generation, e.ifaceName)
	return nil
}

// Detach fences admission before canceling pending work and closing flows. It
// never stops the packet stack or releases the network interface.
func (e *Engine) Detach(ctx context.Context, generation uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.attempt != generation || e.proxy == nil {
		return nil
	}
	return e.detachLocked(ctx)
}

func (e *Engine) detachLocked(ctx context.Context) error {
	if e.router != nil {
		e.router.set(nil)
	}
	if e.proxy == nil {
		return nil
	}
	// Connections still waiting for a TCP slot belong to this attempt; refuse
	// them now instead of admitting them after its flows close.
	platform_engine.CancelPendingTCPAdmissions()
	e.proxy.flows.sealAndClose()
	if e.proxy.udpRelay != nil {
		e.proxy.udpRelay.Close()
	}
	if err := e.proxy.flows.wait(ctx); err != nil {
		return err
	}
	log.Infof(Category, "[Engine] transport detached generation=%d interface=%s", e.attempt, e.ifaceName)
	activeFlowDiagnostics.CompareAndSwap(e.proxy, nil)
	e.proxy = nil
	return nil
}

// Stop releases this handle's resources in reverse start order. A stale handle
// cannot stop a newer owner.
func (e *Engine) Stop(ctx context.Context) error {
	if e == nil {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return e.stopErr
	}
	stopPlatform := e.stopPlatform

	engineMu.Lock()
	if activeEngine != e {
		engineMu.Unlock()
		return nil
	}
	// Keep the reservation while cleanup runs, without making other sessions
	// wait on a proxy handshake merely to discover that this owner is busy.
	engineMu.Unlock()
	started := time.Now()
	generation, iface := e.attempt, e.ifaceName
	operation := stopOperationSequence.Add(1)
	var phase atomic.Value
	phase.Store("starting")
	after := e.stopAfter
	if after == nil {
		after = func(delay time.Duration, callback func()) func() bool {
			timer := time.AfterFunc(delay, callback)
			return timer.Stop
		}
	}
	capture := e.captureStopStacks
	if capture == nil {
		capture = diagnostics.CaptureGoroutines
	}
	var diagnosticOnce sync.Once
	stopTimer := after(3*time.Second, func() {
		diagnosticOnce.Do(func() {
			stage := phase.Load().(string)
			// Announce the entered phase before the expensive capture, so a
			// reader learns the stop is stuck even when capturing takes a while.
			log.Warnf(Category, "[Engine] stop slow operation=%d generation=%d interface=%s phase=%s elapsed=%s contextError=%v", operation, generation, iface, stage, time.Since(started), ctx.Err())
			stacks, truncated, err := capture()
			if len(stacks) > 64*1024 {
				stacks = stacks[:64*1024]
				truncated = true
			}
			if err != nil {
				log.Errorf(Category, "[Engine] stop stack capture failed operation=%d generation=%d interface=%s phase=%s truncated=%t err=%v", operation, generation, iface, stage, truncated, err)
			}
			// Exactly one bounded capture record, written even when the
			// collection was refused, so an export can tell the two apart.
			log.HangCapture(truncated, err, stacks)
			log.StageMark("cleanup", "capture", "", diagnostics.CaptureResult(truncated, err))
		})
	})
	defer stopTimer()
	runPhase := func(name string, fn func() error) error {
		phase.Store(name)
		ended := log.StageBegin("cleanup", name, "")
		phaseStarted := time.Now()
		log.Infof(Category, "[Engine] stop phase=%s started operation=%d generation=%d interface=%s", name, operation, generation, iface)
		err := fn()
		if err != nil {
			log.Errorf(Category, "[Engine] stop phase=%s failed operation=%d generation=%d interface=%s elapsed=%s err=%v", name, operation, generation, iface, time.Since(phaseStarted), err)
			ended("failed")
		} else {
			log.Infof(Category, "[Engine] stop phase=%s finished operation=%d generation=%d interface=%s elapsed=%s", name, operation, generation, iface, time.Since(phaseStarted))
			ended("ok")
		}
		return err
	}
	log.Infof(Category, "[Engine] stopping owned tun2socks engine operation=%d generation=%d interface=%s", operation, generation, iface)
	if e.router != nil {
		_ = runPhase("router-close", func() error { e.router.close(); return nil })
	}
	if e.proxy != nil {
		_ = runPhase("flow-close", func() error {
			e.proxy.flows.sealAndClose()
			if e.proxy.udpRelay != nil {
				e.proxy.udpRelay.Close()
			}
			return nil
		})
	}
	var platformErr error
	if stopPlatform != nil {
		platformErr = runPhase("platform-stop", func() error { return stopPlatform(ctx) })
	}
	var flowErr error
	if e.proxy != nil {
		flowErr = runPhase("flow-wait", func() error { return e.proxy.flows.wait(ctx) })
	}
	e.stopErr = errors.Join(platformErr, flowErr)
	if e.stopErr != nil {
		return e.stopErr
	}
	e.stopped = true
	activeFlowDiagnostics.CompareAndSwap(e.proxy, nil)
	engineMu.Lock()
	if activeEngine == e {
		activeEngine = nil
	}
	engineMu.Unlock()
	log.Infof(Category, "[Engine] owned tun2socks engine stopped operation=%d generation=%d interface=%s", operation, generation, iface)
	e.session.finish()
	e.logProcessResources("end")
	return e.stopErr
}

// InterfaceName is the exact platform interface owned by this engine.
func (e *Engine) InterfaceName() string {
	if e == nil {
		return ""
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.ifaceName
}

func (p *DobbyProxy) flowStats() string {
	return fmt.Sprintf(
		"activeTCP=%d peakTCP=%d activeUDP=%d peakUDP=%d tcpAttempt=%d udpAttempt=%d udpIdleTimeout=%d",
		p.activeTCP.Load(),
		p.peakTCP.Load(),
		p.activeUDP.Load(),
		p.peakUDP.Load(),
		p.tcpDialAttempt.Load(),
		p.udpDialAttempt.Load(),
		p.udpIdleTimeout.Load(),
	)
}

func updatePeakInt64(peak *atomic.Int64, current int64) {
	for {
		old := peak.Load()
		if current <= old || peak.CompareAndSwap(old, current) {
			return
		}
	}
}
