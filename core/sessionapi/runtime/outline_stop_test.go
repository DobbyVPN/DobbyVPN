package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"runtime/pprof"
	"strconv"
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

// testNetwork is the laptop's network as the test sees it: the fail-closed
// protection, the router's DNS, the Outline server and a site on the internet.
// Platform work behind DNS (reading the network, socket setup) is serialized
// and ignores cancellation, as the Windows system calls in the reported logs.
type testNetwork struct {
	platform  sync.Mutex // serialized platform work
	blocked   atomic.Bool
	silent    atomic.Bool
	dnsWork   atomic.Int32 // captures and lookups running now
	violation atomic.Value // set if protection is released while DNS work runs
	server    net.Listener
	internet  net.Listener
}

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("ok"))
			go func() { _, _ = io.Copy(io.Discard, conn); _ = conn.Close() }()
		}
	}()
	return l
}

func (n *testNetwork) platformWork(cost time.Duration) func() {
	n.dnsWork.Add(1)
	n.platform.Lock()
	time.Sleep(cost)
	return func() { n.platform.Unlock(); n.dnsWork.Add(-1) }
}

func (n *testNetwork) capture(context.Context) (string, dnscache.Resolver, error) {
	defer n.platformWork(20 * time.Millisecond)()
	return "home-wifi", n.resolve, nil
}

func (n *testNetwork) resolve(_ context.Context, host string) ([]net.IPAddr, error) {
	if !n.silent.Load() {
		defer n.platformWork(0)()
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	defer n.platformWork(150 * time.Millisecond)()
	return nil, &net.DNSError{Err: "timeout", Name: host, IsTimeout: true}
}

// reach opens a site on the internet directly, as a browser would after Stop.
func (n *testNetwork) reach() error {
	if n.blocked.Load() {
		return errors.New("blocked by the fail-closed protection")
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).Dial("tcp", n.internet.Addr().String())
	if err != nil {
		return err
	}
	defer conn.Close()
	greeting := make([]byte, 2)
	_, err = io.ReadFull(conn, greeting)
	return err
}

// testNetworkCore stands for the platform network core: Connect turns the
// protection on and installs the network's resolver source, Disconnect
// releases the protection.
type testNetworkCore struct {
	network *testNetwork
	cache   *dnscache.Cache
}

func (c testNetworkCore) Connect(context.Context) error {
	c.cache.SetResolverSource(c.network.capture)
	c.network.blocked.Store(true)
	return nil
}
func (c testNetworkCore) Disconnect(context.Context) error {
	if running := c.network.dnsWork.Load(); running != 0 {
		c.network.violation.Store("protection released while " + strconv.Itoa(int(running)) + " DNS operations still ran")
	}
	c.network.blocked.Store(false)
	return nil
}
func (testNetworkCore) Attach(context.Context, uint64, string, *dnscache.Cache, *tunnel.BypassPolicy) error {
	return nil
}
func (testNetworkCore) Detach(context.Context, uint64) error { return nil }
func (testNetworkCore) ProtocolParameters() (int, string)    { return 0, "" }

// socksDial opens an app connection through the Outline device's local SOCKS
// endpoint ("user:password@127.0.0.1:port").
func socksDial(ctx context.Context, endpoint string) (net.Conn, error) {
	credentials, address, _ := strings.Cut(endpoint, "@")
	user, password, _ := strings.Cut(credentials, ":")
	dialer, err := proxy.SOCKS5("tcp", address, &proxy.Auth{User: user, Password: password}, proxy.Direct)
	if err != nil {
		return nil, err
	}
	return dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", "198.51.100.1:443")
}

// goroutinesResolving counts goroutines inside a cache lookup.
func goroutinesResolving() int {
	var dump bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&dump, 2)
	return strings.Count(dump.String(), "core/dnscache.(*Cache).resolve(")
}

