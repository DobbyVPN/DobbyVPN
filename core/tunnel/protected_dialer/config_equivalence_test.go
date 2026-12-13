package protected_dialer

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/transport/shadowsocks"
	"golang.getoutline.org/sdk/x/configurl"

	"core/dnscache"
)

// Outline config parsing must not change when the SDK changes: each config
// below must build the same dialers, dial the same addresses and put the same
// first bytes on the wire. A fake network stands in for the protected dialers.
// The websocket configs have the shape that normalizeOutlineURL produces.

const (
	equivalenceSecret       = "equivalence-secret"
	equivalenceStreamTarget = "198.51.100.7:443"
	equivalencePacketTarget = "198.51.100.7:53"
)

type equivalenceWire int

const (
	wireRaw      equivalenceWire = iota // plain bytes, for the bare base dialers
	wireSSStream                        // Shadowsocks stream: decrypt the target and data
	wireSSPacket                        // Shadowsocks datagram: decrypt the target and data
	wireTLS                             // TLS: record the SNI of the ClientHello
	wireHTTP                            // WebSocket upgrade: record the HTTP request
)

func equivalenceSS(method, host string) string {
	return "ss://" + base64.StdEncoding.EncodeToString([]byte(method+":"+equivalenceSecret)) + "@" + host
}

