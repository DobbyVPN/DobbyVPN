package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"core/log"
)

// flowOwner retains completed routes and accounts for dials whose underlying
// proxy has not returned a socket yet. Closing seals the generation first;
// callers must close any later successful dial before ending that operation.
type flowOwner struct {
	mu          sync.Mutex
	pathEpoch   uint64
	closed      bool
	connections map[io.Closer]error
	pending     int
	settled     chan struct{}
	retired     chan struct{}
	tcpContext  context.Context
	cancelTCP   context.CancelFunc
}

func (o *flowOwner) done() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.retired == nil {
		o.retired = make(chan struct{})
		if o.closed {
			close(o.retired)
		}
	}
	return o.retired
}

func (o *flowOwner) beginDial() error {
	_, err := o.beginPathDial()
	return err
}

func (o *flowOwner) beginPathDial() (uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0, net.ErrClosed
	}
	if o.pending == 0 {
		o.settled = make(chan struct{})
	}
	o.pending++
	return o.pathEpoch, nil
}

// pendingTCPContext links a caller's dial to the engine generation. The raw
// local SOCKS connection uses this context through its complete handshake.
func (o *flowOwner) pendingTCPContext(parent context.Context) (dialCtx context.Context, finish func()) {
	o.mu.Lock()
	if o.tcpContext == nil {
		o.tcpContext, o.cancelTCP = context.WithCancel(context.Background())
	}
	generation, cancelGeneration, closed := o.tcpContext, o.cancelTCP, o.closed
	o.mu.Unlock()
	// Stop may seal the owner between beginDial and context registration.
	if closed {
		cancelGeneration()
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	stop := context.AfterFunc(generation, func() {
		cancel()
		close(done)
	})
	return ctx, func() {
		if !stop() {
			<-done
		}
		cancel()
	}
}

func (o *flowOwner) endDial() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pending--
	if o.pending == 0 {
		close(o.settled)
	}
}

func (o *flowOwner) cancelPendingTCP() {
	o.mu.Lock()
	cancel := o.cancelTCP
	o.tcpContext, o.cancelTCP = nil, nil
	o.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (o *flowOwner) track(conn io.Closer) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.trackLocked(conn, o.pathEpoch)
}

func (o *flowOwner) trackPath(conn io.Closer, epoch uint64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.trackLocked(conn, epoch)
}

func (o *flowOwner) trackLocked(conn io.Closer, epoch uint64) bool {
	if o.closed || epoch != o.pathEpoch {
		return false
	}
	if o.connections == nil {
		o.connections = make(map[io.Closer]error)
	}
	o.connections[conn] = nil
	return true
}

func (o *flowOwner) release(conn io.Closer, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil && !errors.Is(err, net.ErrClosed) {
		if o.connections == nil {
			o.connections = make(map[io.Closer]error)
		}
		// A late dial can fail to close before ever being registered. Retain
		// that residual lease even though the generation has been sealed.
		o.connections[conn] = err
	} else {
		delete(o.connections, conn)
	}
}

func (o *flowOwner) residualErrorLocked() error {
	errs := make([]error, 0, len(o.connections))
	for _, err := range o.connections {
		if err == nil {
			err = errors.New("route connection remains open")
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (o *flowOwner) sealAndClose() {
	o.mu.Lock()
	if !o.closed {
		o.closed = true
		if o.retired != nil {
			close(o.retired)
		}
	}
	connections := make([]io.Closer, 0, len(o.connections))
	for conn := range o.connections {
		connections = append(connections, conn)
	}
	pending, cancelTCP := o.pending, o.cancelTCP
	o.mu.Unlock()
	if cancelTCP != nil {
		cancelTCP()
	}
	log.Debugf(Category, "[Router] closing route flows completed=%d pendingDials=%d", len(connections), pending)
	for _, conn := range connections {
		// Each tracked handle records its latest error and unregisters only
		// after closure succeeds. A later cleanup attempt can retry failures.
		_ = conn.Close()
	}
}

func (o *flowOwner) wait(ctx context.Context) error {
	o.mu.Lock()
	pending, settled := o.pending, o.settled
	o.mu.Unlock()
	if pending != 0 {
		select {
		case <-settled:
		case <-ctx.Done():
			o.mu.Lock()
			pending, closeErr := o.pending, o.residualErrorLocked()
			o.mu.Unlock()
			if pending != 0 {
				err := fmt.Errorf("route cleanup has %d unresolved dials: %w", pending, ctx.Err())
				err = errors.Join(closeErr, err)
				log.Errorf(Category, "[Router] route flow cleanup incomplete pendingDials=%d err=%v", pending, err)
				return err
			}
		}
	}
	o.mu.Lock()
	err := o.residualErrorLocked()
	o.mu.Unlock()
	if err != nil {
		log.Errorf(Category, "[Router] route flow cleanup failed pendingDials=0 err=%v", err)
	} else {
		log.Debugf(Category, "[Router] route flows closed pendingDials=0")
	}
	return err
}

// Advance admission and capture old handles atomically. Closing is deliberately
// outside the lock: wrappers unregister themselves and can finish later.
func (o *flowOwner) advancePath() ([]io.Closer, context.CancelFunc) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pathEpoch++
	connections := make([]io.Closer, 0, len(o.connections))
	for conn := range o.connections {
		connections = append(connections, conn)
	}
	cancel := o.cancelTCP
	o.tcpContext, o.cancelTCP = nil, nil
	return connections, cancel
}
