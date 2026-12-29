package platform_engine

import (
	"net/netip"
	"testing"
)

func TestConditionalActiveRouteChanges(t *testing.T) {
	dns := []netip.Addr{netip.MustParseAddr("9.9.9.9"), netip.MustParseAddr("1.1.1.1")}
	redirects := []priorityRoute{{netip.MustParsePrefix("0.0.0.0/1"), true, false, true}, {netip.MustParsePrefix("128.0.0.0/1"), true, false, true}}
	normal := windowsMetric{5, true}
	for _, tc := range []struct {
		name  string
		route priorityRoute
		ok    bool
	}{
		{"foreign half", priorityRoute{prefix: netip.MustParsePrefix("0.0.0.0/1")}, false},
		{"dns host", priorityRoute{prefix: netip.MustParsePrefix("9.9.9.9/32")}, false},
		{"other dns", priorityRoute{prefix: netip.MustParsePrefix("1.0.0.0/8")}, false},
		{"unmanaged", priorityRoute{prefix: netip.MustParsePrefix("192.0.2.123/32"), own: true}, false},
		{"default", priorityRoute{prefix: netip.MustParsePrefix("0.0.0.0/0")}, true},
		{"unknown", priorityRoute{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !mayPrioritize(normal, 5, dns, redirects) {
				t.Fatal("baseline")
			}
			if mayPrioritize(normal, 5, dns, append(redirects, tc.route)) != tc.ok {
				t.Fatal("unexpected route decision")
			}
			if !mayPrioritize(normal, 5, dns, redirects) {
				t.Fatal("removal")
			}
		})
	}
	for v := uint32(0); v < 65; v++ {
		for other := uint32(0); other < 65; other++ {
			if mayPrioritize(windowsMetric{v, true}, other, dns, redirects) != (other > 1 && v >= other) {
				t.Fatalf("base=%d peer=%d", v, other)
			}
			if mayPrioritize(windowsMetric{v, false}, other, dns, redirects) {
				t.Fatal("manual metric changed")
			}
		}
	}
	if mayPrioritize(normal, 5, dns[:1], redirects) || mayPrioritize(normal, 5, dns, redirects[:1]) {
		t.Fatal("partial snapshot")
	}
}
func TestAutomaticMetricRecomputedAfterRestore(t *testing.T) {
	p := windowsPriority{previous: windowsMetric{5, true}, pending: true}
	state := windowsMetric{1, false}
	err := p.restore(func() (windowsMetric, error) { return state, nil }, func(m windowsMetric) error {
		if !m.automatic {
			t.Fatal("must restore automatic mode")
		}
		state = windowsMetric{15, true}
		return nil
	})
	if err != nil || p.pending || state.value != 15 {
		t.Fatal("recomputed automatic metric lost")
	}
}
