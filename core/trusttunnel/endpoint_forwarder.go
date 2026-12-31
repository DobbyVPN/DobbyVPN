package trusttunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"

	"core/common"
	"core/dnscache"
	"core/log"
	"core/tunnel/protected_dialer"
)

// The native location pinger does not call the bridge's socket protector.
// A local endpoint keeps both its bootstrap and subsequent transport sockets
// inside this attempt's protected dialer. TLS still uses the original hostname.
type endpointForwarder struct {
	// These encrypted transport counts are independent of individual DNS flows.
	udpSent, udpReceived, udpReturned, udpErrors atomic.Uint64
	udpSummary                                   sync.Once
	ctx                                          context.Context
	cancel                                       context.CancelFunc
	address                                      string
	tcp                                          net.Listener
	udp                                          net.PacketConn
	cache                                        *dnscache.Cache
	mu                                           sync.Mutex
	closed                                       bool
	connections                                  map[*endpointConn]struct{}
	peers                                        map[string]*endpointConn
	workers                                      sync.WaitGroup
}

var nextUDPAssociation atomic.Uint64

type udpEvidence struct {
	id                                 uint64
	sent, received, returned, failures atomic.Uint64
	pendingWrite, pendingRead          atomic.Bool
}

func (e *udpEvidence) writeFailed() {
	e.failures.Add(1)
	e.pendingWrite.Store(true)
	e.pendingRead.Store(true)
}

func (e *udpEvidence) progress(stage string, pending *atomic.Bool) {
	if pending.Load() && pending.Swap(false) && e.failures.Load() <= 16 {
		log.Infof("trusttunnel", "endpoint UDP first %s after write error association=%d failures=%d", stage, e.id, e.failures.Load())
	}
}

type endpointConn struct {
	evidence udpEvidence
	net.Conn
	mu     sync.Mutex
	closed bool
}

func (c *endpointConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if err := c.Conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	c.closed = true
	return nil
}

func (c *endpointConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

type endpointPairListener interface {
	Listen(context.Context, string, string) (net.Listener, error)
	ListenPacket(context.Context, string, string) (net.PacketConn, error)
}

// TCP and UDP have separate port namespaces. Keep the first bind reserved
// until the other protocol binds the same loopback port.
func listenEndpointPair(ctx context.Context, listener endpointPairListener) (net.Listener, net.PacketConn, error) {
	const maxAttempts = 16
	const ordinaryAttempts = 2
	windowsFallback := runtime.GOOS == "windows"
	var last error
	var lastAutomaticAddress string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, errors.Join(last, err)
		}
		fallback := windowsFallback && attempt > ordinaryAttempts
		if fallback && attempt%2 != 0 {
			tcp, udp, retry, err := listenEndpointPairUDPFirst(ctx, listener, attempt)
			if err == nil {
				return tcp, udp, nil
			}
			last = errors.Join(last, err)
			if !retry {
				return nil, nil, last
			}
			continue
		}

		address := "127.0.0.1:0"
		if fallback {
			var err error
			address, err = spreadEndpointPairAddress(lastAutomaticAddress, (attempt-ordinaryAttempts)/2)
			if err != nil {
				return nil, nil, errors.Join(last, err)
			}
		}
		tcp, err := listener.Listen(ctx, "tcp4", address)
		if err != nil {
			log.Warnf("trusttunnel", "endpoint pair attempt=%d network=tcp4 listen failed: %v", attempt, err)
			if !fallback {
				return nil, nil, errors.Join(last, err)
			}
			last = errors.Join(last, fmt.Errorf("endpoint pair attempt %d candidate %s tcp4: %w", attempt, address, err))
			if ctx.Err() != nil || !retryEndpointPairBind(err) {
				return nil, nil, errors.Join(last, ctx.Err())
			}
			continue
		}
		candidate := tcp.Addr().String()
		if windowsFallback && attempt == ordinaryAttempts {
			lastAutomaticAddress = candidate
		}
		udp, retry, err := bindEndpointPairUDP(ctx, listener, tcp, candidate, attempt, last)
		if err == nil {
			return tcp, udp, nil
		}
		if !retry {
			return nil, nil, err
		}
		last = err
	}
	return nil, nil, fmt.Errorf("endpoint pair exhausted %d candidates: %w", maxAttempts, last)
}