func TestOutlineConfigParsingIsStable(t *testing.T) {
	chacha := equivalenceSS("chacha20-ietf-poly1305", "203.0.113.10:8388")
	gost := equivalenceSS("AEAD_KUZNYECHIK_MGM", "203.0.113.10:8388")
	wsChacha := "tls:sni=example.net|ws:tcp_path=%2Fp%2Ftcp&udp_path=%2Fp%2Fudp|" + equivalenceSS("chacha20-ietf-poly1305", "example.net:443")
	wsGOST := "tls:sni=example.net|ws:tcp_path=%2Fp%2Ftcp&udp_path=%2Fp%2Fudp|" + equivalenceSS("AEAD_KUZNYECHIK_MGM", "example.net:443")
	wsPlain := "ws:tcp_path=%2Ft&udp_path=%2Fu|" + equivalenceSS("chacha20-ietf-poly1305", "203.0.113.11:80")

	tests := []struct {
		name, config, method, prefix string
		streamWire, packetWire       equivalenceWire
		wantStream, wantPacket       string
	}{
		{
			name: "empty", config: "", streamWire: wireRaw, packetWire: wireRaw,
			wantStream: "*protected_dialer.equivalenceNetwork dials=[tcp 198.51.100.7:443] raw=\"ping\" dialErr=false",
			wantPacket: "*protected_dialer.equivalenceNetwork dials=[udp 198.51.100.7:53] raw=\"pong\" dialErr=false",
		},
		{
			name: "ss chacha", config: chacha, method: "chacha20-ietf-poly1305", streamWire: wireSSStream, packetWire: wireSSPacket,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp 203.0.113.10:8388] ss prefixOK=true target=198.51.100.7:443 data=\"ping\" dialErr=false",
			wantPacket: "transport.PacketListenerDialer dials=[udp 203.0.113.10:8388] ss target=198.51.100.7:53 data=\"pong\" dialErr=false",
		},
		{
			name: "ss aes", config: equivalenceSS("aes-256-gcm", "203.0.113.10:8388"), method: "aes-256-gcm", streamWire: wireSSStream, packetWire: wireSSPacket,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp 203.0.113.10:8388] ss prefixOK=true target=198.51.100.7:443 data=\"ping\" dialErr=false",
			wantPacket: "transport.PacketListenerDialer dials=[udp 203.0.113.10:8388] ss target=198.51.100.7:53 data=\"pong\" dialErr=false",
		},
		{
			name: "ss GOST", config: gost, method: "AEAD_KUZNYECHIK_MGM", streamWire: wireSSStream, packetWire: wireSSPacket,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp 203.0.113.10:8388] ss prefixOK=true target=198.51.100.7:443 data=\"ping\" dialErr=false",
			wantPacket: "transport.PacketListenerDialer dials=[udp 203.0.113.10:8388] ss target=198.51.100.7:53 data=\"pong\" dialErr=false",
		},
		{
			name: "ss prefix", config: chacha + "?prefix=" + "%16%03%01", method: "chacha20-ietf-poly1305", prefix: "\x16\x03\x01", streamWire: wireSSStream, packetWire: wireSSPacket,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp 203.0.113.10:8388] ss prefixOK=true target=198.51.100.7:443 data=\"ping\" dialErr=false",
			wantPacket: "transport.PacketListenerDialer dials=[udp 203.0.113.10:8388] ss target=198.51.100.7:53 data=\"pong\" dialErr=false",
		},
		{
			name: "ws tls chacha", config: wsChacha, streamWire: wireTLS, packetWire: wireTLS,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp example.net:443] tls sni=example.net dialErr=true",
			wantPacket: "transport.PacketListenerDialer dials=[tcp example.net:443] tls sni=example.net dialErr=true",
		},
		{
			name: "ws tls GOST", config: wsGOST, streamWire: wireTLS, packetWire: wireTLS,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp example.net:443] tls sni=example.net dialErr=true",
			wantPacket: "transport.PacketListenerDialer dials=[tcp example.net:443] tls sni=example.net dialErr=true",
		},
		{
			name: "ws plain", config: wsPlain, streamWire: wireHTTP, packetWire: wireHTTP,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp 203.0.113.11:80] http GET /t host=203.0.113.11:80 upgrade=websocket dialErr=true",
			wantPacket: "transport.PacketListenerDialer dials=[tcp 203.0.113.11:80] http GET /u host=203.0.113.11:80 upgrade=websocket dialErr=true",
		},
		{
			name: "unsupported cipher", config: equivalenceSS("rc4-md5", "203.0.113.10:8388"),
			wantStream: "error: failed to decode host string [ss://cmM0LW1kNTplcXVpdmFsZW5jZS1zZWNyZXQ=@203.0.113.10:8388]: illegal base64 data at input byte 3",
			wantPacket: "error: failed to decode host string [ss://cmM0LW1kNTplcXVpdmFsZW5jZS1zZWNyZXQ=@203.0.113.10:8388]: illegal base64 data at input byte 3",
		},
		{
			name: "ws without tcp_path", config: "ws:udp_path=%2Fu|" + chacha, packetWire: wireHTTP,
			wantStream: "error: must specify tcp_path",
			wantPacket: "transport.PacketListenerDialer dials=[tcp 203.0.113.10:8388] http GET /u host=203.0.113.10:8388 upgrade=websocket dialErr=true",
		},
		{
			name: "ws without udp_path", config: "ws:tcp_path=%2Ft|" + chacha, streamWire: wireHTTP,
			wantStream: "*shadowsocks.StreamDialer dials=[tcp 203.0.113.10:8388] http GET /t host=203.0.113.10:8388 upgrade=websocket dialErr=true",
			wantPacket: "error: must specify udp_path",
		},
		{
			name: "ws unknown option", config: "ws:tcp_path=%2Ft&x=1|" + chacha,
			wantStream: "error: unsupported WebSocket option x",
			wantPacket: "error: unsupported WebSocket option x",
		},
		{
			// The registry API names the requested dialer type. normalizeOutlineURL
			// never builds an unregistered type, so this text is not user-visible.
			name: "unknown type", config: "h9://example.net",
			wantStream: "error: transport.StreamDialer config type \"h9\" is not registered",
			wantPacket: "error: transport.PacketDialer config type \"h9\" is not registered",
		},
		{
			name: "bad url", config: "ss://%zz",
			wantStream: "error: part is not a valid URL: parse \"ss://%zz\": invalid URL escape \"%zz\"",
			wantPacket: "error: part is not a valid URL: parse \"ss://%zz\": invalid URL escape \"%zz\"",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var key *shadowsocks.EncryptionKey
			if tc.method != "" {
				var err error
				key, err = shadowsocks.NewEncryptionKey(tc.method, equivalenceSecret)
				if err != nil {
					t.Fatal(err)
				}
			}
			gotStream := observeStream(t, tc.config, &equivalenceNetwork{wire: tc.streamWire, key: key, prefix: tc.prefix})
			gotPacket := observePacket(t, tc.config, &equivalenceNetwork{wire: tc.packetWire, key: key, prefix: tc.prefix})
			if gotStream != tc.wantStream {
				t.Errorf("stream:\n got: %q\nwant: %q", gotStream, tc.wantStream)
			}
			if gotPacket != tc.wantPacket {
				t.Errorf("packet:\n got: %q\nwant: %q", gotPacket, tc.wantPacket)
			}
		})
	}
}

