package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/proxy"
)

type pathHandle struct {
	owner  *flowOwner
	once   sync.Once
	closed atomic.Int32
}

func (h *pathHandle) Close() error {
	h.once.Do(func() { h.closed.Add(1); h.owner.release(h, nil) })
	return nil
}
func admitPath(t *testing.T, owner *flowOwner) *pathHandle {
	t.Helper()
	epoch, err := owner.beginPathDial()
	if err != nil {
		t.Fatal(err)
	}
	defer owner.endDial()
	h := &pathHandle{owner: owner}
	if !owner.trackPath(h, epoch) {
		t.Fatal("current path rejected")
	}
	return h
}

func TestPathRetirementCapturesOnlyObsoleteHandles(t *testing.T) {
	for _, reordered := range []bool{false, true} {
		var owner flowOwner
		a := admitPath(t, &owner)
		fromA, _ := owner.advancePath()
		b := admitPath(t, &owner)
		fromB, _ := owner.advancePath()
		c := admitPath(t, &owner)
		jobs := [][]io.Closer{fromA, fromB}
		if reordered {
			jobs[0], jobs[1] = jobs[1], jobs[0]
		}
		for _, handles := range jobs {
			closePathConnections(handles, 1, 1, 1)
		}
		if a.closed.Load() != 1 || b.closed.Load() != 1 || c.closed.Load() != 0 {
			t.Fatal("path closure reached a replacement or closed an old handle twice")
		}
		_ = c.Close()
		if err := owner.wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

type gatedPathProxy struct {
	proxy.Proxy
	entered chan struct{}
	release chan struct{}
	conn    net.Conn
}

func (p gatedPathProxy) DialContext(context.Context, *M.Metadata) (net.Conn, error) {
	close(p.entered)
	<-p.release
	return p.conn, nil
}
func TestPendingTCPDialCannotRegisterOnReplacementPath(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	proxy := gatedPathProxy{entered: make(chan struct{}), release: make(chan struct{}), conn: left}
	target := &DobbyProxy{generation: 1}
	done := make(chan error, 1)
	go func() {
		_, err := target.dialTCPRoute(context.Background(), &M.Metadata{}, "VPN", proxy, 1, "example.invalid:443", time.Now())
		done <- err
	}()
	select {
	case <-proxy.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not start")
	}
	target.flows.advancePath()
	replacement := admitPath(t, &target.flows)
	close(proxy.release)
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("late dial = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late dial hung")
	}
	if replacement.closed.Load() != 0 {
		t.Fatal("late dial closed the replacement")
	}
	_ = replacement.Close()
	if err := target.flows.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}
