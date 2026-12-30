package mieru

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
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
	bridge         *localsocks.Bridge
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
	client, err := mierudbby.NewClient(config)
	if err != nil {
		cancel()
		return nil, err
	}
	bridge, err := localsocks.New(attemptCtx, client, localsocks.Options{
		ListenAddress:  "127.0.0.1:0",
		Authentication: "password",
		Username:       auth.GenerateRandomAuth(),
		Password:       auth.GenerateRandomAuth(),
		MaxConnections: 1024,
		OnError:        warn,
		OnOpening:      newOpeningLogger(),
	})
	if err != nil {
		cancel()
		return nil, errors.Join(err, client.Close())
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
	clientErr := d.client.Close()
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

// Separate budgets keep normal setup bursts from hiding later outliers.
// The local UDP port joins the first DNS datagram to the router trace.
func newOpeningLogger() func(mierudbby.OpeningStats, int) {
	var ordinary, slow, links, slowLinks atomic.Uint64
	return func(v mierudbby.OpeningStats, port int) {
		if port != 0 {
			if links.Add(1) <= 128 || (v.FinishedUS >= 500000 && slowLinks.Add(1) <= 64) {
				log.Infof("mieru", "DNS relay association=%d carrier=%d relay_port=%d", v.Session, v.Carrier, port)
			}
			return
		}
		budget := &ordinary
		if v.Failed || v.FinishedUS >= 500000 || v.Sends > 1 || v.GapUS >= 0 {
			budget = &slow
		}
		if n := budget.Add(1); n > 64 {
			if n == 65 {
				log.Infof("mieru", "UDP setup trace budget reached slow=%t", budget == &slow)
			}
			return
		}
		phase := "ready"
		if v.Failed {
			phase = "handshake"
			if v.Carrier == 0 {
				phase = "admission"
			} else if v.FirstUS < 0 {
				phase = "before_write"
			}
		}
		log.Info("mieru", "UDP setup", map[string]any{
			"stage":       phase,
			"association": v.Session, "carrier": v.Carrier, "start_ms": v.StartedMS, "admission_us": v.AdmissionUS,
			"first_send_us": v.FirstUS, "initial_rto_us": v.InitialUS, "sends": v.Sends, "retry_us": v.RetryUS,
			"retry_reason": v.Reason, "retry_timer_us": v.TimerUS, "ack_us": v.AckUS, "first_inbound_us": v.InboundUS,
			"gap_us": v.GapUS, "contiguous_us": v.ContiguousUS, "finished_us": v.FinishedUS, "failed": v.Failed,
		})
	}
}
