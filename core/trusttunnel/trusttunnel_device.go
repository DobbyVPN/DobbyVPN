package trusttunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"core/auth"
	"core/common"
	"core/dnscache"
	log "core/log"
	"core/protocol"
	"core/trusttunnel/internal"
	"core/tunnel/protected_dialer"

	tt "trusttunnel-go/manager"
)

type nativeTunnel interface {
	Start(string) error
	Stop()
	SetStateChangedCallback(tt.StateChangedFunc)
	SetLogCallback(tt.LogFunc)
	SetProtectSocketCallback(tt.ProtectSocketFunc)
}

type TrustTunnelDevice struct {
	trusttunnelInstance nativeTunnel
	config              map[string]any
	proxyAddr           string
	socksAddress        string
	svrIP               net.IP
	upstreamIPs         []net.IP
	cache               *dnscache.Cache
	forwarders          []*endpointForwarder
	ctx                 context.Context
	cancel              context.CancelFunc
	readiness           *nativeReadiness
	lifecycleMu         sync.Mutex
	cleanup             common.Cleanup
	nativeOwned         bool
	closed              bool
}

const socksAddressLogField = "socks_address"

var protectSocket = protected_dialer.ProtectSocketDestinations

func protectTrustTunnelSocket(ctx context.Context, addresses []string, fd int) int {
	if err := protectSocket(ctx, fd, addresses); err != nil {
		log.Errorf("trusttunnel", "[TrustTunnel] socket protection failed: %v", err)
		return 1
	}
	return 0
}

func NewTrustTunnelDevice(ctx context.Context, accepted map[string]any, cache *dnscache.Cache) (*TrustTunnelDevice, error) {
	startedAt := time.Now()
	parsedConfig := protocol.CloneFields(accepted)
	endpoint, ok := parsedConfig["endpoint"].(map[string]any)
	if !ok {
		return nil, errors.New("invalid endpoint configuration")
	}
	addresses, ip, err := internal.PrepareEndpointAddresses(ctx, endpoint, cache.ResolveServerAddresses)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare TrustTunnel endpoint addresses: %w", err)
	}
	upstreamIPs, err := numericEndpointIPs(addresses)
	if err != nil {
		return nil, fmt.Errorf("failed to retain numeric TrustTunnel endpoint addresses: %w", err)
	}
	endpoint["addresses"] = addresses
	// Native reconnect must not fall back to direct application/DNS traffic
	// before the shared health monitor retires this attempt. Network lifetime
	// and configured bypass remain owned by the shared packet router.
	parsedConfig["killswitch_enabled"] = true
	parsedConfig["killswitch_allow_ports"] = []any{}
	dns := common.VPNDNSServers()
	dnsUpstreams := make([]any, len(dns))
	for i, server := range dns {
		dnsUpstreams[i] = net.JoinHostPort(server, "53")
	}
	endpoint["dns_upstreams"] = dnsUpstreams
	delete(parsedConfig, "dns_upstreams") // Superseded legacy native DNS field.

	// Pick a free local port for the SOCKS inbound.
	listenConfig := net.ListenConfig{}
	l, err := listenConfig.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to allocate local port: %w", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	socksUser := auth.GenerateRandomAuth()
	socksPass := auth.GenerateRandomAuth()

	// Rewrite listener.socks configuration
	listenerIface, ok := parsedConfig["listener"]
	if !ok {
		listenerIface = make(map[string]interface{})
		parsedConfig["listener"] = listenerIface
	}
	listener, ok := listenerIface.(map[string]interface{})
	if !ok {
		return nil, errors.New("invalid listener section in config")
	}

	socksIface, ok := listener["socks"]
	if !ok {
		socksIface = make(map[string]interface{})
		listener["socks"] = socksIface
	}
	socks, ok := socksIface.(map[string]interface{})
	if !ok {
		return nil, errors.New("invalid listener.socks section in config")
	}

	socksAddress := fmt.Sprintf("127.0.0.1:%d", port)
	socks["address"] = socksAddress
	socks["username"] = socksUser
	socks["password"] = socksPass

	deviceContext, cancelDevice := context.WithCancel(ctx)
	d := &TrustTunnelDevice{
		trusttunnelInstance: tt.NewTrustTunnelManager(),
		config:              parsedConfig,
		proxyAddr:           fmt.Sprintf("%s:%s@127.0.0.1:%d", socksUser, socksPass, port),
		socksAddress:        socksAddress,
		svrIP:               ip,
		upstreamIPs:         upstreamIPs,
		cache:               cache,
		ctx:                 deviceContext,
		cancel:              cancelDevice,
		readiness:           newNativeReadiness(),
	}

	d.trusttunnelInstance.SetLogCallback(internal.LogFunc)
	d.trusttunnelInstance.SetStateChangedCallback(func(state tt.VpnState) {
		if d.readiness.update(state) {
			log.Info("trusttunnel", "TrustTunnel native transport state changed", map[string]any{
				socksAddressLogField: socksAddress,
				"native_state":       nativeStateName(state),
				"native_state_value": int(state),
			})
		}
	})

	numericAddresses := make([]string, len(addresses))
	for i, address := range addresses {
		numericAddresses[i] = address.(string)
	}
	// The callback captures this attempt, rather than consulting a mutable
	// "current generation" when native code eventually creates a socket.
	d.trusttunnelInstance.SetProtectSocketCallback(func(fd int) int {
		return protectTrustTunnelSocket(d.ctx, numericAddresses, fd)
	})

	endpointHostname, _ := endpoint["hostname"].(string)
	log.Info("trusttunnel", "TrustTunnel endpoint prepared for native start", map[string]any{
		"endpoint_hostname":    endpointHostname,
		"endpoint_addresses":   addresses,
		"selected_address":     ip.String(),
		socksAddressLogField:   socksAddress,
		"socks_listener_state": "not_started",
		"preparation_elapsed":  time.Since(startedAt).Truncate(time.Millisecond).String(),
		"vpn_dns_servers":      dns,
		"direct_fallback":      false,
	})
	return d, nil
}

