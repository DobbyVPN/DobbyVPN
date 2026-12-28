package protected_dialer

import (
	"context"
	"core/log"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Temporary comparison only. No application bytes are written by this dialer.
var spareSlot = make(chan struct{}, 1)
var flowCounter atomic.Uint64

type outlineServerKey struct{}

func WithOutlineTiming(ctx context.Context, t *Timing) context.Context {
	return context.WithValue(ctx, outlineServerKey{}, t)
}

type tcpAttempt func(context.Context, func()) (net.Conn, error)
type tcpResult struct {
	conn net.Conn
	err  error
}
type Timing struct {
	id          uint64
	start       time.Time
	read, write atomic.Bool
}

func NewTiming() *Timing { return &Timing{id: flowCounter.Add(1), start: time.Now()} }
func (t *Timing) Mark(stage string) {
	if t == nil {
		return
	}
	log.Infof(Category, "diag48 id=%d stage=%s us=%d", t.id, stage, time.Since(t.start).Microseconds())
}
func (t *Timing) First(read bool, n int, err error) {
	if t == nil || n == 0 && err == nil {
		return
	}
	gate, stage := &t.write, "write"
	if read {
		gate, stage = &t.read, "read"
	}
	if gate.CompareAndSwap(false, true) {
		if n == 0 {
			stage += "_failed"
		}
		t.Mark(stage)
	}
}

// Shared slot held through loser cleanup. Stop cancels both sockets before return.
func selectTCP(parent context.Context, slot chan struct{}, start tcpAttempt) (net.Conn, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	extra := false
	defer func() {
		cancel()
		wg.Wait()
		if extra {
			<-slot
		}
	}()
	replies := make(chan tcpResult)
	ready := make(chan struct{}, 1)
	launch := func(signal func()) {
		wg.Go(func() {
			conn, err := start(ctx, signal)
			if err != nil && conn != nil {
				conn.Close()
				conn = nil
			}
			if err == nil && conn == nil {
				err = errors.New("empty socket")
			}
			select {
			case replies <- tcpResult{conn, err}:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		})
	}
	launch(func() { ready <- struct{}{} })
	outstanding := 1
	var tick <-chan time.Time
	var failures error
	for outstanding > 0 {
		select {
		case <-parent.Done():
			return nil, parent.Err()
		case <-ready:
			timer := time.NewTimer(350 * time.Millisecond)
			defer timer.Stop()
			tick = timer.C
		case <-tick:
			tick = nil
			if err := parent.Err(); err != nil {
				return nil, err
			}
			select {
			case slot <- struct{}{}:
				extra = true
				outstanding++
				launch(func() {})
			default:
			}
		case result := <-replies:
			outstanding--
			if result.err != nil {
				if failures == nil {
					failures = result.err
				} else {
					failures = errors.Join(failures, result.err)
				}
				continue
			}
			if err := parent.Err(); err != nil {
				result.conn.Close()
				return nil, err
			}
			return result.conn, nil
		}
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	return nil, failures
}

// Only callers which own a numeric, protected VPN server endpoint may opt in.
func (t *Timing) Dial(ctx context.Context, network, address string, makeDialer func(context.Context) *net.Dialer) (net.Conn, error) {
	if t == nil || runtime.GOOS != "windows" && runtime.GOOS != "linux" || isLoopback(address) {
		return makeDialer(ctx).DialContext(ctx, network, address)
	}
	if scope, ok := ctx.Value(scopeKey{}).(*SocketScope); ok {
		if err := scope.ctx.Err(); err != nil {
			return nil, err
		}
		scoped, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(scope.ctx, cancel)
		defer stop()
		ctx = scoped
	}
	var serial atomic.Int32
	conn, err := selectTCP(ctx, spareSlot, func(c context.Context, ready func()) (net.Conn, error) {
		if e := c.Err(); e != nil {
			return nil, e
		}
		n := serial.Add(1)
		d := makeDialer(c)
		protect := d.Control
		if protect == nil || d.ControlContext != nil {
			return nil, errors.New("missing TCP protection callback")
		}
		var once sync.Once
		var protected atomic.Int64
		d.Control = func(netw, addr string, fd syscall.RawConn) error {
			if e := c.Err(); e != nil {
				return e
			}
			started := time.Now()
			if e := protect(netw, addr, fd); e != nil {
				return e
			}
			protected.Store(time.Since(started).Microseconds())
			if e := c.Err(); e != nil {
				return e
			}
			once.Do(ready)
			return nil
		}
		started := time.Now()
		socket, e := d.DialContext(c, network, address)
		elapsed := time.Since(started)
		log.Infof(Category, "diag48 id=%d attempt=%d elapsed_us=%d dial_us=%d protect_us=%d retrans=%d ok=%t", t.id, n, time.Since(t.start).Microseconds(), elapsed.Microseconds(), protected.Load(), diagRetrans(socket), e == nil)
		return socket, e
	})
	if err == nil {
		if e := ctx.Err(); e != nil {
			conn.Close()
			return nil, e
		}
		t.Mark("connected")
	}
	return conn, err
}