// bindEndpointPairUDP closes the reserved TCP listener on failure and reports
// whether the caller can try another port.
func bindEndpointPairUDP(ctx context.Context, listener endpointPairListener, tcp net.Listener, candidate string, attempt int, last error) (net.PacketConn, bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		closeErr := tcp.Close()
		log.Warnf("trusttunnel", "endpoint pair attempt=%d candidate=%s network=tcp4 canceled=%v close=%v", attempt, candidate, ctxErr, closeErr)
		return nil, false, errors.Join(last, ctxErr, closeErr)
	}
	udp, err := listener.ListenPacket(ctx, "udp4", candidate)
	if err == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			tcpErr, udpErr := tcp.Close(), udp.Close()
			log.Warnf("trusttunnel", "endpoint pair attempt=%d candidate=%s canceled=%v tcp_close=%v udp_close=%v", attempt, candidate, ctxErr, tcpErr, udpErr)
			return nil, false, errors.Join(last, ctxErr, tcpErr, udpErr)
		}
		if attempt > 1 {
			log.Infof("trusttunnel", "endpoint pair recovered attempt=%d candidate=%s", attempt, candidate)
		}
		return udp, false, nil
	}
	closeErr := tcp.Close()
	log.Warnf("trusttunnel", "endpoint pair attempt=%d candidate=%s network=udp4 bind failed=%v tcp_close=%v", attempt, candidate, err, closeErr)
	last = errors.Join(last, fmt.Errorf("endpoint pair attempt %d candidate %s udp4: %w", attempt, candidate, err))
	if closeErr != nil || ctx.Err() != nil || !retryEndpointPairBind(err) {
		return nil, false, errors.Join(last, ctx.Err(), closeErr)
	}
	return nil, true, last
}

func spreadEndpointPairAddress(automaticAddress string, hop int) (string, error) {
	anchor, err := netip.ParseAddrPort(automaticAddress)
	if err != nil {
		return "", fmt.Errorf("parse endpoint pair fallback anchor: %w", err)
	}
	// Explicit binds stay within the dynamic/private port range. A quarter
	// range plus one disperses the seven hops and works even when Windows
	// handed out an automatic port outside that range.
	const first = 49152
	const size = 16384
	const stride = size/4 + 1
	port := first + (int(anchor.Port())+hop*stride)%size
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port)).String(), nil
}

func listenEndpointPairUDPFirst(ctx context.Context, listener endpointPairListener, attempt int) (net.Listener, net.PacketConn, bool, error) {
	udp, err := listener.ListenPacket(ctx, "udp4", "127.0.0.1:0")
	if err != nil {
		log.Warnf("trusttunnel", "endpoint pair attempt=%d network=udp4 listen failed: %v", attempt, err)
		ctxErr := ctx.Err()
		return nil, nil, ctxErr == nil && retryEndpointPairBind(err),
			errors.Join(fmt.Errorf("endpoint pair attempt %d udp4: %w", attempt, err), ctxErr)
	}
	candidate := udp.LocalAddr().String()
	if ctxErr := ctx.Err(); ctxErr != nil {
		closeErr := udp.Close()
		log.Warnf("trusttunnel", "endpoint pair attempt=%d candidate=%s network=udp4 canceled=%v close=%v", attempt, candidate, ctxErr, closeErr)
		return nil, nil, false, errors.Join(ctxErr, closeErr)
	}
	tcp, err := listener.Listen(ctx, "tcp4", candidate)
	if err != nil {
		closeErr := udp.Close()
		log.Warnf("trusttunnel", "endpoint pair attempt=%d candidate=%s network=tcp4 bind failed=%v udp_close=%v", attempt, candidate, err, closeErr)
		ctxErr := ctx.Err()
		return nil, nil, closeErr == nil && ctxErr == nil && retryEndpointPairBind(err),
			errors.Join(fmt.Errorf("endpoint pair attempt %d candidate %s tcp4: %w", attempt, candidate, err), ctxErr, closeErr)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		tcpErr, udpErr := tcp.Close(), udp.Close()
		log.Warnf("trusttunnel", "endpoint pair attempt=%d candidate=%s canceled=%v tcp_close=%v udp_close=%v", attempt, candidate, ctxErr, tcpErr, udpErr)
		return nil, nil, false, errors.Join(ctxErr, tcpErr, udpErr)
	}
	log.Infof("trusttunnel", "endpoint pair recovered attempt=%d candidate=%s order=udp-first", attempt, candidate)
	return tcp, udp, false, nil
}

