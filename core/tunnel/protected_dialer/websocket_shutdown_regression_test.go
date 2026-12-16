package protected_dialer

import (
	"bufio"
	"context"
	stdtls "crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.getoutline.org/sdk/transport"
	sdktls "golang.getoutline.org/sdk/transport/tls"
)

// Observation never replaces the actual pipe write or its deadline behavior.
type outlineWSLocalPipe struct {
	net.Conn
	armed  atomic.Bool
	writes chan struct{}
}

func (c *outlineWSLocalPipe) Write(p []byte) (int, error) {
	if c.armed.Load() {
		select {
		case c.writes <- struct{}{}:
		default:
		}
	}
	return c.Conn.Write(p)
}

func (c *outlineWSLocalPipe) CloseRead() error {
	return c.SetReadDeadline(time.Now())
}

func (c *outlineWSLocalPipe) CloseWrite() error {
	return c.SetWriteDeadline(time.Now())
}

type outlineWSLocalResponse struct {
	conn   net.Conn
	header http.Header
}

func (w *outlineWSLocalResponse) Header() http.Header {
	return w.header
}

func (w *outlineWSLocalResponse) WriteHeader(int) {}

func (w *outlineWSLocalResponse) Write(p []byte) (int, error) {
	return w.conn.Write(p)
}

func (w *outlineWSLocalResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

type outlineWSLocalFixture struct {
	conn    net.Conn
	pipe    *outlineWSLocalPipe
	stop    chan struct{}
	workers sync.WaitGroup
	abort   func()
}

func (f *outlineWSLocalFixture) run(operation func()) {
	f.workers.Add(1)
	go func() {
		defer f.workers.Done()
		operation()
	}()
}

func outlineWSLocalConnect(t *testing.T, stream, secure bool, handler func(*websocket.Conn, net.Conn, <-chan struct{}) error) *outlineWSLocalFixture {
	t.Helper()
	client, server := net.Pipe()
	f := &outlineWSLocalFixture{
		pipe:  &outlineWSLocalPipe{Conn: client, writes: make(chan struct{}, 1)},
		stop:  make(chan struct{}),
		abort: func() { _ = client.Close(); _ = server.Close() },
	}
	serverDone := make(chan error, 1)
	// Establish ownership before certificate setup, TLS, or HTTP can fail.
	t.Cleanup(func() {
		close(f.stop)
		f.abort()
		f.workers.Wait()
		select {
		case err := <-serverDone:
			if err != nil {
				t.Errorf("peer: %v", err)
			}
		default:
		}
	})
	peer := server
	var base transport.StreamDialer = transport.FuncStreamDialer(func(context.Context, string) (transport.StreamConn, error) {
		return f.pipe, nil
	})
	if secure {
		certificateServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		roots := x509.NewCertPool()
		roots.AddCert(certificateServer.Certificate())
		certificates := certificateServer.TLS.Certificates
		certificateServer.Close()
		peer = stdtls.Server(server, &stdtls.Config{Certificates: certificates, MinVersion: stdtls.VersionTLS12})
		var err error
		base, err = sdktls.NewStreamDialer(base, sdktls.WithCertVerifier(&sdktls.StandardCertVerifier{CertificateName: "127.0.0.1", Roots: roots}))
		if err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	f.run(func() {
		defer server.Close()
		_ = peer.SetDeadline(deadline)
		request, err := http.ReadRequest(bufio.NewReader(peer))
		if err != nil {
			serverDone <- err
			return
		}
		defer request.Body.Close()
		upgrader := websocket.Upgrader{}
		ws, err := upgrader.Upgrade(&outlineWSLocalResponse{conn: peer, header: make(http.Header)}, request, nil)
		if err == nil {
			err = handler(ws, peer, f.stop)
		}
		serverDone <- err
	})
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var err error
	if stream {
		f.conn, err = dialWebsocketStream(ctx, base, "127.0.0.1:443", "/tcp")
	} else {
		f.conn, err = dialWebsocketPacket(ctx, base, "127.0.0.1:443", "/udp")
	}
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func outlineWSLocalAwait(t *testing.T, f *outlineWSLocalFixture, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(200 * time.Millisecond):
		f.abort()
		t.Fatal("operation exceeded 200ms")
	}
}

func outlineWSLocalSignal(t *testing.T, f *outlineWSLocalFixture, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(200 * time.Millisecond):
		f.abort()
		t.Fatal("signal exceeded 200ms")
	}
}

func outlineWSLocalStartClose(f *outlineWSLocalFixture) (<-chan error, time.Time) {
	done := make(chan error, 1)
	start := time.Now()
	f.run(func() {
		_ = f.conn.Close()
		done <- nil
	})
	return done, start
}

func outlineWSLocalFinishClose(t *testing.T, f *outlineWSLocalFixture, done <-chan error, start time.Time) {
	t.Helper()
	remaining := 200*time.Millisecond - time.Since(start)
	timer := time.NewTimer(max(remaining, 0))
	defer timer.Stop()
	select {
	case <-done:
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("Close took %v; want <200ms", elapsed)
		}
	case <-timer.C:
		f.abort()
		t.Fatal("Close exceeded 200ms")
	}
}

func outlineWSLocalPeerEOF(peer net.Conn) error {
	_, err := peer.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("transport closure: got %w, want EOF", err)
	}
	return nil
}

