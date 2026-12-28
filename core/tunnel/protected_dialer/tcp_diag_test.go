package protected_dialer

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestTraces(t *testing.T) {
	for _, tc := range []struct {
		name                string
		first, second, rest int
		success             bool
		wantCalls           int
	}{
		{"normal", 138, 160, 150, true, 1},
		{"normal-windows", 206, 210, 210, true, 1},
		{"linux-loss", 1179, 139, 448, true, 2},
		{"windows-loss", 1157, 147, 167, true, 2},
		{"both-slow", 1212, 1200, 0, false, 2},
		{"slow-after-tcp", 195, 147, 857, false, 1},
		{"no-budget-after-connect", 1157, 210, 550, false, 2},
		{"original-wins", 389, 192, 50, true, 2},
		{"simultaneous", 500, 150, 20, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				deadline, _ := ctx.Deadline()
				var calls atomic.Int32
				peers := make(chan net.Conn, 2)
				start := time.Now()
				c, err := selectTCP(ctx, make(chan struct{}, 1), func(child context.Context, ready func()) (net.Conn, error) {
					if d, _ := child.Deadline(); !d.Equal(deadline) {
						t.Error("deadline renewed")
					}
					n := calls.Add(1)
					ms := tc.first
					if n == 2 {
						ms = tc.second
					}
					ready()
					// Model cancellation of a pending TCP dial.
					select {
					case <-child.Done():
						return nil, child.Err()
					case <-time.After(time.Duration(ms) * time.Millisecond):
					}
					a, b := net.Pipe()
					peers <- b
					return a, nil
				})
				if c != nil {
					c.Close()
				}
				if err == nil {
					time.Sleep(time.Duration(tc.rest) * time.Millisecond)
				}
				ok := err == nil && time.Since(start) <= time.Second
				if ok != tc.success || int(calls.Load()) != tc.wantCalls {
					t.Fatalf("ok=%v calls=%d err=%v", ok, calls.Load(), err)
				}
				t.Logf("elapsed=%s calls=%d meets deadline=%t", time.Since(start), calls.Load(), ok)
				synctest.Wait()
				close(peers)
				for range len(peers) {
					p := <-peers
					if _, e := p.Read(make([]byte, 1)); e != io.EOF {
						t.Error(e)
					}
					p.Close()
				}
			})
		})
	}
}
func TestStopAndProtection(t *testing.T) {
	for _, ms := range []int{0, 30, 360, 600} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if ms == 0 {
				cancel()
			} else {
				time.AfterFunc(time.Duration(ms)*time.Millisecond, cancel)
			}
			var calls atomic.Int32
			_, err := selectTCP(ctx, make(chan struct{}, 1), func(c context.Context, ready func()) (net.Conn, error) {
				calls.Add(1)
				ready()
				<-c.Done()
				return nil, c.Err()
			})
			synctest.Wait()
			want := int32(1)
			if ms == 0 {
				want = 0
			} else if ms > 350 {
				want = 2
			}
			if !errors.Is(err, context.Canceled) || calls.Load() != want {
				t.Fatal(err, calls.Load())
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		reject := errors.New("protection denied")
		var calls atomic.Int32
		_, err := selectTCP(context.Background(), make(chan struct{}, 1), func(c context.Context, ready func()) (net.Conn, error) {
			calls.Add(1)
			time.Sleep(time.Second)
			return nil, reject
		})
		if !errors.Is(err, reject) || calls.Load() != 1 {
			t.Fatal("retried denied protection")
		}
	})
}
func TestBothAttemptsFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := errors.New("primary"), errors.New("secondary")
		var n atomic.Int32
		slot := make(chan struct{}, 1)
		_, err := selectTCP(context.Background(), slot, func(ctx context.Context, ready func()) (net.Conn, error) {
			idx := n.Add(1)
			ready()
			if idx == 1 {
				time.Sleep(600 * time.Millisecond)
				return nil, first
			}
			return nil, second
		})
		synctest.Wait()
		if len(slot) != 0 || !errors.Is(err, first) || !errors.Is(err, second) {
			t.Fatal(err, len(slot))
		}
	})
}

// Loopback fixture only. Invoke the protection callback on every socket before
// timing the TCP connect. The spare never receives an application request.
func localAttempt(addr string, protect func(context.Context, syscall.RawConn) error) tcpAttempt {
	return func(ctx context.Context, ready func()) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil || !net.ParseIP(host).IsLoopback() || protect == nil {
			return nil, errors.New("local fixture only")
		}
		d := net.Dialer{ControlContext: func(c context.Context, _, _ string, fd syscall.RawConn) error {
			if err := protect(c, fd); err != nil {
				return err
			}
			ready()
			return nil
		}}
		return d.DialContext(ctx, "tcp", addr)
	}
}

func TestRealLoopback(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var calls atomic.Int32
	local := localAttempt(l.Addr().String(), func(_ context.Context, fd syscall.RawConn) error {
		return fd.Control(func(uintptr) { calls.Add(1) })
	})
	var started atomic.Int32
	c, err := selectTCP(ctx, make(chan struct{}, 1), func(child context.Context, ready func()) (net.Conn, error) {
		n := started.Add(1)
		socket, err := local(child, ready)
		if err == nil && n == 1 {
			<-child.Done()
		}
		return socket, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
	if _, err = c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	c.Close()
	deadline, _ := ctx.Deadline()
	l.(*net.TCPListener).SetDeadline(deadline)
	total := 0
	for range 2 {
		p, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		p.SetDeadline(deadline)
		b, e := io.ReadAll(p)
		p.Close()
		if e != nil {
			t.Fatal(e)
		}
		total += len(b)
	}
	if total != 1 {
		t.Fatal(total)
	}
}