func newEndpointForwarder(ctx context.Context, cache *dnscache.Cache, address string) (*endpointForwarder, error) {
	ctx, cancel := context.WithCancel(ctx)
	tcp, udp, err := listenEndpointPair(ctx, &net.ListenConfig{})
	if err != nil {
		cancel()
		return nil, err
	}
	f := &endpointForwarder{ctx: ctx, cancel: cancel, address: address, tcp: tcp, udp: udp, cache: cache,
		connections: make(map[*endpointConn]struct{}), peers: make(map[string]*endpointConn)}
	f.workers.Add(2)
	go f.acceptTCP()
	go f.receiveUDP()
	return f, nil
}

func (f *endpointForwarder) localAddress() string { return f.tcp.Addr().String() }

func (f *endpointForwarder) track(conn net.Conn) *endpointConn {
	owned := &endpointConn{Conn: conn}
	f.mu.Lock()
	f.connections[owned] = struct{}{}
	closed := f.closed
	f.mu.Unlock()
	if closed {
		_ = f.release(owned)
		return nil
	}
	return owned
}

func (f *endpointForwarder) release(conn *endpointConn) error {
	if err := conn.Close(); err != nil {
		log.Warnf("trusttunnel", "endpoint socket close failed destination=%s: %v", f.address, err)
		return err
	}
	f.mu.Lock()
	delete(f.connections, conn)
	f.mu.Unlock()
	return nil
}

func (f *endpointForwarder) acceptTCP() {
	defer f.workers.Done()
	for {
		local, err := f.tcp.Accept()
		if err != nil {
			return
		}
		ownedLocal := f.track(local)
		if ownedLocal == nil {
			return
		}
		f.workers.Add(1)
		go func() {
			defer f.workers.Done()
			defer func() { _ = f.release(ownedLocal) }()
			remote, err := protected_dialer.DialContextWithProtect(protected_dialer.WithServerEndpoint(f.ctx), f.cache, "tcp", f.address)
			if err != nil {
				if f.ctx.Err() == nil {
					log.Warnf("trusttunnel", "endpoint TCP dial failed destination=%s: %v", f.address, err)
				}
				return
			}
			ownedRemote := f.track(remote)
			if ownedRemote == nil {
				return
			}
			defer func() { _ = f.release(ownedRemote) }()
			copyStream := func(destination, source *endpointConn) {
				if _, copyErr := io.Copy(destination, source); copyErr != nil {
					_ = f.release(destination)
					_ = f.release(source)
					return
				}
				closeWrite(destination)
			}
			var copies sync.WaitGroup
			copies.Add(1)
			go func() { defer copies.Done(); copyStream(ownedRemote, ownedLocal) }()
			copyStream(ownedLocal, ownedRemote)
			copies.Wait()
		}()
	}
}

func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	}
}

func (f *endpointForwarder) udpFailure(stage string, err error, association uint64) {
	count := f.udpErrors.Add(1)
	if count > 16 {
		return
	}
	var errno syscall.Errno
	errors.As(err, &errno)
	log.Warnf("trusttunnel", "endpoint UDP %s failed class=%s errno=%d association=%d", stage, common.StreamErrorClass(err), uint64(errno), association)
}

