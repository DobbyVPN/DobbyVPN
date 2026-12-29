package platform_engine

import (
	"errors"
	"golang.org/x/sys/windows"
	w "golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"net/netip"
	"os"
	"time"
)

// One diagnostic run. The injected input affects only the decision function.
// The real competitor and all OS route costs are left intact.
func (s *WindowsPriorityWatch) control() (err error) {
	const marker = `C:\ProgramData\dobby527.control`
	fi, e := os.Lstat(marker)
	if e != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
		return nil
	}
	base, e := adapter.readMetric()
	if e != nil {
		return e
	}
	s.simulateTie = true
	defer func() { s.simulateTie = false; err = errors.Join(err, s.undo()) }()
	if e = s.refresh(); e != nil {
		return e
	}
	if !adapter.priority.pending {
		return os.WriteFile(marker, []byte("preconditions-missing"), 0600)
	}
	p := netip.MustParsePrefix("192.0.2.123/32")
	hop := netip.MustParseAddr("0.0.0.0")
	rows, e := w.GetIPForwardTable2(windows.AF_INET)
	if e != nil {
		return e
	}
	for _, r := range rows {
		if r.DestinationPrefix.Prefix() == p {
			return errors.New("527 reserved route exists")
		}
	}
	added := false
	remove := func() error {
		if !added {
			return nil
		}
		r, e := s.id.Route(p, hop)
		if e != nil {
			return e
		}
		if !s.same() || r.Metric != 527 || r.InterfaceLUID != s.id {
			return errors.New("527 route ownership changed")
		}
		if e = s.id.DeleteRoute(p, hop); e == nil {
			added = false
		}
		return e
	}
	defer func() { err = errors.Join(err, remove()) }()
	wait := func(active bool) error {
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				return errors.New("527 state transition missing")
			case <-s.events:
				if e := s.refresh(); e != nil {
					return e
				}
				cur, e := adapter.readMetric()
				if e != nil {
					return e
				}
				if adapter.priority.pending == active && ((active && cur.owned()) || (!active && cur.automatic)) {
					return nil
				}
			}
		}
	}
	if e = s.id.AddRoute(p, hop, 527); e != nil {
		return e
	}
	added = true
	if e = wait(false); e != nil {
		return e
	}
	if e = remove(); e != nil {
		return e
	}
	if e = wait(true); e != nil {
		return e
	}
	if e = s.undo(); e != nil {
		return e
	}
	cur, e := adapter.readMetric()
	if e != nil || !cur.automatic || !base.automatic || adapter.metricKey != "" {
		return errors.New("527 rollback unverified")
	}
	return os.WriteFile(marker, []byte("applied-suspended-resumed-restored"), 0600)
}
