package protected_dialer

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"

	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/proxy"

	"core/dnscache"
	"core/log"
)

const (
	networkTCP4 = "tcp4"
	networkTCP6 = "tcp6"
	networkUDP4 = "udp4"
	networkUDP6 = "udp6"
)

type ProtectedDirectProxy struct {
	proxy.Proxy
	DNSCache     *dnscache.Cache
	OwnerContext context.Context
}

func isLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func normalizeTCP(address string) string {
	host, _, _ := net.SplitHostPort(address)
	ip, err := netip.ParseAddr(host)
	if err == nil && ip.Is6() && !ip.Is4In6() {
		return networkTCP6
	}
	return networkTCP4
}

func normalizeUDP(address string) string {
	host, _, _ := net.SplitHostPort(address)
	ip, err := netip.ParseAddr(host)
	if err == nil && ip.Is6() && !ip.Is4In6() {
		return networkUDP6
	}
	return networkUDP4
}

func listenAddr(network string) string {
	if network == networkUDP6 {
		return "[::]:0"
	}
	return "0.0.0.0:0"
}

// protectFD applies the platform's route-exclusion policy. It is deliberately
// strict: a non-loopback connection without successful protection is unsafe,
// because it can be sent back through the VPN tunnel it is trying to create.
func protectPlatformFD(fd uintptr, network, address string) error {
	if isLoopback(address) {
		return nil
	}
	if protector == nil {
		return ErrSocketProtectionUnavailable
	}

	log.Debugf(Category, "[Protect] protect_begin network=%s fd=%d destination=%s protector=%T", network, fd, address, protector)
	if err := protector.Protect(fd, network, address); err != nil {
		return fmt.Errorf("%w: network=%s destination=%s: %w", ErrSocketProtectionUnavailable, network, address, err)
	}
	log.Debugf(Category, "[Protect] protect_end network=%s fd=%d destination=%s protector=%T", network, fd, address, protector)
	return nil
}

func socketNetwork(family, socketType int) (string, error) {
	var network string
	switch family {
	case syscall.AF_INET:
		switch socketType {
		case syscall.SOCK_STREAM:
			network = networkTCP4
		case syscall.SOCK_DGRAM:
			network = networkUDP4
		}
	case syscall.AF_INET6:
		switch socketType {
		case syscall.SOCK_STREAM:
			network = networkTCP6
		case syscall.SOCK_DGRAM:
			network = networkUDP6
		}
	default:
		return "", fmt.Errorf("unsupported socket family %d", family)
	}
	if network == "" {
		return "", fmt.Errorf("unsupported socket type %d for family %d", socketType, family)
	}
	return network, nil
}

// Resolve before the socket hook using the retained physical-network context.
// The original hostname remains with TLS/protocol configuration.
func resolvedDialAddresses(ctx context.Context, cache *dnscache.Cache, address string) ([]string, error) {
	if cache == nil {
		return nil, fmt.Errorf("DNS resolver is required for protected dialing")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	resolve := cache.ResolveAddresses
	if isServerEndpoint(ctx) {
		resolve = cache.ResolveServerAddresses
	}
	addresses, err := resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(addresses))
	for _, ip := range addresses {
		result = append(result, net.JoinHostPort(ip.String(), port))
	}
	return result, nil
}

func DialContextWithProtect(ctx context.Context, cache *dnscache.Cache, network, address string) (net.Conn, error) {
	return dialProtectedTCP(ctx, cache, network, address, nil)
}

func dialProtectedTCP(ctx context.Context, cache *dnscache.Cache, network, address string, spare chan struct{}) (net.Conn, error) {
	addresses, err := resolvedDialAddresses(ctx, cache, address)
	if err != nil {
		return nil, err
	}
	serverEndpoint := isServerEndpoint(ctx)
	endpointHost := endpointDialHost(address)
	return DialEach(ctx, addresses, func(ctx context.Context, dialAddress string) (net.Conn, error) {
		dial := func(attempt context.Context) (net.Conn, error) {
			started := time.Now()
			conn, dialErr := dialResolvedTCP(attempt, network, dialAddress)
			if serverEndpoint {
				dnscache.LogEndpointSocket(attempt, endpointHost, dialAddress, network, started, conn, dialErr)
			}
			return conn, dialErr
		}
		if spare == nil || !serverEndpoint || isLoopback(dialAddress) {
			return dial(ctx)
		}
		return outlineConnect(ctx, spare, dial)
	})
}

func endpointDialHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return address
}

