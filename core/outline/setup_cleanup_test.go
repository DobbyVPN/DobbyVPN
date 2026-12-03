package outline

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"core/common"
	"core/dnscache"

	"golang.getoutline.org/sdk/transport"
	"golang.org/x/net/proxy"
)

type setupStreamFunc func(context.Context, string) (transport.StreamConn, error)

func (f setupStreamFunc) DialStream(ctx context.Context, address string) (transport.StreamConn, error) {
	return f(ctx, address)
}

type testStream struct{ net.Conn }

func (testStream) CloseRead() error  { return nil }
func (testStream) CloseWrite() error { return nil }

func TestSetupBudgetClosesPendingSocketWithoutDeviceClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client, peer := net.Pipe()
		defer peer.Close()
		d := &OutlineDevice{ctx: ctx, cancel: cancel, connections: make(map[*ownedConn]struct{})}
		d.streamDialer = setupStreamFunc(func(ctx context.Context, _ string) (transport.StreamConn, error) {
			if err := registerPendingStreamConn(ctx, client); err != nil {
				return nil, err
			}
			var b [1]byte
			_, err := client.Read(b[:])
			return nil, err
		})
		start := time.Now()
		if _, err := d.handleDial(context.Background(), "tcp", "example.test:443"); err == nil {
			t.Fatal("held setup succeeded")
		}
		if time.Since(start) != common.SetupTimeout || d.ctx.Err() != nil {
			t.Fatal("setup failed to expire independently")
		}
		if _, err := peer.Write([]byte{1}); err == nil {
			t.Fatal("pending raw socket survived")
		}
	})
}

func TestSuccessfulSetupSurvivesFormerBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client, peer := net.Pipe()
		defer peer.Close()
		d := &OutlineDevice{ctx: ctx, cancel: cancel, connections: make(map[*ownedConn]struct{})}
		d.streamDialer = setupStreamFunc(func(ctx context.Context, _ string) (transport.StreamConn, error) {
			if err := registerPendingStreamConn(ctx, client); err != nil {
				return nil, err
			}
			return testStream{client}, nil
		})
		conn, err := d.handleDial(context.Background(), "tcp", "example.test:443")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		time.Sleep(common.SetupTimeout + time.Second)
		done := make(chan error, 1)
		go func() { _, err := conn.Write([]byte{1}); done <- err }()
		var b [1]byte
		if _, err := peer.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestCancelledSOCKSClientHeldWebSocketExpires(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	request := make(chan struct{})
	peerDone := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			peerDone <- acceptErr
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if _, readErr := http.ReadRequest(reader); readErr != nil {
			peerDone <- readErr
			return
		}
		close(request)
		_, readErr := reader.ReadByte()
		peerDone <- readErr
	}()
	cache := dnscache.New()
	defer cache.Close()
	config := "ws:tcp_path=/held/tcp&udp_path=/held/udp|ss://Y2hhY2hhMjAtaWV0Zi1wb2x5MTMwNTp0ZXN0@" + listener.Addr().String()
	d, err := NewOutlineDevice(context.Background(), config, cache)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	expire := make(chan struct{})
	d.mu.Lock()
	d.setupContext = func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		go func() {
			select {
			case <-expire:
				cancel()
			case <-ctx.Done():
			}
		}()
		return ctx, cancel
	}
	d.mu.Unlock()
	endpoint, err := url.Parse("socks5://" + d.GetProxyAddr())
	if err != nil {
		t.Fatal(err)
	}
	password, _ := endpoint.User.Password()
	dialer, err := proxy.SOCKS5("tcp", endpoint.Host, &proxy.Auth{User: endpoint.User.Username(), Password: password}, &net.Dialer{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		conn, err := dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", "example.test:443")
		if conn != nil {
			conn.Close()
		}
		done <- err
	}()
	select {
	case <-request:
	case <-time.After(5 * time.Second):
		t.Fatal("upgrade did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled client connected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SOCKS caller did not cancel")
	}
	close(expire)
	select {
	case err := <-peerDone:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("backend socket: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending backend socket survived setup expiry")
	}
	if d.ctx.Err() != nil {
		t.Fatal("device retired with setup")
	}
}

func TestCloseContextRetainsHeldWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		d := &OutlineDevice{ctx: ctx, cancel: cancel, connections: make(map[*ownedConn]struct{}), listener: closedTestListener{}}
		held := make(chan struct{})
		if err := d.Submit(func() { <-held }); err != nil {
			t.Fatal(err)
		}
		expired, finish := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer finish()
		if err := d.CloseContext(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.activeWorkers.Load() != 1 {
			t.Fatal("held worker was declared drained")
		}
		close(held)
		if err := d.CloseContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		if d.activeWorkers.Load() != 0 {
			t.Fatal("worker survived cleanup")
		}
	})
}

type closedTestListener struct{ net.Listener }

func (closedTestListener) Close() error { return nil }