func (f *endpointForwarder) receiveUDP() {
	defer f.workers.Done()
	buffer := make([]byte, 65535)
	for {
		n, peer, err := f.udp.ReadFrom(buffer)
		if err != nil {
			return
		}
		key := peer.String()
		f.mu.Lock()
		remote := f.peers[key]
		f.mu.Unlock()
		if remote == nil {
			dialed, err := protected_dialer.DialUDPConnWithProtect(protected_dialer.WithServerEndpoint(f.ctx), f.cache, "udp", f.address)
			if err != nil {
				if f.ctx.Err() == nil {
					f.udpFailure("dial", err, 0)
				}
				continue
			}
			remote = f.track(dialed)
			if remote == nil {
				return
			}
			f.mu.Lock()
			remote.evidence.id = nextUDPAssociation.Add(1)
			f.peers[key] = remote
			f.mu.Unlock()
			f.workers.Add(1)
			go f.returnUDP(key, peer, remote)
		}
		if _, err := remote.Write(buffer[:n]); err == nil {
			f.udpSent.Add(1)
			remote.evidence.sent.Add(1)
			remote.evidence.progress("write", &remote.evidence.pendingWrite)
		} else if f.ctx.Err() == nil {
			remote.evidence.writeFailed()
			f.udpFailure("write", err, remote.evidence.id)
		}
	}
}

func (f *endpointForwarder) returnUDP(key string, peer net.Addr, remote *endpointConn) {
	defer f.workers.Done()
	e := &remote.evidence
	defer func() {
		log.Infof("trusttunnel", "endpoint UDP reader exit association=%d sent=%d received=%d returned=%d write_errors=%d canceled=%t", e.id, e.sent.Load(), e.received.Load(), e.returned.Load(), e.failures.Load(), f.ctx.Err() != nil)
	}()
	defer func() { f.mu.Lock(); delete(f.peers, key); f.mu.Unlock(); _ = f.release(remote) }()
	buffer := make([]byte, 65535)
	for {
		n, err := remote.Read(buffer)
		if err != nil {
			if f.ctx.Err() == nil {
				f.udpFailure("read", err, e.id)
			}
			return
		}
		f.udpReceived.Add(1)
		e.received.Add(1)
		e.progress("read", &e.pendingRead)
		if _, err = f.udp.WriteTo(buffer[:n], peer); err != nil {
			if f.ctx.Err() == nil {
				f.udpFailure("local return", err, e.id)
			}
			return
		}
		f.udpReturned.Add(1)
		e.returned.Add(1)
	}
}

func (f *endpointForwarder) Close() error {
	f.cancel()
	f.mu.Lock()
	f.closed = true
	connections := make([]*endpointConn, 0, len(f.connections))
	for conn := range f.connections {
		connections = append(connections, conn)
	}
	f.mu.Unlock()
	var result error
	for _, close := range []func() error{f.tcp.Close, f.udp.Close} {
		if err := close(); err != nil && !errors.Is(err, net.ErrClosed) {
			result = errors.Join(result, err)
		}
	}
	for _, conn := range connections {
		if err := f.release(conn); err != nil {
			result = errors.Join(result, err)
		}
	}
	if result != nil {
		return fmt.Errorf("close protected endpoint forwarder: %w", result)
	}
	f.workers.Wait()
	f.udpSummary.Do(func() {
		log.Infof("trusttunnel", "endpoint UDP totals sent=%d received=%d returned=%d errors=%d", f.udpSent.Load(), f.udpReceived.Load(), f.udpReturned.Load(), f.udpErrors.Load())
	})
	// A dial may hand back a socket after the first snapshot. Failed late
	// closes remain tracked until cleanup can complete safely.
	f.mu.Lock()
	connections = connections[:0]
	for conn := range f.connections {
		connections = append(connections, conn)
	}
	f.mu.Unlock()
	for _, conn := range connections {
		result = errors.Join(result, f.release(conn))
	}
	if result != nil {
		return fmt.Errorf("close late protected endpoint socket: %w", result)
	}
	return nil
}
