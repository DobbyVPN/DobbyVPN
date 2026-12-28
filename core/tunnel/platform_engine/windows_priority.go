package platform_engine

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Wintun uses IPv4 transport for both A and AAAA. When its automatic
// metric ties the uplink, DNS Client may wait for blocked uplink queries
// even after receiving the tunnel answer. Never change the uplink.
type windowsMetric struct {
	value     uint32
	automatic bool
}

var errMetricReplaced = errors.New("VPN metric no longer owned")

func (m windowsMetric) owned() bool { return !m.automatic && m.value == 1 }

type windowsPriority struct {
	previous windowsMetric
	pending  bool
}

func (p *windowsPriority) apply(read func() (windowsMetric, error), write, save func(windowsMetric) error) error {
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
	if err = save(current); err != nil {
		return fmt.Errorf("save VPN metric: %w", err)
	}
	// A setter may report an error after a partial change. Stop must
	// restore the snapshot even in that case.
	p.previous, p.pending = current, true
	target := windowsMetric{value: 1}
	if err = write(target); err != nil {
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
	// Stop and crash recovery may only undo the exact manual value we set.
	current, err := read()
	if err != nil {
		return fmt.Errorf("read VPN IPv4 metric before restore: %w", err)
	}
	if !current.owned() {
		*p = windowsPriority{}
		return nil
	}
	if err = write(p.previous); errors.Is(err, errMetricReplaced) {
		*p = windowsPriority{}
		return nil
	} else if err != nil {
		return fmt.Errorf("restore VPN IPv4 metric: %w", err)
	}
	current, err = read()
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

// Clear a crashed owner's record only after verification, or if another
// writer has already replaced our manual metric. Never replay a stale row.
func recoverMetric(saved windowsMetric, sameAdapter, ownerAlive bool, read func() (windowsMetric, error), write func(windowsMetric) error) (bool, error) {
	if !sameAdapter || ownerAlive {
		return false, nil
	}
	p := windowsPriority{previous: saved, pending: true}
	err := p.restore(read, write)
	return err == nil, err
}

func windowsRecoveryResult(firewallErr, metricErr error) error {
	if firewallErr != nil {
		firewallErr = fmt.Errorf("recover stale Windows IPv6 firewall rules: %w", firewallErr)
	}
	if metricErr != nil {
		metricErr = fmt.Errorf("recover Windows VPN IPv4 metrics: %w", metricErr)
	}
	return errors.Join(firewallErr, metricErr)
}

// A metric error remains diagnostic once all cleanup obligations are gone.
func windowsStopResult(metric, configuration, device, removal, guard error) error {
	if configuration == nil && device == nil && removal == nil && guard == nil {
		return nil
	}
	return errors.Join(metric, configuration, device, removal, guard)
}

type metricSnapshot struct {
	Name      string
	PID       uint32
	Created   int64
	Value     *uint32
	Automatic *bool
}

func decodeMetricSnapshot(data []byte) (metricSnapshot, error) {
	var s metricSnapshot
	if err := json.Unmarshal(data, &s); err != nil || s.Name == "" || s.PID == 0 || s.Created <= 0 ||
		s.Value == nil || s.Automatic == nil || (!*s.Automatic && *s.Value <= 1) {
		return metricSnapshot{}, errors.New("invalid VPN metric snapshot")
	}
	return s, nil
}
