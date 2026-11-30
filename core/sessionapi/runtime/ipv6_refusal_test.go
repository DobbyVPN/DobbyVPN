package runtime

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	socks5 "github.com/things-go/go-socks5"

	"core/dnscache"
	"core/outline"
	"core/protocol"
	"core/sessionapi"
	"core/tunnel"
	"core/xray"
)

// tcpPipe gives a pipe the TCP addresses the SOCKS server puts in its reply.
type tcpPipe struct{ net.Conn }

func (tcpPipe) LocalAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (tcpPipe) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2} }

// profileServer stands for the profile's server: the protocol's outbound
// reaches it through a SOCKS hop that sees each real destination. Without
// IPv6 it closes IPv6 streams at once; IPv4 (and IPv6 when it has it) answers.
type profileServer struct {
	port        int
	ipv4Answers atomic.Int32
	ipv6Answers atomic.Int32
	finished    atomic.Int32 // connections the server is done with
}

func startProfileServer(t *testing.T, hasIPv6 bool) *profileServer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	server := &profileServer{port: listener.Addr().(*net.TCPAddr).Port}
	socks := socks5.NewServer(socks5.WithDial(func(_ context.Context, _, target string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(target)
		ip, _ := netip.ParseAddr(host)
		client, remote := net.Pipe()
		go func() {
			defer server.finished.Add(1)
			defer remote.Close()
			if (ip.Is6() && !hasIPv6) || port != "80" {
				return
			}
			_, _ = remote.Read(make([]byte, 64))
			if _, err := remote.Write([]byte("HTTP/1.0 301 Moved Permanently\r\n\r\n")); err == nil {
				if ip.Is6() {
					server.ipv6Answers.Add(1)
				} else {
					server.ipv4Answers.Add(1)
				}
			}
		}()
		return tcpPipe{client}, nil
	}))
	go func() { _ = socks.Serve(listener) }()
	return server
}

// Real protocol devices whose only way out is a SOCKS hop to the server.
var protocolsBehind = map[string]func(context.Context, *profileServer, *dnscache.Cache) (protocol.ProtocolDevice, error){
	"Outline": func(ctx context.Context, server *profileServer, cache *dnscache.Cache) (protocol.ProtocolDevice, error) {
		return outline.NewOutlineDevice(ctx, "socks5://127.0.0.1:"+strconv.Itoa(server.port), cache)
	},
	"Xray": func(ctx context.Context, server *profileServer, cache *dnscache.Cache) (protocol.ProtocolDevice, error) {
		return xray.NewXrayDevice(ctx, map[string]any{"outbounds": []any{map[string]any{
			"protocol": "socks",
			"settings": map[string]any{"servers": []any{map[string]any{"address": "127.0.0.1", "port": server.port}}},
		}}}, cache)
	},
}

type idleNetworkCore struct{}

func (idleNetworkCore) Connect(context.Context) error    { return nil }
func (idleNetworkCore) Disconnect(context.Context) error { return nil }
func (idleNetworkCore) Attach(context.Context, uint64, string, *dnscache.Cache, *tunnel.BypassPolicy) error {
	return nil
}
func (idleNetworkCore) Detach(context.Context, uint64) error { return nil }
func (idleNetworkCore) ProtocolParameters() (int, string)    { return 0, "" }

