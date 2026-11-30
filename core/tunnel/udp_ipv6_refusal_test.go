package tunnel

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// appDatagrams stands for an application's UDP flow inside the packet stack:
// every read returns the next datagram the application sent.
type appDatagrams struct {
	net.Conn // unused methods
	closed   atomic.Bool
	payload  string
}

func (a *appDatagrams) ReadFrom(b []byte) (int, net.Addr, error) {
	if a.closed.Load() {
		return 0, nil, net.ErrClosed
	}
	return copy(b, a.payload), &net.UDPAddr{IP: net.ParseIP("2620:fe::fe"), Port: 53}, nil
}
func (a *appDatagrams) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }
func (a *appDatagrams) Close() error                              { a.closed.Store(true); return nil }
func (a *appDatagrams) LocalAddr() net.Addr                       { return &net.UDPAddr{} }
func (a *appDatagrams) RemoteAddr() net.Addr                      { return &net.UDPAddr{} }
func (a *appDatagrams) ID() *stack.TransportEndpointID            { return &stack.TransportEndpointID{} }

// An IPv6 UDP flow opened while the IPv6 check was still running keeps going;
// once the attempt refuses IPv6, its next datagram ends the flow, so the
// application's following datagram opens a new flow that the packet stack
// answers with "unreachable".
func TestIPv6FlowOpenedDuringTheCheckEndsOnceIPv6IsRefused(t *testing.T) {
	for name, payload := range map[string]string{"datagram": "query", "empty datagram": ""} {
		t.Run(name, func(t *testing.T) {
			var refused atomic.Bool
			app := &appDatagrams{payload: payload}
			owner := &flowOwner{}
			origin := &trackedUDPOrigin{UDPConn: app, owner: owner, refused: refused.Load}
			if !owner.track(origin) {
				t.Fatal("track")
			}
			buffer := make([]byte, 64)
			if n, _, err := origin.ReadFrom(buffer); err != nil || n != len(payload) {
				t.Fatalf("while the check runs the flow must carry datagrams: n=%d err=%v", n, err)
			}
			refused.Store(true) // the check finished: no IPv6
			if _, _, err := origin.ReadFrom(buffer); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("the next datagram must end the flow, got %v", err)
			}
			if !app.closed.Load() {
				t.Fatal("the application's flow must be closed in the packet stack")
			}
		})
	}
}