func numericEndpointIPs(addresses []any) ([]net.IP, error) {
	ips := make([]net.IP, 0, len(addresses))
	for index, value := range addresses {
		address, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("endpoint address[%d] is not a string", index)
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = strings.Trim(address, "[]")
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return nil, fmt.Errorf("endpoint address[%d] %q is not numeric: %w", index, address, err)
		}
		ips = append(ips, net.IP(ip.AsSlice()))
	}
	if len(ips) == 0 {
		return nil, errors.New("no numeric endpoint addresses")
	}
	return ips, nil
}

func (d *TrustTunnelDevice) Open(routingTableID int, uplinkIface string) error {
	if d == nil {
		return errors.New("trusttunnel device is not initialized")
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.closed {
		return errNativeStopped
	}
	if d.nativeOwned {
		return errors.New("TrustTunnel native transport already opened")
	}
	select {
	case <-d.ctx.Done():
		return d.ctx.Err()
	case nativeOwner <- struct{}{}:
		d.nativeOwned = true
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}

	startedAt := time.Now()
	parsedConfig := d.config
	endpoint, _ := parsedConfig["endpoint"].(map[string]any)
	addresses, _ := endpoint["addresses"].([]any)
	localAddresses := make([]any, 0, len(addresses))
	for _, value := range addresses {
		address, _ := value.(string)
		forwarder, err := newEndpointForwarder(d.ctx, d.cache, address)
		if err != nil {
			return fmt.Errorf("prepare protected native endpoint %s: %w", address, err)
		}
		d.forwarders = append(d.forwarders, forwarder)
		localAddresses = append(localAddresses, forwarder.localAddress())
		log.Info("trusttunnel", "TrustTunnel protected endpoint forwarder ready", map[string]any{
			"destination": address, "local_address": forwarder.localAddress(), "transports": "TCP,UDP",
		})
	}
	endpoint["addresses"] = localAddresses

	routingIface, ok := parsedConfig["routing"]
	if !ok {
		routingIface = make(map[string]interface{})
		parsedConfig["routing"] = routingIface
	}
	routingMap, ok := routingIface.(map[string]interface{})
	if !ok {
		return errors.New("invalid routing section in config")
	}

	routingMap["routing_table_id"] = routingTableID
	if uplinkIface != "" {
		routingMap["uplink_interface"] = uplinkIface
	}

	buf := new(bytes.Buffer)
	if err := toml.NewEncoder(buf).Encode(parsedConfig); err != nil {
		return fmt.Errorf("failed to re-encode config with routing: %w", err)
	}
	finalConfig := buf.String()

	loglevel, err := internal.ExtractLogLevel(parsedConfig)
	if err != nil {
		log.Warnf("trusttunnel", "[TrustTunnel] invalid log level, using info: %v", err)
	}
	internal.SetLogLevel(loglevel)
	if err := d.trusttunnelInstance.Start(finalConfig); err != nil {
		return fmt.Errorf("failed to start trusttunnel: %w", err)
	}

	endpointHostname, _ := endpoint["hostname"].(string)
	log.Info("trusttunnel", "TrustTunnel native start accepted; local SOCKS listener readiness is not observed here", map[string]any{
		"endpoint_hostname":        endpointHostname,
		"selected_address":         d.svrIP.String(),
		socksAddressLogField:       d.socksAddress,
		"native_start_result":      "accepted",
		"socks_listener_readiness": "unobserved",
		"start_elapsed":            time.Since(startedAt).Truncate(time.Millisecond).String(),
	})

	return nil
}

// WaitReady uses the caller's existing readiness-attempt deadline. Accepting
// native Start is asynchronous and is not evidence of an upstream connection.
func (d *TrustTunnelDevice) WaitReady(ctx context.Context) error {
	if d == nil || d.readiness == nil {
		return errors.New("TrustTunnel native readiness unavailable")
	}
	started := time.Now()
	err := d.readiness.wait(ctx)
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	log.Info("trusttunnel", "TrustTunnel native readiness wait finished", map[string]any{
		socksAddressLogField: d.socksAddress,
		"elapsed":            time.Since(started).Truncate(time.Millisecond).String(),
		"error":              errorText,
	})
	return err
}

// UpstreamIPs returns the numeric addresses TrustTunnel can use for its native
// upstream connection, for diagnostics. This inventory does not authorize
// application bypass. The returned slices do not expose the device's state.
func (d *TrustTunnelDevice) UpstreamIPs() []net.IP {
	if d == nil {
		return nil
	}
	ips := make([]net.IP, len(d.upstreamIPs))
	for index, ip := range d.upstreamIPs {
		ips[index] = append(net.IP(nil), ip...)
	}
	return ips
}

func (d *TrustTunnelDevice) GetProxyAddr() string {
	if d == nil {
		return ""
	}
	return d.proxyAddr
}

func (d *TrustTunnelDevice) Close() error { return d.CloseContext(context.Background()) }

// CloseContext retains native ownership until Stop and all forwarders finish.
func (d *TrustTunnelDevice) CloseContext(ctx context.Context) error {
	if d == nil {
		return errors.New("trusttunnel device is not initialized")
	}
	if d.cancel != nil {
		d.cancel()
	}
	if d.readiness != nil {
		d.readiness.close()
	}
	return d.cleanup.CloseContext(ctx, d.close)
}

func (d *TrustTunnelDevice) close() error {
	if d == nil {
		// A device that was never created holds nothing; Stop must not fail on it.
		return nil
	}
	if d.readiness != nil {
		d.readiness.close()
	}
	if d.cancel != nil {
		d.cancel()
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.closed {
		return nil
	}
	if d.trusttunnelInstance != nil {
		d.trusttunnelInstance.SetStateChangedCallback(nil)
	}
	if d.nativeOwned {
		d.trusttunnelInstance.Stop()
	}
	var closeErr error
	for _, forwarder := range d.forwarders {
		closeErr = errors.Join(closeErr, forwarder.Close())
	}
	if closeErr != nil {
		return closeErr
	}
	d.closed = true
	if d.nativeOwned {
		<-nativeOwner
		d.nativeOwned = false
	}
	return nil
}
