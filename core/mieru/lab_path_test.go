package mieru

import (
	"context"
	m "github.com/DobbyVPN/mieru-dbby"
	"github.com/DobbyVPN/mieru-dbby/localsocks"
	"golang.org/x/net/proxy"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type routeSocket struct {
	net.PacketConn
	lost atomic.Bool
}

func (p *routeSocket) WriteTo(buf []byte, addr net.Addr) (int, error) {
	if p.lost.Load() {
		return 0, syscall.ENETUNREACH
	}
	return p.PacketConn.WriteTo(buf, addr)
}

func echo(c net.Conn) error {
	c.SetDeadline(time.Now().Add(time.Second))
	defer c.SetDeadline(time.Time{})
	if _, err := c.Write([]byte("X")); err != nil {
		return err
	}
	var b [1]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		return err
	}
	if b[0] != 'X' {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestLabTransition(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	listen := func(ctx context.Context, n, a string) (net.PacketConn, error) {
		return (&net.ListenConfig{}).ListenPacket(ctx, "udp4", "127.0.0.1:0")
	}
	dst, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer dst.Close()
	go func() {

		for {
			c, e := dst.Accept()
			if e != nil {
				return
			}
			// End the response explicitly. The bridge preserves half-closed
			// sessions until the server signals EOF. Q ends a stream.
			go func() {
				defer c.Close()
				var v [1]byte
				for {
					if _, err := io.ReadFull(c, v[:]); err != nil {
						return
					}
					if v[0] == 'Q' {
						return
					}
					if _, err := c.Write(v[:]); err != nil {
						return
					}
				}
			}()

		}
	}()
	s, e := m.NewServer(m.ServerConfig{ListenAddress: "127.0.0.1", Ports: []m.PortSpec{{Port: 9000, Network: "udp"}}, Users: []m.User{{Name: "local", Password: "test-only", AllowLoopbackIP: true}}, Transport: m.Transport{PacketListen: listen}})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	go s.Serve(ctx)
	if e = s.WaitReady(ctx); e != nil {
		t.Fatal(e)
	}
	host, port, _ := net.SplitHostPort(s.Listeners()[0].Address)
	p, _ := strconv.Atoi(port)

	var mu sync.Mutex
	var sockets []*routeSocket
	cfg := m.ClientConfig{Username: "local", Password: "test-only", Servers: []m.Endpoint{{Host: host, Ports: []m.PortSpec{{Network: "udp", Port: p}}}}, Transport: m.Transport{PacketDialer: func(ctx context.Context, n, a string) (net.PacketConn, error) {
		pc, e := listen(ctx, n, a)
		if e != nil {
			return nil, e
		}

		pc2 := &routeSocket{PacketConn: pc}
		mu.Lock()
		sockets = append(sockets, pc2)
		mu.Unlock()
		return pc2, nil
	}}}

	var id atomic.Uint64
	id.Store(1)
	opts := localsocks.Options{Username: "local", Password: "test-only", Authentication: "password", MaxConnections: 4}
	sampling := make(chan struct{})
	b, e := newPathBridge(ctx, cfg, opts, func() pathKey {
		v := id.Load()
		if v == 6 {
			close(sampling)
			<-ctx.Done()
		}
		if v >= 4 {
			return pathKey{luid: 4, source: netip.AddrFrom4([4]byte{192, 0, 2, byte(v)})}
		}
		return pathKey{luid: v}
	})
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = b.Open(); e != nil {
		t.Fatal(e)
	}
	if e = b.WaitReady(ctx); e != nil {
		t.Fatal(e)
	}
	d, e := proxy.SOCKS5("tcp", b.ln.Addr().String(), &proxy.Auth{User: opts.Username, Password: opts.Password}, nil)
	if e != nil {
		t.Fatal(e)
	}
	open := func() net.Conn {
		t.Helper()
		x, e := d.(proxy.ContextDialer).DialContext(ctx, "tcp", dst.Addr().String())
		if e != nil {
			t.Fatal(e)
		}
		if e = echo(x); e != nil {
			x.Close()
			t.Fatal(e)
		}
		return x
	}
	udp := func() {
		if err := udpCheck(b.ln.Addr(), opts.Username, opts.Password); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(n *atomic.Int32, want int32) {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for time.Now().Before(until) {
			if n.Load() == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("counter=%d want %d", n.Load(), want)
	}
	finish := func(x net.Conn) {
		t.Helper()
		x.SetDeadline(time.Now().Add(time.Second))
		if _, e := x.Write([]byte("Q")); e != nil {
			t.Fatal(e)
		}
		var buf [1]byte
		if _, e := x.Read(buf[:]); e != io.EOF {
			t.Fatalf("expected EOF, got %v", e)
		}
		x.Close()
	}
	held := open()
	defer held.Close()
	udp()
	for i := 0; i < 8; i++ {
		finish(open())
	}
	mu.Lock()
	for _, p := range sockets[1:] {
		p.lost.Store(true)
	}
	mu.Unlock()
	id.Store(2)
	wait(&b.rotations, 1)
	if b.drained.Load() != 0 {
		t.Fatal("closed active stream")
	}
	for i := 0; i < 32; i++ {
		finish(open())
	}
	udp()
	if e = echo(held); e != nil {
		t.Fatal(e)
	}
	second := open()
	defer second.Close()
	if err := udpCheck(b.ln.Addr(), opts.Username, opts.Password, func() {
		id.Store(3)
		wait(&b.rotations, 2)
	}); err != nil {
		t.Fatal(err)
	}
	if e = echo(held); e != nil {
		t.Fatal(e)
	}
	if e = echo(second); e != nil {
		t.Fatal(e)
	}
	id.Store(4)
	wait(&b.rotations, 3)
	wait(&b.drained, 1)
	third := open()
	defer third.Close()
	id.Store(5)
	wait(&b.rotations, 4)
	fourth := open()
	defer fourth.Close()
	for _, c := range []net.Conn{held, second, third, fourth} {
		if err := echo(c); err != nil {
			t.Fatal(err)
		}
	}
	if x, e := d.Dial("tcp", dst.Addr().String()); e == nil {
		x.Close()
		t.Fatal("exceeded shared connection limit")
	}
	finish(held)
	wait(&b.drained, 2)
	finish(open())
	finish(second)
	finish(third)
	finish(fourth)
	wait(&b.drained, 4)
	udp()
	finish(open())
	if b.rotations.Load() != 4 {
		t.Fatal("duplicate refresh")
	}
	id.Store(6)
	select {
	case <-sampling:
		cancel()
	case <-ctx.Done():
		t.Fatal("did not reach pending route lookup")
	}
	if e = b.Close(); e != nil {
		t.Fatal(e)
	}
	if b.rotations.Load() != 4 {
		t.Fatal("rotated during Stop")
	}
	if x, e := d.Dial("tcp", dst.Addr().String()); e == nil {
		x.Close()
		t.Fatal("Stop did not close listener")
	}
}