func outlineWSLocalExpired(t *testing.T, stream, secure bool) {
	t.Helper()
	ping := make(chan struct{})
	pong := make(chan error, 1)
	payload := fmt.Sprintf("outline-local-%t-%t", stream, secure)
	f := outlineWSLocalConnect(t, stream, secure, func(ws *websocket.Conn, _ net.Conn, stop <-chan struct{}) error {
		select {
		case <-ping:
		case <-stop:
			return nil
		}
		ws.SetPongHandler(func(got string) error {
			if got != payload {
				pong <- fmt.Errorf("Pong %q, want %q", got, payload)
				return io.EOF
			}
			pong <- nil
			if err := ws.WriteMessage(websocket.BinaryMessage, []byte("inbound")); err != nil {
				return err
			}
			return io.EOF
		})
		if err := ws.WriteControl(websocket.PingMessage, []byte(payload), time.Now().Add(time.Second)); err != nil {
			return err
		}
		_, _, _ = ws.ReadMessage()
		<-stop
		return nil
	})
	if err := f.conn.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	f.run(func() {
		buf := make([]byte, 64)
		n, err := f.conn.Read(buf)
		if err == nil && string(buf[:n]) != "inbound" {
			err = fmt.Errorf("inbound payload %q", buf[:n])
		}
		read <- err
	})
	close(ping)
	outlineWSLocalAwait(t, f, pong)
	outlineWSLocalAwait(t, f, read)
	_, err := f.conn.Write([]byte("expired"))
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("application deadline not retained: %v", err)
	}
}

func outlineWSLocalHealthy(t *testing.T, stream, secure bool) {
	t.Helper()
	result := make(chan error, 1)
	f := outlineWSLocalConnect(t, stream, secure, func(ws *websocket.Conn, peer net.Conn, _ <-chan struct{}) error {
		ws.SetCloseHandler(func(int, string) error { return nil })
		_, _, err := ws.ReadMessage()
		if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			result <- fmt.Errorf("normal Close frame: %w", err)
			return nil
		}
		result <- outlineWSLocalPeerEOF(peer)
		return nil
	})
	done, start := outlineWSLocalStartClose(f)
	outlineWSLocalFinishClose(t, f, done, start)
	outlineWSLocalAwait(t, f, result)
}

func outlineWSLocalMatrix(t *testing.T, stream, secure bool) {
	t.Helper()
	t.Run("expired_application_deadline", func(t *testing.T) {
		outlineWSLocalExpired(t, stream, secure)
	})
	t.Run("dead_peer", func(t *testing.T) {
		f := outlineWSLocalConnect(t, stream, secure, func(_ *websocket.Conn, _ net.Conn, stop <-chan struct{}) error {
			<-stop
			return nil
		})
		done, start := outlineWSLocalStartClose(f)
		outlineWSLocalFinishClose(t, f, done, start)
	})
	t.Run("healthy_close", func(t *testing.T) {
		outlineWSLocalHealthy(t, stream, secure)
	})
}

func TestOutlineWebsocketLocalControlAndClose(t *testing.T) {
	for _, stream := range []bool{true, false} {
		kind := "packet"
		if stream {
			kind = "stream"
		}
		t.Run(kind, func(t *testing.T) {
			t.Run("WS", func(t *testing.T) { outlineWSLocalMatrix(t, stream, false) })
			t.Run("WSS", func(t *testing.T) { outlineWSLocalMatrix(t, stream, true) })
		})
	}
}

func TestOutlineWebsocketLocalHalfCloseTLSGrace(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		name := "dead_peer"
		if healthy {
			name = "healthy_close"
		}
		t.Run(name, func(t *testing.T) {
			consumed := make(chan error, 1)
			release := make(chan struct{})
			result := make(chan error, 1)
			f := outlineWSLocalConnect(t, true, true, func(ws *websocket.Conn, peer net.Conn, stop <-chan struct{}) error {
				ws.SetCloseHandler(func(int, string) error { return nil })
				_, _, err := ws.ReadMessage()
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
					consumed <- fmt.Errorf("normal half-close frame: %w", err)
					return nil
				}
				consumed <- nil
				select {
				case <-release:
					result <- outlineWSLocalPeerEOF(peer)
				case <-stop:
				}
				return nil
			})
			half := make(chan error, 1)
			f.run(func() { half <- f.conn.(transport.StreamConn).CloseWrite() })
			outlineWSLocalAwait(t, f, half)
			outlineWSLocalAwait(t, f, consumed)
			if err := f.conn.SetWriteDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.conn.Write([]byte("must stay closed")); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("write reopened after CloseWrite: %v", err)
			}
			// No handshake or WebSocket frame can satisfy this observation.
			f.pipe.armed.Store(true)
			done, start := outlineWSLocalStartClose(f)
			if healthy {
				outlineWSLocalSignal(t, f, f.pipe.writes)
				timer := time.NewTimer(20 * time.Millisecond)
				select {
				case <-done:
					timer.Stop()
					f.abort()
					t.Fatal("Close completed before the parked TLS peer was released")
				case <-timer.C:
				}
				close(release)
			}
			outlineWSLocalFinishClose(t, f, done, start)
			if healthy {
				outlineWSLocalAwait(t, f, result)
			}
		})
	}
}
