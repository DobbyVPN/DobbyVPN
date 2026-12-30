package mieru

import (
	"context"
	"core/log"
	"core/protocol"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	m "github.com/DobbyVPN/mieru-dbby"
	"github.com/DobbyVPN/mieru-dbby/localsocks"
)

// Temporary diagnostic branch only. Only a numeric Windows UDP endpoint
// enables this factory. The bridge always uses the existing protected dialer.
var labRoute = func(*protocol.MieruConfig) func() pathKey { return nil }
var pathLost = func(error) bool { return false }

type labBridge interface {
	Open() error
	Close() error
	Wait() error
	ProxyAddress() string
	WaitReady(context.Context) error
}
type pathKey struct {
	luid    uint64
	gateway netip.Addr
	source  netip.Addr
}
type pathSocket struct {
	net.PacketConn
	loss *atomic.Bool
	sent atomic.Bool
}

func (p *pathSocket) WriteTo(b []byte, a net.Addr) (int, error) {
	n, err := p.PacketConn.WriteTo(b, a)
	if err == nil && n > 0 {
		p.sent.Store(true)
	}
	if err != nil && p.sent.Load() && pathLost(err) && p.loss.CompareAndSwap(false, true) {
		log.Infof("mieru", "lab527 UDP path unreachable")
	}
	return n, err
}

type streamFeed struct {
	addr net.Addr
	next chan net.Conn
	done chan struct{}
	once sync.Once
}

func (f *streamFeed) Addr() net.Addr { return f.addr }
func (f *streamFeed) Close() error   { f.once.Do(func() { close(f.done) }); return nil }
func (f *streamFeed) Accept() (net.Conn, error) {
	select {
	case <-f.done:
		return nil, net.ErrClosed
	case c := <-f.next:
		return c, nil
	}
}

type pathClient struct {
	client *m.Client
	bridge *localsocks.Bridge
	feed   *streamFeed
	lost   atomic.Bool
	conns  []*net.TCPConn
}

func (g *pathClient) close() error { return errors.Join(g.client.Close(), g.bridge.Close()) }

// Preserve *net.TCPConn so the native SOCKS bridge retains its reset semantics.
// Control only pins the descriptor while checking whether Go already closed it.
func (g *pathClient) live() int {
	keep := g.conns[:0]
	for _, c := range g.conns {
		raw, err := c.SyscallConn()
		if err == nil && raw.Control(func(uintptr) {}) == nil {
			keep = append(keep, c)
		}
	}
	clear(g.conns[len(keep):])
	g.conns = keep
	return len(keep)
}

type pathBridge struct {
	ctx         context.Context
	cancel      context.CancelFunc
	ln          *net.TCPListener
	cfg         m.ClientConfig
	opts        localsocks.Options
	sample      func() pathKey
	ready, done chan struct{}
	open        sync.Once
	err         error
	rotations   atomic.Int32
	drained     atomic.Int32
}

