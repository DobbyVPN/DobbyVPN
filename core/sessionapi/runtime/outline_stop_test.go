package runtime

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/dnscache"
	"core/outline"
	"core/protocol"
	"core/sessionapi"
	"core/tunnel"

	"golang.org/x/net/proxy"
)

const outlineByNameConfig = `
[[Outline]]
Description = "outline"
Server = "outline.example"
Port = 8388
Password = "synthetic-password"
`

// stuckRouterDNS stands for the router's DNS as the Windows resolver sees it:
// a lookup of the Outline server name does not answer, and the work behind it
// (socket setup through the system's interface and route tables) does not
// notice a cancelled context. It returns only when the test releases it.
type stuckRouterDNS struct {
	release chan struct{}
	pending atomic.Int32
}

func (r *stuckRouterDNS) resolve(context.Context, string) ([]net.IPAddr, error) {
	r.pending.Add(1)
	defer r.pending.Add(-1)
	<-r.release
	return nil, context.DeadlineExceeded
}

// outlineProtectionCore stands for the platform network core: Connect turns
// the fail-closed protection on and installs the physical network's DNS,
// Attach hands over the protocol's local SOCKS endpoint, Disconnect releases
// the protection.
type outlineProtectionCore struct {
	cache *dnscache.Cache
	dns   *stuckRouterDNS
	on    atomic.Bool
	mu    sync.Mutex
	proxy string
}

func (c *outlineProtectionCore) Connect(context.Context) error {
	c.cache.SetResolver("home-wifi", c.dns.resolve)
	c.on.Store(true)
	return nil
}
func (c *outlineProtectionCore) Disconnect(context.Context) error {
	c.on.Store(false)
	return nil
}
func (c *outlineProtectionCore) Attach(_ context.Context, _ uint64, address string, _ *dnscache.Cache, _ *tunnel.BypassPolicy) error {
	c.mu.Lock()
	c.proxy = address
	c.mu.Unlock()
	return nil
}
func (*outlineProtectionCore) Detach(context.Context, uint64) error { return nil }
func (*outlineProtectionCore) ProtocolParameters() (int, string)    { return 0, "" }

func (c *outlineProtectionCore) socksAddress() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.proxy
}

func waitManager(t *testing.T, m *sessionapi.Manager, id string, limit time.Duration, done func(sessionapi.SnapshotResult) bool) (sessionapi.SnapshotResult, bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		snapshot, err := m.Snapshot(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if done(snapshot) || time.Now().After(deadline) {
			return snapshot, done(snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The Outline server stops answering while apps keep reconnecting -> Stop
// releases the protection within a few seconds and the internet works.
func TestOutlineServerStopsAnsweringWhileAppsReconnectThenStopReleasesProtection(t *testing.T) {
	dns := &stuckRouterDNS{release: make(chan struct{})}
	t.Cleanup(func() { close(dns.release) })
	var core *outlineProtectionCore
	r := New(Options{
		NewDevice: func(ctx context.Context, profile sessionapi.RuntimeProfile, cache *dnscache.Cache) (protocol.ProtocolDevice, error) {
			return outline.NewOutlineDevice(ctx, profile.Config.OutlineURL, cache)
		},
		NewCore: func(_ io.ReadWriteCloser, cache *dnscache.Cache) sessionCore {
			core = &outlineProtectionCore{cache: cache, dns: dns}
			return core
		},
		InitialReadiness: func(context.Context, sessionapi.SessionRef, string) error { return nil },
		ConnectedHealth: func(ctx context.Context, _ sessionapi.SessionRef, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})
	m := sessionapi.NewManager(sessionapi.ManagerOptions{Runtime: r})
	snapshot, err := m.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	id := snapshot.SessionID
	if _, err = m.Configure(context.Background(), id, snapshot.Sequence, []byte(outlineByNameConfig)); err != nil {
		t.Fatal(err)
	}
	snapshot, err = m.Snapshot(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	started, err := m.Start(context.Background(), id, snapshot.Sequence, sessionapi.StartTarget{Mode: sessionapi.ProfileIndex, Index: 0})
	if err != nil {
		t.Fatal(err)
	}
	if connected, ok := waitManager(t, m, id, 10*time.Second, func(s sessionapi.SnapshotResult) bool { return s.State == sessionapi.StateConnected }); !ok {
		t.Fatalf("session did not connect: %#v", connected)
	}

	// Apps keep opening connections through the tunnel; each one waits for
	// the Outline server's address.
	credentials, address, _ := strings.Cut(core.socksAddress(), "@")
	user, password, _ := strings.Cut(credentials, ":")
	socks, err := proxy.SOCKS5("tcp", address, &proxy.Auth{User: user, Password: password}, proxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	appCtx, stopApps := context.WithCancel(context.Background())
	t.Cleanup(stopApps)
	const apps = 100
	for range apps {
		go func() {
			if conn, dialErr := socks.(proxy.ContextDialer).DialContext(appCtx, "tcp", "198.51.100.1:443"); dialErr == nil {
				_ = conn.Close()
			}
		}()
	}
	if _, ok := waitManager(t, m, id, 10*time.Second, func(sessionapi.SnapshotResult) bool { return dns.pending.Load() > 0 }); !ok {
		t.Fatal("no app connection reached the Outline server lookup")
	}
	time.Sleep(200 * time.Millisecond) // let the rest of the apps pile up
	t.Logf("pending server lookups before Stop: %d", dns.pending.Load())

	stopAt := time.Now()
	if _, err = m.Stop(context.Background(), id, started.Generation); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped, ok := waitManager(t, m, id, 5*time.Second, func(s sessionapi.SnapshotResult) bool {
		return s.State != sessionapi.StateStopping && (s.CleanupComplete || s.State == sessionapi.StateFailed)
	})
	if !ok || stopped.State == sessionapi.StateFailed || !stopped.CleanupComplete {
		t.Fatalf("Stop did not finish within 5 s: state=%s failure=%s message=%q", stopped.State, stopped.LastFailure, stopped.LastFailureMessage)
	}
	t.Logf("Stop finished in %s", time.Since(stopAt).Round(time.Millisecond))
	if stopped.VPNActive {
		t.Fatal("vpn_active stayed true after Stop")
	}
	if core.on.Load() {
		t.Fatal("the fail-closed protection is still on after Stop: the internet stays blocked")
	}
}