// startAttempt runs the runtime's real attempt start for a protocol device.
func startAttempt(t *testing.T, name string, server *profileServer) *lease {
	t.Helper()
	cache := dnscache.New()
	t.Cleanup(cache.Close)
	r := &runtime{
		options: Options{NewDevice: func(ctx context.Context, _ sessionapi.RuntimeProfile, cache *dnscache.Cache) (protocol.ProtocolDevice, error) {
			return protocolsBehind[name](ctx, server, cache)
		}},
		network: &networkOwner{ref: sessionapi.SessionRef{SessionID: "s", Generation: 1}, cache: cache, core: idleNetworkCore{}},
	}
	profile := sessionapi.RuntimeProfile{Config: protocol.Config{OutlineURL: "set"}}
	owned, err := r.startLocked(context.Background(), sessionapi.SessionRef{SessionID: "s", Generation: 2}, profile)
	if err != nil {
		t.Fatalf("%s: start: %v", name, err)
	}
	t.Cleanup(func() { _ = owned.Stop(context.Background()) })
	return owned
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var ipv6Site = netip.MustParseAddrPort("[2a02:6b8::1d0]:443")

// A profile whose server has no IPv6 -> IPv6 is refused at once and apps use
// IPv4, for every protocol: the runtime checks IPv6 through the device's SOCKS
// endpoint right after the device opens, before any app traffic is attached,
// and the attempt's policy then refuses IPv6 (the packet stack answers a SYN
// with a reset and a datagram with "unreachable") while IPv4 is untouched.
func TestProfileWithoutIPv6RefusesIPv6AtOnceForEveryProtocol(t *testing.T) {
	for _, name := range []string{"Outline", "Xray"} {
		t.Run(name, func(t *testing.T) {
			server := startProfileServer(t, false)
			started := time.Now()
			attempt := startAttempt(t, name, server)
			// Nothing but the attempt start has asked about IPv6: the IPv4
			// control reaching the server proves the start began the check.
			waitUntil(t, "the check started with the attempt", func() bool { return server.ipv4Answers.Load() > 0 })
			waitUntil(t, "IPv6 refusal", func() bool { return attempt.bypass.RefusesIPv6(ipv6Site) })
			t.Logf("%s: IPv6 refused %s after the attempt started", name, time.Since(started).Round(time.Millisecond))
			if attempt.bypass.RefusesIPv6(netip.MustParseAddrPort("192.0.2.1:443")) {
				t.Fatal("IPv4 must not be refused")
			}
		})
	}
}

// A profile whose server carries IPv6 -> IPv6 keeps working, for every
// protocol. The final answer is read after Stop, which waits for the check.
func TestProfileWithIPv6KeepsIPv6WorkingForEveryProtocol(t *testing.T) {
	for _, name := range []string{"Outline", "Xray"} {
		t.Run(name, func(t *testing.T) {
			server := startProfileServer(t, true)
			attempt := startAttempt(t, name, server)
			waitUntil(t, "the check reaching IPv6 and IPv4", func() bool {
				return server.ipv6Answers.Load() > 0 && server.ipv4Answers.Load() > 0
			})
			attempt.ipv6.work.Wait() // the check has finished and stored its answer
			if attempt.bypass.RefusesIPv6(ipv6Site) {
				t.Fatal("IPv6 must keep working when the server carries it")
			}
			// Closing Xray while one of its own dials is still in flight trips a
			// race inside xray-core's global system dialer, unrelated to this
			// check: let the server see no new connections for a moment first.
			for last := int32(-1); last != server.finished.Load(); {
				last = server.finished.Load()
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
}

// Stop ends a running check before the device closes.
func TestStopEndsARunningIPv6Check(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	hold := make(chan struct{})
	defer close(hold)
	held := atomic.Int32{}
	socks := socks5.NewServer(socks5.WithDial(func(context.Context, string, string) (net.Conn, error) {
		client, remote := net.Pipe()
		go func() {
			defer remote.Close()
			held.Add(1)
			<-hold // a server that silently holds every stream
		}()
		return tcpPipe{client}, nil
	}))
	go func() { _ = socks.Serve(listener) }()
	server := &profileServer{port: listener.Addr().(*net.TCPAddr).Port}
	// Outline: closing Xray while one of its dials is in flight trips a race
	// inside xray-core's global system dialer, unrelated to this check.
	attempt := startAttempt(t, "Outline", server)
	waitUntil(t, "the check waiting on the server", func() bool { return held.Load() > 0 })
	started := time.Now()
	if err := attempt.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Stop waited %s for the check", elapsed)
	}
}
