package tunnel

import (
	"context"
	"net"
	"net/netip"
	"runtime"
	"sync"

	"core/log"

	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/proxy"
	"github.com/xjasonlyu/tun2socks/v2/proxy/proto"
	stackTunnel "github.com/xjasonlyu/tun2socks/v2/tunnel"
	"github.com/xjasonlyu/tun2socks/v2/tunnel/statistic"
)

// switchingProxy belongs to the packet stack, not a protocol. TCP waits under
// the stack's existing dial context; UDP has no queue and is dropped while no
// attempt is available. Retired targets seal their own flow owner, fencing a
// dial that raced removal without holding a lock over network IO.
type switchingProxy struct {
	mu        sync.Mutex
	target    proxy.Proxy
	changed   chan struct{}
	done      chan struct{}
	tcpRelay  *stackTunnel.Tunnel
	closed    bool
	udpPaused bool
	udpLimit  int32
}

func newSwitchingProxy() *switchingProxy {
	router := &switchingProxy{changed: make(chan struct{}), done: make(chan struct{})}
	if runtime.GOOS == iosPlatform {
		router.udpLimit = iosUDPAssociationLimit
	}
	return router
}

func (p *switchingProxy) startTCPRelay() {
	p.tcpRelay = stackTunnel.New(p, statistic.DefaultManager)
	p.tcpRelay.ProcessAsync()
}

func (p *switchingProxy) set(target proxy.Proxy) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.target = target
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *switchingProxy) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed, p.target = true, nil
	close(p.changed)
	close(p.done)
	if p.tcpRelay != nil {
		p.tcpRelay.Close()
	}
}

func (p *switchingProxy) DialContext(ctx context.Context, metadata *M.Metadata) (net.Conn, error) {
	for {
		p.mu.Lock()
		target, changed, closed := p.target, p.changed, p.closed
		p.mu.Unlock()
		if closed {
			return nil, net.ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if target != nil {
			return target.DialContext(ctx, metadata)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (p *switchingProxy) DialUDP(metadata *M.Metadata) (net.PacketConn, error) {
	p.mu.Lock()
	target := p.target
	p.mu.Unlock()
	if target == nil {
		return nil, net.ErrClosed
	}
	return target.DialUDP(metadata)
}

// RejectTCP lets the packet stack refuse an IPv6 connection that the current
// attempt's transport cannot carry, so the application falls back to IPv4.
func (p *switchingProxy) RejectTCP(dst netip.AddrPort) bool { return p.refuseIPv6(dst, "TCP") }

// RejectUDP lets the packet stack answer an IPv6 datagram that the current
// attempt's transport cannot carry with "unreachable", so DNS clients and QUIC
// move on to IPv4 instead of waiting.
func (p *switchingProxy) RejectUDP(dst netip.AddrPort) bool { return p.refuseIPv6(dst, "UDP") }

func (p *switchingProxy) refuseIPv6(dst netip.AddrPort, network string) bool {
	if !dst.Addr().Is6() || dst.Addr().Is4In6() {
		return false
	}
	for {
		p.mu.Lock()
		target, _ := p.target.(*DobbyProxy)
		p.mu.Unlock()
		if target == nil || !target.bypass.RefusesIPv6(dst) {
			return false
		}
		// Detach and Attach may have replaced the attempt while its policy ran; a
		// refusal from a retired attempt must not reset a SYN the new one carries.
		p.mu.Lock()
		current := p.target
		p.mu.Unlock()
		if current != proxy.Proxy(target) {
			continue
		}
		log.Debugf(Category, "[Router] IPv6 %s refused, transport has no IPv6 dst=%s", network, dst)
		return true
	}
}

func (p *switchingProxy) Addr() string       { return "vpn-network" }
func (p *switchingProxy) Proto() proto.Proto { return proto.Socks5 }