func dialResolvedTCP(ctx context.Context, network, address string) (net.Conn, error) {
	start := time.Now()
	dialAddress := address
	realNet := normalizeTCP(dialAddress)
	if deadline, ok := ctx.Deadline(); ok {
		log.Debugf(Category, "[Protect] TCP dial begin requestedNetwork=%s realNetwork=%s destination=%s deadline=%s protector=%T", network, realNet, address, deadline.Format(time.RFC3339Nano), protector)
	} else {
		log.Debugf(Category, "[Protect] TCP dial begin requestedNetwork=%s realNetwork=%s destination=%s deadline=(none) protector=%T", network, realNet, address, protector)
	}

	if isLoopback(dialAddress) {
		log.Debugf(Category, "[Protect] TCP BYPASS loopback")
		var d net.Dialer
		conn, dialErr := d.DialContext(ctx, realNet, dialAddress)
		if dialErr != nil {
			log.Debugf(Category, "[Protect] TCP BYPASS loopback failed network=%s dest=%s dialDest=%s elapsed=%s err=%v", realNet, address, dialAddress, time.Since(start), dialErr)
			return nil, dialErr
		}
		log.Debugf(Category, "[Protect] TCP BYPASS loopback OK network=%s dest=%s dialDest=%s elapsed=%s local=%s remote=%s", realNet, address, dialAddress, time.Since(start), conn.LocalAddr(), conn.RemoteAddr())
		return conn, nil
	}

	d := &net.Dialer{
		Control: func(network, address string, c syscall.RawConn) error {
			protectErr := ProtectRawConnContext(ctx, realNet, address, c)
			if protectErr != nil {
				log.Errorf(Category, "[Protect] TCP protection failed network=%s dest=%s err=%v", realNet, address, protectErr)
			}
			return protectErr
		},
	}

	conn, err := d.DialContext(ctx, realNet, dialAddress)
	if err != nil {
		log.Debugf(Category, "[Protect] TCP dial FAILED dest=%s dialDest=%s elapsed=%s err=%v", address, dialAddress, time.Since(start), err)
		return nil, err
	}

	log.Debugf(Category, "[Protect] TCP dial OK dest=%s dialDest=%s elapsed=%s local=%s remote=%s", address, dialAddress, time.Since(start), conn.LocalAddr(), conn.RemoteAddr())
	return conn, nil
}

func DialUDPConnWithProtect(ctx context.Context, cache *dnscache.Cache, network, address string) (net.Conn, error) {
	start := time.Now()
	addresses, err := resolvedDialAddresses(ctx, cache, address)
	if err != nil {
		return nil, err
	}
	serverEndpoint := isServerEndpoint(ctx)
	endpointHost := endpointDialHost(address)
	return DialEach(ctx, addresses, func(ctx context.Context, dialAddress string) (net.Conn, error) {
		attemptStart := time.Now()
		conn, dialErr := dialResolvedUDPConn(ctx, network, address, dialAddress, start)
		if serverEndpoint {
			dnscache.LogEndpointDial(ctx, endpointHost, dialAddress, network, attemptStart, dialErr)
		}
		return conn, dialErr
	})
}

func dialResolvedUDPConn(ctx context.Context, network, address, dialAddress string, start time.Time) (net.Conn, error) {
	realNet := normalizeUDP(dialAddress)
	if deadline, ok := ctx.Deadline(); ok {
		log.Debugf(Category, "[Protect] UDP conn dial begin requestedNetwork=%s realNetwork=%s dest=%s dialDest=%s deadline=%s protector=%T", network, realNet, address, dialAddress, deadline.Format(time.RFC3339Nano), protector)
	} else {
		log.Debugf(Category, "[Protect] UDP conn dial begin requestedNetwork=%s realNetwork=%s dest=%s dialDest=%s deadline=(none) protector=%T", network, realNet, address, dialAddress, protector)
	}

	d := net.Dialer{
		Control: func(network, address string, c syscall.RawConn) error {
			return ProtectRawConnContext(ctx, network, address, c)
		},
	}
	conn, err := d.DialContext(ctx, realNet, dialAddress)
	if err != nil {
		log.Debugf(Category, "[Protect] UDP conn dial FAILED dest=%s dialDest=%s elapsed=%s err=%v", address, dialAddress, time.Since(start), err)
		return nil, err
	}
	log.Debugf(Category, "[Protect] UDP conn dial OK dest=%s dialDest=%s elapsed=%s local=%s remote=%s", address, dialAddress, time.Since(start), conn.LocalAddr(), conn.RemoteAddr())
	return conn, nil
}

