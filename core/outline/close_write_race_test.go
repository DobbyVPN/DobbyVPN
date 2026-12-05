package outline

import (
	"net"
	"sync"
	"testing"
)

// unsyncHalfCloseConn writes the same unsynchronized state from CloseWrite and
// Close, as the SDK's WebSocket stream does, so the race detector reports any
// overlap of the two calls.
type unsyncHalfCloseConn struct {
	net.Conn
	writeErr    error
	closeWrites int
}

func (c *unsyncHalfCloseConn) CloseWrite() error {
	c.writeErr = net.ErrClosed
	c.closeWrites++
	return nil
}

func (c *unsyncHalfCloseConn) Close() error {
	c.writeErr = net.ErrClosed
	return c.Conn.Close()
}

// The SOCKS relay half-closes its target from one goroutine while another
// closes it; ownedConn must not let the transport see both at once.
func TestOwnedConnCloseWriteDoesNotOverlapClose(t *testing.T) {
	for range 50 {
		device := newBareDevice(t)
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		owned := trackOwned(t, device, &unsyncHalfCloseConn{Conn: local})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = owned.CloseWrite() }()
		go func() { defer wg.Done(); _ = owned.Close() }()
		wg.Wait()
	}
}

func TestOwnedConnCloseWriteAfterCloseIsNoOp(t *testing.T) {
	device := newBareDevice(t)
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })
	conn := &unsyncHalfCloseConn{Conn: local}
	owned := trackOwned(t, device, conn)

	if err := owned.CloseWrite(); err != nil || conn.closeWrites != 1 {
		t.Fatalf("CloseWrite before Close: err=%v calls=%d", err, conn.closeWrites)
	}
	if err := owned.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owned.CloseWrite(); err != nil || conn.closeWrites != 1 {
		t.Fatalf("CloseWrite after Close: err=%v calls=%d; want a no-op", err, conn.closeWrites)
	}
}
