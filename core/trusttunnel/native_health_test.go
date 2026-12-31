package trusttunnel

import (
	"testing"
	tt "trusttunnel-go/manager"
)

func TestNativeHealthAttemptIsolation(t *testing.T) {
	d := &TrustTunnelDevice{readiness: newNativeReadiness()}
	next := &TrustTunnelDevice{readiness: newNativeReadiness()}
	r := d.readiness
	r.update(tt.StateConnected)
	r.update(tt.StateReconnecting)
	select {
	case <-d.TransportErrors():
		t.Fatal("transient reconnect reported as failure")
	default:
	}
	r.update(tt.StateError)
	if !d.TransportFailed() || r.update(tt.StateError) {
		t.Fatal("missing or duplicate error")
	}
	select {
	case <-d.TransportErrors():
	default:
		t.Fatal("monitor not notified")
	}
	r.update(tt.StateConnected)
	if d.TransportFailed() {
		t.Fatal("error survived reconnection")
	}
	r.close()
	if r.update(tt.StateError) || d.TransportFailed() {
		t.Fatal("late callback accepted")
	}
	select {
	case <-next.TransportErrors():
		t.Fatal("new generation received old error")
	default:
	}
}