func DialUDPWithProtect(ctx context.Context, cache *dnscache.Cache, network, address string) (net.PacketConn, error) {
	start := time.Now()
	addresses, err := resolvedDialAddresses(ctx, cache, address)
	if err != nil {
		return nil, err
	}
	serverEndpoint := isServerEndpoint(ctx)
	endpointHost := endpointDialHost(address)
	return DialEach(ctx, addresses, func(ctx context.Context, dialAddress string) (net.PacketConn, error) {
		attemptStart := time.Now()
		conn, dialErr := dialResolvedUDPPacket(ctx, network, address, dialAddress, start)
		if serverEndpoint {
			dnscache.LogEndpointDial(ctx, endpointHost, dialAddress, network, attemptStart, dialErr)
		}
		return conn, dialErr
	})
}

func dialResolvedUDPPacket(ctx context.Context, network, address, dialAddress string, start time.Time) (net.PacketConn, error) {
	realNet := normalizeUDP(dialAddress)
	if deadline, ok := ctx.Deadline(); ok {
		log.Debugf(Category, "[Protect] UDP dial begin requestedNetwork=%s realNetwork=%s dest=%s dialDest=%s deadline=%s protector=%T", network, realNet, address, dialAddress, deadline.Format(time.RFC3339Nano), protector)
	} else {
		log.Debugf(Category, "[Protect] UDP dial begin requestedNetwork=%s realNetwork=%s dest=%s dialDest=%s deadline=(none) protector=%T", network, realNet, address, dialAddress, protector)
	}
	loopback := isLoopback(dialAddress)
	if loopback {
		log.Debugf(Category, "[Protect] UDP BYPASS loopback: %s", dialAddress)
	}

	lc := net.ListenConfig{}
	if !loopback {
		lc.Control = func(network, _ string, c syscall.RawConn) error {
			protectErr := ProtectRawConnContext(ctx, realNet, dialAddress, c)
			if protectErr != nil {
				log.Errorf(Category, "[Protect] UDP protection failed network=%s dest=%s err=%v", realNet, address, protectErr)
			}
			return protectErr
		}
	}

	pc, err := lc.ListenPacket(ctx, realNet, listenAddr(realNet))
	if err != nil {
		log.Debugf(Category, "[Protect] UDP listen error network=%s destination=%s dialDest=%s loopback=%v elapsed=%s err=%v", realNet, address, dialAddress, loopback, time.Since(start), err)
		return nil, err
	}

	udpAddr, err := net.ResolveUDPAddr(realNet, dialAddress)
	if err != nil {
		if closeErr := pc.Close(); closeErr != nil {
			log.Debugf(Category, "[Protect] UDP close after resolve error failed network=%s destination=%s closeErr=%v", realNet, address, closeErr)
		}
		log.Debugf(Category, "[Protect] UDP resolve error network=%s destination=%s dialDest=%s elapsed=%s err=%v", realNet, address, dialAddress, time.Since(start), err)
		return nil, err
	}

	log.Debugf(Category, "[Protect] UDP dial OK network=%s destination=%s dialDest=%s loopback=%v elapsed=%s local=%s remote=%s", realNet, address, dialAddress, loopback, time.Since(start), pc.LocalAddr(), udpAddr)
	return &connectedUDPConn{
		PacketConn: pc,
		remoteAddr: udpAddr,
	}, nil
}

type connectedUDPConn struct {
	net.PacketConn
	remoteAddr net.Addr
}

func (c *connectedUDPConn) Write(b []byte) (int, error) {
	return c.WriteTo(b, c.remoteAddr)
}

func (c *connectedUDPConn) RemoteAddr() net.Addr {
	return c.remoteAddr
}

func (p *ProtectedDirectProxy) DialContext(ctx context.Context, metadata *M.Metadata) (net.Conn, error) {
	if p == nil {
		return nil, fmt.Errorf("protected direct proxy is required")
	}
	ctx = withSocketScope(ctx, p.OwnerContext)
	return DialContextWithProtect(ctx, p.DNSCache, metadata.Network.String(), metadata.DestinationAddress())
}

func (p *ProtectedDirectProxy) DialUDP(metadata *M.Metadata) (net.PacketConn, error) {
	if p == nil {
		return nil, fmt.Errorf("protected direct proxy is required")
	}
	ctx := p.OwnerContext
	if ctx == nil {
		ctx = context.Background()
	}
	return DialUDPWithProtect(ctx, p.DNSCache, metadata.Network.String(), metadata.DestinationAddress())
}
