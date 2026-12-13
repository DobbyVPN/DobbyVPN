package outline

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/transport/shadowsocks"
	sdktls "golang.getoutline.org/sdk/transport/tls"
	"golang.getoutline.org/sdk/x/configurl"
	"golang.getoutline.org/sdk/x/websocket"
	"golang.org/x/net/proxy"

	"core/dnscache"
	"core/log"
	"core/tunnel/protected_dialer"
)

const deadServerHost = "outline.test"

// wssServer is a local Outline WebSocket server (TLS + WebSocket +
// Shadowsocks) whose behaviour after the first request is chosen per test.
type wssServer struct {
	mode     string // echo | close | reset | silent
	key      *shadowsocks.EncryptionKey
	listener net.Listener
	roots    *x509.CertPool
	mu       sync.Mutex
	raw      []*net.TCPConn
	release  chan struct{}
}

type wssRawConnKey struct{}

func startWSSServer(t *testing.T, mode string) *wssServer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: deadServerHost},
		DNSNames: []string{deadServerHost}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	key, err := shadowsocks.NewEncryptionKey(shadowsocks.CHACHA20IETFPOLY1305, "dead-server")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &wssServer{mode: mode, key: key, listener: listener, roots: x509.NewCertPool(), release: make(chan struct{})}
	s.roots.AddCert(cert)
	server := &http.Server{
		Handler: http.HandlerFunc(s.serve),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if tc, ok := c.(*tls.Conn); ok {
				if raw, ok := tc.NetConn().(*net.TCPConn); ok {
					s.mu.Lock()
					s.raw = append(s.raw, raw)
					s.mu.Unlock()
					return context.WithValue(ctx, wssRawConnKey{}, raw)
				}
			}
			return ctx
		},
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}},
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		s.resetAll()
		_ = server.Close()
	})
	return s
}

func (s *wssServer) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	raw, _ := r.Context().Value(wssRawConnKey{}).(*net.TCPConn)
	reader := shadowsocks.NewReader(conn, s.key)
	buf := make([]byte, 4096)
	switch s.mode {
	case "silent":
		// The server accepted the stream and never answers.
		<-s.release
	case "echo":
		writer := shadowsocks.NewWriter(conn, s.key)
		if _, err := reader.Read(buf); err == nil {
			_, _ = writer.Write([]byte("ok"))
			for {
				if _, err := reader.Read(buf); err != nil {
					break
				}
			}
		}
		_ = conn.Close()
	case "close":
		// The server ends the stream without answering.
		_, _ = reader.Read(buf)
		if raw != nil {
			_ = raw.Close()
		}
	case "reset":
		// The server is gone: the connection is reset without an answer.
		_, _ = reader.Read(buf)
		if raw != nil {
			_ = raw.SetLinger(0)
			_ = raw.Close()
		}
	}
}

// resetAll makes the server disappear for every open connection.
func (s *wssServer) resetAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, raw := range s.raw {
		_ = raw.SetLinger(0)
		_ = raw.Close()
	}
	select {
	case <-s.release:
	default:
		close(s.release)
	}
}

// failedFirstCloses counts transport closes that reported an error, so a test
// can show it exercised the failing close it is about.
type failedFirstCloses struct{ n atomic.Int64 }

type closeCountingConn struct {
	transport.StreamConn
	counter *failedFirstCloses
	once    sync.Once
}

func (c *closeCountingConn) Close() error {
	err := c.StreamConn.Close()
	c.once.Do(func() {
		if err != nil {
			c.counter.n.Add(1)
		}
	})
	return err
}