func newPathBridge(parent context.Context, cfg m.ClientConfig, o localsocks.Options, sample func() pathKey) (*pathBridge, error) {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	b := &pathBridge{ctx: ctx, cancel: cancel, ln: l, cfg: cfg, opts: o, sample: sample, ready: make(chan struct{}), done: make(chan struct{})}
	first, err := b.create()
	if err != nil {
		cancel()
		l.Close()
		return nil, err
	}
	go b.run(first)
	return b, nil
}
func (b *pathBridge) create() (*pathClient, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	g := &pathClient{feed: &streamFeed{addr: b.ln.Addr(), next: make(chan net.Conn), done: make(chan struct{})}}
	cfg := b.cfg
	dial := cfg.Transport.PacketDialer
	cfg.Transport.PacketDialer = func(ctx context.Context, n, a string) (net.PacketConn, error) {
		pc, err := dial(ctx, n, a)
		if err != nil {
			return nil, err
		}
		return &pathSocket{PacketConn: pc, loss: &g.lost}, nil
	}
	var err error
	g.client, err = m.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	opts := b.opts
	opts.Transport.StreamListen = func(context.Context, string, string) (net.Listener, error) { return g.feed, nil }
	g.bridge, err = localsocks.New(b.ctx, g.client, opts)
	if err != nil {
		return nil, errors.Join(err, g.client.Close())
	}
	if err = g.bridge.Open(); err != nil {
		return nil, errors.Join(err, g.close())
	}
	return g, nil
}
func (b *pathBridge) ProxyAddress() string {
	return url.UserPassword(b.opts.Username, b.opts.Password).String() + "@" + b.ln.Addr().String()
}
func (b *pathBridge) Wait() error  { <-b.done; return b.err }
func (b *pathBridge) Close() error { b.cancel(); return b.Wait() }
func (b *pathBridge) Open() error  { b.open.Do(func() { close(b.ready) }); return b.ctx.Err() }
func (b *pathBridge) WaitReady(ctx context.Context) error {
	select {
	case <-b.ready:
		return b.ctx.Err()
	case <-b.ctx.Done():
		return b.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *pathBridge) run(active *pathClient) {
	var old []*pathClient
	var unavailable bool
	defer close(b.done)
	defer func() {
		b.cancel()
		b.ln.Close()
		for _, g := range old {
			b.err = errors.Join(b.err, g.close())
		}
		if active != nil {
			b.err = errors.Join(b.err, active.close())
		}
		log.Infof("mieru", "lab527 stopped rotations=%d drained=%d", b.rotations.Load(), b.drained.Load())
	}()
	select {
	case <-b.ctx.Done():
		return
	case <-b.ready:
	}
	stop := context.AfterFunc(b.ctx, func() { b.ln.Close() })
	defer stop()
	prior := b.sample()
	log.Infof("mieru", "lab527 path monitor started valid=%t", prior.luid != 0)
	var next time.Time
	var pending *net.TCPConn
	defer func() {
		if pending != nil {
			pending.Close()
		}
	}()
	for b.ctx.Err() == nil {
		used := 0
		for i := len(old) - 1; i >= 0; i-- {
			if n := old[i].live(); n != 0 {
				used += n
				continue
			}
			if err := old[i].close(); err != nil {
				b.err = err
				return
			}
			old[i] = old[len(old)-1]
			old[len(old)-1] = nil
			old = old[:len(old)-1]
			b.drained.Add(1)
			log.Infof("mieru", "lab527 old client drained remaining=%d", len(old))
		}
		if time.Now().After(next) || (pending != nil && active.lost.Load() && !unavailable) {
			current := b.sample()
			if b.ctx.Err() != nil {
				return
			}
			unavailable = current.luid == 0
			next = time.Now().Add(time.Second)
			if current.luid != 0 {
				if prior.luid == 0 {
					prior = current
				}
				changed := prior != current
				lost := active.lost.Load()
				n := active.live()
				if changed || lost {
					// Every retired client must own at least one of the shared
					// connection slots. No independent generation quota.
					if n == 0 {
						if err := active.close(); err != nil {
							b.err = err
							return
						}
						active = nil
						b.drained.Add(1)
					}
					replacement, err := b.create()
					if err != nil {
						if b.ctx.Err() == nil {
							b.err = err
						}
						return
					}
					if b.ctx.Err() != nil {
						b.err = replacement.close()
						return
					}
					if active != nil {
						old = append(old, active)
					}
					active = replacement
					b.rotations.Add(1)
					log.Infof("mieru", "lab527 rotated route_changed=%t unreachable=%t open=%d draining=%d", changed, lost, n, len(old))
					prior = current
					continue
				}
			}
		}
		if pending == nil {
			if err := b.ln.SetDeadline(next); err != nil {
				if b.ctx.Err() == nil {
					b.err = err
				}
				return
			}
			c, err := b.ln.AcceptTCP()
			if err != nil {
				if b.ctx.Err() != nil {
					return
				}
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					continue
				}
				b.err = err
				return
			}
			pending = c
			continue
		}
		c := pending
		pending = nil
		used += active.live()
		if unavailable || used >= b.opts.MaxConnections || b.ctx.Err() != nil {
			c.Close()
			continue
		}
		select {
		case <-b.ctx.Done():
			c.Close()
			return
		case <-active.feed.done:
			c.Close()
			b.err = active.bridge.Wait()
			return
		case active.feed.next <- c:
			active.conns = append(active.conns, c)
		}
	}
}
