package protected_dialer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"
)

// Packet reads must return one whole WebSocket message, including all of its
// frames and TCP reads, before Shadowsocks authenticates the datagram.
func registerOutlineWebsocketPackets(registry configurl.MutableRegistry) {
	configurl.Register(registry, "ws", func(ctx context.Context, r configurl.Registry, config *configurl.Config) (transport.PacketDialer, error) {
		stream, err := configurl.NewFromConfig[transport.StreamDialer](ctx, r, config.BaseConfig)
		if err != nil {
			return nil, err
		}
		values, err := url.ParseQuery(config.URL.Opaque)
		if err != nil {
			return nil, err
		}
		var path string
		for key, entries := range values {
			if len(entries) != 1 {
				return nil, fmt.Errorf("WebSocket option %s must have one value", key)
			}
			switch strings.ToLower(key) {
			case "tcp_path":
			case "udp_path":
				path = entries[0]
			default:
				return nil, fmt.Errorf("unsupported WebSocket option %s", key)
			}
		}
		if path == "" {
			return nil, errors.New("must specify udp_path")
		}
		return transport.FuncPacketDialer(func(ctx context.Context, address string) (net.Conn, error) {
			return dialWebsocketPacket(ctx, stream, address, path)
		}), nil
	})
}

func dialWebsocketPacket(ctx context.Context, stream transport.StreamDialer, address, path string) (net.Conn, error) {
	var wire *packetWebsocketWire
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := stream.DialStream(ctx, address)
		if err != nil {
			return nil, err
		}
		wire = &packetWebsocketWire{Conn: conn, shutdownConn: websocketShutdownConn(conn)}
		return wire, nil
	}}
	endpoint := url.URL{Scheme: "ws", Host: address, Path: path}
	headers := http.Header{"User-Agent": {fmt.Sprintf("Outline (%s; %s; %s)", runtime.GOOS, runtime.GOARCH, runtime.Version())}}
	conn, response, err := dialer.DialContext(ctx, endpoint.String(), headers)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if response != nil {
			return nil, fmt.Errorf("WebSocket packet upgrade response=%q: %w", response.Status, err)
		}
		return nil, err
	}
	recordOutlineWSSConnection(stream)
	conn.SetReadLimit(65535)
	return &websocketPacketConn{websocket: conn, wire: wire}, nil
}

// Application deadlines stay here, not in Gorilla's data-write deadline field.
// Its data frames therefore supply zero, while bounded control frames supply
// their own deadline. Never hold mu across network I/O: setters must interrupt it.
type packetWebsocketWire struct {
	net.Conn
	shutdownConn             net.Conn
	mu                       sync.Mutex
	applicationWriteDeadline time.Time
	transportWriteDeadline   time.Time
	closing                  bool
	closeDeadline            time.Time
}

func (w *packetWebsocketWire) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.transportWriteDeadline = deadline
	return w.applyWriteDeadline()
}

func (w *packetWebsocketWire) setApplicationWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.applicationWriteDeadline = deadline
	return w.applyWriteDeadline()
}

func (w *packetWebsocketWire) applyWriteDeadline() error {
	deadline := w.transportWriteDeadline
	if deadline.IsZero() {
		deadline = w.applicationWriteDeadline
	} else if application := w.applicationWriteDeadline; w.closing && !application.IsZero() && application.Before(deadline) {
		deadline = application
	}
	if w.closing && (deadline.IsZero() || w.closeDeadline.Before(deadline)) {
		deadline = w.closeDeadline
	}
	return w.Conn.SetWriteDeadline(deadline)
}

func (w *packetWebsocketWire) Write(p []byte) (int, error) {
	n, writeErr := w.Conn.Write(p)
	// Gorilla still holds its write semaphore until this method returns.
	// Recompute from current state so a concurrent setter is not overwritten.
	w.mu.Lock()
	w.transportWriteDeadline = time.Time{}
	restoreErr := w.applyWriteDeadline()
	w.mu.Unlock()
	return n, errors.Join(writeErr, restoreErr)
}

const websocketCloseTimeout = 100 * time.Millisecond

// Capture before transport.WrapConn hides the SDK TLS connection's NetConn.
func websocketShutdownConn(conn net.Conn) net.Conn {
	if wrapped, ok := conn.(interface{ NetConn() net.Conn }); ok {
		return wrapped.NetConn()
	}
	return conn
}

func (w *packetWebsocketWire) beginClose(deadline time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closing = true
	if w.closeDeadline.IsZero() || deadline.Before(w.closeDeadline) {
		w.closeDeadline = deadline
	}
	_ = w.applyWriteDeadline()
	return w.closeDeadline
}

func (w *packetWebsocketWire) closeWrite() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closing = true
	now := time.Now()
	if w.closeDeadline.IsZero() || now.Before(w.closeDeadline) {
		w.closeDeadline = now
	}
	return w.applyWriteDeadline()
}

func (w *packetWebsocketWire) closeWebsocket(conn *websocket.Conn) error {
	deadline := time.Now().Add(websocketCloseTimeout)
	// A completed half-close must not consume the final TLS shutdown grace.
	w.beginClose(deadline)
	_ = w.SetReadDeadline(time.Now())
	// TLS Close replaces write deadlines with its own five-second close_notify
	// budget. Abort below TLS so both that write and active I/O remain bounded.
	finished := make(chan error, 1)
	watchdog := time.AfterFunc(time.Until(deadline), func() {
		finished <- w.shutdownConn.Close()
	})
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline)
	err := conn.Close()
	if !watchdog.Stop() {
		if closeErr := <-finished; closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
	}
	return err
}

type websocketPacketConn struct {
	websocket       *websocket.Conn
	wire            *packetWebsocketWire
	readMu, writeMu sync.Mutex
}

func (c *websocketPacketConn) Read(buffer []byte) (int, error) {
	if len(buffer) == 0 {
		return 0, nil
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	kind, message, err := c.websocket.ReadMessage()
	if err != nil {
		var closed *websocket.CloseError
		if errors.As(err, &closed) && closed.Code == websocket.CloseNormalClosure {
			return 0, io.EOF
		}
		return 0, err
	}
	if kind != websocket.BinaryMessage {
		return 0, errors.New("WebSocket packet is not binary")
	}
	if len(message) > len(buffer) {
		return 0, io.ErrShortBuffer
	}
	return copy(buffer, message), nil
}

func (c *websocketPacketConn) Write(packet []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.websocket.WriteMessage(websocket.BinaryMessage, packet); err != nil {
		return 0, err
	}
	return len(packet), nil
}

func (c *websocketPacketConn) LocalAddr() net.Addr  { return c.wire.LocalAddr() }
func (c *websocketPacketConn) RemoteAddr() net.Addr { return c.wire.RemoteAddr() }
func (c *websocketPacketConn) SetReadDeadline(deadline time.Time) error {
	return c.wire.SetReadDeadline(deadline)
}
func (c *websocketPacketConn) SetWriteDeadline(deadline time.Time) error {
	return c.wire.setApplicationWriteDeadline(deadline)
}
func (c *websocketPacketConn) SetDeadline(deadline time.Time) error {
	return errors.Join(c.SetReadDeadline(deadline), c.SetWriteDeadline(deadline))
}
func (c *websocketPacketConn) Close() error { return c.wire.closeWebsocket(c.websocket) }