func waitSnapshot(t *testing.T, m *sessionapi.Manager, id string, limit time.Duration, done func(sessionapi.SnapshotResult) bool) (sessionapi.SnapshotResult, bool) {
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

// connectOutline starts an Outline session over the real Manager, runtime and
// Outline device, with a server reached by name, and returns the session, its
// start generation, the runtime and the device's SOCKS endpoint.
func connectOutline(t *testing.T, network *testNetwork) (*sessionapi.Manager, string, uint64, *runtime, string) {
	t.Helper()
	var endpoint atomic.Value
	r := New(Options{
		NewDevice: func(ctx context.Context, profile sessionapi.RuntimeProfile, cache *dnscache.Cache) (protocol.ProtocolDevice, error) {
			return outline.NewOutlineDevice(ctx, profile.Config.OutlineURL, cache)
		},
		NewCore: func(_ io.ReadWriteCloser, cache *dnscache.Cache) sessionCore {
			return testNetworkCore{network: network, cache: cache}
		},
		// Readiness opens a real app connection through the Outline device.
		InitialReadiness: func(ctx context.Context, _ sessionapi.SessionRef, proxyAddr string) error {
			endpoint.Store(proxyAddr)
			conn, err := socksDial(ctx, proxyAddr)
			if err == nil {
				_ = conn.Close()
			}
			return err
		},
		ConnectedHealth: func(ctx context.Context, _ sessionapi.SessionRef, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}).(*runtime)
	m := sessionapi.NewManager(sessionapi.ManagerOptions{Runtime: r})
	snapshot, err := m.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	id := snapshot.SessionID
	port := network.server.Addr().(*net.TCPAddr).Port
	config := "[[Outline]]\nDescription = \"outline\"\nServer = \"outline.example\"\nPort = " + strconv.Itoa(port) + "\nPassword = \"synthetic-password\"\n"
	if _, err = m.Configure(context.Background(), id, snapshot.Sequence, []byte(config)); err != nil {
		t.Fatal(err)
	}
	if snapshot, err = m.Snapshot(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	started, err := m.Start(context.Background(), id, snapshot.Sequence, sessionapi.StartTarget{Mode: sessionapi.ProfileIndex, Index: 0})
	if err != nil {
		t.Fatal(err)
	}
	if connected, ok := waitSnapshot(t, m, id, 10*time.Second, func(s sessionapi.SnapshotResult) bool { return s.State == sessionapi.StateConnected }); !ok {
		t.Fatalf("session did not connect: %#v", connected)
	}
	return m, id, started.Generation, r, endpoint.Load().(string)
}

// reconnectingApps keeps n apps reconnecting through socks and returns once
// every one of them waits for the server's address.
func reconnectingApps(t *testing.T, socks string, n int) {
	t.Helper()
	appCtx, stopApps := context.WithCancel(context.Background())
	t.Cleanup(stopApps)
	for range n {
		go func() {
			for appCtx.Err() == nil {
				if conn, err := socksDial(appCtx, socks); err == nil {
					_ = conn.Close()
				}
			}
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for goroutinesResolving() < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d app connections reached the server lookup", goroutinesResolving(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The Outline server stops answering while apps keep reconnecting -> Stop
// releases the protection within a few seconds and the internet works.
func TestOutlineServerStopsAnsweringWhileAppsReconnectThenStopReleasesProtection(t *testing.T) {
	network := &testNetwork{}
	network.server = listenLocal(t)
	network.internet = listenLocal(t)
	m, id, generation, r, socks := connectOutline(t, network)
	if network.reach() == nil {
		t.Fatal("while connected the protection must block direct internet access")
	}

	// The server works: apps connect through the tunnel.
	for range 5 {
		conn, err := socksDial(context.Background(), socks)
		if err != nil {
			t.Fatalf("app connection while the server works: %v", err)
		}
		_ = conn.Close()
	}

	// The laptop's Wi-Fi reconnects (so no answer is remembered for this
	// network), then the server and the router's DNS stop answering, and apps
	// keep reconnecting.
	_ = network.server.Close()
	r.NetworkChanged()
	network.silent.Store(true)
	reconnectingApps(t, socks, 40)

	stopAt := time.Now()
	if _, err := m.Stop(context.Background(), id, generation); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped, ok := waitSnapshot(t, m, id, 5*time.Second, func(s sessionapi.SnapshotResult) bool {
		return s.State != sessionapi.StateStopping && (s.CleanupComplete || s.State == sessionapi.StateFailed)
	})
	if !ok || stopped.State == sessionapi.StateFailed || !stopped.CleanupComplete {
		t.Fatalf("Stop did not finish within 5 s: state=%s failure=%s message=%q", stopped.State, stopped.LastFailure, stopped.LastFailureMessage)
	}
	t.Logf("Stop finished in %s", time.Since(stopAt).Round(time.Millisecond))
	if stopped.VPNActive {
		t.Fatal("vpn_active stayed true after Stop")
	}
	if v := network.violation.Load(); v != nil {
		t.Fatal(v)
	}
	if err := network.reach(); err != nil {
		t.Fatalf("the internet does not work after Stop: %v", err)
	}
}