// The two helpers below build the dialers for config as NewOutlineDevice does,
// with network as the base stream and packet dialer.

func equivalenceStreamDialer(ctx context.Context, config string, network *equivalenceNetwork) (transport.StreamDialer, error) {
	return configurl.New[transport.StreamDialer](ctx, equivalenceRegistry(ctx, network), config)
}

func equivalencePacketDialer(ctx context.Context, config string, network *equivalenceNetwork) (transport.PacketDialer, error) {
	return configurl.New[transport.PacketDialer](ctx, equivalenceRegistry(ctx, network), config)
}

func equivalenceRegistry(ctx context.Context, network *equivalenceNetwork) configurl.MutableRegistry {
	registry := NewOutlineProviders(ctx, dnscache.New(), nil)
	configurl.RegisterBase(registry, func(context.Context, configurl.Registry, *configurl.Config) (transport.StreamDialer, error) {
		return network, nil
	})
	configurl.RegisterBase(registry, func(context.Context, configurl.Registry, *configurl.Config) (transport.PacketDialer, error) {
		return network, nil
	})
	return registry
}

func observeStream(t *testing.T, config string, network *equivalenceNetwork) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sd, err := equivalenceStreamDialer(ctx, config, network)
	if err != nil {
		return "error: " + err.Error()
	}
	conn, err := sd.DialStream(ctx, equivalenceStreamTarget)
	if err == nil {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("ping"))
	}
	return fmt.Sprintf("%T %s dialErr=%v", sd, network.result(t), err != nil)
}

func observePacket(t *testing.T, config string, network *equivalenceNetwork) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pd, err := equivalencePacketDialer(ctx, config, network)
	if err != nil {
		return "error: " + err.Error()
	}
	conn, err := pd.DialPacket(ctx, equivalencePacketTarget)
	if err == nil {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("pong"))
	}
	return fmt.Sprintf("%T %s dialErr=%v", pd, network.result(t), err != nil)
}

// equivalenceNetwork is the base stream and packet dialer. It serves the first
// connection itself, as the wire kind describes, and reports what it saw.
type equivalenceNetwork struct {
	wire   equivalenceWire
	key    *shadowsocks.EncryptionKey
	prefix string

	once  sync.Once
	dials chan string
	seen  chan string
}

func (n *equivalenceNetwork) init() {
	n.once.Do(func() {
		n.dials = make(chan string, 8)
		n.seen = make(chan string, 1)
	})
}

func (n *equivalenceNetwork) DialStream(_ context.Context, address string) (transport.StreamConn, error) {
	n.init()
	n.dials <- "tcp " + address
	client, server := net.Pipe()
	go n.serve(server)
	return equivalenceStreamConn{client}, nil
}

func (n *equivalenceNetwork) DialPacket(_ context.Context, address string) (net.Conn, error) {
	n.init()
	n.dials <- "udp " + address
	client, server := net.Pipe()
	go n.serve(server)
	return client, nil
}

