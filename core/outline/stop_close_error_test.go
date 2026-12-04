package outline

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// relayWorker stands for a SOCKS relay: it runs until its connection is
// closed, then finishes.
func relayWorker(t *testing.T, device *OutlineDevice, conn *scriptedCloseConn) *atomic.Bool {
	t.Helper()
	finished := &atomic.Bool{}
	if err := device.Submit(func() {
		buf := make([]byte, 1)
		_, _ = conn.Conn.Read(buf) // returns once the pipe is closed
		time.Sleep(50 * time.Millisecond)
		finished.Store(true)
	}); err != nil {
		t.Fatal(err)
	}
	return finished
}

func TestStopWaitsForWorkersWhenCloseErrorIsAcknowledged(t *testing.T) {
	device := newBareDevice(t)
	conn := newScriptedCloseConn(t, errCloseNotify, net.ErrClosed)
	trackOwned(t, device, conn)
	finished := relayWorker(t, device, conn)

	if err := device.Close(); err != nil {
		t.Fatalf("Stop returned %v; an acknowledged close released ownership", err)
	}
	if !finished.Load() {
		t.Fatal("Stop returned before the relay worker finished")
	}
	if left := trackedConnections(device); left != 0 {
		t.Fatalf("table has %d entries after Stop", left)
	}
}

func TestStopKeepsUnreleasedConnectionForRetry(t *testing.T) {
	device := newBareDevice(t)
	persistent := errors.New("close failed")
	conn := newScriptedCloseConn(t, persistent, persistent)
	trackOwned(t, device, conn)

	if err := device.Close(); !errors.Is(err, persistent) {
		t.Fatalf("Stop returned %v; want the real close failure", err)
	}
	if left := trackedConnections(device); left != 1 {
		t.Fatalf("table has %d entries; the unreleased connection must stay for retry", left)
	}
	conn.setLater(net.ErrClosed)
	if err := device.Close(); err != nil {
		t.Fatalf("retried Stop returned %v", err)
	}
	if left := trackedConnections(device); left != 0 {
		t.Fatalf("table has %d entries after the retried Stop", left)
	}
}

// A dial that completes after Stop began still hands its connection to the
// device; Stop closes it after the worker drain even when its first close fails.
func TestStopReleasesLateDialWithFailingFirstClose(t *testing.T) {
	device := newBareDevice(t)
	late := newScriptedCloseConn(t, errCloseNotify, net.ErrClosed)
	var trackErr error
	if err := device.Submit(func() {
		for {
			device.mu.Lock()
			closing := device.closing
			device.mu.Unlock()
			if closing {
				break
			}
			time.Sleep(time.Millisecond)
		}
		_, trackErr = device.track(late)
	}); err != nil {
		t.Fatal(err)
	}

	if err := device.Close(); err != nil {
		t.Fatalf("Stop returned %v", err)
	}
	if !errors.Is(trackErr, net.ErrClosed) {
		t.Fatalf("late track returned %v; want net.ErrClosed", trackErr)
	}
	if late.closeCalls() == 0 {
		t.Fatal("Stop did not close the late connection")
	}
	if left := trackedConnections(device); left != 0 {
		t.Fatalf("table has %d entries after Stop", left)
	}
}

// Relays closing their own connections while Stop closes the same table must
// neither close a transport more than close-plus-retry nor leave entries.
func TestConcurrentRelayCloseAndStop(t *testing.T) {
	device := newBareDevice(t)
	const n = 200
	conns := make([]*scriptedCloseConn, n)
	owned := make([]*ownedConn, n)
	for i := range n {
		conns[i] = newScriptedCloseConn(t, errCloseNotify, net.ErrClosed)
		owned[i] = trackOwned(t, device, conns[i])
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = owned[i].Close()
		}()
	}
	var stopErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		stopErr = device.Close()
	}()
	close(start)
	wg.Wait()

	if stopErr != nil {
		t.Fatalf("Stop returned %v", stopErr)
	}
	if left := trackedConnections(device); left != 0 {
		t.Fatalf("table has %d entries", left)
	}
	for i, conn := range conns {
		if calls := conn.closeCalls(); calls != 2 {
			t.Fatalf("connection %d: transport Close called %d times; want close plus one retry", i, calls)
		}
	}
}
