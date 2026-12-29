package platform_engine

import (
	"context"
	"core/common"
	"core/routing"
	"errors"
	"golang.org/x/sys/windows"
	"net"
	"sync"

	w "golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

// Callbacks only wake the retained network loop. They never write OS state.
type WindowsPriorityWatch struct {
	simulateTie       bool
	mu                sync.Mutex
	events            chan struct{}
	off               []func() error
	stopped, disabled bool
	id                w.LUID
	index             uint32
	key, name         string
	routes            func() bool
	speed             [2]uint64
}

func (s *WindowsPriorityWatch) Events() <-chan struct{} { return s.events }
func (s *WindowsPriorityWatch) wake() {
	select {
	case s.events <- struct{}{}:
	default:
	}
}

func WatchWindowsPriority(plan *routing.Plan, name string, routes func() bool) (*WindowsPriorityWatch, error) {
	s := &WindowsPriorityWatch{name: name, routes: routes, id: adapter.lastLUID, events: make(chan struct{}, 1)}
	_, err := plan.Acquire("Wintun DNS priority", func() error { return nil }, s.close)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return s, nil
	}
	nic, err := net.InterfaceByName(name)
	if err != nil || name != adapter.ownedAdapterName {
		s.disabled = true
		return s, nil
	}
	s.index = uint32(nic.Index)
	s.key, err = metricKeyFor(s.id)
	if err != nil {
		s.disabled = true
		return s, nil
	}
	r, err := w.RegisterRouteChangeCallback(func(_ w.MibNotificationType, _ *w.MibIPforwardRow2) { s.wake() })
	if err != nil {
		s.disabled = true
		return s, nil
	}
	s.off = append(s.off, r.Unregister)
	i, err := w.RegisterInterfaceChangeCallback(func(_ w.MibNotificationType, _ *w.MibIPInterfaceRow) { s.wake() })
	if err != nil {
		s.disabled = true
		return s, nil
	}
	s.off = append(s.off, i.Unregister)
	if err := s.control(); err != nil {
		return s, err
	}
	return s, s.refresh()
}

func (s *WindowsPriorityWatch) same() bool {
	if s.id != adapter.lastLUID || adapter.ownedAdapterName != s.name {
		return false
	}
	id, err := w.LUIDFromIndex(s.index)
	if err != nil || s.id != id {
		return false
	}
	key, err := metricKeyFor(id)
	return err == nil && key == s.key
}

func (s *WindowsPriorityWatch) eligible(base windowsMetric) bool {
	if !s.routes() {
		return false
	}
	nic, err := s.id.Interface()
	if err != nil || nic.Alias() != s.name {
		return false
	}
	speed := [2]uint64{nic.TransmitLinkSpeed, nic.ReceiveLinkSpeed}
	if adapter.priority.pending && speed != s.speed {
		return false
	}
	s.speed = speed
	dns, err := s.id.DNS()
	want := common.VPNDNSServers()
	if err != nil || len(dns) != len(want) {
		return false
	}
	for i := range dns {
		dns[i] = dns[i].Unmap()
		if dns[i].String() != want[i] {
			return false
		}
	}
	all, err := net.Interfaces()
	if err != nil {
		return false
	}
	var lowest uint32
	for _, n := range all {
		if n.Flags&net.FlagUp == 0 || n.Flags&net.FlagLoopback != 0 {
			continue
		}
		id, err := w.LUIDFromIndex(uint32(n.Index))
		if err != nil {
			return false
		}
		if id == s.id {
			continue
		}
		servers, err := id.DNS()
		if err != nil {
			return false
		}
		for _, a := range servers {
			if !a.Unmap().Is4() {
				continue
			}
			row, err := id.IPInterface(windows.AF_INET)
			if err != nil || row.Metric == 0 {
				return false
			}
			if lowest == 0 || row.Metric < lowest {
				lowest = row.Metric
			}
			break
		}
	}
	table, err := w.GetIPForwardTable2(windows.AF_INET)
	if err != nil {
		return false
	}
	rows := make([]priorityRoute, 0, len(table))
	for _, r := range table {
		rows = append(rows, priorityRoute{r.DestinationPrefix.Prefix(), r.InterfaceLUID == s.id, r.Protocol == w.RouteProtocolLocal, r.Metric == 0 && r.NextHop.Addr().IsUnspecified()})
	}
	if s.simulateTie && lowest > base.value {
		lowest = base.value
	}
	return mayPrioritize(base, lowest, dns, rows)
}

func (s *WindowsPriorityWatch) Refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.disabled {
		return nil
	}
	return s.refresh()
}

func (s *WindowsPriorityWatch) undo() error {
	if !s.same() {
		if adapter.priority.pending {
			return errors.New("priority adapter identity changed")
		}
		return nil
	}
	if err := adapter.priority.restore(adapter.readMetric, adapter.restoreMetric); err != nil {
		return err
	}
	if adapter.metricKey != "" {
		if err := clearWindowsMetric(adapter.metricKey); err != nil {
			return err
		}
		adapter.metricKey = ""
	}
	return nil
}

func (s *WindowsPriorityWatch) refresh() error {
	if !s.same() {
		s.disabled = true
		return s.undo()
	}
	cur, err := adapter.readMetric()
	if err != nil {
		return s.undo()
	}
	p := &adapter.priority
	if p.pending {
		if !cur.owned() {
			s.disabled = true
			return s.undo()
		}
		if !s.eligible(p.previous) {
			return s.undo()
		}
		return nil
	}
	if !s.eligible(cur) {
		return nil
	}
	read := func() (windowsMetric, error) {
		if !s.same() {
			return windowsMetric{}, errMetricReplaced
		}
		m, err := adapter.readMetric()
		if !p.pending && m != cur {
			return m, errMetricReplaced
		}
		return m, err
	}
	if err := p.apply(read, adapter.writeMetric, adapter.saveMetric); err != nil {
		s.disabled = true
		if errors.Is(err, errMetricReplaced) {
			*p = windowsPriority{}
		}
		return s.undo()
	}
	if !s.eligible(cur) {
		s.disabled = true
		return s.undo()
	}
	return nil
}

func (s *WindowsPriorityWatch) close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	var errs []error
	var pending []func() error
	for _, off := range s.off {
		if err := off(); err != nil {
			pending = append(pending, off)
			errs = append(errs, err)
		}
	}
	s.off = pending
	if adapter.priority.pending || adapter.metricKey != "" {
		errs = append(errs, s.undo())
	}
	return errors.Join(errs...)
}
