// Disposable hosted diagnostic. No production imports or persistent configuration.
package main

import (
	"fmt"
	"golang.org/x/sys/windows"
	w "golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"time"
)

func check(ok bool, step string) {
	if !ok {
		panic(step)
	}
}
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

type metric struct {
	value uint32
	auto  bool
}

var fast = metric{1, false}

func read(id w.LUID) metric {
	r := must(id.IPInterface(windows.AF_INET))
	return metric{r.Metric, r.UseAutomaticMetric}
}
func apply(id w.LUID, from, to metric) {
	r := must(id.IPInterface(windows.AF_INET))
	check((metric{r.Metric, r.UseAutomaticMetric}) == from, "ownership")
	r.SitePrefixLength = 0
	r.Metric = to.value
	r.UseAutomaticMetric = to.auto
	check(r.Set() == nil, "set")
	check(read(id) == to, "verify")
}
func competitor(id w.LUID) uint32 {
	var lowest uint32
	for _, nic := range must(net.Interfaces()) {
		if nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagLoopback != 0 {
			continue
		}
		other := must(w.LUIDFromIndex(uint32(nic.Index)))
		if other == id {
			continue
		}
		for _, a := range must(other.DNS()) {
			if a.Unmap().Is4() {
				v := read(other).value
				check(v > 0, "unknown cost")
				if lowest == 0 || v < lowest {
					lowest = v
				}
				break
			}
		}
	}
	return lowest
}
func decide(id w.LUID, base metric) bool {
	lowest := competitor(id)
	fmt.Println("base", base, "competitor", lowest)
	if lowest <= 1 || base.value != lowest {
		return false
	}
	dns := must(id.DNS())
	have := false
	routes := must(w.GetIPForwardTable2(windows.AF_INET))
	halves := 0
	for _, r := range routes {
		p := r.DestinationPrefix.Prefix()
		if r.InterfaceLUID == id {
			if p.Bits() == 1 && r.Metric == 0 && r.NextHop.Addr().IsUnspecified() {
				halves++
			} else if r.Protocol != w.RouteProtocolLocal {
				return false
			}
			for _, s := range routes {
				if s.InterfaceLUID != id && s.DestinationPrefix.Prefix() == p {
					cost := uint64(s.Metric) + uint64(read(s.InterfaceLUID).value)
					if cost > uint64(r.Metric) && cost-uint64(r.Metric) <= 0xffffffff && competes(uint32(cost-uint64(r.Metric)), 5, base.value) {
						return false
					}
				}
			}
		}
		for _, a := range dns {
			if a.Unmap().Is4() {
				have = true
				if p.Bits() > 1 && p.Contains(a.Unmap()) {
					return false
				}
			}
		}
	}
	return halves == 2 && have
}
func main() {
	check(os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted" && os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("DOBBY_HOSTED_MINI") == "1" && os.Getenv("GITHUB_REF") == "refs/heads/diag/equal-windows-527", "scope")
	index := must(strconv.Atoi(os.Args[1]))
	id := must(w.LUIDFromIndex(uint32(index)))
	check(regexp.MustCompile("^DobbyVPN-[a-f0-9]{32}$").MatchString(must(net.InterfaceByIndex(index)).Name), "alias")
	check(uint64(id) == must(strconv.ParseUint(os.Args[2], 10, 64)), "identity")
	original := read(id)
	uplink := competitor(id)
	fmt.Println("base original", original, "uplink", uplink)
	check(original.auto && safeTie(original.value, uplink), "unexpected fixture")
	base := original
	if original.value != uplink {
		base = metric{uplink, false}
		// Check routes using the proposed metric before changing anything.
		check(decide(id, base), "unsafe tie fixture")
		defer func() {
			if read(id) == base {
				apply(id, base, original)
			}
			check(read(id) == original, "fixture rollback")
			fmt.Println("restored original", original)
		}()
		apply(id, original, base)
	}
	check(read(id) == base && base.value == competitor(id), "tie missing")
	owned := false
	restore := func() {
		if owned {
			if read(id) == fast {
				apply(id, fast, base)
			}
			owned = false
			check(read(id) == base, "external change")
			fmt.Println("restored", base)
		}
	}
	defer restore()
	reconcile := func() {
		if decide(id, base) {
			if !owned {
				owned = true
				apply(id, base, fast)
			}
		} else {
			restore()
		}
	}
	reconcile()
	initial := owned
	check(initial && read(id) == fast, "tie was not resolved")
	if os.Args[3] == "exercise" {
		p := netip.MustParsePrefix("192.0.2.123/32")
		hop := netip.MustParseAddr("0.0.0.0")
		for _, r := range must(w.GetIPForwardTable2(windows.AF_INET)) {
			check(r.DestinationPrefix.Prefix() != p, "reserved route exists")
		}
		events := make(chan w.MibNotificationType, 8)
		cb := must(w.RegisterRouteChangeCallback(func(k w.MibNotificationType, r *w.MibIPforwardRow2) {
			if r != nil && r.InterfaceLUID == id && r.DestinationPrefix.Prefix() == p {
				select {
				case events <- k:
				default:
				}
			}
		}))
		defer cb.Unregister()
		wait := func(kind w.MibNotificationType) {
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			for {
				select {
				case k := <-events:
					if k == kind {
						reconcile()
						return
					}
				case <-timer.C:
					panic("missing route event")
				}
			}
		}
		added := false
		remove := func() {
			if added {
				r := must(id.Route(p, hop))
				check(r.Metric == 527 && r.InterfaceLUID == id, "route ownership")
				check(id.DeleteRoute(p, hop) == nil, "delete")
				added = false
			}
		}
		defer remove()
		check(id.AddRoute(p, hop, 527) == nil, "add")
		added = true
		wait(w.MibAddInstance)
		check(!owned && read(id) == base, "suspend")
		fmt.Println("add verified")
		remove()
		wait(w.MibDeleteInstance)
		check(owned == initial && ((!owned && read(id) == base) || (owned && read(id) == fast)), "resume")
		fmt.Println("delete verified")
	}
	fmt.Println("READY", owned, read(id))
	var b [1]byte
	os.Stdin.Read(b[:])
	restore()
	check(read(id) == base, "final state")
	fmt.Println("DONE")
}
