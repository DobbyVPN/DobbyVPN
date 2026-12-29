package mieru

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	mierudbby "github.com/DobbyVPN/mieru-dbby"
	"github.com/DobbyVPN/mieru-dbby/localsocks"

	"core/auth"
	"core/dnscache"
	"core/log"
	"core/protocol"
	"core/tunnel/protected_dialer"
)

// MieruDevice owns one attempt's client, authenticated local bridge, and teardown.
type MieruDevice struct {
	ctx            context.Context
	cancel         context.CancelFunc
	client         *mierudbby.Client
	bridge         labBridge
	done           chan struct{}
	supervisorDone chan struct{}
	closeErr       error
}

// Each attempt reports at most one warning per operation every five seconds.
// Hooks and asynchronous bridge callbacks may run concurrently.
func newFailureLogger() func(string, error) {
	var mu sync.Mutex
	last := make(map[string]time.Time)
	return func(op string, err error) {
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		mu.Lock()
		now := time.Now()
		if now.Sub(last[op]) < 5*time.Second {
			mu.Unlock()
			return
		}
		last[op] = now
		mu.Unlock()
		log.Warnf("mieru", "Mieru %s failed: %s", op, failureReason(op, err))
	}
}

// Never format arbitrary library or transport-hook errors: they can contain
// credentials or subscription URLs. Report only known, credential-free reasons.
func failureReason(op string, err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	var errno syscall.Errno
	switch {
	case op == "resolve", errors.As(err, &dnsErr):
		return "dns resolution failed"
	case errors.Is(err, protected_dialer.ErrSocketProtectionUnavailable):
		return "socket protection denied"
	case errors.Is(err, mierudbby.ErrCapacity):
		return "connection or session capacity exceeded"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "transport or handshake deadline exceeded"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "remote closed the connection before exchange completed"
	case errors.Is(err, mierudbby.ErrClosed), errors.Is(err, net.ErrClosed):
		return "connection closed"
	case errors.As(err, &errno):
		return errno.Error()
	default:
		return "unclassified transport failure"
	}
}

func NewMieruDevice(ctx context.Context, accepted *protocol.MieruConfig, cache *dnscache.Cache) (*MieruDevice, error) {
	if accepted == nil {
		return nil, errors.New("mieru configuration is required")
	}
	if cache == nil {
		return nil, errors.New("DNS cache is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	config, err := NewClientConfig(*accepted)
	if err != nil {
		cancel()
		return nil, err
	}
	warn := newFailureLogger()
	config.Transport = mierudbby.Transport{
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			ctx = dnscache.InheritEndpointIdentity(ctx, attemptCtx)
			conn, dialErr := protected_dialer.DialContextWithProtect(protected_dialer.WithServerEndpoint(ctx), cache, network, address)
			warn("carrier_dial", dialErr)
			return conn, dialErr
		},
		PacketDialer: func(ctx context.Context, network, address string) (net.PacketConn, error) {
			ctx = dnscache.InheritEndpointIdentity(ctx, attemptCtx)
			conn, dialErr := protected_dialer.DialUDPWithProtect(protected_dialer.WithServerEndpoint(ctx), cache, network, address)
			warn("carrier_packet_dial", dialErr)
			return conn, dialErr
		},
		Resolver: func(ctx context.Context, host string) ([]net.IP, error) {
			ctx = dnscache.InheritEndpointIdentity(ctx, attemptCtx)
			addresses, resolveErr := cache.ResolveServerAddresses(ctx, host)
			if resolveErr != nil {
				warn("resolve", resolveErr)
				return nil, resolveErr
			}
			ips := make([]net.IP, len(addresses))
			for i, address := range addresses {
				ips[i] = address.IP
			}
			return ips, nil
		},
	}
	opts := localsocks.Options{
		ListenAddress: "127.0.0.1:0", Authentication: "password",
		Username: auth.GenerateRandomAuth(), Password: auth.GenerateRandomAuth(), MaxConnections: 1024, OnError: warn,
	}
	var client *mierudbby.Client
	var bridge labBridge
	if sample := labRoute(accepted); sample != nil {
		bridge, err = newPathBridge(attemptCtx, config, opts, sample)
	} else {
		client, err = mierudbby.NewClient(config)
		if err == nil {
			bridge, err = localsocks.New(attemptCtx, client, opts)
		}
	}
	if err != nil {
		cancel()
		if client != nil {
			err = errors.Join(err, client.Close())
		}
		return nil, err
	}
	device := &MieruDevice{
		ctx: attemptCtx, cancel: cancel, client: client, bridge: bridge,
		done: make(chan struct{}), supervisorDone: make(chan struct{}),
	}
	go device.supervise()
	go device.cleanup()
	return device, nil
}

func (d *MieruDevice) supervise() {
	defer close(d.supervisorDone)
	if err := d.bridge.Wait(); err != nil {
		log.Errorf("mieru", "Mieru bridge failed: %s", failureReason("bridge", err))
	}
	d.cancel()
}

func (d *MieruDevice) cleanup() {
	<-d.ctx.Done()
	var clientErr error
	if d.client != nil {
		clientErr = d.client.Close()
	}
	bridgeErr := d.bridge.Close()
	<-d.supervisorDone
	d.closeErr = errors.Join(clientErr, bridgeErr)
	close(d.done)
}

func (d *MieruDevice) Open() error {
	if d == nil {
		return errors.New("mieru device is not initialized")
	}
	return d.bridge.Open()
}

func (d *MieruDevice) GetProxyAddr() string {
	if d == nil {
		return ""
	}
	return d.bridge.ProxyAddress()
}

func (d *MieruDevice) WaitReady(ctx context.Context) error {
	if d == nil {
		return errors.New("mieru device is not initialized")
	}
	return d.bridge.WaitReady(ctx)
}

func (d *MieruDevice) Close() error {
	if d == nil {
		return nil
	}
	d.cancel()
	<-d.done
	return d.closeErr
}

func (d *MieruDevice) CloseContext(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.cancel()
	select {
	case <-d.done:
		return d.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
