package platform_engine

import "fmt"

// Wintun uses IPv4 transport for both A and AAAA. When its automatic
// metric ties the uplink, DNS Client may wait for blocked uplink queries
// even after receiving the tunnel answer. Never change the uplink.
type windowsMetric struct {
	value     uint32
	automatic bool
}

type windowsPriority struct {
	previous windowsMetric
	pending  bool
}

func (p *windowsPriority) apply(read func() (windowsMetric, error), write func(windowsMetric) error) error {
	if p.pending {
		return fmt.Errorf("prior VPN metric still owned")
	}
	current, err := read()
	if err != nil {
		return fmt.Errorf("read VPN IPv4 metric: %w", err)
	}
	if !current.automatic && current.value <= 1 {
		return nil
	}
	// A setter may report an error after a partial change. Stop must
	// restore the snapshot even in that case.
	p.previous, p.pending = current, true
	target := windowsMetric{value: 1}
	if err := write(target); err != nil {
		return fmt.Errorf("set VPN IPv4 metric: %w", err)
	}
	actual, err := read()
	if err != nil {
		return fmt.Errorf("check VPN IPv4 metric: %w", err)
	}
	if actual != target {
		return fmt.Errorf("VPN IPv4 metric did not take effect")
	}
	return nil
}

func (p *windowsPriority) restore(read func() (windowsMetric, error), write func(windowsMetric) error) error {
	if !p.pending {
		return nil
	}
	if err := write(p.previous); err != nil {
		return fmt.Errorf("restore VPN IPv4 metric: %w", err)
	}
	current, err := read()
	if err != nil {
		return fmt.Errorf("check restored VPN IPv4 metric: %w", err)
	}
	// Windows recomputes automatic metrics when link speed changes.
	if current.automatic != p.previous.automatic || (!current.automatic && current.value != p.previous.value) {
		return fmt.Errorf("VPN IPv4 metric was not restored")
	}
	*p = windowsPriority{}
	return nil
}
