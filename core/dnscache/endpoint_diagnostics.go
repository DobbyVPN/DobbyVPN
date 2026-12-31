package dnscache

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"core/log"
)

// EndpointIdentity is diagnostic correlation captured for one protocol
// attempt. It is never an authorization or lifecycle input.
type EndpointIdentity struct {
	SessionID    string
	Generation   uint64
	ProfileIndex int32
}

type endpointIdentityKey struct{}

// WithEndpointIdentity attaches diagnostic attempt identity to ctx.
func WithEndpointIdentity(ctx context.Context, identity EndpointIdentity) context.Context {
	return context.WithValue(ctx, endpointIdentityKey{}, identity)
}

// InheritEndpointIdentity copies only diagnostic endpoint identity from owner.
func InheritEndpointIdentity(ctx, owner context.Context) context.Context {
	if owner == nil {
		return ctx
	}
	identity, ok := owner.Value(endpointIdentityKey{}).(EndpointIdentity)
	if !ok {
		return ctx
	}
	return WithEndpointIdentity(ctx, identity)
}

func endpointIdentityFrom(ctx context.Context) (EndpointIdentity, bool) {
	if ctx == nil {
		return EndpointIdentity{}, false
	}
	identity, ok := ctx.Value(endpointIdentityKey{}).(EndpointIdentity)
	return identity, ok
}

func addEndpointIdentity(ctx context.Context, fields map[string]any) {
	if identity, ok := endpointIdentityFrom(ctx); ok {
		fields["session_id"] = identity.SessionID
		fields["generation"] = identity.Generation
		fields["profile_index"] = identity.ProfileIndex
	}
}

type resolutionSourceContextKey struct{}

type resolutionSourceMarker struct {
	source atomic.Value
}

func withResolutionSourceMarker(ctx context.Context) (context.Context, *resolutionSourceMarker) {
	marker := &resolutionSourceMarker{}
	return context.WithValue(ctx, resolutionSourceContextKey{}, marker), marker
}

func markResolutionSource(ctx context.Context, source string) {
	if ctx == nil {
		return
	}
	if marker, ok := ctx.Value(resolutionSourceContextKey{}).(*resolutionSourceMarker); ok {
		marker.source.Store(source)
	}
}

func resolutionSourceOf(marker *resolutionSourceMarker) string {
	if marker != nil {
		if value := marker.source.Load(); value != nil {
			if source, ok := value.(string); ok && source != "" {
				return source
			}
		}
	}
	return "resolver"
}

var (
	endpointTokenKey     [32]byte
	endpointTokenKeyOnce sync.Once
)

func loadEndpointTokenKey() {
	if _, err := rand.Read(endpointTokenKey[:]); err != nil {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%d", os.Getpid(), time.Now().UnixNano())))
		copy(endpointTokenKey[:], digest[:])
	}
}

func opaqueEndpointToken(kind, value string) string {
	endpointTokenKeyOnce.Do(loadEndpointTokenKey)
	mac := hmac.New(sha256.New, endpointTokenKey[:])
	_, _ = mac.Write([]byte(kind))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func endpointToken(host string) string {
	return opaqueEndpointToken("endpoint", NormalizeHost(host))
}

func canonicalAddressHost(address string) string {
	host := address
	if splitHost, _, err := net.SplitHostPort(address); err == nil {
		host = splitHost
	}
	host = NormalizeHost(host)
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.String()
	}
	return host
}

func addressToken(address string) string {
	return opaqueEndpointToken("address", canonicalAddressHost(address))
}

func addressFamily(address string) string {
	host := canonicalAddressHost(address)
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return "unknown"
	}
	if ip.Is4() {
		return "ipv4"
	}
	return "ipv6"
}

func ipAddressFamily(ip net.IP) string {
	if ip == nil {
		return "unknown"
	}
	if ip.To4() != nil {
		return "ipv4"
	}
	return "ipv6"
}

// LogEndpointDial records one attempt to dial a numeric VPN endpoint peer.
// Callers use it only for marked server-endpoint dials.
func LogEndpointDial(ctx context.Context, host, address, network string, started time.Time, err error) {
	LogEndpointSocket(ctx, host, address, network, started, nil, err)
}

// LogEndpointSocket enriches slow successful TCP dials without changing the
// dial deadline or reading from the application stream.
func LogEndpointSocket(ctx context.Context, host, address, network string, started time.Time, conn net.Conn, err error) {
	logSocket(ctx, host, address, network, started, conn, err, nil)
}

// LogXrayEndpointSocket associates a server dial with Xray's local transport log.
func LogXrayEndpointSocket(ctx context.Context, host, address, network string, started time.Time, conn net.Conn, err error, flow uint32) {
	logSocket(ctx, host, address, network, started, conn, err, &flow)
}

func logSocket(ctx context.Context, host, address, network string, started time.Time, conn net.Conn, err error, flow *uint32) {
	elapsed := time.Since(started)
	fields := map[string]any{
		"endpoint_id":    endpointToken(host),
		"address_id":     addressToken(address),
		"address_family": addressFamily(address),
		"network":        network,
		"result":         "success",
		"duration_ms":    elapsed.Milliseconds(),
	}
	if flow != nil {
		fields["xray_flow"] = *flow
		fields["start_ms"] = started.UnixMilli()
	}
	if err != nil {
		fields["result"] = "error"
	} else if tcp, ok := conn.(*net.TCPConn); ok && tcp != nil {
		// TLS resets can follow a fast connect. Retain the timing on Windows
		// without requesting extra socket statistics on the fast path.
		slow := elapsed >= 500*time.Millisecond
		if runtime.GOOS == "windows" || slow {
			addDialTiming(tcp.LocalAddr(), started, elapsed, fields)
		}
		if slow {
			addSlowTCPInfo(tcp, fields)
		}
	}
	addEndpointIdentity(ctx, fields)
	log.Info(Category, "endpoint dial completed", fields)
}

func logEndpointResolution(ctx context.Context, started time.Time, host, source, staticOverride string, addresses []net.IPAddr, revision uint64, resolverIdentity string, resultErr error) {
	ids := make([]string, 0, len(addresses))
	families := make([]string, 0, 2)
	seenFamilies := make(map[string]struct{})
	for _, address := range addresses {
		ids = append(ids, addressToken(address.IP.String()))
		family := ipAddressFamily(address.IP)
		if _, ok := seenFamilies[family]; !ok {
			seenFamilies[family] = struct{}{}
			families = append(families, family)
		}
	}
	fields := map[string]any{
		"resolution_source": source,
		"static_override":   staticOverride,
		"endpoint_id":       endpointToken(host),
		"network_revision":  revision,
		"resolver_id":       resolverLogIdentity(resolverIdentity).String(),
		"address_ids":       ids,
		"address_families":  families,
		"result":            "success",
		"duration_ms":       time.Since(started).Milliseconds(),
	}
	if resultErr != nil {
		fields["result"] = "error"
	}
	addEndpointIdentity(ctx, fields)
	log.Info(Category, "endpoint resolution completed", fields)
}

// Correlate endpoint sockets with the runner's pre-NAT handshake metadata.
// The client DNS socket and the physical endpoint socket use different ports.
func addDialTiming(local net.Addr, started time.Time, elapsed time.Duration, fields map[string]any) {
	fields["dial_start_us"] = started.UnixMicro()
	fields["dial_duration_us"] = elapsed.Microseconds()
	if addr, ok := local.(*net.TCPAddr); ok && addr != nil && addr.Port > 0 && addr.Port <= 65535 {
		fields["endpoint_local_port"] = addr.Port
	}
}
