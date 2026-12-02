//go:build linux && !android

package dnscache

import (
	"context"

	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"strconv"
	"syscall"

	"github.com/miekg/dns"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

// UseInterface selects resolved's physical-link resolver before VPN DNS is
// installed. A loopback stub and the global VPN routing domain are never used.
func (c *Cache) UseInterface(index int) error {
	if index <= 0 || index > math.MaxInt32 {
		return fmt.Errorf("invalid underlying interface index %d", index)
	}
	iface, err := net.InterfaceByIndex(index)
	if err != nil {
		return err
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return err
	}
	linkIndex := int32(index)
	identity := fmt.Sprintf("%s:%d:%v", iface.Name, index, addresses)
	c.SetResolver(identity, func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return resolveOnLink(ctx, linkIndex, host)
	})
	return nil
}

type linkAddress struct {
	Index   int32
	Family  int32
	Address []byte
}

func resolveOnLink(ctx context.Context, index int32, host string) (addresses []net.IPAddr, resultErr error) {
	conn, link, err := openResolvedLink(ctx, index)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	manager := conn.Object("org.freedesktop.resolve1", "/org/freedesktop/resolve1")
	// Retain the per-link DNS identity around the query. Native cache updates
	// belong to resolved; an answer racing link reconfiguration is discarded.
	var before, after dbus.Variant
	if err := link.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.resolve1.Link", "DNS").Store(&before); err != nil {
		return nil, err
	}
	var records []linkAddress
	var canonical string
	var flags uint64
	if err := manager.CallWithContext(ctx, "org.freedesktop.resolve1.Manager.ResolveHostname", 0, index, host, int32(unix.AF_UNSPEC), uint64(0)).Store(&records, &canonical, &flags); err != nil {
		return nil, resolvedNegativeAnswer(host, err)
	}
	if err := link.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.resolve1.Link", "DNS").Store(&after); err != nil {
		return nil, err
	}
	if before.String() != after.String() {
		return nil, errors.New("underlying DNS changed during lookup")
	}
	for _, record := range records {
		if record.Index != 0 && record.Index != index {
			return nil, fmt.Errorf("resolver returned an address from interface %d, expected %d", record.Index, index)
		}
		if (record.Family != unix.AF_INET && record.Family != unix.AF_INET6) || record.Family == unix.AF_INET && len(record.Address) != net.IPv4len || record.Family == unix.AF_INET6 && len(record.Address) != net.IPv6len {
			return nil, errors.New("invalid native resolver address length")
		}
		ip := net.IP(record.Address)
		address := net.IPAddr{IP: ip}
		if ip.To4() == nil && ip.IsLinkLocalUnicast() {
			address.Zone = strconv.Itoa(int(index))
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}

type linuxDNSServer struct {
	Family  int32
	Address []byte
	Port    uint16
	Name    string
}
type linuxDNSLink struct {
	index    int32
	name     string
	identity string
	native   bool
	servers  []netip.AddrPort
}

// Read the link settings in one resolved reply. Include transport, validation,
// addresses and interface identity in the fence checked after every lookup.
func captureLinuxDNSLink(ctx context.Context, index int) (result linuxDNSLink, resultErr error) {
	if index <= 0 || index > math.MaxInt32 {
		return result, fmt.Errorf("invalid physical link %d", index)
	}
	iface, err := net.InterfaceByIndex(index)
	if err != nil {
		return result, err
	}
	local, err := iface.Addrs()
	if err != nil {
		return result, err
	}
	conn, link, err := openResolvedLink(ctx, int32(index))
	if err != nil {
		return result, err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	var properties map[string]dbus.Variant
	if readErr := link.CallWithContext(ctx, "org.freedesktop.DBus.Properties.GetAll", 0, "org.freedesktop.resolve1.Link").Store(&properties); readErr != nil {
		return result, readErr
	}
	tlsMode, tlsOK := properties["DNSOverTLS"].Value().(string)
	validation, validationOK := properties["DNSSEC"].Value().(string)
	if !tlsOK || !validationOK {
		return result, errors.New("physical DNS policy unavailable")
	}
	result.index = int32(index)
	result.name = iface.Name
	result.native = tlsMode != "no" || validation != "no"
	var servers []linuxDNSServer
	extended, ok := properties["DNSEx"]
	if !ok {
		return result, errors.New("physical DNS server configuration unavailable")
	}
	if decodeErr := extended.Store(&servers); decodeErr != nil {
		return result, decodeErr
	}
	result.identity = fmt.Sprintf("linux:%s:%d:%s:%v:%s:%s:%s", iface.Name, index, iface.HardwareAddr, local, tlsMode, validation, extended.String())
	err = result.setServers(servers)
	return result, err
}

func (result *linuxDNSLink) setServers(servers []linuxDNSServer) error {
	for _, server := range servers {
		ip, ok := netip.AddrFromSlice(server.Address)
		if !ok || ip.IsLoopback() || ip.IsUnspecified() || server.Family != unix.AF_INET && server.Family != unix.AF_INET6 {
			return errors.New("invalid underlying DNS address")
		}
		ip = ip.Unmap()
		if ip.Is6() && ip.IsLinkLocalUnicast() {
			ip = ip.WithZone(result.name)
		}
		port := server.Port
		if port == 0 {
			port = 53
		}
		result.servers = append(result.servers, netip.AddrPortFrom(ip, port))
		result.native = result.native || server.Name != "" || port == 853
	}
	return nil
}

// CaptureLinuxLink exposes the configured address inventory for diagnostics.
func CaptureLinuxLink(ctx context.Context, index int) (string, []netip.Addr, error) {
	link, err := captureLinuxDNSLink(ctx, index)
	if err != nil {
		return "", nil, err
	}
	servers := make([]netip.Addr, 0, len(link.servers))
	for _, server := range link.servers {
		servers = append(servers, server.Addr().WithZone(""))
	}
	return link.identity, servers, nil
}

// CaptureLinuxBootstrap uses backend-owned DNS sockets for plain DNS.
// Policies requiring the shared resolver fail closed until isolated sockets
// can honor their validation and encryption requirements.
// The optional legacy authorization hook is ignored; shared-service egress is
// never authorized, including when a caller supplies that hook.
func CaptureLinuxBootstrap(ctx context.Context, index, mark int, _ ...func(context.Context, int, int, []netip.AddrPort) (func() error, error)) (string, Resolver, error) {
	link, err := captureLinuxDNSLink(ctx, index)
	if err != nil {
		return "", nil, err
	}
	resolve, err := linuxBootstrapResolver(link, mark)
	if err != nil {
		return "", nil, err
	}
	lookup := func(ctx context.Context, host string) ([]net.IPAddr, error) {
		addresses, lookupErr := resolve(ctx, host)
		if lookupErr != nil {
			return nil, lookupErr
		}
		current, err := captureLinuxDNSLink(ctx, index)
		if err != nil || current.identity != link.identity {
			return nil, errors.Join(err, errors.New("physical DNS configuration changed during lookup"))
		}
		return addresses, nil
	}
	return link.identity, lookup, nil
}

func linuxBootstrapResolver(link linuxDNSLink, mark int) (Resolver, error) {
	if link.native {
		return nil, errors.New("physical DNS policy requires unsupported isolated validation or encryption")
	}
	upstreams := make([]string, 0, len(link.servers))
	for _, server := range link.servers {
		upstreams = append(upstreams, server.String())
	}
	dialer := LinuxPhysicalDialer(link.name, mark)
	var resolve Resolver = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return resolveCapturedDNSServers(ctx, host, upstreams, dialer, link.identity, []uint16{dns.TypeA, dns.TypeAAAA})
	}
	return resolve, nil
}

// LinuxPhysicalDialer binds only the sockets opened by this caller to the uplink.
func LinuxPhysicalDialer(ifname string, mark int) *net.Dialer {
	return &net.Dialer{Control: func(_, _ string, raw syscall.RawConn) error {
		var socketErr error
		err := raw.Control(func(fd uintptr) {
			socketErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, ifname)
			if socketErr == nil {
				socketErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, mark)
			}
		})
		return errors.Join(err, socketErr)
	}}
}