func (n *equivalenceNetwork) result(t *testing.T) string {
	n.init()
	var dials []string
	for len(n.dials) > 0 {
		dials = append(dials, <-n.dials)
	}
	if len(dials) == 0 {
		return "dials=[]"
	}
	select {
	case seen := <-n.seen:
		return fmt.Sprintf("dials=%v %s", dials, seen)
	case <-time.After(5 * time.Second):
		t.Errorf("the fake server saw nothing after %v", dials)
		return fmt.Sprintf("dials=%v seen=nothing", dials)
	}
}

func (n *equivalenceNetwork) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	seen, err := n.read(conn)
	if err != nil {
		seen = "serverErr=" + err.Error()
	}
	select {
	case n.seen <- seen:
	default:
	}
}

var errEquivalenceStop = errors.New("stop after ClientHello")

func (n *equivalenceNetwork) read(conn net.Conn) (string, error) {
	switch n.wire {
	case wireRaw:
		data := make([]byte, 4)
		if _, err := io.ReadFull(conn, data); err != nil {
			return "", err
		}
		return fmt.Sprintf("raw=%q", data), nil
	case wireSSStream:
		r := bufio.NewReader(conn)
		start, err := r.Peek(len(n.prefix))
		if err != nil {
			return "", err
		}
		prefixOK := string(start) == n.prefix
		plain := shadowsocks.NewReader(r, n.key)
		target, err := readEquivalenceAddress(plain)
		if err != nil {
			return "", err
		}
		data := make([]byte, 4)
		if _, err := io.ReadFull(plain, data); err != nil {
			return "", err
		}
		return fmt.Sprintf("ss prefixOK=%v target=%s data=%q", prefixOK, target, data), nil
	case wireSSPacket:
		packet := make([]byte, 65536)
		size, err := conn.Read(packet)
		if err != nil {
			return "", err
		}
		plain, err := shadowsocks.Unpack(nil, packet[:size], n.key)
		if err != nil {
			return "", err
		}
		reader := strings.NewReader(string(plain))
		target, err := readEquivalenceAddress(reader)
		if err != nil {
			return "", err
		}
		data, _ := io.ReadAll(reader)
		return fmt.Sprintf("ss target=%s data=%q", target, data), nil
	case wireTLS:
		var sni string
		server := tls.Server(conn, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			sni = hello.ServerName
			return nil, errEquivalenceStop
		}})
		if err := server.HandshakeContext(context.Background()); !errors.Is(err, errEquivalenceStop) {
			return "", fmt.Errorf("TLS handshake: %w", err)
		}
		return "tls sni=" + sni, nil
	case wireHTTP:
		request, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("http %s %s host=%s upgrade=%s", request.Method, request.URL.Path, request.Host, request.Header.Get("Upgrade")), nil
	default:
		return "", fmt.Errorf("unknown wire %d", n.wire)
	}
}

// readEquivalenceAddress reads a SOCKS address, as Shadowsocks sends it.
func readEquivalenceAddress(r io.Reader) (string, error) {
	var kind [1]byte
	if _, err := io.ReadFull(r, kind[:]); err != nil {
		return "", err
	}
	var host []byte
	switch kind[0] {
	case 1:
		host = make([]byte, net.IPv4len)
	case 4:
		host = make([]byte, net.IPv6len)
	case 3:
		var size [1]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return "", err
		}
		host = make([]byte, size[0])
	default:
		return "", fmt.Errorf("address type %d", kind[0])
	}
	var port [2]byte
	if _, err := io.ReadFull(r, host); err != nil {
		return "", err
	}
	if _, err := io.ReadFull(r, port[:]); err != nil {
		return "", err
	}
	name := string(host)
	if kind[0] != 3 {
		name = net.IP(host).String()
	}
	return net.JoinHostPort(name, strconv.Itoa(int(port[0])<<8|int(port[1]))), nil
}

type equivalenceStreamConn struct{ net.Conn }

func (c equivalenceStreamConn) CloseRead() error  { return nil }
func (c equivalenceStreamConn) CloseWrite() error { return nil }
