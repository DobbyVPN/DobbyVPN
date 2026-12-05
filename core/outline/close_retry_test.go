package outline

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
)

var errCloseNotify = errors.New("tls: failed to send closeNotify alert (but connection was closed anyway): write: broken pipe")

// scriptedCloseConn answers Close from a script: the first answer, then the
// answer to every later call. The underlying pipe is always closed.
type scriptedCloseConn struct {
	net.Conn
	mu    sync.Mutex
	calls int
	first error
	later error
}

func newScriptedCloseConn(t *testing.T, first, later error) *scriptedCloseConn {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })
	return &scriptedCloseConn{Conn: local, first: first, later: later}
}

func (c *scriptedCloseConn) Close() error {
	_ = c.Conn.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls == 1 {
		return c.first
	}
	return c.later
}

func (c *scriptedCloseConn) setLater(err error) {
	c.mu.Lock()
	c.later = err
	c.mu.Unlock()
}

func (c *scriptedCloseConn) closeCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// newBareDevice is an Outline device with an owned listener and no SOCKS
// server, so a test controls every tracked connection and worker.
func newBareDevice(t *testing.T) *OutlineDevice {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Tests that never call device.Close still release the listener.
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &OutlineDevice{ctx: ctx, cancel: cancel, connections: make(map[*ownedConn]struct{}), listener: listener}
}

func trackOwned(t *testing.T, device *OutlineDevice, conn net.Conn) *ownedConn {
	t.Helper()
	tracked, err := device.track(conn)
	if err != nil {
		t.Fatal(err)
	}
	return tracked.(*ownedConn)
}

func TestOwnedConnCloseRetryReleasesWhenTransportIsAlreadyClosed(t *testing.T) {
	for name, later := range map[string]error{"ErrClosed": net.ErrClosed, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			device := newBareDevice(t)
			conn := newScriptedCloseConn(t, errCloseNotify, later)
			owned := trackOwned(t, device, conn)

			if err := owned.Close(); !errors.Is(err, errCloseNotify) {
				t.Fatalf("Close returned %v; want the first close error for the caller", err)
			}
			if conn.closeCalls() != 2 {
				t.Fatalf("transport Close called %d times; want one retry", conn.closeCalls())
			}
			if left := trackedConnections(device); left != 0 {
				t.Fatalf("released connection stayed in the table: %d entries", left)
			}
			if err := owned.Close(); err != nil || conn.closeCalls() != 2 {
				t.Fatalf("second ownedConn.Close = %v after %d transport closes; want nil and no new close", err, conn.closeCalls())
			}
		})
	}
}

func TestOwnedConnClosePersistentErrorKeepsEntryForStop(t *testing.T) {
	device := newBareDevice(t)
	persistent := errors.New("close failed")
	conn := newScriptedCloseConn(t, persistent, persistent)
	owned := trackOwned(t, device, conn)

	if err := owned.Close(); !errors.Is(err, persistent) {
		t.Fatalf("Close returned %v; want %v", err, persistent)
	}
	if conn.closeCalls() != 2 {
		t.Fatalf("transport Close called %d times; want one retry", conn.closeCalls())
	}
	if left := trackedConnections(device); left != 1 {
		t.Fatalf("table has %d entries; a close that really failed must stay for Stop", left)
	}
	// A later close that succeeds releases the entry.
	conn.setLater(net.ErrClosed)
	if err := owned.Close(); err != nil {
		t.Fatalf("Close after recovery returned %v", err)
	}
	if left := trackedConnections(device); left != 0 {
		t.Fatalf("table has %d entries after a successful close", left)
	}
}

func TestOwnedConnCloseFirstErrClosedNeedsNoRetry(t *testing.T) {
	device := newBareDevice(t)
	conn := newScriptedCloseConn(t, net.ErrClosed, errors.New("unexpected retry"))
	owned := trackOwned(t, device, conn)
	if err := owned.Close(); err != nil {
		t.Fatalf("Close returned %v; want nil", err)
	}
	if conn.closeCalls() != 1 || trackedConnections(device) != 0 {
		t.Fatalf("closeCalls=%d entries=%d; want 1 and 0", conn.closeCalls(), trackedConnections(device))
	}
}
