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

type transportTimingKey struct{}

// DialTiming binds a single socket attempt to the Xray dispatch log. Atomics
// permit a pending dial to be cancelled during the socket control callback.
type DialTiming struct {
	FlowID    uint32
	ControlUS atomic.Int64
}

func WithDialTiming(ctx context.Context, timing *DialTiming) context.Context {
	return context.WithValue(ctx, transportTimingKey{}, timing)
}
func TimingFrom(ctx context.Context) *DialTiming {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(transportTimingKey{}).(*DialTiming)
	return v
}

// LogEndpointDial records one attempt to dial a numeric VPN endpoint peer.
// Callers use it only for marked server-endpoint dials.
func LogEndpointDial(ctx context.Context, host, address, network string, started time.Time, err error) {
	LogEndpointSocket(ctx, host, address, network, started, nil, err)
}

// LogEndpointSocket enriches slow successful TCP dials without changing the
// dial deadline or reading from the application stream.
func LogEndpointSocket(ctx context.Context, host, address, network string, started time.Time, conn net.Conn, err error) {
	elapsed := time.Since(started)
	fields := map[string]any{
		"endpoint_id":    endpointToken(host),
		"address_id":     addressToken(address),
		"address_family": addressFamily(address),
		"network":        network,
		"result":         "success",
		"duration_ms":    elapsed.Milliseconds(),
	}
	if err != nil {
		fields["result"] = "error"
	} else if tcp, ok := conn.(*net.TCPConn); ok && tcp != nil && elapsed >= 500*time.Millisecond {
		addSlowTCPInfo(tcp, fields)
	}
	if timing := TimingFrom(ctx); timing != nil {
		if timing.FlowID != 0 {
			fields["xray_flow"] = timing.FlowID
		}
		if elapsed >= 500*time.Millisecond && (network == "tcp" || network == "tcp4" || network == "tcp6") {
			if _, present := fields["tcp_info_available"]; !present {
				fields["tcp_info_available"] = false
			}
		}
		fields["control_us"] = timing.ControlUS.Load()
		fields["dial_start_ms"] = started.UnixMilli()
		fields["dial_us"] = elapsed.Microseconds()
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
