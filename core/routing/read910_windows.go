// Temporary hosted diagnostic. No setters, route changes or resolver requests.
package routing

import (
	"core/common"
	"core/log"
	"fmt"
	"golang.org/x/sys/windows"
	w "golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"net/netip"
)

func Read910(id w.LUID) string {
	if id == 0 {
		return "unavailable"
	}
	want := common.VPNDNSServers()
	servers, err := id.DNS()
	if err != nil || len(want) != 2 {
		return "unavailable"
	}
	v4, e4 := id.IPInterface(windows.AF_INET)
	v6, e6 := id.IPInterface(windows.AF_INET6)
	if e4 != nil || e6 != nil {
		return "unavailable"
	}
	role := func(a string) string {
		r, e := windowsBestRoute(netip.MustParseAddr(a))
		if e != nil {
			return "unknown"
		}
		if r.InterfaceLUID == id {
			return "owned"
		}
		return "other"
	}
	return fmt.Sprintf("dns=%s first=%s second=%s v4=%d auto4=%t v6=%d auto6=%t", dnsOrder(servers, want), role(want[0]), role(want[1]), v4.Metric, v4.UseAutomaticMetric, v6.Metric, v6.UseAutomaticMetric)
}
func read910Stage(stage string, id w.LUID) {
	log.Infof(Category, "diag910 stage=%s %s", stage, Read910(id))
}
func Group910(id w.LUID) string {
	table, err := w.GetIPForwardTable2(windows.AF_INET)
	if err != nil {
		return "unavailable"
	}
	v4, err := id.IPInterface(windows.AF_INET)
	if err != nil || v4.Metric <= 1 {
		return "unavailable"
	}
	classify := func(prefix string) string {
		p := netip.MustParsePrefix(prefix)
		var own, other uint64
		var gotOwn, gotOther bool
		for _, r := range table {
			if r.DestinationPrefix.Prefix() != p {
				continue
			}
			nic, e := r.InterfaceLUID.IPInterface(windows.AF_INET)
			if e != nil {
				return "unknown"
			}
			cost := uint64(r.Metric) + uint64(nic.Metric)
			if r.InterfaceLUID == id {
				if !gotOwn || cost < own {
					own = cost
				}
				gotOwn = true
			} else {
				if !gotOther || cost < other {
					other = cost
				}
				gotOther = true
			}
		}
		if !gotOwn || !gotOther {
			return "unpaired"
		}
		return order910(own, other) + "-to-" + order910(own-1, other)
	}
	return "multicast=" + classify("224.0.0.0/4") + " broadcast=" + classify("255.255.255.255/32")
}
