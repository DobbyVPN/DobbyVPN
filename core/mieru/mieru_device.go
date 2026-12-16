package mieru

import (
	"context"
	"errors"
	"net"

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
	config.Transport = mierudbby.Transport{
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			return protected_dialer.DialContextWithProtect(protected_dialer.WithServerEndpoint(ctx), cache, network, address)
		},
		PacketDialer: func(ctx context.Context, network, address string) (net.PacketConn, error) {
			return protected_dialer.DialUDPWithProtect(protected_dialer.WithServerEndpoint(ctx), cache, network, address)
		},
		Resolver: func(ctx context.Context, host string) ([]net.IP, error) {
			addresses, resolveErr := cache.ResolveServerAddresses(ctx, host)
			if resolveErr != nil {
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
	if _, err = client.UpstreamIPsContext(attemptCtx); err != nil {
		cancel()
		return nil, errors.Join(err, client.Close())
	}
	bridge, err := localsocks.New(attemptCtx, client, localsocks.Options{
		ListenAddress:  "127.0.0.1:0",
		Authentication: "password",
		Username:       auth.GenerateRandomAuth(),
		Password:       auth.GenerateRandomAuth(),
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
		log.Errorf("mieru", "Mieru bridge failed: %v", err)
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

func (d *MieruDevice) UpstreamIPs() []net.IP {
	if d == nil {
		return nil
	}
	return d.client.UpstreamIPs()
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