func openResolvedLink(ctx context.Context, index int32) (*dbus.Conn, dbus.BusObject, error) {
	socket, err := (&net.Dialer{}).DialContext(ctx, "unix", "/run/dbus/system_bus_socket")
	if err != nil {
		return nil, nil, fmt.Errorf("connect underlying resolver bus: %w", err)
	}
	conn, err := dbus.NewConn(socket, dbus.WithContext(ctx))
	if err != nil {
		return nil, nil, errors.Join(err, socket.Close())
	}
	fail := func(err error) (*dbus.Conn, dbus.BusObject, error) { return nil, nil, errors.Join(err, conn.Close()) }
	if err := conn.Auth(nil); err != nil {
		return fail(err)
	}
	if err := conn.Hello(); err != nil {
		return fail(err)
	}
	var path dbus.ObjectPath
	if err := conn.Object("org.freedesktop.resolve1", "/org/freedesktop/resolve1").CallWithContext(ctx, "org.freedesktop.resolve1.Manager.GetLink", 0, index).Store(&path); err != nil {
		return fail(err)
	}
	object := conn.Object("org.freedesktop.resolve1", path)
	return conn, object, nil
}

// resolvedNegativeAnswer turns systemd-resolved's "no such name" and "no such
// record" errors into a negative answer, so the cache does not replace them
// with an address remembered for DNS failures.
func resolvedNegativeAnswer(host string, err error) error {
	var resolved dbus.Error
	if errors.As(err, &resolved) && (resolved.Name == "org.freedesktop.resolve1.DnsError.NXDOMAIN" || resolved.Name == "org.freedesktop.resolve1.NoSuchRR") {
		return &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return err
}
