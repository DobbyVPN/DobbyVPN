package protected_dialer

import (
	"context"
	"fmt"
	"net"
	"runtime"

	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"

	"core/dnscache"
	"core/log"
)

type outlineStreamDialer struct {
	spare    chan struct{}
	owner    context.Context
	dnsCache *dnscache.Cache
	register func(context.Context, net.Conn) error
}

func (d outlineStreamDialer) DialStream(ctx context.Context, addr string) (transport.StreamConn, error) {
	conn, err := dialProtectedTCP(WithServerEndpoint(withSocketScope(ctx, d.owner)), d.dnsCache, "tcp", addr, d.spare)
	if err != nil {
		return nil, err
	}
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("outline protected stream dialer returned %T for %s", conn, addr)
	}
	if d.register != nil {
		if err := d.register(ctx, tcpConn); err != nil {
			_ = tcpConn.Close()
			return nil, fmt.Errorf("register pending Outline stream connection: %w", err)
		}
	}
	return tcpConn, nil
}

type outlinePacketDialer struct {
	dnsCache *dnscache.Cache
	owner    context.Context
}

func (d outlinePacketDialer) DialPacket(ctx context.Context, addr string) (net.Conn, error) {
	return DialUDPConnWithProtect(WithServerEndpoint(withSocketScope(ctx, d.owner)), d.dnsCache, "udp", addr)
}

// NewOutlineProviders returns the config URL registry for Outline. Its base
// stream and packet dialers are the attempt-scoped protected dialers; the base
// packet listener is the registry's default &transport.UDPListener{}.
func NewOutlineProviders(owner context.Context, dnsCache *dnscache.Cache, register func(context.Context, net.Conn) error) configurl.MutableRegistry {
	registry := configurl.NewRegistry()
	streamDialer := outlineStreamDialer{owner: owner, dnsCache: dnsCache, register: register}
	configurl.RegisterBase(registry, func(context.Context, configurl.Registry, *configurl.Config) (transport.StreamDialer, error) {
		return streamDialer, nil
	})
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		streamDialer.spare = make(chan struct{}, 1)
	}
	packetDialer := outlinePacketDialer{dnsCache, owner}
	configurl.RegisterBase(registry, func(context.Context, configurl.Registry, *configurl.Config) (transport.PacketDialer, error) {
		return packetDialer, nil
	})
	log.Debugf(Category, "[Protect][Outline] SDK providers use attempt-scoped protected stream/packet dialers")
	configurl.RegisterDefaultTypes(registry)
	registerOutlineVerifiedTLS(registry)
	registerOutlineWebsocketStreams(registry)
	registerOutlineWebsocketPackets(registry)
	return registry
}