// newWSSDevice builds the real Outline device for a WebSocket profile, in the
// transport shape normalizeOutlineURL produces, trusting the test server's CA.
func newWSSDevice(t *testing.T, server *wssServer) (*OutlineDevice, *failedFirstCloses) {
	t.Helper()
	cache := dnscache.New()
	cache.SetResolver("test", func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	})
	port := server.listener.Addr().(*net.TCPAddr).Port
	ss := "ss://" + base64.StdEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:dead-server")) +
		"@" + net.JoinHostPort(deadServerHost, strconv.Itoa(port))
	config := "tls:sni=" + deadServerHost + "|ws:tcp_path=%2Fp%2Ftcp&udp_path=%2Fp%2Fudp|" + ss
	device, err := NewOutlineDevice(context.Background(), config, cache)
	if err != nil {
		t.Fatal(err)
	}
	providers := protected_dialer.NewOutlineProviders(device.ctx, cache, registerPendingStreamConn)
	configurl.Register(providers, "tls", func(ctx context.Context, registry configurl.Registry, c *configurl.Config) (transport.StreamDialer, error) {
		base, baseErr := configurl.NewFromConfig[transport.StreamDialer](ctx, registry, c.BaseConfig)
		if baseErr != nil {
			return nil, baseErr
		}
		return sdktls.NewStreamDialer(base, sdktls.WithSNI(deadServerHost),
			sdktls.WithCertVerifier(&sdktls.StandardCertVerifier{CertificateName: deadServerHost, Roots: server.roots}))
	})
	dialer, err := configurl.New[transport.StreamDialer](context.Background(), providers, config)
	if err != nil {
		t.Fatal(err)
	}
	failed := &failedFirstCloses{}
	device.streamDialer = transport.FuncStreamDialer(func(ctx context.Context, addr string) (transport.StreamConn, error) {
		conn, err := dialer.DialStream(ctx, addr)
		if err != nil {
			return nil, err
		}
		return &closeCountingConn{StreamConn: conn, counter: failed}, nil
	})
	t.Cleanup(func() { _ = device.Close() })
	return device, failed
}

// runApps opens n application connections through the device's SOCKS
// endpoint; each sends a request, waits briefly for an answer and closes.
func runApps(t *testing.T, device *OutlineDevice, n int) {
	t.Helper()
	credentials, address, _ := strings.Cut(device.proxyAddr, "@")
	user, password, _ := strings.Cut(credentials, ":")
	dialer, err := proxy.SOCKS5("tcp", address, &proxy.Auth{User: user, Password: password}, proxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var failed atomic.Int64
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := dialer.Dial("tcp", "198.51.100.1:443")
			if err != nil {
				failed.Add(1)
				return
			}
			_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: example\r\n\r\n"))
			_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			_, _ = bufio.NewReader(conn).ReadByte()
			_ = conn.Close()
		}()
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d of %d application connections failed to open", failed.Load(), n)
	}
}

// waitRelaysFinished waits until only the SOCKS accept loop is a worker.
func waitRelaysFinished(t *testing.T, device *OutlineDevice) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for device.activeWorkers.Load() > 1 {
		if time.Now().After(deadline) {
			t.Fatalf("relays still running: activeWorkers=%d", device.activeWorkers.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func trackedConnections(device *OutlineDevice) int {
	device.mu.Lock()
	defer device.mu.Unlock()
	return len(device.connections)
}

// A relay that ends after the Outline server closed, reset or abandoned the
// stream must leave the device's table, even though closing TLS towards a peer
// that is gone reports an error. Otherwise every such connection stays until
// Stop, and Stop closes them all one by one (DobbyVPN#671).
func TestFinishedRelaysLeaveTableWhenServerIsGone(t *testing.T) {
	// Own the log: records written before a log is open stay buffered and
	// would land in the next test's log file.
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if err := log.SetPath(filepath.Join(t.TempDir(), "outline.jsonl")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	const apps = 40
	for _, mode := range []string{"echo", "close", "reset", "silent"} {
		t.Run(mode, func(t *testing.T) {
			server := startWSSServer(t, mode)
			device, failedCloses := newWSSDevice(t, server)
			runApps(t, device, apps)
			if mode == "silent" {
				server.resetAll()
			}
			waitRelaysFinished(t, device)
			if mode == "reset" || mode == "silent" {
				if failedCloses.n.Load() == 0 {
					t.Fatal("no transport close failed; the test no longer exercises a peer that is gone")
				}
			}
			if left := trackedConnections(device); left != 0 {
				t.Fatalf("%d finished connections stayed in the table (%d transport closes failed first)", left, failedCloses.n.Load())
			}
			started := time.Now()
			if err := device.Close(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Fatalf("Stop took %s", elapsed)
			}
		})
	}
}
