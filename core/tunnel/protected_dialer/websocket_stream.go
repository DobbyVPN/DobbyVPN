package protected_dialer

import (
	"bytes"
	"context"
	"core/dnscache"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"
)

// Own stream shutdown here: the SDK adapter changes reader/writer state from
// Close without synchronizing with active I/O.
func registerOutlineWebsocketStreams(registry configurl.MutableRegistry) {
	configurl.Register(registry, "ws", func(ctx context.Context, r configurl.Registry, config *configurl.Config) (transport.StreamDialer, error) {
		base, err := configurl.NewFromConfig[transport.StreamDialer](ctx, r, config.BaseConfig)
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
				path = entries[0]
			case "udp_path":
			default:
				return nil, fmt.Errorf("unsupported WebSocket option %s", key)
			}
		}
		if path == "" {
			return nil, errors.New("must specify tcp_path")
		}
		return transport.FuncStreamDialer(func(ctx context.Context, address string) (transport.StreamConn, error) {
			return dialWebsocketStream(ctx, base, address, path)
		}), nil
	})
}

func dialWebsocketStream(ctx context.Context, stream transport.StreamDialer, address, path string) (transport.StreamConn, error) {
	responseStatus := &websocketResponseStatus{}
	var wire *packetWebsocketWire
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := stream.DialStream(ctx, address)
		dnscache.DiagMark(ctx, "outline_ws_base", err == nil)
		if err != nil {
			return nil, err
		}
		wire = &packetWebsocketWire{
			Conn:         transport.WrapConn(conn, io.TeeReader(conn, responseStatus), conn),
			shutdownConn: websocketShutdownConn(conn),
		}
		return wire, nil
	}}
	endpoint := url.URL{Scheme: "ws", Host: address, Path: path}
	headers := http.Header{"User-Agent": {fmt.Sprintf("Outline (%s; %s; %s)", runtime.GOOS, runtime.GOARCH, runtime.Version())}}
	conn, response, err := dialer.DialContext(ctx, endpoint.String(), headers)
	dnscache.DiagMark(ctx, "outline_upgrade", err == nil)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, fmt.Errorf("WebSocket stream upgrade response=%q: %w", responseStatus.status(), err)
	}
	recordOutlineWSSConnection(stream)
	// Match the SDK's stream EOF behavior without a handler changing read state.
	conn.SetCloseHandler(func(int, string) error { return nil })
	return &websocketStreamConn{websocket: conn, wire: wire}, nil
}

type websocketStreamConn struct {
	websocket       *websocket.Conn
	wire            *packetWebsocketWire
	readMu, writeMu sync.Mutex
	readDeadlineMu  sync.Mutex
	pendingReader   io.Reader
	readClosed      atomic.Bool
	writeClosed     atomic.Bool
}

var _ transport.StreamConn = (*websocketStreamConn)(nil)

func (c *websocketStreamConn) Read(buffer []byte) (int, error) {
	if len(buffer) == 0 {
		return 0, nil
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for {
		if c.readClosed.Load() {
			return 0, net.ErrClosed
		}
		if c.pendingReader != nil {
			n, err := c.pendingReader.Read(buffer)
			if c.readClosed.Load() {
				return n, net.ErrClosed
			}
			if errors.Is(err, io.EOF) {
				c.pendingReader = nil
				if n == 0 {
					continue
				}
				return n, nil
			}
			return n, err
		}
		kind, reader, err := c.websocket.NextReader()
		if c.readClosed.Load() {
			return 0, net.ErrClosed
		}
		if err != nil {
			var closed *websocket.CloseError
			if errors.As(err, &closed) {
				return 0, io.EOF
			}
			return 0, err
		}
		if kind != websocket.BinaryMessage {
			return 0, errors.New("read message is not binary")
		}
		c.pendingReader = reader
	}
}

func (c *websocketStreamConn) Write(buffer []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeClosed.Load() {
		return 0, net.ErrClosed
	}
	if err := c.websocket.WriteMessage(websocket.BinaryMessage, buffer); err != nil {
		if c.writeClosed.Load() {
			return 0, net.ErrClosed
		}
		return 0, err
	}
	return len(buffer), nil
}

func (c *websocketStreamConn) LocalAddr() net.Addr  { return c.wire.LocalAddr() }
func (c *websocketStreamConn) RemoteAddr() net.Addr { return c.wire.RemoteAddr() }

func (c *websocketStreamConn) SetReadDeadline(deadline time.Time) error {
	c.readDeadlineMu.Lock()
	defer c.readDeadlineMu.Unlock()
	if c.readClosed.Load() {
		deadline = time.Now()
	}
	return c.wire.SetReadDeadline(deadline)
}

func (c *websocketStreamConn) SetWriteDeadline(deadline time.Time) error {
	return c.wire.setApplicationWriteDeadline(deadline)
}

func (c *websocketStreamConn) SetDeadline(deadline time.Time) error {
	return errors.Join(c.SetReadDeadline(deadline), c.SetWriteDeadline(deadline))
}

func (c *websocketStreamConn) CloseRead() error {
	c.readDeadlineMu.Lock()
	defer c.readDeadlineMu.Unlock()
	if c.readClosed.Swap(true) {
		return nil
	}
	_ = c.wire.SetReadDeadline(time.Now())
	return nil
}

func (c *websocketStreamConn) CloseWrite() error {
	if c.writeClosed.Swap(true) {
		return nil
	}
	deadline := c.wire.beginClose(time.Now().Add(time.Second))
	_ = c.websocket.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline)
	_ = c.wire.closeWrite()
	return nil
}

func (c *websocketStreamConn) Close() error {
	c.readClosed.Store(true)
	c.writeClosed.Store(true)
	// Never wait for I/O locks: closing the socket is what releases their owners.
	return c.wire.closeWebsocket(c.websocket)
}

// Retain only the status line, without buffering or inspecting application data.
// The bound limits diagnostic memory even if a peer never terminates its line.
type websocketResponseStatus struct {
	mu       sync.Mutex
	line     []byte
	complete bool
	overflow bool
}

func (r *websocketResponseStatus) Write(p []byte) (int, error) {
	n := len(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.complete || r.overflow {
		return n, nil
	}
	if end := bytes.IndexByte(p, '\n'); end >= 0 {
		p, r.complete = p[:end+1], true
	}
	if len(r.line)+len(p) > 8192 {
		r.line, r.overflow = nil, true
		return n, nil
	}
	r.line = append(r.line, p...)
	return n, nil
}

func (r *websocketResponseStatus) status() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.overflow {
		return "unavailable: status line exceeded 8192 bytes"
	}
	if !r.complete {
		return "unavailable: no complete HTTP status line"
	}
	return strings.TrimRight(string(r.line), "\r\n")
}
