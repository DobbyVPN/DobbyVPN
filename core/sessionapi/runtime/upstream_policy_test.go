package runtime

import (
	"context"
	"errors"
	"net"
	"net/netip"
	goruntime "runtime"
	"testing"
	"testing/synctest"
	"time"

	"core/common"
	"core/dnscache"
	"core/iprange"
	"core/protocol"
	"core/sessionapi"

	M "github.com/xjasonlyu/tun2socks/v2/metadata"
)

type endpointInventoryDevice struct{ ips []net.IP }

func (*endpointInventoryDevice) Open(int, string) error  { return nil }
func (*endpointInventoryDevice) Close() error            { return nil }
func (*endpointInventoryDevice) GetProxyAddr() string    { return "127.0.0.1:1" }
func (d *endpointInventoryDevice) UpstreamIPs() []net.IP { return d.ips }

func TestProtocolEndpointsDoNotAuthorizeApplicationBypass(t *testing.T) {
	for _, excluded := range []bool{false, true} {
		cache := dnscache.New()
		current := []string{"192.0.2.10", "2001:db8::10"}
		r := &runtime{options: Options{NewDevice: func(context.Context, sessionapi.RuntimeProfile, *dnscache.Cache) (protocol.ProtocolDevice, error) {
			return &endpointInventoryDevice{ips: []net.IP{net.ParseIP(current[0]), net.ParseIP(current[1])}}, nil
		}}, network: &networkOwner{ref: sessionapi.SessionRef{SessionID: "s", Generation: 1}, cache: cache, core: idleCore{}}}
		for generation := uint64(1); generation <= 2; generation++ {
			profile := sessionapi.RuntimeProfile{Config: protocol.Config{TrustTunnel: map[string]any{"endpoint": true}}}
			if excluded {
				ranges := make([]iprange.Range, 0, len(current))
				for _, host := range current {
					address := netip.MustParseAddr(host)
					ranges = append(ranges, iprange.Range{First: address, Last: address})
				}
				profile.ExcludeSet = iprange.New(ranges)
			}
			lease, err := r.startLocked(context.Background(), sessionapi.SessionRef{SessionID: "s", Generation: generation}, profile)
			if err != nil {
				t.Fatal(err)
			}
			for _, address := range current {
				for _, network := range []M.Network{M.TCP, M.UDP} {
					for _, port := range []uint16{53, 443} {
						metadata := &M.Metadata{Network: network, DstIP: netip.MustParseAddr(address), DstPort: port}
						want := excluded
						if port == 53 && goruntime.GOOS == "darwin" {
							want = false
						}
						if got := lease.bypass.IsBypass(metadata); got != want {
							t.Fatalf("excluded=%v address=%s network=%v port=%d bypass=%v", excluded, address, network, port, got)
						}
					}
				}
			}
			if err := lease.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			current = []string{"192.0.2.20", "2001:db8::20"}
		}
		cache.Close()
	}
}

// A protocol deadline must leave the undo entry and active attempt retained.
func TestProtocolCleanupDeadlineRetainsRuntimeLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := make(chan struct{})
		d := &pendingCleanupDevice{held: held}
		cache := dnscache.New()
		defer cache.Close()
		r := &runtime{active: true, options: Options{NewDevice: func(context.Context, sessionapi.RuntimeProfile, *dnscache.Cache) (protocol.ProtocolDevice, error) {
			return d, nil
		}}, network: &networkOwner{ref: sessionapi.SessionRef{SessionID: "s", Generation: 1}, cache: cache, core: idleCore{}}}
		lease, err := r.startLocked(context.Background(), sessionapi.SessionRef{SessionID: "s", Generation: 1}, sessionapi.RuntimeProfile{Config: protocol.Config{OutlineURL: "ss://example.test"}})
		if err != nil {
			t.Fatal(err)
		}
		lease.setOnDone(r.releaseActive)
		expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if err := lease.Stop(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if !r.active || len(lease.undo) == 0 || lease.stopped {
			t.Fatal("runtime released pending cleanup")
		}
		close(held)
		if err := lease.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if r.active || len(lease.undo) != 0 || !lease.stopped {
			t.Fatal("runtime failed to release drained cleanup")
		}
	})
}

type pendingCleanupDevice struct {
	cleanup common.Cleanup
	held    chan struct{}
}

func (*pendingCleanupDevice) Open(int, string) error { return nil }
func (*pendingCleanupDevice) GetProxyAddr() string   { return "127.0.0.1:1" }
func (d *pendingCleanupDevice) Close() error         { return d.CloseContext(context.Background()) }
func (d *pendingCleanupDevice) CloseContext(ctx context.Context) error {
	return d.cleanup.CloseContext(ctx, func() error { <-d.held; return nil })
}
