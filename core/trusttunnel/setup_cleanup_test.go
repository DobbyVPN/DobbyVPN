package trusttunnel

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"core/common"
	"core/dnscache"
	tt "trusttunnel-go/manager"
)

func TestEndpointTCPSetupExpiresWhileForwarderLives(t *testing.T) {
	// The setup context is controlled by a barrier; production timeout behavior
	// is separately covered with the fake clock in common and Outline.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tcp, udp, err := listenEndpointPair(ctx, &net.ListenConfig{})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan context.Context, 1)
	ended := make(chan struct{})
	expire := make(chan struct{})
	f := &endpointForwarder{ctx: ctx, cancel: cancel, tcp: tcp, udp: udp, address: "192.0.2.1:443",
		connections: make(map[*endpointConn]struct{}), peers: make(map[string]*endpointConn),
		setupContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			setupCtx, setupCancel := context.WithCancel(parent)
			go func() {
				select {
				case <-expire:
					setupCancel()
				case <-setupCtx.Done():
				}
			}()
			return setupCtx, setupCancel
		},
		dialTCP: func(ctx context.Context, _ *dnscache.Cache, _, _ string) (net.Conn, error) {
			started <- ctx
			<-ctx.Done()
			close(ended)
			return nil, ctx.Err()
		},
	}
	f.workers.Add(1)
	go f.acceptTCP()
	defer f.Close()
	local, err := (&net.Dialer{}).DialContext(ctx, "tcp", f.localAddress())
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("endpoint dial did not start")
	}
	local.Close()
	close(expire)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("endpoint setup survived expiry")
	}
	if f.ctx.Err() != nil {
		t.Fatal("forwarder retired")
	}
}

type heldNative struct{ started, release chan struct{} }

func (n *heldNative) Stop()                                       { close(n.started); <-n.release }
func (*heldNative) Start(string) error                            { return nil }
func (*heldNative) SetStateChangedCallback(tt.StateChangedFunc)   {}
func (*heldNative) SetLogCallback(tt.LogFunc)                     {}
func (*heldNative) SetProtectSocketCallback(tt.ProtectSocketFunc) {}

func TestCloseContextRetainsNativeOwnerUntilStopAndWorkersDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nativeOwner <- struct{}{}
		ctx, cancel := context.WithCancel(context.Background())
		native := &heldNative{started: make(chan struct{}), release: make(chan struct{})}
		fctx, fcancel := context.WithCancel(ctx)
		f := &endpointForwarder{ctx: fctx, cancel: fcancel, tcp: emptyListener{}, udp: emptyPacket{}, connections: make(map[*endpointConn]struct{})}
		f.workers.Add(1)
		d := &TrustTunnelDevice{ctx: ctx, cancel: cancel, nativeOwned: true, trusttunnelInstance: native, forwarders: []*endpointForwarder{f}}
		expired, finish := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer finish()
		if err := d.CloseContext(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		<-native.started
		if len(nativeOwner) != 1 {
			t.Fatal("native ownership released before Stop finished")
		}
		results := make(chan error, 1)
		go func() { results <- d.CloseContext(context.Background()) }()
		close(native.release)
		synctest.Wait()
		if len(nativeOwner) != 1 {
			t.Fatal("native ownership released before forwarder drained")
		}
		select {
		case err := <-results:
			t.Fatalf("cleanup finished with held worker: %v", err)
		default:
		}
		f.workers.Done()
		if err := <-results; err != nil {
			t.Fatal(err)
		}
		if len(nativeOwner) != 0 || !d.closed {
			t.Fatal("cleanup did not release ownership")
		}
		if err := d.CloseContext(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

type emptyListener struct{ net.Listener }

func (emptyListener) Close() error { return nil }

type emptyPacket struct{ net.PacketConn }

func (emptyPacket) Close() error { return nil }

// Ensure the shared setup policy preserves a shorter caller deadline.
func TestEndpointSetupHonorsInheritedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ctx, finish := common.SetupContext(parent)
		defer finish()
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) || parent.Err() == nil {
			t.Fatal("inherited deadline lost")
		}
	})
}
